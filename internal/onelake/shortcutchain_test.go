package onelake

import (
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/calvinchengx/fabric-emulator/internal/store"
)

// lakehouse makes a lakehouse in a workspace of its own, owned by owner.
func (f *fixture) lakehouse(name, owner string) *store.Item {
	f.t.Helper()
	ws := &store.Workspace{DisplayName: name + "-ws"}
	if err := f.st.CreateWorkspace(ws, store.Principal{ID: owner, Type: "ServicePrincipal"}); err != nil {
		f.t.Fatal(err)
	}
	it := &store.Item{WorkspaceID: ws.ID, Type: "Lakehouse", DisplayName: name}
	if err := f.st.CreateItem(it, nil); err != nil {
		f.t.Fatal(err)
	}
	return it
}

// link makes item's path/name a OneLake shortcut to targetPath of target.
func (f *fixture) link(item *store.Item, path, name string, target *store.Item, targetPath string) {
	f.t.Helper()
	if err := f.st.CreateShortcut(&store.Shortcut{ItemID: item.ID, Path: path, Name: name, TargetType: "OneLake",
		TargetWorkspace: target.WorkspaceID, TargetItem: target.ID, TargetPath: targetPath}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) put(it *store.Item, rel, content string) {
	f.t.Helper()
	if err := f.st.CreateOneLakePath(&store.OneLakePath{WorkspaceID: it.WorkspaceID, ItemID: it.ID, RelPath: rel,
		Content: []byte(content)}, false); err != nil {
		f.t.Fatal(err)
	}
}

// loadCSV loads the folder rel of the fixture's lakehouse as its CSV files.
func (f *fixture) loadCSV(rel string) (got []string, refusal string) {
	f.t.Helper()
	files, refusal, err := f.svc.LoadFiles(f.it.ID, rel, true, true, "admin-1",
		func(name string) bool { return strings.HasSuffix(name, ".csv") })
	if err != nil {
		f.t.Fatal(err)
	}
	for _, e := range files {
		got = append(got, e.RelPath+"="+string(e.Content))
	}
	return got, refusal
}

func (f *fixture) get(rel string) *httptest.ResponseRecorder {
	f.t.Helper()
	return f.do(http.MethodGet, "/"+f.ws.ID+"/"+f.it.ID+"/"+rel, f.token, nil)
}

func TestAShortcutToAShortcutReadsFromTheEndOfTheChain(t *testing.T) {
	f := newFixture(t)
	middle, src := f.lakehouse("middle", "admin-1"), f.lakehouse("src", "admin-1")
	f.put(src, "Files/data/in/a.csv", "a")
	f.link(middle, "Files", "hop", src, "Files/data")
	// One target is the next shortcut itself, one a path inside it.
	f.link(f.it, "Files", "whole", middle, "Files/hop")
	f.link(f.it, "Files", "inside", middle, "Files/hop/in")

	for _, rel := range []string{"Files/whole/in/a.csv", "Files/inside/a.csv"} {
		if w := f.get(rel); w.Code != http.StatusOK || w.Body.String() != "a" {
			t.Fatalf("GET %s = %d %q", rel, w.Code, w.Body.String())
		}
		files, refusal, err := f.svc.LoadFiles(f.it.ID, rel, false, false, "admin-1", nil)
		if err != nil || refusal != "" || len(files) != 1 || string(files[0].Content) != "a" {
			t.Fatalf("LoadFiles %s = %v %q %v", rel, files, refusal, err)
		}
	}
	// The folder at the end of the chain stats and loads as one.
	if w := f.do(http.MethodHead, "/"+f.ws.ID+"/"+f.it.ID+"/Files/whole/in", f.token, nil); w.Code != http.StatusOK {
		t.Fatalf("HEAD folder through chain = %d", w.Code)
	}
	got, refusal := f.loadCSV("Files/whole")
	if want := []string{"Files/whole/in/a.csv=a"}; refusal != "" || !slices.Equal(got, want) {
		t.Fatalf("got %q refusal %q", got, refusal)
	}
	// Nothing at the end of the chain is a dangling shortcut.
	if w := f.get("Files/whole/absent.csv"); w.Code != http.StatusNotFound {
		t.Fatalf("absent = %d", w.Code)
	}
}

func TestEveryWorkspaceAlongAChainIsAuthorized(t *testing.T) {
	f := newFixture(t)
	middle, private := f.lakehouse("middle", "admin-1"), f.lakehouse("private", "someone-else")
	f.put(private, "Files/data/a.csv", "secret")
	f.link(middle, "Files", "hop", private, "Files/data")
	f.link(f.it, "Files", "far", middle, "Files/hop")

	if w := f.get("Files/far/a.csv"); w.Code != http.StatusForbidden {
		t.Fatalf("GET = %d %q", w.Code, w.Body.String())
	}
	if _, refusal := f.loadCSV("Files/far"); !strings.Contains(refusal, "requires ReadAll") {
		t.Fatalf("refusal = %q", refusal)
	}
}

func TestAChainThatEndsOutsideOneLakeIsReadFromThatTarget(t *testing.T) {
	f := newFixture(t)
	middle := f.lakehouse("middle", "admin-1")
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("comp") == "list" {
			_, _ = w.Write([]byte(listing("ADLSGen2", "root/in/a.csv")))
			return
		}
		_, _ = w.Write([]byte(r.URL.Path))
	}))
	t.Cleanup(target.Close)
	conn := &store.Connection{DisplayName: "c", CredentialsJSON: `{"credentialType":"Anonymous"}`}
	if err := f.st.CreateConnection(conn); err != nil {
		t.Fatal(err)
	}
	if err := f.st.CreateShortcut(&store.Shortcut{ItemID: middle.ID, Path: "Files", Name: "ext",
		TargetType: "ADLSGen2", TargetLocation: target.URL, TargetPath: "root", ConnectionID: conn.ID}); err != nil {
		t.Fatal(err)
	}
	f.link(f.it, "Files", "far", middle, "Files/ext")

	if w := f.get("Files/far/in/a.csv"); w.Code != http.StatusOK || w.Body.String() != "/root/in/a.csv" {
		t.Fatalf("GET = %d %q", w.Code, w.Body.String())
	}
	got, refusal := f.loadCSV("Files/far/in")
	if want := []string{"Files/far/in/a.csv=/root/in/a.csv"}; refusal != "" || !slices.Equal(got, want) {
		t.Fatalf("got %q refusal %q", got, refusal)
	}
}

