package server_test

// A shortcut under Tables/ whose target is itself behind a shortcut, on a
// lakehouse's SQL analytics endpoint (docs/61). Every location the chain reads
// from is a source of the table, so each one's security applies.

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	entra "github.com/calvinchengx/entra-emulator/emulator"

	"github.com/calvinchengx/fabric-emulator/internal/store"
)

// chain makes consumer's Tables/orders a shortcut to mid's, itself a shortcut to
// producer's, which holds the rows.
func (f *secFixture) chain(t *testing.T, consumer *store.Item) (mid, producer *store.Item) {
	t.Helper()
	mid, producer = f.producer(t, "mid"), f.producer(t, "producer")
	f.commitDelta(t, producer, "orders", 0, []whRow{{"us", 80}, {"eu", 60}, {"ap", 90}})
	f.shortcutTo(t, mid, producer, "orders", "orders")
	f.shortcutTo(t, consumer, mid, "orders", "orders")
	return mid, producer
}

func (f *secFixture) putRoles(t *testing.T, item *store.Item, roles ...store.OneLakeRole) {
	t.Helper()
	for i := range roles {
		roles[i].ItemID = item.ID
	}
	if err := f.srv.Store.PutOneLakeRoles(item.ID, roles); err != nil {
		t.Fatal(err)
	}
}

func TestAShortcutChainReadsAsATableOnTheEndpoint(t *testing.T) {
	f := newSecFixture(t)
	consumer, _ := f.lakehouse(t)
	_, producer := f.chain(t, consumer)

	count := func() int {
		t.Helper()
		db, err := f.open(t, entra.DaemonClientID, consumer.ID)
		if err != nil {
			t.Fatal(err)
		}
		return scalar(t, db, `SELECT COUNT(*) FROM dbo.orders`)
	}
	if n := count(); n != 3 {
		t.Errorf("the chain reads %d row(s), want 3", n)
	}
	f.commitDelta(t, producer, "orders", 1, []whRow{{"ap", 5}})
	if n := count(); n != 4 {
		t.Errorf("after the far source changed the chain reads %d row(s), want 4", n)
	}
}

// The middle of the chain is re-pointed at itself. The rows reflected before
// must not stay readable: whose security they now owe cannot be known.
func TestAShortcutChainThatStopsResolvingDropsItsTable(t *testing.T) {
	f := newSecFixture(t)
	web := httptest.NewServer(f.srv.Handler())
	t.Cleanup(web.Close)
	consumer, endpoint := f.lakehouse(t)
	mid, _ := f.chain(t, consumer)

	db, err := f.open(t, entra.DaemonClientID, consumer.ID)
	if err != nil {
		t.Fatal(err)
	}
	if n := scalar(t, db, `SELECT COUNT(*) FROM dbo.orders`); n != 3 {
		t.Fatalf("before the loop the chain reads %d row(s), want 3", n)
	}
	if err := f.srv.Store.DeleteShortcut(mid.ID, "Tables", "orders"); err != nil {
		t.Fatal(err)
	}
	f.shortcutTo(t, mid, mid, "orders", "orders")

	db, err = f.open(t, entra.DaemonClientID, consumer.ID)
	if err != nil {
		t.Fatal(err)
	}
	err = canRead(db, "SELECT region FROM dbo.orders")
	if err == nil || !strings.Contains(err.Error(), "Invalid object name") {
		t.Errorf("reading a shortcut table whose chain loops: %v, want no such table", err)
	}
	// User identity mode syncs the same loop without failing the connection.
	if code, body := f.switchMode(t, web, endpoint, entra.DaemonClientID, "UserIdentity"); code != http.StatusOK {
		t.Fatalf("switch = %d %s", code, body)
	}
	if db, err = f.open(t, entra.DaemonClientID, consumer.ID); err != nil {
		t.Fatalf("connecting with a looping shortcut in user identity mode: %v", err)
	}
	if err := canRead(db, "SELECT region FROM dbo.orders"); err == nil {
		t.Error("a looping shortcut table is readable in user identity mode")
	}
}

