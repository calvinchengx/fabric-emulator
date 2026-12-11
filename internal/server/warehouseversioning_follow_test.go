package server

import (
	"testing"

	"github.com/calvinchengx/fabric-emulator/internal/tsql"
)

func TestWarehouseVersionerFollowsATableThroughItsTransaction(t *testing.T) {
	f := newLineageFixture(t)
	v := newWarehouseVersioner(f.st, &fakeWH{}, 30)
	write := func(sql string) []tsql.Flow { return tsql.DataFlows(sql) }
	written := write("INSERT INTO dbo.tmp VALUES (1)")
	written = append(written, write("INSERT INTO dbo.other VALUES (1)")...)

	renamed := v.follow(f.wh.ID, written, write("EXEC sp_rename 'DBO.TMP', 'built'")[0], "built")
	if got := renamed[0].Target; got[len(got)-1] != "built" || len(renamed) != 2 {
		t.Fatalf("after the rename: %+v", renamed)
	}
	dropped := v.follow(f.wh.ID, renamed, write("DROP TABLE built")[0], "")
	if got := dropped[0].Target; len(dropped) != 1 || got[len(got)-1] != "other" {
		t.Fatalf("after the drop: %+v", dropped)
	}
	// A name that is not a warehouse table leaves the pending ones alone.
	left := v.follow(f.wh.ID, dropped, tsql.Flow{Target: []string{f.lake.ID, "dbo", "other"}}, "")
	if len(left) != 1 {
		t.Fatalf("a lakehouse drop removed a warehouse snapshot: %+v", left)
	}
}
