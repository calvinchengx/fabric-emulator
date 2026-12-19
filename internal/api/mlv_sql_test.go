package api

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/calvinchengx/fabric-emulator/internal/auth"
	"github.com/calvinchengx/fabric-emulator/internal/store"
)

// The statement issue #762 reports a real tenant accepting, with its optional
// clauses filled in, behind the comment dbt puts in front of everything.
const mlvDDL = `/* {"app": "dbt"} */
CREATE OR REPLACE MATERIALIZED LAKE VIEW Silver.Example_View
(
  CONSTRAINT example_not_null CHECK (example_id IS NOT NULL) ON MISMATCH DROP,
  CONSTRAINT sane CHECK (n > (0) -- ) is in a comment
  )
)
PARTITIONED BY (plant_id)
COMMENT "one view's notes"
TBLPROPERTIES (
  'delta.enableChangeDataFeed' = 'true',
  delta.columnMapping.mode = name,
  'fabric-emulator.dependsOn' = 'Src, silver.other'
)
AS
SELECT example_id, plant_id, n FROM src;`

func TestParseMLVStatement(t *testing.T) {
	st, err := parseMLVStatement(mlvDDL)
	if err != nil {
		t.Fatal(err)
	}
	want := &mlvStatement{
		verb: mlvCreate, name: "silver.example_view", orReplace: true,
		constraints: []store.MLVConstraint{
			{Name: "example_not_null", Check: "example_id IS NOT NULL", OnMismatch: "DROP"},
			{Name: "sane", Check: "n > (0) -- ) is in a comment", OnMismatch: "FAIL"},
		},
		partitionedBy: []string{"plant_id"}, comment: "one view's notes",
		properties: map[string]string{
			"delta.enableChangeDataFeed": "true", "delta.columnMapping.mode": "name",
			"fabric-emulator.dependsOn": "Src, silver.other",
		},
		query: "SELECT example_id, plant_id, n FROM src",
	}
	if !reflect.DeepEqual(st, want) {
		t.Fatalf("parsed\n%#v\nwant\n%#v", st, want)
	}

	for sql, want := range map[string]mlvStatement{
		"create materialized lake view if not exists v as select 1":  {verb: mlvCreate, name: "v", ifNotExists: true, query: "select 1"},
		"CREATE MATERIALIZED LAKE VIEW `My WS`.lake.s.v AS SELECT 1": {verb: mlvCreate, workspace: "My WS", lakehouse: "lake", name: "s.v", query: "SELECT 1"},
		"create materialized lake view s.v (constraint c check (a='it''s \\'') on mismatch fail) as select 1": {
			verb: mlvCreate, name: "s.v", query: "select 1",
			constraints: []store.MLVConstraint{{Name: "c", Check: "a='it''s \\''", OnMismatch: "FAIL"}}},
		"drop materialized lake view lake.s.V;":    {verb: mlvDrop, lakehouse: "lake", name: "s.v"},
		"REFRESH MATERIALIZED LAKE VIEW s.v FULL;": {verb: mlvRefresh, name: "s.v"},
		"show tblproperties s.v":                   {verb: mlvShowProperties, name: "s.v"},
		"SHOW TBLPROPERTIES s.v ('dbt.hash')":      {verb: mlvShowProperties, name: "s.v", propertyKey: "dbt.hash"},
	} {
		got, err := parseMLVStatement(sql)
		if err != nil || got == nil || !reflect.DeepEqual(*got, want) {
			t.Errorf("%s\n got %#v, %v\nwant %#v", sql, got, err, want)
		}
	}

	// The engine's own statements are left to it.
	for _, sql := range []string{
		"", "select 1", "create table t (n int)", "drop view v", "show tables",
		"-- drop materialized lake view v", "select 'refresh materialized lake view'",
		"show tblproperties", "show tblproperties `a b`", "show tblproperties t extended",
		"/* unterminated", "`create` materialized lake view v as select 1",
	} {
		if st, err := parseMLVStatement(sql); st != nil || err != nil {
			t.Errorf("%q = %#v, %v; want it left to the engine", sql, st, err)
		}
	}

	const c = "create materialized lake view "
	for sql, msg := range map[string]string{
		"create or replace materialized lake view if not exists v as select 1": "cannot be combined",
		c + "as":                    "expected AS",
		c:                           "expected a view name",
		c + "a.b.c.d.e as select 1": "at most four parts",
		c + "`a/b` as select 1":     "not a schema or view name",
		c + "SILVER.v as select 1":  "all-uppercase schema",
		c + "v":                     "expected AS",
		c + "v as":                  "expected AS",
		c + "v (refresh_hint h unique (a)) as select 1":                            "REFRESH_HINT",
		c + "v (constraint c check (1=1)) (refresh_hint h unique (a)) as select 1": "REFRESH_HINT",
		c + "v using onelake_files options ('a'='b')":                              "file ingestion",
		c + "v (a int) as select 1":                                                "expected CONSTRAINT",
		c + "v (constraint c (1=1)) as select 1":                                   "CHECK (condition)",
		c + "v (constraint c check ()) as select 1":                                "CHECK (condition)",
		c + "v (constraint c check (1=1":                                           "CHECK (condition)",
		c + "v (constraint c check (1=1) on mismatch warn) as select 1":            "DROP or FAIL",
		c + "v (constraint c check (1=1) as select 1":                              "expected )",
		c + "v partitioned by a as select 1":                                       "PARTITIONED BY",
		c + "v partitioned by () as select 1":                                      "partition column",
		c + "v partitioned by (a b) as select 1":                                   "expected )",
		c + "v comment x as select 1":                                              "COMMENT",
		c + "v tblproperties a as select 1":                                        "TBLPROPERTIES",
		c + "v tblproperties (=1) as select 1":                                     "TBLPROPERTIES",
		c + "v tblproperties (a.=1) as select 1":                                   "TBLPROPERTIES",
		c + "v tblproperties (a 1) as select 1":                                    "TBLPROPERTIES",
		c + "v tblproperties (a=) as select 1":                                     "TBLPROPERTIES",
		c + "v tblproperties (a=1 b=2) as select 1":                                "TBLPROPERTIES",
		"drop materialized lake view v cascade":                                    "expected DROP",
		"refresh materialized lake view v":                                         "FULL",
		"show materialized lake views in s":                                        "does not model",
		"show create materialized lake view v":                                     "does not model",
		"alter materialized lake view v rename w":                                  "RENAME TO",
	} {
		if _, err := parseMLVStatement(sql); err == nil || !strings.Contains(err.Error(), msg) {
			t.Errorf("%q: err = %v, want %q", sql, err, msg)
		}
	}
}