// chain makes n shortcuts, each targeting the next directly, the last one a
// folder holding a.csv, and returns the first one's path in the fixture item.
func (f *fixture) chain(n int) string {
	f.t.Helper()
	src := f.lakehouse("src", "admin-1")
	f.put(src, "Files/data/a.csv", "a")
	items := []*store.Item{f.it}
	for i := 1; i < n; i++ {
		items = append(items, f.lakehouse(fmt.Sprintf("l%d", i), "admin-1"))
	}
	f.link(items[n-1], "Files", "s", src, "Files/data")
	for i := n - 2; i >= 0; i-- {
		f.link(items[i], "Files", "s", items[i+1], "Files/s")
	}
	return "Files/s"
}

func TestAChainIsBoundedAtFiveDirectLinks(t *testing.T) {
	f := newFixture(t)
	at := f.chain(6) // five links
	if w := f.get(at + "/a.csv"); w.Code != http.StatusOK || w.Body.String() != "a" {
		t.Fatalf("five links: %d %q", w.Code, w.Body.String())
	}

	f = newFixture(t)
	at = f.chain(7)
	w := f.get(at + "/a.csv")
	if w.Code != http.StatusBadRequest || errCode(t, w) != "ShortcutChainTooDeep" ||
		!strings.Contains(w.Body.String(), "5 direct shortcut-to-shortcut links") {
		t.Fatalf("six links: %d %s", w.Code, w.Body.String())
	}
	if _, refusal := f.loadCSV(at); !strings.Contains(refusal, "5 direct") {
		t.Fatalf("refusal = %q", refusal)
	}
}

