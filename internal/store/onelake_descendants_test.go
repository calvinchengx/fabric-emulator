package store

import (
	"testing"

	"github.com/calvinchengx/fabric-emulator/internal/clock"
)

func TestHasOneLakeDescendants(t *testing.T) {
	st, err := Open("", clock.New())
	if err != nil {
		t.Fatal(err)
	}
	ws := &Workspace{DisplayName: "w"}
	if err := st.CreateWorkspace(ws, Principal{ID: "p", Type: "User"}); err != nil {
		t.Fatal(err)
	}
	it := &Item{WorkspaceID: ws.ID, Type: "Lakehouse", DisplayName: "lh"}
	if err := st.CreateItem(it, nil); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateOneLakePath(&OneLakePath{WorkspaceID: ws.ID, ItemID: it.ID, RelPath: "Tables/people/_delta_log/0.json", Content: []byte("x")}, false); err != nil {
		t.Fatal(err)
	}
	for dir, want := range map[string]bool{
		"Tables/people":                   true,
		"Tables/people/_delta_log":        true,
		"Tables/peop":                     false, // a name prefix is not a parent
		"Tables/people/_delta_log/0.json": false, // a file has nothing under it
		"Files/none":                      false,
	} {
		got, err := st.HasOneLakeDescendants(it.ID, dir)
		if err != nil || got != want {
			t.Errorf("%s = %v, %v; want %v", dir, got, err, want)
		}
	}
	_ = st.Close()
	if _, err := st.HasOneLakeDescendants(it.ID, "Tables"); err == nil {
		t.Error("a closed store answered")
	}
}
