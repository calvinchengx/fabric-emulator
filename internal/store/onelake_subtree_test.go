package store

import (
	"testing"

	"github.com/calvinchengx/fabric-emulator/internal/clock"
)

// A rename or delete touches exactly the named subtree: `_` and `%` are
// characters in a path, and paths differing only in case are different paths.
func TestOneLakeSubtreeIsMatchedExactly(t *testing.T) {
	s, err := Open("", clock.New())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	ws := &Workspace{DisplayName: "w"}
	if err := s.CreateWorkspace(ws, Principal{ID: "p", Type: "User"}); err != nil {
		t.Fatal(err)
	}
	it := &Item{WorkspaceID: ws.ID, Type: "Lakehouse", DisplayName: "lh"}
	if err := s.CreateItem(it, nil); err != nil {
		t.Fatal(err)
	}
	neighbours := []string{"Tables/aXb/f", "Tables/A_B/f", "Tables/c%/f", "Tables/cd/f"}
	for _, p := range append([]string{"Tables/a_b/f", "Tables/c_/f"}, neighbours...) {
		if err := s.CreateOneLakePath(&OneLakePath{WorkspaceID: ws.ID, ItemID: it.ID, RelPath: p, Content: []byte("x")}, false); err != nil {
			t.Fatal(err)
		}
	}
	there := func(p string) bool {
		_, err := s.GetOneLakePath(it.ID, p)
		return err == nil
	}
	// `a_b` onto `c_`: LIKE would also move aXb and A_B, and clear c% and cd.
	if err := s.RenameOneLakePath(it.ID, "Tables/a_b", "Tables/c_"); err != nil {
		t.Fatal(err)
	}
	if !there("Tables/c_/f") || there("Tables/a_b/f") {
		t.Fatal("the named subtree did not move")
	}
	for _, p := range neighbours {
		if !there(p) {
			t.Errorf("rename disturbed %s", p)
		}
	}
	if err := s.DeleteOneLakePath(it.ID, "Tables/c_"); err != nil {
		t.Fatal(err)
	}
	for _, p := range neighbours {
		if !there(p) {
			t.Errorf("delete removed %s", p)
		}
	}
}
