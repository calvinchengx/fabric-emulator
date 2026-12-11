package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/calvinchengx/fabric-emulator/internal/store"
	"github.com/calvinchengx/fabric-emulator/internal/warehouse"
)

// shortcutRig adds a source lakehouse in a second workspace admin owns, and a
// shortcut Files/ref in the loading lakehouse onto its Files/data.
func shortcutRig(t *testing.T) (loadRig, *store.Item) {
	t.Helper()
	rig := newLoadRig(t)
	far := &store.Workspace{DisplayName: "far"}
	if err := rig.st.CreateWorkspace(far, store.Principal{ID: admin.ID, Type: admin.Type}); err != nil {
		t.Fatal(err)
	}
	src := seedItem(t, rig.st, far.ID, "Lakehouse", "source")
	for path, content := range map[string]string{
		"Files/data/a.csv":        "id,name\n1,ann\n",
		"Files/data/b.csv":        "id,name\n2,bob\n",
		"Files/data/_SUCCESS":     "done",
		"Files/data/deep/c.csv":   "id,name\n3,cat\n",
		"Files/elsewhere/no.csv":  "id,name\n9,no\n",
		"Files/database/also.csv": "id,name\n8,no\n",
	} {
		if err := rig.st.CreateOneLakePath(&store.OneLakePath{WorkspaceID: far.ID, ItemID: src.ID, RelPath: path, Content: []byte(content)}, false); err != nil {
			t.Fatal(err)
		}
	}
	if err := rig.st.CreateShortcut(&store.Shortcut{ItemID: rig.lake.ID, Path: "Files", Name: "ref",
		TargetType: "OneLake", TargetWorkspace: far.ID, TargetItem: src.ID, TargetPath: "Files/data"}); err != nil {
		t.Fatal(err)
	}
	return rig, src
}

func TestLoadTableThroughAOneLakeShortcut(t *testing.T) {
	for _, c := range []struct {
		name, body string
		rows       int
	}{
		{"a file", `{"relativePath":"Files/ref/a.csv","pathType":"File"}`, 1},
		{"a file below", `{"relativePath":"Files/ref/deep/c.csv","pathType":"File"}`, 1},
		// The target's own folder has no row, as a folder the emulator wrote has none.
		{"the shortcut as a folder", `{"relativePath":"Files/ref","pathType":"Folder"}`, 2},
		{"the shortcut, recursive", `{"relativePath":"Files/ref","pathType":"Folder","recursive":true}`, 3},
		{"a folder below it", `{"relativePath":"Files/ref/deep","pathType":"Folder"}`, 1},
		// a, b, in/a, in/b, in/deep/c, and the three behind the shortcut.
		{"a recursive folder holding it", `{"relativePath":"Files","pathType":"Folder","recursive":true}`, 6},
		// A shortcut is a folder, so a flat load of its parent does not enter it.
		{"a flat folder holding it", `{"relativePath":"Files/in","pathType":"Folder"}`, 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			rig, _ := shortcutRig(t)
			op := rig.operation(t, rig.load(admin, "t", c.body))
			if op.Status != store.OpSucceeded {
				t.Fatalf("operation = %+v", op)
			}
			if n := rig.rows(t, "t"); n != c.rows {
				t.Fatalf("rows = %d, want %d", n, c.rows)
			}
		})
	}
}

func TestLoadTableThroughAShortcutRefusals(t *testing.T) {
	file := `{"relativePath":"Files/ref/a.csv","pathType":"File"}`
	folder := `{"relativePath":"Files/ref","pathType":"Folder"}`
	under := `{"relativePath":"Files","pathType":"Folder","recursive":true}`

	// Contributor on the loading workspace is not a role on the target's.
	rig, _ := shortcutRig(t)
	writer := *nobody
	if err := rig.st.CreateRoleAssignment(&store.RoleAssignment{WorkspaceID: rig.ws.ID,
		Principal: store.Principal{ID: writer.ID, Type: writer.Type}, Role: store.RoleContributor}); err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{file, folder, under} {
		op := rig.operation(t, rig.load(&writer, "t", body))
		if op.Status != store.OpFailed || !strings.Contains(op.Error.Message, "target workspace") {
			t.Fatalf("%s without a role on the target: %+v", body, op)
		}
	}
	if _, err := warehouse.ReadDeltaTable(rig.st, rig.lake.ID, "t"); err == nil {
		t.Fatal("a refused load left a table")
	}

	for _, c := range []struct{ body, want string }{
		{`{"relativePath":"Files/ref/none.csv","pathType":"File"}`, "there is no file at Files/ref/none.csv"},
		{`{"relativePath":"Files/ref/deep","pathType":"File"}`, "is a folder"},
		// The target of the shortcut has no row of its own, and is still a folder.
		{`{"relativePath":"Files/ref","pathType":"File"}`, "is a folder"},
		{`{"relativePath":"Files/ref/none","pathType":"Folder"}`, "there is no .csv file in Files/ref/none"},
	} {
		rig, _ := shortcutRig(t)
		op := rig.operation(t, rig.load(admin, "t", c.body))
		if op.Status != store.OpFailed || !strings.Contains(op.Error.Message, c.want) {
			t.Errorf("%s: %+v, want %q", c.body, op, c.want)
		}
	}
}

