package store

import (
	"errors"
	"fmt"
	"testing"
)

func TestFollowShortcuts(t *testing.T) {
	s := newTestStore(t)
	ws := &Workspace{DisplayName: "w"}
	if err := s.CreateWorkspace(ws, Principal{ID: "u", Type: "User"}); err != nil {
		t.Fatal(err)
	}
	id := map[string]string{}
	for _, n := range []string{"a", "b", "c", "d", "e", "f"} {
		it := &Item{WorkspaceID: ws.ID, Type: "Lakehouse", DisplayName: n}
		if err := s.CreateItem(it, nil); err != nil {
			t.Fatal(err)
		}
		id[n] = it.ID
	}
	link := func(item, name, target, targetPath string) *Shortcut {
		t.Helper()
		sc := &Shortcut{ItemID: id[item], Path: "Tables", Name: name, TargetWorkspace: ws.ID,
			TargetItem: id[target], TargetPath: targetPath, TargetType: "OneLake"}
		if err := s.CreateShortcut(sc); err != nil {
			t.Fatal(err)
		}
		return sc
	}
	// a -> b (a shortcut) -> c, which is not one.
	link("b", "t", "c", "Tables/real")
	first := link("a", "t", "b", "Tables/t")

	end, err := s.FollowShortcuts(first, "f", OneShortcut, nil)
	if err != nil {
		t.Fatal(err)
	}
	if end.ItemID != id["c"] || end.Path != "Tables/real/f" || end.External != nil || end.Hops != (ShortcutHops{2, 1}) {
		t.Errorf("end = %+v", end)
	}
	want := []ShortcutSource{{ws.ID, id["b"], "Tables/t/f"}, {ws.ID, id["c"], "Tables/real/f"}}
	if fmt.Sprint(end.Sources) != fmt.Sprint(want) {
		t.Errorf("sources = %v, want %v", end.Sources, want)
	}

	refused := errors.New("no")
	entered := 0
	if _, err := s.FollowShortcuts(first, "", OneShortcut, func(*Shortcut) error {
		if entered++; entered == 2 {
			return refused
		}
		return nil
	}); !errors.Is(err, refused) {
		t.Errorf("a refusal at the second target: %v", err)
	}

	loop := link("d", "t", "d", "Tables/t")
	var deep *ShortcutDepthError
	if _, err := s.FollowShortcuts(loop, "", OneShortcut, nil); !errors.As(err, &deep) || deep.Error() == "" {
		t.Errorf("a loop: %v, want a depth error", err)
	}
	if _, err := s.FollowShortcuts(loop, "", ShortcutHops{Shortcuts: MaxShortcutsInPath}, nil); !errors.As(err, &deep) {
		t.Errorf("past the path limit: %v", err)
	}

	ext := &Shortcut{ItemID: id["e"], Path: "Files", Name: "x", TargetType: "Dataverse", TargetPath: "lake", TargetTable: "tbl", TargetLocation: "http://h"}
	if err := s.CreateShortcut(ext); err != nil {
		t.Fatal(err)
	}
	out, err := s.FollowShortcuts(link("f", "t", "e", "Files/x/part"), "", OneShortcut, nil)
	if err != nil {
		t.Fatal(err)
	}
	if out.External == nil || out.Remainder != "part" || len(out.Sources) != 1 {
		t.Fatalf("external end = %+v", out)
	}
	if under := out.External.Under(out.Remainder); under.TargetPath != "lake/tbl/part" || under.TargetTable != "" || out.External.TargetPath != "lake" {
		t.Errorf("Under = %q/%q, original %q", under.TargetPath, under.TargetTable, out.External.TargetPath)
	}
	if same := out.External.Under(""); same != out.External {
		t.Error("Under with no remainder copied the shortcut")
	}
}

// Every source of a chain is a source table in delegated mode; a chain that
// cannot be resolved has no table to block, and a store failure is reported.
func TestDelegatedShortcutBlockOnAChain(t *testing.T) {
	s := newTestStore(t)
	ws := &Workspace{DisplayName: "w"}
	if err := s.CreateWorkspace(ws, Principal{ID: "u", Type: "User"}); err != nil {
		t.Fatal(err)
	}
	mk := func(typ, name string) *Item {
		it := &Item{WorkspaceID: ws.ID, Type: typ, DisplayName: name}
		if err := s.CreateItem(it, nil); err != nil {
			t.Fatal(err)
		}
		return it
	}
	lake, mid, far, ep := mk("Lakehouse", "lake"), mk("Lakehouse", "mid"), mk("Lakehouse", "far"), mk("SQLEndpoint", "lake")
	if err := s.SetItemProperties(ep.ID, map[string]string{PropParentLakehouse: lake.ID}); err != nil {
		t.Fatal(err)
	}
	link := func(from *Item, name string, to *Item, path string) *Shortcut {
		sc := &Shortcut{ItemID: from.ID, Path: "Tables", Name: name, TargetType: "OneLake", TargetWorkspace: ws.ID, TargetItem: to.ID, TargetPath: path}
		if err := s.CreateShortcut(sc); err != nil {
			t.Fatal(err)
		}
		return sc
	}
	link(mid, "t", far, "Tables/t")
	sc := link(lake, "t", mid, "Tables/t")
	loop := link(lake, "loop", lake, "Tables/loop")
	if err := s.PutOneLakeRoles(far.ID, []OneLakeRole{{ItemID: far.ID, Name: "R", Body: []byte(`{"name":"R","decisionRules":[{"effect":"Permit","permission":[
	  {"attributeName":"Path","attributeValueIncludedIn":["Tables/t"]},
	  {"attributeName":"Action","attributeValueIncludedIn":["Read"]}],
	  "constraints":{"rows":[{"tablePath":"/Tables/t","value":"SELECT * FROM t WHERE a = 1"}]}}],
	  "members":{"microsoftEntraMembers":[{"objectId":"someone"}]}}`)}}); err != nil {
		t.Fatal(err)
	}
	if why, err := s.DelegatedShortcutBlock(lake, sc); err != nil || why != "row-level security" {
		t.Errorf("secured at the far end of a chain: %q, %v", why, err)
	}
	if why, err := s.DelegatedShortcutBlock(lake, loop); err != nil || why != "" {
		t.Errorf("a looping chain: %q, %v", why, err)
	}
	if _, err := s.db.Exec("DROP TABLE onelake_paths"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DelegatedShortcutBlock(lake, sc); err == nil {
		t.Error("a failing store read was reported as unblocked")
	}
}