// mlvLivy is a lakehouse with one source table, an engine that commits the
// table a statement writes, and an open `sql` session on it.
type mlvLivy struct {
	t      *testing.T
	a      *API
	st     *store.Store
	ws     *store.Workspace
	lh     *store.Item
	agent  *fakeAgent
	writes map[string]int // table path -> next Delta version
	fail   bool
}

func newMLVLivy(t *testing.T) *mlvLivy {
	a, st := newAPI(t)
	ws := seedWorkspace(t, st)
	lh := seedLakehouse(t, st, ws.ID, "lake")
	commitDelta(t, st, ws.ID, lh.ID, "src", 0)
	f := &mlvLivy{t: t, a: a, st: st, ws: ws, lh: lh, agent: newFakeAgent(t, a), writes: map[string]int{}}
	f.agent.reply = func(code string) map[string]any {
		_, rest, writes := strings.Cut(code, ".save(\"")
		if !writes {
			return nil
		}
		if f.fail {
			return map[string]any{"status": "error", "ename": "ValueError", "evalue": "constraint sane violated"}
		}
		path, _, _ := strings.Cut(rest, "\"")
		table := path[strings.Index(path, "/Tables/")+len("/Tables/"):]
		commitDelta(t, st, ws.ID, lh.ID, table, f.writes[table])
		f.writes[table]++
		return nil
	}
	w := do(a.livyProxy, admin, "POST", `{"kind":"sql"}`, pv(ws.ID, lh.ID, "sessions"))
	if w.Code != http.StatusCreated {
		t.Fatalf("session = %d %s", w.Code, w.Body)
	}
	return f
}

