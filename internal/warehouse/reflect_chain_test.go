package warehouse

import (
	"testing"

	"github.com/calvinchengx/fabric-emulator/internal/store"
)

// A table shortcut whose target is behind another shortcut is read from where
// the chain comes out (docs/61); one past OneLake's limits is marked broken, so
// what it reflected before is dropped.
func TestTableSourcesFollowShortcutChains(t *testing.T) {
	st, wsID, itemID := seedLakehouse(t)
	mid := &store.Item{WorkspaceID: wsID, Type: "Lakehouse", DisplayName: "mid"}
	if err := st.CreateItem(mid, nil); err != nil {
		t.Fatal(err)
	}
	link := func(item, path, name, target, targetPath string) {
		t.Helper()
		if err := st.CreateShortcut(&store.Shortcut{ItemID: item, Path: path, Name: name, TargetType: "OneLake",
			TargetWorkspace: wsID, TargetItem: target, TargetPath: targetPath}); err != nil {
			t.Fatal(err)
		}
	}
	link(mid.ID, "Tables", "orders", "far-item", "Tables/real")
	link(itemID, "Tables", "chained", mid.ID, "Tables/orders")
	if err := st.CreateShortcut(&store.Shortcut{ItemID: mid.ID, Path: "Files", Name: "ext", TargetType: "AmazonS3",
		TargetLocation: "https://s3.example", TargetPath: "raw", ConnectionID: "c"}); err != nil {
		t.Fatal(err)
	}
	link(itemID, "Tables", "outside", mid.ID, "Files/ext/orders")
	link(itemID, "Tables", "loop", itemID, "Tables/loop")

	got, err := tableSources(st, itemID)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]tableSource{}
	for _, g := range got {
		byName[g.name] = g
	}
	if g := byName["chained"]; g.item != "far-item" || g.root != "Tables/real" || !g.shortcut || g.broken {
		t.Errorf("chained: %+v", g)
	}
	if g := byName["outside"]; g.external == nil || g.external.TargetPath != "raw/orders" || g.item != "" {
		t.Errorf("outside: %+v", g)
	}
	if g := byName["loop"]; !g.broken || !g.shortcut || g.item != "" {
		t.Errorf("loop: %+v", g)
	}
}
