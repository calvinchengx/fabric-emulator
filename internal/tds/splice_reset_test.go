package tds

import (
	"context"
	"database/sql"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	mssql "github.com/microsoft/go-mssqldb"
	"github.com/microsoft/go-mssqldb/msdsn"

	"github.com/calvinchengx/fabric-emulator/internal/testsupport"
	"github.com/calvinchengx/fabric-emulator/internal/tsql"
)

// A pooled client asks for its session to be wiped by setting a STATUS BIT on
// the next request it sends, not by sending a request of its own (MS-TDS
// 2.2.3.1.2). The splice rebuilt every packet header with only EOM, so the bit
// never reached the engine: temp tables, SET options and an open transaction
// all outlived the logical connection that made them.

// tcpPair is two ends of a loopback socket, which buffers as a real one does.
func tcpPair(t *testing.T) (near, far net.Conn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		c, _ := ln.Accept()
		accepted <- c
	}()
	near, err = net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	far = <-accepted
	t.Cleanup(func() { _ = near.Close(); _ = far.Close() })
	_ = near.SetDeadline(time.Now().Add(10 * time.Second))
	return near, far
}

// spliceHarness runs spliceSession between a test client and a test engine.
type spliceHarness struct {
	t              *testing.T
	client, engine net.Conn
}

func newSpliceHarness(t *testing.T, refuse func(string) string, obs Observer) *spliceHarness {
	t.Helper()
	client, clientSide := tcpPair(t)
	backend, engine := tcpPair(t)
	go func() {
		_ = spliceSession(clientSide, backend, refuse, false, obs, "item-db", nil)
	}()
	return &spliceHarness{t: t, client: client, engine: engine}
}

// send writes one client request and returns the status byte of every packet
// the engine received for it, then answers with response.
func (h *spliceHarness) send(typ, status byte, payload, response []byte) []byte {
	h.t.Helper()
	if err := writeMessageStatus(h.client, typ, status, payload); err != nil {
		h.t.Fatal(err)
	}
	var seen []byte
	for {
		p, err := ReadPacket(h.engine)
		if err != nil {
			h.t.Fatal(err)
		}
		seen = append(seen, p.Status)
		if p.EOM() {
			break
		}
	}
	if err := WriteMessage(h.engine, PktTabular, response); err != nil {
		h.t.Fatal(err)
	}
	if _, _, err := ReadMessage(h.client); err != nil {
		h.t.Fatal(err)
	}
	return seen
}

func TestSpliceForwardsTheResetBitOnTheFirstPacketOnly(t *testing.T) {
	h := newSpliceHarness(t, nil, nil)
	long := batchPayload("select 1 -- " + strings.Repeat("x", maxPacketData))
	for _, bit := range []byte{statusReset, statusResetKeepTran} {
		got := h.send(PktSQLBatch, bit, long, done(doneFinal, 0))
		if len(got) < 2 || got[0] != bit || got[len(got)-1] != statusEOM {
			t.Fatalf("status %#x: engine saw packet statuses %x", bit, got)
		}
		for _, later := range got[1:] {
			if later&(statusReset|statusResetKeepTran) != 0 {
				t.Fatalf("status %#x repeated on a later packet: %x", bit, got)
			}
		}
	}
	// And only when the client asked: it is not sticky.
	if got := h.send(PktSQLBatch, 0, batchPayload("select 1"), done(doneFinal, 0)); got[0] != statusEOM {
		t.Fatalf("an ordinary request reached the engine with status %#x", got[0])
	}
}

