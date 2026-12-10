package api

import (
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/calvinchengx/fabric-emulator/internal/auth"
	"github.com/calvinchengx/fabric-emulator/internal/store"
	"github.com/calvinchengx/fabric-emulator/internal/warehouse"
)

type loadRig struct {
	a    *API
	st   *store.Store
	ws   *store.Workspace
	lake *store.Item
}

func newLoadRig(t *testing.T) loadRig {
	t.Helper()
	a, st := newAPI(t)
	ws := seedWorkspace(t, st)
	rig := loadRig{a, st, ws, seedItem(t, st, ws.ID, "Lakehouse", "lake")}
	rig.put(t, "Files/in/a.csv", "id,name\n1,ann\n")
	rig.put(t, "Files/in/b.CSV", "id,name\n2,bob\n")
	rig.put(t, "Files/in/_SUCCESS", "done")
	rig.put(t, "Files/in/deep/c.csv", "id,name\n3,cat\n")
	rig.put(t, "Files/semi.txt", "id;name\n4;dee\n")
	rig.put(t, "Files/wide.dat", "id||name\n5||\"e||ve\"\n")
	if err := st.CreateOneLakePath(&store.OneLakePath{WorkspaceID: ws.ID, ItemID: rig.lake.ID, RelPath: "Files/in", IsDir: true, Content: []byte{}}, false); err != nil {
		t.Fatal(err)
	}
	return rig
}

func (rig loadRig) put(t *testing.T, path, content string) {
	t.Helper()
	err := rig.st.CreateOneLakePath(&store.OneLakePath{
		WorkspaceID: rig.ws.ID, ItemID: rig.lake.ID, RelPath: path, Content: []byte(content)}, false)
	if err != nil {
		t.Fatal(err)
	}
}

func (rig loadRig) load(p *auth.Principal, table, body string) *httptest.ResponseRecorder {
	return do(rig.a.loadTable, p, "POST", body,
		map[string]string{"wid": rig.ws.ID, "iid": rig.lake.ID, "table": table})
}

func (rig loadRig) operation(t *testing.T, w *httptest.ResponseRecorder) operationBody {
	t.Helper()
	if w.Code != 202 {
		t.Fatalf("load = %d, want 202: %s", w.Code, w.Body)
	}
	id := w.Header().Get("x-ms-operation-id")
	if id == "" || !strings.HasSuffix(w.Header().Get("Location"), "/v1/operations/"+id) || w.Header().Get("Retry-After") == "" {
		t.Fatalf("202 envelope: %v", w.Header())
	}
	got := do(rig.a.getOperation, admin, "GET", "", map[string]string{"oid": id})
	var body operationBody
	if err := json.Unmarshal(got.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	return body
}

func (rig loadRig) rows(t *testing.T, table string) int {
	t.Helper()
	tbl, err := warehouse.ReadDeltaTable(rig.st, rig.lake.ID, table)
	if err != nil {
		t.Fatal(err)
	}
	return len(tbl.Rows)
}

func TestLoadTable(t *testing.T) {
	for _, c := range []struct {
		name, body string
		rows       int
	}{
		{"file with defaults", `{"relativePath":"Files/in/a.csv","pathType":"File"}`, 1},
		{"folder", `{"relativePath":"Files/in","pathType":"Folder","mode":"Overwrite"}`, 2},
		{"folder, recursive", `{"relativePath":"Files/in","pathType":"Folder","recursive":true}`, 3},
		{"extension and delimiter", `{"relativePath":"Files","pathType":"Folder","fileExtension":"txt",
			"formatOptions":{"format":"Csv","header":true,"delimiter":";"}}`, 1},
		{"delimiter of two characters", `{"relativePath":"Files/wide.dat","pathType":"File",
			"formatOptions":{"format":"Csv","header":true,"delimiter":"||"}}`, 1},
		{"no header", `{"relativePath":"Files/in/a.csv","pathType":"File","formatOptions":{"format":"Csv","header":false,"delimiter":""}}`, 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			rig := newLoadRig(t)
			op := rig.operation(t, rig.load(admin, "people", c.body))
			if op.Status != store.OpSucceeded {
				t.Fatalf("operation = %+v %+v", op, op.Error)
			}
			if n := rig.rows(t, "people"); n != c.rows {
				t.Fatalf("rows = %d, want %d", n, c.rows)
			}
		})
	}
}

func TestLoadTableAppendsAndReadsParquet(t *testing.T) {
	rig := newLoadRig(t)
	body := `{"relativePath":"Files/in/a.csv","pathType":"File","mode":"Append"}`
	for range 2 {
		rig.operation(t, rig.load(admin, "people", body))
	}
	if n := rig.rows(t, "people"); n != 2 {
		t.Fatalf("rows after two appends = %d", n)
	}
	// The table's own data file is a Parquet file to load from.
	files, err := rig.st.ListOneLakePaths(rig.lake.ID, "Tables/people", false)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if strings.HasSuffix(f.RelPath, ".parquet") {
			rig.put(t, "Files/copy.parquet", string(f.Content))
			break
		}
	}
	op := rig.operation(t, rig.load(admin, "copy",
		`{"relativePath":"Files","pathType":"Folder","formatOptions":{"format":"Parquet"}}`))
	if op.Status != store.OpSucceeded || rig.rows(t, "copy") != 1 {
		t.Fatalf("parquet load = %+v %+v", op, op.Error)
	}
}