func (f *mlvLivy) run(p *auth.Principal, code string) map[string]any {
	f.t.Helper()
	body, _ := json.Marshal(map[string]any{"code": code})
	w := do(f.a.livyProxy, p, "POST", string(body), pv(f.ws.ID, f.lh.ID, "sessions/0/statements"))
	if w.Code != http.StatusCreated {
		f.t.Fatalf("statement = %d %s", w.Code, w.Body)
	}
	var st struct {
		ID     int
		State  string
		Output map[string]any
	}
	_ = json.Unmarshal(w.Body.Bytes(), &st)
	// The result is polled back like any other statement's.
	get := do(f.a.livyProxy, p, "GET", "", pv(f.ws.ID, f.lh.ID, "sessions/0/statements/"+strconv.Itoa(st.ID)))
	if get.Code != http.StatusOK || st.State != "available" {
		f.t.Fatalf("poll = %d, state %s", get.Code, st.State)
	}
	return st.Output
}

func (f *mlvLivy) ok(code string) map[string]any {
	f.t.Helper()
	out := f.run(admin, code)
	if out["status"] != "ok" {
		f.t.Fatalf("%s: %v", code, out)
	}
	return out
}

func (f *mlvLivy) refused(p *auth.Principal, code, want string) {
	f.t.Helper()
	out := f.run(p, code)
	if v, _ := out["evalue"].(string); out["status"] != "error" || !strings.Contains(v, want) {
		f.t.Fatalf("%s: %v; want an error naming %q", code, out, want)
	}
}