func TestAPathGoesThroughAtMostTenShortcuts(t *testing.T) {
	// Each shortcut lies in the folder the previous one targets, so none of the
	// links is direct and only the path's own limit applies.
	nested := func(n int) (*fixture, string) {
		f := newFixture(t)
		last := f.lakehouse("src", "admin-1")
		f.put(last, "Files/d/a.csv", "a")
		for i := n - 1; i >= 1; i-- {
			it := f.lakehouse(fmt.Sprintf("l%d", i), "admin-1")
			f.link(it, "Files/d", "s", last, "Files/d")
			last = it
		}
		f.link(f.it, "Files", "s", last, "Files/d")
		return f, "Files/s" + strings.Repeat("/s", n-1) + "/a.csv"
	}
	f, rel := nested(10)
	if w := f.get(rel); w.Code != http.StatusOK || w.Body.String() != "a" {
		t.Fatalf("ten: %d %s", w.Code, w.Body.String())
	}
	if got, refusal := f.loadCSV("Files/s"); refusal != "" || len(got) != 1 {
		t.Fatalf("folder of ten: %q %q", got, refusal)
	}

	f, rel = nested(11)
	if w := f.get(rel); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "10 shortcuts") {
		t.Fatalf("eleven: %d %s", w.Code, w.Body.String())
	}
	if _, refusal := f.loadCSV("Files/s"); !strings.Contains(refusal, "more than 10 shortcuts") {
		t.Fatalf("refusal = %q", refusal)
	}
}

func TestALoopOfShortcutsIsRefused(t *testing.T) {
	f := newFixture(t)
	other := f.lakehouse("other", "admin-1")
	// Each is the other's target.
	f.link(f.it, "Files", "a", other, "Files/b")
	f.link(other, "Files", "b", f.it, "Files/a")
	if w := f.get("Files/a/x.csv"); w.Code != http.StatusBadRequest {
		t.Fatalf("direct loop = %d", w.Code)
	}
	// Folders that hold shortcuts to each other loop only when walked.
	f = newFixture(t)
	other = f.lakehouse("other", "admin-1")
	f.link(f.it, "Files/d", "a", other, "Files/d")
	f.link(other, "Files/d", "b", f.it, "Files/d")
	if _, refusal := f.loadCSV("Files/d"); !strings.Contains(refusal, "more than 10 shortcuts") {
		t.Fatalf("refusal = %q", refusal)
	}
}

func TestAWalkTakesInShortcutsUnderAShortcutTarget(t *testing.T) {
	f := newFixture(t)
	middle, src := f.lakehouse("middle", "admin-1"), f.lakehouse("src", "admin-1")
	f.put(src, "Files/data/b.csv", "b")
	f.put(middle, "Files/dir/a.csv", "a")
	f.link(middle, "Files/dir", "more", src, "Files/data")
	f.link(f.it, "Files", "s", middle, "Files/dir")
	f.link(middle, "Files/elsewhere", "x", src, "Files/data") // not under the target
	got, refusal := f.loadCSV("Files/s")
	want := []string{"Files/s/a.csv=a", "Files/s/more/b.csv=b"}
	if refusal != "" || !slices.Equal(got, want) {
		t.Fatalf("got %q refusal %q", got, refusal)
	}
	// A shortcut may target an item's root.
	f.link(f.it, "Files", "root", middle, "")
	got, refusal = f.loadCSV("Files/root")
	want = []string{"Files/root/Files/dir/a.csv=a", "Files/root/Files/dir/more/b.csv=b",
		"Files/root/Files/elsewhere/x/b.csv=b"}
	if refusal != "" || !slices.Equal(got, want) {
		t.Fatalf("root: got %q refusal %q", got, refusal)
	}
}

func TestAChainReportsTheStoresOwnFailures(t *testing.T) {
	for name, statement := range map[string]string{
		"reading the target path":      `ALTER TABLE onelake_paths RENAME TO gone`,
		"looking up the next shortcut": `ALTER TABLE shortcuts RENAME TO gone`,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			f := newFixtureIn(t, dir)
			src := f.lakehouse("src", "admin-1")
			f.link(f.it, "Files", "s", src, "Files/data")
			sc, _, err := f.st.ShortcutFor(f.it.ID, "Files/s")
			if err != nil {
				t.Fatal(err)
			}
			db, err := sql.Open("sqlite", filepath.Join(dir, "fabric-emulator.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err := db.Exec(statement); err != nil {
				t.Fatal(err)
			}
			if _, derr := f.svc.followShortcuts(sc, "a.csv", "admin-1", store.OneShortcut); derr == nil || derr.code != "InternalError" {
				t.Fatalf("derr = %+v", derr)
			}
		})
	}
}