// A request the emulator answers itself never reaches the engine, but the
// client still considers its session reset: the bit goes with the next one.
func TestSpliceCarriesAResetPastARefusedRequest(t *testing.T) {
	refuse := func(sql string) string {
		if strings.HasPrefix(sql, "INSERT") {
			return "read only"
		}
		return ""
	}
	h := newSpliceHarness(t, refuse, nil)
	if err := writeMessageStatus(h.client, PktSQLBatch, statusReset, batchPayload("INSERT INTO t VALUES (1)")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ReadMessage(h.client); err != nil {
		t.Fatal(err)
	}
	// An attention may not carry the bit, so it must wait for a request.
	if got := h.send(PktAttention, 0, nil, done(doneAttn, 0)); got[0] != statusEOM {
		t.Fatalf("attention reached the engine with status %#x", got[0])
	}
	if got := h.send(PktSQLBatch, 0, batchPayload("select 1"), done(doneFinal, 0)); got[0] != statusEOM|statusReset {
		t.Fatalf("the refused request's reset was lost: status %#x", got[0])
	}
}

// A reset rolls the open transaction back, so its writes never happened and
// must not be reported by whatever commits next.
func TestSpliceDropsPendingWritesOnAReset(t *testing.T) {
	for _, tc := range []struct {
		bit  byte
		want string
	}{
		{statusReset, "b"},
		{statusResetKeepTran, "a,b"},
	} {
		observed := make(chan []tsql.Flow, 4)
		h := newSpliceHarness(t, nil, func(_ string, f []tsql.Flow) { observed <- f })
		h.send(PktSQLBatch, 0, batchPayload("BEGIN TRAN"), tran(envBeginTran))
		h.send(PktSQLBatch, 0, batchPayload("INSERT INTO a VALUES (1)"), done(doneFinal, 0))
		// After a full reset this autocommits; with the transaction kept it is
		// still inside it, and the commit below releases both.
		resp := done(doneFinal, 0)
		h.send(PktSQLBatch, tc.bit, batchPayload("INSERT INTO b VALUES (1)"), resp)
		if tc.bit == statusResetKeepTran {
			h.send(PktSQLBatch, 0, batchPayload("COMMIT"), tran(envCommitTran))
		}
		var names []string
		select {
		case flows := <-observed:
			for _, f := range flows {
				names = append(names, f.Target[len(f.Target)-1])
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("status %#x: nothing observed", tc.bit)
		}
		if got := strings.Join(names, ","); got != tc.want {
			t.Errorf("status %#x observed %q, want %q", tc.bit, got, tc.want)
		}
	}
}

// The witness against a real engine: a pooled go-mssqldb connection, reused
// through the splice, comes back clean -- as it does against SQL Server itself.
func TestSpliceResetsAPooledSessionOnARealEngine(t *testing.T) {
	testsupport.OpenMSSQL(t) // skips without WAREHOUSE_MSSQL_DSN
	// The Windows leg's engine is LocalDB over a named pipe, which insists on
	// TLS, and the splice cannot speak it (client.go). No splice, no witness.
	cfg, err := msdsn.Parse(testsupport.DSN(t))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Protocols) == 1 && cfg.Protocols[0] == "np" {
		t.Skip("the splice cannot reach a named-pipe engine that mandates encryption")
	}
	be, err := NewSQLServerBackend(testsupport.DSN(t))
	if err != nil {
		t.Fatal(err)
	}
	srv := &Server{
		Auth:    func(string) error { return nil },
		Backend: be,
		OnConnect: func(context.Context, string, string, string) (Connection, error) {
			return Connection{TargetDB: "tempdb"}, nil
		},
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() { _ = srv.Serve(ln) }()

	dsn := fmt.Sprintf("server=127.0.0.1;port=%d;database=lh;encrypt=disable;dial timeout=15", ln.Addr().(*net.TCPAddr).Port)
	connector, err := mssql.NewAccessTokenConnector(dsn, func() (string, error) { return "a.b.c", nil })
	if err != nil {
		t.Fatal(err)
	}
	db := sql.OpenDB(connector)
	defer db.Close()
	db.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	type session struct {
		spid, lockTimeout, trancount int
		tempTable                    sql.NullInt64
	}
	use := func(setup ...string) session {
		t.Helper()
		c, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Close() }() // back to the pool, not closed
		for _, q := range setup {
			if _, err := c.ExecContext(ctx, q); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
		}
		var s session
		if err := c.QueryRowContext(ctx,
			"SELECT @@SPID, @@LOCK_TIMEOUT, @@TRANCOUNT, OBJECT_ID('tempdb..#left_behind')").
			Scan(&s.spid, &s.lockTimeout, &s.trancount, &s.tempTable); err != nil {
			t.Fatal(err)
		}
		return s
	}

	dirty := use("SET LOCK_TIMEOUT 1234", "CREATE TABLE #left_behind (i int)", "BEGIN TRANSACTION")
	if dirty.lockTimeout != 1234 || !dirty.tempTable.Valid || dirty.trancount != 1 {
		t.Fatalf("setup did not take: %+v", dirty)
	}
	reused := use()
	if reused.spid != dirty.spid {
		t.Fatalf("not the same engine session (%d then %d): this proves nothing", dirty.spid, reused.spid)
	}
	if reused.lockTimeout != -1 || reused.tempTable.Valid || reused.trancount != 0 {
		t.Errorf("the reused connection kept the last one's state: %+v", reused)
	}
}
