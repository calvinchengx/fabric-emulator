package tds

import (
	"slices"
	"testing"

	"github.com/calvinchengx/fabric-emulator/internal/tsql"
)

// tran is the ENVCHANGE a response carries when a transaction starts or ends,
// ahead of its DONE.
func tran(typ byte) []byte {
	id := []byte{1, 2, 3, 4, 5, 6, 7, 8}
	tok := []byte{tokEnvChange, 11, 0, typ}
	if typ == envBeginTran {
		tok = append(append(append(tok, 8), id...), 0)
	} else {
		tok = append(append(append(tok, 0), 8), id...)
	}
	return append(tok, done(doneFinal, 0)...)
}

func TestSessionObserverReportsWritesOnlyOnceCommitted(t *testing.T) {
	var got [][]string
	s := &sessionObserver{database: "wh", obs: func(_ string, flows []tsql.Flow) {
		var names []string
		for _, f := range flows {
			names = append(names, f.Target[len(f.Target)-1])
		}
		got = append(got, names)
	}}
	send := func(sql string, response []byte) { s.after(PktSQLBatch, batchMsg(sql), response) }
	ok := done(doneFinal, 0)
	want := func(step string, expected ...[]string) {
		t.Helper()
		if !slices.EqualFunc(got, expected, slices.Equal[[]string]) {
			t.Fatalf("%s: reported %q, want %q", step, got, expected)
		}
		got = nil
	}

	send("DROP TABLE dbo.alone", ok)
	want("outside a transaction", []string{"alone"})

	send("BEGIN TRANSACTION", tran(envBeginTran))
	send("DROP TABLE dbo.a", ok)
	send("DROP TABLE dbo.b", ok)
	want("while open")
	// A transaction manager request ends it as well as a COMMIT batch does.
	s.after(0x0E, nil, tran(envCommitTran))
	want("on commit", []string{"a", "b"})

	send("BEGIN TRANSACTION", tran(envBeginTran))
	send("DROP TABLE dbo.gone", ok)
	send("ROLLBACK", tran(envRollbackTran))
	want("after a rollback")
	send("DROP TABLE dbo.next", ok)
	want("after the rollback", []string{"next"})

	// A response that starts with a result set cannot be walked, and the commit
	// inside it must still be seen.
	send("BEGIN TRANSACTION", tran(envBeginTran))
	send("DROP TABLE dbo.c", ok)
	s.after(PktSQLBatch, batchMsg("SELECT 1 COMMIT"), append([]byte{0x81, 0x01, 0x00}, tran(envCommitTran)...))
	want("commit behind rows", []string{"c"})
}

func TestLastTransactionChange(t *testing.T) {
	for name, c := range map[string]struct {
		data []byte
		want byte
	}{
		"none":           {done(doneFinal, 0), 0},
		"truncated":      {tran(envBeginTran)[:9], 0},
		"the later wins": {append(tran(envCommitTran), tran(envBeginTran)...), envBeginTran},
		// ENVCHANGE of another kind with the same length.
		"another change": {append([]byte{tokEnvChange, 11, 0, 1, 8}, make([]byte, 12)...), 0},
		"wrong shape":    {append([]byte{tokEnvChange, 11, 0, envCommitTran, 3}, make([]byte, 12)...), 0},
	} {
		if got := lastTransactionChange(c.data); got != c.want {
			t.Errorf("%s: %d, want %d", name, got, c.want)
		}
	}
}