func TestMLVOverLivySQL(t *testing.T) {
	f := newMLVLivy(t)
	f.ok(mlvDDL)

	v, err := f.st.GetMaterializedLakeView(f.lh.ID, "silver.example_view")
	if err != nil || v.LastRefreshStatus != "Succeeded" || v.SourceVersions["src"] != 0 ||
		!reflect.DeepEqual(v.DependsOn, []string{"src", "silver.other"}) || len(v.Constraints) != 2 {
		t.Fatalf("stored view = %+v, %v", v, err)
	}
	sent := strings.Join(f.agent.statements(), "\n")
	for _, want := range []string{
		`/Tables/silver/example_view")`,
		`.partitionBy(*["plant_id"])`,
		`option("overwriteSchema", "true")`,
		`__df = __df.where("coalesce((example_id IS NOT NULL\n), false)")`,
		`if __df.where("NOT " + "coalesce((n \u003e (0) -- ) is in a comment\n), false)").count():`,
		`raise ValueError("constraint sane violated (ON MISMATCH FAIL)")`,
	} {
		if !strings.Contains(sent, want) {
			t.Errorf("the engine was not sent %q:\n%s", want, sent)
		}
	}
	// FAIL reads the whole output, so it comes before the DROP filter.
	if strings.Index(sent, "raise ValueError") > strings.Index(sent, "__df = __df.where") {
		t.Error("the DROP filter ran before the FAIL check")
	}
	if strings.Contains(sent, "MATERIALIZED LAKE VIEW") {
		t.Error("the DDL itself reached the engine, which cannot read it")
	}

	// Stale once a declared source moves; REFRESH makes it current again.
	commitDelta(t, f.st, f.ws.ID, f.lh.ID, "src", 1)
	if stale, moved := f.a.mlvStale(v); !stale || moved[0] != "src" {
		t.Fatalf("stale = %v %v", stale, moved)
	}
	f.ok("REFRESH MATERIALIZED LAKE VIEW silver.example_view FULL")
	v, _ = f.st.GetMaterializedLakeView(f.lh.ID, "silver.example_view")
	if v.SourceVersions["src"] != 1 {
		t.Fatalf("after refresh: %+v", v)
	}

	// Properties are read back, sorted, or one by name.
	rows := func(code string) []any {
		data := f.ok(code)["data"].(map[string]any)["application/json"].(map[string]any)
		return data["data"].([]any)
	}
	if got := rows("show tblproperties lake.silver.example_view"); len(got) != 3 ||
		got[0].([]any)[0] != "delta.columnMapping.mode" {
		t.Fatalf("properties = %v", got)
	}
	if got := rows("show tblproperties silver.example_view ('delta.enableChangeDataFeed')"); len(got) != 1 ||
		got[0].([]any)[1] != "true" {
		t.Fatalf("one property = %v", got)
	}

	// REST shows the same view, clauses included.
	_, body := mlvDo(t, f.a, f.a.getMLV, "GET", "", map[string]string{
		"wid": f.ws.ID, "iid": f.lh.ID, "name": "silver.example_view"})
	if body["tablePath"] != "Tables/silver/example_view" || body["comment"] != "one view's notes" ||
		body["partitionedBy"] == nil || body["constraints"] == nil || body["properties"] == nil {
		t.Fatalf("REST body = %v", body)
	}

	// A second CREATE: refused, skipped or replacing, by its own words.
	const again = "create materialized lake view silver.example_view as select 2"
	f.refused(admin, again, "already exists")
	f.ok("create materialized lake view if not exists silver.example_view as select 2")
	if got, _ := f.st.GetMaterializedLakeView(f.lh.ID, "silver.example_view"); got.Query != v.Query {
		t.Fatalf("IF NOT EXISTS changed the query to %q", got.Query)
	}

	// A replacement that fails leaves the old definition and its state.
	f.fail = true
	const replace = "create or replace materialized lake view w.lake.silver.example_view as select 3"
	f.refused(admin, replace, "constraint sane violated")
	got, _ := f.st.GetMaterializedLakeView(f.lh.ID, "silver.example_view")
	if got.Query != v.Query || got.LastRefreshStatus != "Succeeded" {
		t.Fatalf("a failed replacement disturbed the view: %+v", got)
	}
	f.refused(admin, "create materialized lake view silver.fresh as select 4", "constraint sane violated")
	if _, err := f.st.GetMaterializedLakeView(f.lh.ID, "silver.fresh"); err == nil {
		t.Fatal("a failed CREATE left a view behind")
	}
	f.refused(admin, "refresh materialized lake view silver.example_view full", "constraint sane violated")
	f.fail = false
	f.ok(replace)
	got, _ = f.st.GetMaterializedLakeView(f.lh.ID, "silver.example_view")
	if got.Query != "select 3" || got.ID != v.ID || len(got.Constraints) != 0 || got.LastRefreshStatus != "Succeeded" {
		t.Fatalf("replaced = %+v", got)
	}

	f.ok("drop materialized lake view silver.example_view")
	f.refused(admin, "drop materialized lake view silver.example_view", "was not found")
	f.refused(admin, "refresh materialized lake view silver.example_view full", "was not found")
}

func TestMLVOverLivySQLRefusals(t *testing.T) {
	f := newMLVLivy(t)
	f.refused(viewer, "create materialized lake view v as select 1", "Contributor")
	f.refused(admin, "create materialized lake view other.s.v as select 1", "session's own lakehouse")
	f.refused(admin, "create materialized lake view nope.lake.s.v as select 1", "session's own lakehouse")
	f.refused(admin, "refresh materialized lake view v", "FULL")

	// What is not a view's statement still reaches the engine.
	before := len(f.agent.statements())
	f.ok("show tblproperties src")
	f.ok("show tblproperties other.s.v")
	f.ok("select 1")
	if got := len(f.agent.statements()); got != before+3 {
		t.Fatalf("%d statement(s) reached the engine, want 3", got-before)
	}
	// And a python statement is python, whatever it says.
	if _, handled := f.a.mlvSQL("0", f.ws.ID, f.lh.ID, admin, "pyspark", "drop materialized lake view v"); handled {
		t.Fatal("a pyspark statement was read as SQL")
	}

	// A store that cannot answer is an error, not a missing view.
	if err := f.st.Close(); err != nil {
		t.Fatal(err)
	}
	out, handled := f.a.mlvSQL("0", f.ws.ID, f.lh.ID, admin, "sql", "drop materialized lake view v")
	if !handled || out["ename"] != "InternalError" {
		t.Fatalf("closed store = %v", out)
	}
}

