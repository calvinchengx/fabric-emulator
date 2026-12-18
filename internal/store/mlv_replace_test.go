package store

import (
	"errors"
	"reflect"
	"testing"

	"github.com/calvinchengx/fabric-emulator/internal/clock"
)

// The DDL clauses survive a round trip, and replacing a definition keeps the
// view's identity.
func TestReplaceMaterializedLakeView(t *testing.T) {
	s, err := Open("", clock.New())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	ws := &Workspace{DisplayName: "w"}
	if err := s.CreateWorkspace(ws, Principal{ID: "p", Type: "User"}); err != nil {
		t.Fatal(err)
	}
	lh := &Item{WorkspaceID: ws.ID, Type: "Lakehouse", DisplayName: "lh"}
	if err := s.CreateItem(lh, nil); err != nil {
		t.Fatal(err)
	}
	v := &MaterializedLakeView{WorkspaceID: ws.ID, LakehouseID: lh.ID, Name: "s.v", Query: "select 1"}
	if err := s.ReplaceMaterializedLakeView(v); !errors.Is(err, ErrNotFound) {
		t.Fatalf("replacing a view that is not there = %v", err)
	}
	if err := s.CreateMaterializedLakeView(v); err != nil {
		t.Fatal(err)
	}
	next := *v
	next.Query, next.DependsOn = "select 2", nil
	next.Constraints = []MLVConstraint{{Name: "c", Check: "a > 0", OnMismatch: "DROP"}}
	next.PartitionedBy, next.Comment = []string{"a"}, "note"
	next.Properties = map[string]string{"k": "v"}
	if err := s.ReplaceMaterializedLakeView(&next); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetMaterializedLakeView(lh.ID, "s.v")
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != v.ID || got.Query != "select 2" || got.Comment != "note" || got.Properties["k"] != "v" ||
		!reflect.DeepEqual(got.Constraints, next.Constraints) || !reflect.DeepEqual(got.PartitionedBy, next.PartitionedBy) {
		t.Fatalf("got %+v", got)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.ReplaceMaterializedLakeView(&next); err == nil {
		t.Fatal("a closed store replaced a view")
	}
}