// Access is needed at every location the chain reads from, not only at the far
// end; what each narrows narrows the read, and the most restrictive wins.
func TestAShortcutChainNeedsAccessAtEverySourceAndTakesEveryNarrowing(t *testing.T) {
	f := newSecFixture(t)
	web := httptest.NewServer(f.srv.Handler())
	t.Cleanup(web.Close)
	consumer, endpoint := f.lakehouse(t)
	mid, producer := f.chain(t, consumer)

	both := "aaaa1111-0000-0000-0000-0000000008c1"    // unrestricted at both sources
	midOnly := "bbbb2222-0000-0000-0000-0000000008c2" // no access at the far source
	farOnly := "cccc3333-0000-0000-0000-0000000008c3" // no access at the middle one
	rows := "dddd4444-0000-0000-0000-0000000008c4"    // a different row filter at each
	cols := "eeee5555-0000-0000-0000-0000000008c5"    // region and amount in the middle, region at the far end
	apart := "ffff6666-0000-0000-0000-0000000008c6"   // no column in common
	admin := "abcd7777-0000-0000-0000-0000000008c7"   // Contributor in both row filters
	everyone := []string{both, midOnly, farOnly, rows, cols, apart}
	for _, m := range everyone {
		f.grantRole(t, m, store.RoleViewer)
	}
	f.grantRole(t, admin, store.RoleContributor)

	f.putRoles(t, consumer, tableRole("Plain", "orders", "", nil, everyone...))
	f.putRoles(t, mid,
		tableRole("Whole", "orders", "", nil, both, midOnly),
		tableRole("NotEurope", "orders", "SELECT * FROM orders WHERE region <> 'eu'", nil, rows, admin),
		tableRole("Both", "orders", "", []string{"region", "amount"}, cols),
		tableRole("Amount", "orders", "", []string{"amount"}, apart))
	f.putRoles(t, producer,
		tableRole("Whole", "orders", "", nil, both, farOnly),
		tableRole("NotAsia", "orders", "SELECT * FROM orders WHERE region <> 'ap'", nil, rows, admin),
		tableRole("RegionOnly", "orders", "", []string{"region"}, cols, apart))
	if code, body := f.switchMode(t, web, endpoint, entra.DaemonClientID, "UserIdentity"); code != http.StatusOK {
		t.Fatalf("switch = %d %s", code, body)
	}

	read := func(who, q string) error {
		t.Helper()
		db, err := f.open(t, who, consumer.ID)
		if err != nil {
			t.Fatalf("%s connects: %v", who[:8], err)
		}
		return canRead(db, q)
	}
	count := func(who string) int {
		t.Helper()
		db, err := f.open(t, who, consumer.ID)
		if err != nil {
			t.Fatalf("%s connects: %v", who[:8], err)
		}
		return scalar(t, db, "SELECT COUNT(*) FROM dbo.orders")
	}
	if n := count(both); n != 3 {
		t.Errorf("a reader unrestricted at both sources sees %d row(s), want 3", n)
	}
	for _, who := range []string{midOnly, farOnly} {
		if err := read(who, "SELECT region FROM dbo.orders"); err == nil {
			t.Errorf("%s reads the table without access at one of its two sources", who[:8])
		}
	}
	for _, who := range []string{rows, admin} {
		if n := count(who); n != 1 {
			t.Errorf("%s, filtered at both sources, sees %d row(s), want 1 (only 'us')", who[:8], n)
		}
	}
	if err := read(cols, "SELECT region FROM dbo.orders"); err != nil {
		t.Errorf("the column both sources permit: %v", err)
	}
	if err := read(cols, "SELECT amount FROM dbo.orders"); err == nil {
		t.Error("a column the far source withholds is read because the middle one permits it")
	}
	for _, q := range []string{"SELECT region FROM dbo.orders", "SELECT amount FROM dbo.orders"} {
		if err := read(apart, q); err == nil {
			t.Errorf("sources permitting no column in common let %q through", q)
		}
	}
}