// The high-concurrency surface is the other way a statement arrives, and the
// two must agree.
func TestMLVOverHighConcurrencyLivy(t *testing.T) {
	f := newMLVLivy(t)
	r := acquire(t, f.a, f.ws.ID, f.lh.ID, "")
	post := hcPV(f.ws.ID, f.lh.ID, map[string]string{"sid": r.ID, "replid": r.ReplId})
	w := do(f.a.hcStatement, admin, "POST",
		`{"kind":"sql","code":"create materialized lake view s.hc as select 1"}`, post)
	if w.Code != http.StatusCreated || !strings.Contains(w.Body.String(), `"status":"ok"`) {
		t.Fatalf("hc create = %d %s", w.Code, w.Body)
	}
	if _, err := f.st.GetMaterializedLakeView(f.lh.ID, "s.hc"); err != nil {
		t.Fatal(err)
	}
}

// A declared source is found however its name is cased, as Spark resolves it:
// OneLake paths are case-sensitive, so the folder's own spelling is stored.
func TestMLVDependsOnKeepsTheSourcesSpelling(t *testing.T) {
	f := newMLVLivy(t)
	commitDelta(t, f.st, f.ws.ID, f.lh.ID, "Sales/Orders", 0)
	f.ok("create materialized lake view s.v tblproperties " +
		"('fabric-emulator.dependsOn' = 'sales.ORDERS, src, Not.There') as select 1")
	v, err := f.st.GetMaterializedLakeView(f.lh.ID, "s.v")
	if err != nil || !reflect.DeepEqual(v.DependsOn, []string{"Sales.Orders", "src", "Not.There"}) {
		t.Fatalf("dependsOn = %v, %v", v.DependsOn, err)
	}
	if stale, moved := f.a.mlvStale(v); !stale || !reflect.DeepEqual(moved, []string{"Not.There"}) {
		t.Fatalf("stale = %v %v, want only the missing source", stale, moved)
	}
}