func TestLoadTableThroughAnExternalShortcut(t *testing.T) {
	// An S3-shaped target: a delimited listing, and the objects themselves.
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Query().Get("list-type") == "2" && r.URL.Query().Get("prefix") == "sales/":
			_, _ = fmt.Fprint(w, `<ListBucketResult><Contents><Key>sales/</Key></Contents>`+
				`<Contents><Key>sales/b.csv</Key></Contents><Contents><Key>sales/a.csv</Key></Contents>`+
				`<Contents><Key>sales/readme.txt</Key></Contents><Contents><Key>sales/old/z.csv</Key></Contents></ListBucketResult>`)
		case r.URL.Query().Get("list-type") == "2" && r.URL.Query().Get("prefix") == "sales/gone/":
			_, _ = fmt.Fprint(w, `<ListBucketResult><Contents><Key>sales/gone/x.csv</Key></Contents></ListBucketResult>`)
		case r.URL.Query().Get("list-type") == "2":
			w.WriteHeader(http.StatusForbidden)
		case r.URL.Path == "/sales/a.csv":
			_, _ = fmt.Fprint(w, "id,name\n1,x\n")
		case r.URL.Path == "/sales/b.csv":
			_, _ = fmt.Fprint(w, "id,name\n2,x\n")
		case r.URL.Path == "/sales/old/z.csv":
			_, _ = fmt.Fprint(w, "id,name\n3,x\n")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer target.Close()
	newRig := func(t *testing.T) loadRig {
		rig := newLoadRig(t)
		conn := &store.Connection{DisplayName: "s3", CredentialsJSON: `{"credentialType":"Basic","username":"AKIA","password":"secret"}`}
		if err := rig.st.CreateConnection(conn); err != nil {
			t.Fatal(err)
		}
		if err := rig.st.CreateShortcut(&store.Shortcut{ItemID: rig.lake.ID, Path: "Files", Name: "s3",
			TargetType: "AmazonS3", TargetLocation: target.URL, TargetPath: "sales", ConnectionID: conn.ID}); err != nil {
			t.Fatal(err)
		}
		return rig
	}

	for body, rows := range map[string]int{
		`{"relativePath":"Files/s3/a.csv","pathType":"File"}`:              1,
		`{"relativePath":"Files/s3","pathType":"Folder"}`:                  2,
		`{"relativePath":"Files/s3","pathType":"Folder","recursive":true}`: 3,
		// The lakehouse's own three rows as well as the three behind the shortcut.
		`{"relativePath":"Files","pathType":"Folder","recursive":true}`: 6,
	} {
		rig := newRig(t)
		if op := rig.operation(t, rig.load(admin, "t", body)); op.Status != store.OpSucceeded || rig.rows(t, "t") != rows {
			t.Errorf("%s: %+v, want %d rows", body, op, rows)
		}
	}
	for body, want := range map[string]string{
		`{"relativePath":"Files/s3/none.csv","pathType":"File"}`: "Files/s3/none.csv: external target returned HTTP 404",
		// Listed and then unreadable, and not listable at all.
		`{"relativePath":"Files/s3/gone","pathType":"Folder"}`:   "Files/s3/gone/x.csv",
		`{"relativePath":"Files/s3/denied","pathType":"Folder"}`: "HTTP 403",
	} {
		rig := newRig(t)
		if op := rig.operation(t, rig.load(admin, "t", body)); op.Status != store.OpFailed || !strings.Contains(op.Error.Message, want) {
			t.Errorf("%s: %+v, want %q", body, op, want)
		}
	}
}