// Delegated mode reads OneLake as the item owner, who can only read a table
// whole: security on any source of the chain blocks it, the middle included.
func TestDelegatedModeBlocksAShortcutChainSecuredAnywhere(t *testing.T) {
	for _, secured := range []string{"middle", "far end"} {
		t.Run(secured, func(t *testing.T) {
			f := newSecFixture(t)
			consumer, _ := f.lakehouse(t)
			mid, producer := f.chain(t, consumer)
			at := mid
			if secured == "far end" {
				at = producer
			}
			f.putRoles(t, at, tableRole("US", "orders", "SELECT * FROM orders WHERE region = 'us'", nil, entra.DaemonClientID))

			db, err := f.open(t, entra.DaemonClientID, consumer.ID)
			if err != nil {
				t.Fatal(err)
			}
			if err := canRead(db, "SELECT region FROM dbo.orders"); err == nil || !strings.Contains(err.Error(), "blocked") {
				t.Errorf("secured at the %s: %v, want it blocked", secured, err)
			}
		})
	}
}

// A chain can come out at external storage, part way down an external
// shortcut's tree. It reads as a table from there, and the OneLake item it
// passed through still has its say.
func TestAShortcutChainOutToExternalStorage(t *testing.T) {
	f := newSecFixture(t)
	web := httptest.NewServer(f.srv.Handler())
	t.Cleanup(web.Close)
	consumer, endpoint := f.lakehouse(t)
	mid := f.producer(t, "mid")

	target := newFakeBlobTarget()
	ts := target.server()
	t.Cleanup(ts.Close)
	target.putDelta(t, "root/orders", 0, []whRow{{"us", 80}, {"eu", 60}})
	conn := &store.Connection{DisplayName: "adls", CredentialsJSON: `{"credentialType":"Anonymous"}`}
	if err := f.srv.Store.CreateConnection(conn); err != nil {
		t.Fatal(err)
	}
	if err := f.srv.Store.CreateShortcut(&store.Shortcut{ItemID: mid.ID, Path: "Tables", Name: "ext",
		TargetType: "ADLSGen2", TargetLocation: ts.URL, TargetPath: "root", ConnectionID: conn.ID}); err != nil {
		t.Fatal(err)
	}
	if err := f.srv.Store.CreateShortcut(&store.Shortcut{ItemID: consumer.ID, Path: "Tables", Name: "orders",
		TargetWorkspace: mid.WorkspaceID, TargetItem: mid.ID, TargetPath: "Tables/ext/orders", TargetType: "OneLake"}); err != nil {
		t.Fatal(err)
	}

	db, err := f.open(t, entra.DaemonClientID, consumer.ID)
	if err != nil {
		t.Fatal(err)
	}
	if n := scalar(t, db, `SELECT COUNT(*) FROM dbo.orders`); n != 2 {
		t.Errorf("the chain to external storage reads %d row(s), want 2", n)
	}

	// Secured at the item on the way: blocked in delegated mode.
	f.putRoles(t, mid, tableRole("US", "ext/orders", "SELECT * FROM orders WHERE region = 'us'", nil, entra.DaemonClientID))
	db, err = f.open(t, entra.DaemonClientID, consumer.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := canRead(db, "SELECT region FROM dbo.orders"); err == nil || !strings.Contains(err.Error(), "blocked") {
		t.Errorf("secured on the way to external storage: %v, want it blocked", err)
	}

	// User identity: a reader with no access at the item on the way is refused.
	stranger := "aaaa1111-0000-0000-0000-0000000009c1"
	f.grantRole(t, stranger, store.RoleViewer)
	f.putRoles(t, consumer, tableRole("Plain", "orders", "", nil, stranger))
	if code, body := f.switchMode(t, web, endpoint, entra.DaemonClientID, "UserIdentity"); code != http.StatusOK {
		t.Fatalf("switch = %d %s", code, body)
	}
	db, err = f.open(t, stranger, consumer.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := canRead(db, "SELECT region FROM dbo.orders"); err == nil {
		t.Error("a reader with no access on the way to external storage reads the table")
	}
}