func TestMLVRenameOverLivySQL(t *testing.T) {
	f := newMLVLivy(t)
	f.ok("create materialized lake view s.v as select 1")
	f.ok("create materialized lake view s.other as select 1")
	f.ok("create materialized lake view s.reader tblproperties ('fabric-emulator.dependsOn' = 's.v') as select 1")
	v, _ := f.st.GetMaterializedLakeView(f.lh.ID, "s.v")

	for code, want := range map[string]string{
		"alter materialized lake view s.v rename to s.other":       "already exists",
		"alter materialized lake view s.v rename to v":             "already exists",
		"alter materialized lake view s.v rename to t.w":           "another schema",
		"alter materialized lake view s.v rename to other.s.w":     "another lakehouse",
		"alter materialized lake view s.v rename to w.other.s.w":   "another lakehouse",
		"alter materialized lake view s.v rename to":               "expected a view name",
		"alter materialized lake view s.v rename to w cascade":     "RENAME TO",
		"alter materialized lake view s.v set tblproperties (a=1)": "RENAME TO",
		"alter materialized lake view s.gone rename to w":          "was not found",
	} {
		f.refused(admin, code, want)
	}
	f.refused(viewer, "alter materialized lake view s.v rename to w", "Contributor")
	// A table that is no view is not overwritten either.
	commitDelta(t, f.st, f.ws.ID, f.lh.ID, "s/plain", 0)
	f.refused(admin, "alter materialized lake view s.v rename to plain", "already exists")

	// Nor a file, nor a view that has no table yet.
	if err := f.st.CreateOneLakePath(&store.OneLakePath{
		WorkspaceID: f.ws.ID, ItemID: f.lh.ID, RelPath: "Tables/s/file", Content: []byte("x")}, false); err != nil {
		t.Fatal(err)
	}
	f.refused(admin, "alter materialized lake view s.v rename to file", "already exists")
	if err := f.st.CreateMaterializedLakeView(&store.MaterializedLakeView{
		WorkspaceID: f.ws.ID, LakehouseID: f.lh.ID, Name: "s.unbuilt", Query: "select 1"}); err != nil {
		t.Fatal(err)
	}
	f.refused(admin, "alter materialized lake view s.v rename to unbuilt", "already exists")

	f.ok("ALTER MATERIALIZED LAKE VIEW s.v RENAME TO W;")
	got, err := f.st.GetMaterializedLakeView(f.lh.ID, "s.w")
	if err != nil || got.ID != v.ID {
		t.Fatalf("renamed = %+v, %v", got, err)
	}
	if _, ok := f.st.DeltaTableVersion(f.lh.ID, "Tables/s/w"); !ok {
		t.Fatal("the table did not move")
	}
	if _, ok := f.st.DeltaTableVersion(f.lh.ID, "Tables/s/v"); ok {
		t.Fatal("the old table is still there")
	}
	if sent := f.agent.statements(); !slices.Contains(sent, "DROP TABLE IF EXISTS `s`.`v`") {
		t.Errorf("the session was not told to forget s.v: %q", sent)
	}
	reader, _ := f.st.GetMaterializedLakeView(f.lh.ID, "s.reader")
	if stale, moved := f.a.mlvStale(reader); !stale || !reflect.DeepEqual(moved, []string{"s.v"}) {
		t.Fatalf("dependent = %v %v", stale, moved)
	}
	f.ok("alter materialized lake view lake.s.w rename to lake.s.v")

	// A view defined over REST and never refreshed has no table to move.
	if err := f.st.CreateMaterializedLakeView(&store.MaterializedLakeView{
		WorkspaceID: f.ws.ID, LakehouseID: f.lh.ID, Name: "bare", Query: "select 1"}); err != nil {
		t.Fatal(err)
	}
	f.refused(admin, "alter materialized lake view bare rename to s.bare", "another schema")
	f.ok("alter materialized lake view bare rename to barer")
}

// runNotebookCells runs a notebook attached to the given lakehouse, one `%%sql`
// cell per statement, and returns the finished run.
func (f *mlvLivy) runNotebookCells(lhWID, lhID string, cells ...string) notebookRun {
	f.t.Helper()
	src := "# Fabric notebook source\n\n"
	if lhID != "" {
		src += `# META {"dependencies":{"lakehouse":{"default_lakehouse":"` + lhID +
			`","default_lakehouse_workspace_id":"` + lhWID + `"}}}` + "\n\n"
	}
	for _, c := range cells {
		src += "# CELL ********************\n# MAGIC %%sql\n"
		for _, line := range strings.Split(c, "\n") {
			src += "# MAGIC " + line + "\n"
		}
		src += "\n"
	}
	nb := &store.Item{WorkspaceID: f.ws.ID, Type: "Notebook", DisplayName: "nb" + store.NewID()}
	if err := f.st.CreateItem(nb, []store.DefinitionPart{{
		Path: "notebook-content.py", PayloadType: "InlineBase64",
		Payload: base64.StdEncoding.EncodeToString([]byte(src)),
	}}); err != nil {
		f.t.Fatal(err)
	}
	_, jid := runJob(f.t, f.a, f.ws.ID, nb.ID, "jobType=RunNotebook", "")
	awaitJob(f.t, f.a, f.ws.ID, nb.ID, jid)
	return notebookRunDetail(f.t, f.a, f.ws.ID, nb.ID, jid)
}