func TestLoadTableFailsTheOperation(t *testing.T) {
	for _, c := range []struct{ name, body, want string }{
		{"missing file", `{"relativePath":"Files/none.csv","pathType":"File"}`, "there is no file at Files/none.csv"},
		{"folder as file", `{"relativePath":"Files/in","pathType":"File"}`, "is a folder"},
		{"nothing to load", `{"relativePath":"Files/in","pathType":"Folder","fileExtension":"tsv"}`, "no .tsv file"},
		{"bad data", `{"relativePath":"Files/in/a.csv","pathType":"File","formatOptions":{"format":"Parquet"}}`, "not a Parquet file"},
	} {
		t.Run(c.name, func(t *testing.T) {
			rig := newLoadRig(t)
			op := rig.operation(t, rig.load(admin, "people", c.body))
			if op.Status != store.OpFailed || op.Error == nil || op.Error.ErrorCode != "LoadTableFailed" ||
				!strings.Contains(op.Error.Message, c.want) {
				t.Fatalf("operation = %+v %+v, want a failure about %q", op, op.Error, c.want)
			}
		})
	}
}

func TestLoadTableRejectsTheRequest(t *testing.T) {
	file := `"relativePath":"Files/in/a.csv","pathType":"File"`
	for _, c := range []struct{ name, table, body, want string }{
		{"digits only", "123", `{` + file + `}`, "table name"},
		{"bad character", "a-b", `{` + file + `}`, "table name"},
		{"too long", strings.Repeat("a", 257), `{` + file + `}`, "table name"},
		{"not json", "t", `{`, "not a load table request"},
		{"outside Files", "t", `{"relativePath":"Tables/x","pathType":"File"}`, "relativePath"},
		{"dot segment", "t", `{"relativePath":"Files/../x","pathType":"File"}`, "relativePath"},
		{"path type", "t", `{"relativePath":"Files/a"}`, "pathType"},
		{"mode", "t", `{` + file + `,"mode":"Merge"}`, "mode must be"},
		{"extension", "t", `{` + file + `,"fileExtension":".csv"}`, "fileExtension"},
		{"format", "t", `{` + file + `,"formatOptions":{"format":"Json"}}`, "formatOptions.format"},
		{"quote in a long delimiter", "t", `{` + file + `,"formatOptions":{"format":"Csv","delimiter":"|\""}}`, "cannot be a delimiter"},
		{"replacement character", "t", `{` + file + `,"formatOptions":{"format":"Csv","delimiter":"\uFFFD"}}`, "cannot be a delimiter"},
		{"banned delimiter", "t", `{` + file + `,"formatOptions":{"format":"Csv","delimiter":"("}}`, "cannot be a delimiter"},
	} {
		t.Run(c.name, func(t *testing.T) {
			rig := newLoadRig(t)
			w := rig.load(admin, c.table, c.body)
			if w.Code != 400 || errorCode(t, w) != "InvalidRequest" || !strings.Contains(w.Body.String(), c.want) {
				t.Fatalf("= %d %s, want a 400 about %q", w.Code, w.Body, c.want)
			}
		})
	}
}

func TestLoadTableAccess(t *testing.T) {
	rig := newLoadRig(t)
	body := `{"relativePath":"Files/in/a.csv","pathType":"File"}`
	if w := rig.load(viewer, "t", body); w.Code != 403 {
		t.Fatalf("viewer = %d, want 403: %s", w.Code, w.Body)
	}
	other := seedItem(t, rig.st, rig.ws.ID, "Notebook", "nb")
	w := do(rig.a.loadTable, admin, "POST", body, map[string]string{"wid": rig.ws.ID, "iid": other.ID, "table": "t"})
	if w.Code != 404 {
		t.Fatalf("a notebook as lakehouse = %d, want 404", w.Code)
	}
}

// An injected failure is a load that did not happen.
func TestLoadTableUnderAnInjectedFailureWritesNothing(t *testing.T) {
	rig := newLoadRig(t)
	rig.a.SetFaults(1, -1, -1)
	op := rig.operation(t, rig.load(admin, "t", `{"relativePath":"Files/in/a.csv","pathType":"File"}`))
	if op.Status != store.OpFailed || op.Error.ErrorCode != "OperationFailed" {
		t.Fatalf("operation = %+v", op)
	}
	if _, err := warehouse.ReadDeltaTable(rig.st, rig.lake.ID, "t"); err == nil {
		t.Fatal("the failed load left a table")
	}
}

// A store that cannot be read is a 500's worth of failure, never "your data is
// wrong".
func TestLoadSourcesPassesStoreFailuresThrough(t *testing.T) {
	rig := newLoadRig(t)
	_ = rig.st.Close()
	for _, folder := range []bool{false, true} {
		_, err := rig.a.loadSources(rig.lake.ID, loadPlan{relativePath: "Files/in", folder: folder, extension: "csv"}, admin.ID)
		var refused *warehouse.DataError
		if err == nil || errors.As(err, &refused) {
			t.Fatalf("folder=%v: err = %v, want a store failure", folder, err)
		}
	}
}