// A notebook's `%%sql` cell is the other way Fabric's statement arrives.
func TestMLVInNotebookSQLCells(t *testing.T) {
	f := newMLVLivy(t)
	run := f.runNotebookCells(f.ws.ID, f.lh.ID,
		"CREATE MATERIALIZED LAKE VIEW s.v\nTBLPROPERTIES ('fabric-emulator.dependsOn' = 'src')\nAS SELECT * FROM src",
		"REFRESH MATERIALIZED LAKE VIEW s.v FULL",
		"SELECT 1")
	if run.Status != "Completed" || len(run.Cells) != 3 {
		t.Fatalf("run = %+v", run)
	}
	v, err := f.st.GetMaterializedLakeView(f.lh.ID, "s.v")
	if err != nil || v.LastRefreshStatus != "Succeeded" || f.writes["s/v"] != 2 {
		t.Fatalf("view = %+v, %v, writes %v", v, err, f.writes)
	}
	// The views' statements stayed here; the ordinary one went to the engine.
	sent := f.agent.statements()
	if !slices.Contains(sent, "SELECT 1") {
		t.Errorf("the plain cell did not reach the engine: %q", sent)
	}
	for _, code := range sent {
		if strings.HasPrefix(code, "CREATE MATERIALIZED") || strings.HasPrefix(code, "REFRESH") {
			t.Errorf("the engine was sent %q", code)
		}
	}

	// A refused statement fails its cell and stops the run.
	run = f.runNotebookCells(f.ws.ID, f.lh.ID, "DROP MATERIALIZED LAKE VIEW s.gone", "DROP MATERIALIZED LAKE VIEW s.v")
	if run.Status != "Failed" || len(run.Cells) == 0 || !strings.Contains(run.Cells[0].Error, "was not found") {
		t.Fatalf("run = %+v", run)
	}
	if _, err := f.st.GetMaterializedLakeView(f.lh.ID, "s.v"); err != nil {
		t.Fatalf("the cell after the failure ran: %v", err)
	}
}

func TestMLVInNotebookSQLCellsRefusals(t *testing.T) {
	f := newMLVLivy(t)
	other := &store.Workspace{DisplayName: "other"}
	if err := f.st.CreateWorkspace(other, store.Principal{ID: admin.ID, Type: "User"}); err != nil {
		t.Fatal(err)
	}
	theirs := seedLakehouse(t, f.st, other.ID, "theirs")

	for _, c := range []struct{ wid, lid, code, want string }{
		{"", "", "DROP MATERIALIZED LAKE VIEW v", "has none"},
		{f.ws.ID, f.lh.ID, "REFRESH MATERIALIZED LAKE VIEW v", "FULL"},
		{other.ID, theirs.ID, "CREATE MATERIALIZED LAKE VIEW v AS SELECT 1", "own workspace"},
	} {
		run := f.runNotebookCells(c.wid, c.lid, c.code)
		if run.Status != "Failed" || len(run.Cells) == 0 || !strings.Contains(run.Cells[0].Error, c.want) {
			t.Errorf("%q: run = %+v, want %q", c.code, run, c.want)
		}
	}
	if _, err := f.st.GetMaterializedLakeView(theirs.ID, "v"); err == nil {
		t.Fatal("a view was defined in another workspace")
	}
}

// A table folder spelled in another case is the same table to Spark, so a
// rename onto it is refused.
func TestMLVRenameRefusesACaseVariantDestination(t *testing.T) {
	f := newMLVLivy(t)
	f.ok("create materialized lake view s.v as select 1")
	commitDelta(t, f.st, f.ws.ID, f.lh.ID, "s/Plain", 0)
	f.refused(admin, "alter materialized lake view s.v rename to plain", "Tables/s/Plain already exists")
	if _, ok := f.st.DeltaTableVersion(f.lh.ID, "Tables/s/v"); !ok {
		t.Fatal("the view's table moved")
	}
}
