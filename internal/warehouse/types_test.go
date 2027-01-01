package warehouse

// The Delta ↔ SQL type mapping, in both directions.
//
// Reported from contoso-data-platform: a Spark DateType column surfaced through
// the SQL analytics endpoint as BIGINT — the raw days-since-epoch — where real
// Fabric says `date`. Measuring it found three more of the same shape, because
// they share one cause: the reader kept only the DECIMAL logical annotation and
// discarded the rest, so date, timestamp and int all arrived as int64 and all
// three reflected as BIGINT, while binary arrived as a Go string.
//
// It fails two ways, and the quiet one is worse. A dbt model joining the column
// against a real date dies with `Operand type clash: date is incompatible with
// bigint`, naming neither the column nor the cause — loud, findable. But
// `SELECT rate_date` just returns 20627, a perfectly plausible integer that
// nothing marks as a date, and a report or a semantic model carries it straight
// through.
//
// None of this needs a SQL Server: readParquet and sqlType are pure, so these
// run in the default suite rather than behind WAREHOUSE_MSSQL_DSN.

import (
	"bytes"
	"context"
	"fmt"
	"github.com/calvinchengx/fabric-emulator/internal/testsupport"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/parquet-go/parquet-go"
)

// everyType is one column per type worth asserting, in the physical encodings
// Spark and delta-rs actually write.
type everyType struct {
	Dt  int32   `parquet:"dt,date"`
	Ts  int64   `parquet:"ts,timestamp(microsecond)"`
	Bin []byte  `parquet:"bin"`
	I   int32   `parquet:"i"`
	L   int64   `parquet:"l"`
	S   string  `parquet:"s"`
	F   float64 `parquet:"f"`
	B   bool    `parquet:"b"`
}

func writeEveryType(t *testing.T, row everyType) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := parquet.NewGenericWriter[everyType](&buf)
	if _, err := w.Write([]everyType{row}); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func columnIndex(tbl *Table, name string) int {
	for i, c := range tbl.Columns {
		if c == name {
			return i
		}
	}
	return -1
}

// TestReflectedSQLTypesMatchFabric is the regression test for the report. Each
// expectation is the type real Fabric surfaces for that Delta type.
func TestReflectedSQLTypesMatchFabric(t *testing.T) {
	tbl, err := readParquet(writeEveryType(t, everyType{
		Dt: 20627, Ts: 1700000000000000, Bin: []byte{0x01, 0x02},
		I: 7, L: 9, S: "x", F: 1.5, B: true,
	}))
	if err != nil {
		t.Fatal(err)
	}

	for col, want := range map[string]string{
		"dt":  "DATE",
		"ts":  "DATETIME2",
		"bin": "VARBINARY(4000)",
		"i":   "INT",
		"l":   "BIGINT",
		"s":   "VARCHAR(8000)", // varchar, not nvarchar — Parquet has no unicode type
		"f":   "FLOAT",
		"b":   "BIT",
	} {
		i := columnIndex(tbl, col)
		if i < 0 {
			t.Fatalf("column %q missing from %v", col, tbl.Columns)
		}
		if got := sqlType(tbl, i); got != want {
			t.Errorf("%s: reflected as %s, want %s (Fabric's mapping) — value arrived as %T",
				col, got, want, tbl.Rows[0][i])
		}
	}
}

// TestDateDecodesToTheCalendarDayNotTheDayCount: the type name alone is not
// enough. If DATE were emitted while the value stayed 20627, the insert would
// fail or store a nonsense day — the number has to become the date it denotes.
func TestDateDecodesToTheCalendarDayNotTheDayCount(t *testing.T) {
	tbl, err := readParquet(writeEveryType(t, everyType{Dt: 20627}))
	if err != nil {
		t.Fatal(err)
	}
	v := tbl.Rows[0][columnIndex(tbl, "dt")]
	d, ok := v.(Date)
	if !ok {
		t.Fatalf("date column decoded as %T (%v); want warehouse.Date", v, v)
	}
	// 20627 days after 1970-01-01, checked against the stdlib rather than by
	// hand — the first version of this line said 2026-06-11, which is day 20615.
	if got := d.String(); got != "2026-06-23" {
		t.Errorf("Date = %s, want 2026-06-23", got)
	}
	// And what reaches the bulk-copy encoder is a time, not the day count.
	if _, ok := bulkValue(d).(time.Time); !ok {
		t.Errorf("bulkValue(Date) = %T; the destination column is DATE, so an "+
			"integer here would put the bug back one layer down", bulkValue(d))
	}
}

// TestTimestampHonoursItsUnit: the unit lives only in the annotation, so
// reading microseconds as milliseconds is silent — it lands in 1970 rather
// than failing.
func TestTimestampHonoursItsUnit(t *testing.T) {
	tbl, err := readParquet(writeEveryType(t, everyType{Ts: 1700000000000000}))
	if err != nil {
		t.Fatal(err)
	}
	v := tbl.Rows[0][columnIndex(tbl, "ts")]
	ts, ok := v.(Timestamp)
	if !ok {
		t.Fatalf("timestamp column decoded as %T; want warehouse.Timestamp", v)
	}
	if got := ts.T.UTC().Format("2006-01-02 15:04:05"); got != "2023-11-14 22:13:20" {
		t.Errorf("Timestamp = %s, want 2023-11-14 22:13:20 (micros, not millis)", got)
	}
}

// TestBinaryStaysBytes: unannotated BYTE_ARRAY is binary. Stringifying it both
// loses the distinction and can produce invalid UTF-8 in a string column —
// which is why sqlType's VARBINARY arm was unreachable for anything read from
// Parquet.
func TestBinaryStaysBytes(t *testing.T) {
	tbl, err := readParquet(writeEveryType(t, everyType{Bin: []byte{0xff, 0x00, 0xfe}}))
	if err != nil {
		t.Fatal(err)
	}
	v := tbl.Rows[0][columnIndex(tbl, "bin")]
	b, ok := v.([]byte)
	if !ok {
		t.Fatalf("binary column decoded as %T; want []byte", v)
	}
	if !bytes.Equal(b, []byte{0xff, 0x00, 0xfe}) {
		t.Errorf("binary round-trip = % x, want ff 00 fe", b)
	}
	// A UTF-8 annotated column is still text.
	if got := tbl.Rows[0][columnIndex(tbl, "s")]; got != nil {
		if _, isStr := got.(string); !isStr {
			t.Errorf("an annotated string column decoded as %T; want string", got)
		}
	}
}

// TestMirrorRoundTripPreservesLogicalTypes drives the WRITE direction: a table
// mirrored out to Delta and read back must come home as the same logical types.
// Before, colKind had no date/timestamp/binary/int at all and deltaTypeName
// collapsed everything that was not long/double/boolean to "string", so this
// was unrepresentable in both directions — the report's half that could not be
// seen from the reporting repo.
func TestMirrorRoundTripPreservesLogicalTypes(t *testing.T) {
	day := time.Date(2026, 6, 23, 0, 0, 0, 0, time.UTC)
	instant := time.Date(2023, 11, 14, 22, 13, 20, 0, time.UTC)
	tbl := &Table{
		Columns: []string{"dt", "ts", "bin", "i", "l", "s", "f", "b"},
		Rows: [][]any{{
			Date{T: day}, Timestamp{T: instant}, []byte{0x01, 0x02},
			int32(7), int64(9), "x", 1.5, true,
		}},
	}
	kinds := make([]colType, len(tbl.Columns))
	for i := range tbl.Columns {
		kinds[i] = colTypeOf(tbl.Rows[0][i])
	}

	// The Delta schema names the logical type, which is what any other reader
	// (Spark, delta-rs, DuckDB) resolves the file by.
	for i, want := range map[int]string{
		0: "date", 1: "timestamp", 2: "binary", 3: "integer",
		4: "long", 5: "string", 6: "double", 7: "boolean",
	} {
		if got := deltaTypeName(kinds[i]); got != want {
			t.Errorf("%s: Delta schema type %q, want %q", tbl.Columns[i], got, want)
		}
	}

	pq, err := encodeParquet(tbl, kinds)
	if err != nil {
		t.Fatal(err)
	}
	back, err := readParquet(pq)
	if err != nil {
		t.Fatal(err)
	}

	got := map[string]any{}
	for i, c := range back.Columns {
		got[c] = back.Rows[0][i]
	}
	if d, ok := got["dt"].(Date); !ok || !d.T.Equal(day) {
		t.Errorf("date round-tripped as %T %v, want %v", got["dt"], got["dt"], day)
	}
	if ts, ok := got["ts"].(Timestamp); !ok || !ts.T.Equal(instant) {
		t.Errorf("timestamp round-tripped as %T %v, want %v", got["ts"], got["ts"], instant)
	}
	if b, ok := got["bin"].([]byte); !ok || !bytes.Equal(b, []byte{0x01, 0x02}) {
		t.Errorf("binary round-tripped as %T %v", got["bin"], got["bin"])
	}
	if got["i"] != int32(7) {
		t.Errorf("int round-tripped as %T %v, want int32(7)", got["i"], got["i"])
	}
	if got["l"] != int64(9) {
		t.Errorf("long round-tripped as %T %v, want int64(9)", got["l"], got["l"])
	}
}

// TestReflectedDateIsUsableAsADateInSQLServer is the report's own scenario, end
// to end against a real engine: what INFORMATION_SCHEMA says, and whether a
// join against a real date works.
//
// The unit tests above assert the type NAME sqlType chooses. This asserts the
// two things the reporter actually hit — `INFORMATION_SCHEMA.COLUMNS` reporting
// `bigint`, and `Operand type clash: date is incompatible with bigint` on a
// join — neither of which a pure-Go test can reach.
func TestReflectedDateIsUsableAsADateInSQLServer(t *testing.T) {
	db := testsupport.OpenMSSQL(t)
	ctx := context.Background()

	// The table is READ FROM PARQUET, not hand-built with Date values. That is
	// the whole chain the report describes — a Spark-written Delta file reaching
	// the analytics endpoint — and it is the only way this test can fail when
	// the reader stops decoding the DATE annotation. Built by hand, it passes
	// with the reader's date arm deleted, which is how the first version of this
	// test proved nothing.
	day := time.Date(2026, 6, 23, 0, 0, 0, 0, time.UTC)
	pq := writeEveryType(t, everyType{
		Dt: 20627, Ts: day.UnixMicro(), S: "GBP", F: 1.27, B: true,
	})
	read, err := readParquet(pq)
	if err != nil {
		t.Fatal(err)
	}
	tbl := &Table{
		Columns: []string{"rate_date", "quoted_on", "currency", "rate_to_usd", "carried"},
		Rows: [][]any{{
			read.Rows[0][columnIndex(read, "dt")],
			read.Rows[0][columnIndex(read, "ts")],
			read.Rows[0][columnIndex(read, "s")],
			read.Rows[0][columnIndex(read, "f")],
			read.Rows[0][columnIndex(read, "b")],
		}},
	}
	if err := reflectTable(ctx, db, "silver_fx_daily", tbl); err != nil {
		t.Fatalf("reflect: %v", err)
	}

	got := map[string]string{}
	rows, err := db.QueryContext(ctx,
		`SELECT COLUMN_NAME, DATA_TYPE FROM INFORMATION_SCHEMA.COLUMNS
		 WHERE TABLE_NAME = 'silver_fx_daily'`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var c, dt string
		if err := rows.Scan(&c, &dt); err != nil {
			t.Fatal(err)
		}
		got[c] = dt
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}

	// The exact table from the report, plus the two that were already right.
	for col, want := range map[string]string{
		"rate_date": "date", "quoted_on": "datetime2",
		// varchar, per Fabric's documented Delta STRING -> varchar mapping.
		"currency": "varchar", "rate_to_usd": "float", "carried": "bit",
	} {
		if got[col] != want {
			t.Errorf("INFORMATION_SCHEMA reports %s as %q, want %q", col, got[col], want)
		}
	}

	// The loud failure: a join against a real date. This is the query that died
	// with "Operand type clash: date is incompatible with bigint".
	var n int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM silver_fx_daily f
		 JOIN (SELECT CAST('2026-06-23' AS date) AS order_date) o
		   ON f.rate_date = o.order_date`).Scan(&n); err != nil {
		t.Fatalf("joining the reflected date against a real date: %v", err)
	}
	if n != 1 {
		t.Errorf("join matched %d rows, want 1", n)
	}

	// The quiet failure: selecting it returns a date, not 20627.
	var day2 time.Time
	if err := db.QueryRowContext(ctx, "SELECT rate_date FROM silver_fx_daily").Scan(&day2); err != nil {
		t.Fatalf("selecting the reflected date: %v", err)
	}
	if !day2.UTC().Equal(day) {
		t.Errorf("rate_date = %v, want %v", day2.UTC(), day)
	}
}

// TestMirrorPreservesDecimalScale is the write-direction half of the decimal
// story. `sqlType` has guarded the READ direction since the comment there was
// written ("reflecting a decimal as BIGINT drops the scale and every aggregate
// over it is then wrong by 10^scale") — but mirroring a SQL decimal OUT to
// Delta collapsed it to a string, so the same value could not make the round
// trip at all.
//
// Each width is asserted because the physical encoding changes with precision:
// delta-rs picks INT32 to 9 digits, INT64 to 18, byte array beyond, and a
// reader resolving by annotation has to find what it expects at every one.
func TestMirrorPreservesDecimalScale(t *testing.T) {
	for _, tc := range []struct {
		name             string
		precision, scale int
		in               string
		want             string
	}{
		{"int32-backed", 9, 2, "1234.56", "1234.56"},
		{"int64-backed", 18, 4, "12345678.9012", "12345678.9012"},
		{"byte-array-backed", 30, 6, "123456789012345678.123456", "123456789012345678.123456"},
		{"negative", 12, 3, "-42.500", "-42.500"},
		{"scale padded from a shorter literal", 10, 2, "1.5", "1.50"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ct := colType{kind: kindDecimal, precision: tc.precision, scale: tc.scale}
			tbl := &Table{Columns: []string{"amt"}, Rows: [][]any{{tc.in}}}

			// The Delta schema must name the precision and scale, since that is
			// what any other reader resolves the column by.
			wantType := fmt.Sprintf("decimal(%d,%d)", tc.precision, tc.scale)
			if got := deltaTypeName(ct); got != wantType {
				t.Fatalf("Delta type = %q, want %q", got, wantType)
			}

			pq, err := encodeParquet(tbl, []colType{ct})
			if err != nil {
				t.Fatal(err)
			}
			back, err := readParquet(pq)
			if err != nil {
				t.Fatal(err)
			}
			d, ok := back.Rows[0][0].(Decimal)
			if !ok {
				t.Fatalf("round-tripped as %T (%v); want Decimal — a decimal that "+
					"comes back a string or an int has lost its scale",
					back.Rows[0][0], back.Rows[0][0])
			}
			if got := d.String(); got != tc.want {
				t.Errorf("round-trip = %s, want %s", got, tc.want)
			}
			// And it reflects back to SQL as the same declared type.
			if got := sqlType(back, 0); got != fmt.Sprintf("DECIMAL(%d,%d)", tc.precision, tc.scale) {
				t.Errorf("reflected as %s, want DECIMAL(%d,%d)", got, tc.precision, tc.scale)
			}
		})
	}
}

// TestMirrorDecimalUsesTheColumnScaleNotTheValues: the driver hands back a
// printed string, so "1.5" in a DECIMAL(10,2) must become 150 and not 15.
// Reading the scale off the value is how it gets lost — and the two are
// indistinguishable by value alone.
func TestMirrorDecimalUsesTheColumnScaleNotTheValues(t *testing.T) {
	ct := colType{kind: kindDecimal, precision: 10, scale: 2}
	v := coerce("1.5", ct)
	if v != int64(150) {
		t.Fatalf("coerce(\"1.5\", decimal(10,2)) = %v (%T); want the unscaled 150", v, v)
	}
	// The same digits at a different declared scale are a different number.
	if v := coerce("1.5", colType{kind: kindDecimal, precision: 10, scale: 3}); v != int64(1500) {
		t.Errorf("coerce at scale 3 = %v; want 1500", v)
	}
}

// TestMirroredDecimalSurvivesARealSQLServer drives the whole mirror path
// against the engine: a SQL DECIMAL column is snapshotted to Delta and read
// back, with the scale intact. The unit tests above construct the colType by
// hand; this one gets it from the driver's DecimalSize, which is the part that
// can silently return "not ok" and quietly fall back.
func TestMirroredDecimalSurvivesARealSQLServer(t *testing.T) {
	db := testsupport.OpenMSSQL(t)
	ctx := context.Background()
	if _, err := db.ExecContext(ctx,
		"CREATE TABLE [prices] (sku NVARCHAR(10), amt DECIMAL(12,3), fee MONEY)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx,
		"INSERT INTO prices VALUES ('a', 1234.567, 9.99), ('b', -0.500, 0.01)"); err != nil {
		t.Fatal(err)
	}

	tbl, kinds, err := readSQLTable(ctx, db, "prices")
	if err != nil {
		t.Fatal(err)
	}
	col := func(n string) int {
		for i, c := range tbl.Columns {
			if c == n {
				return i
			}
		}
		t.Fatalf("no column %q in %v", n, tbl.Columns)
		return -1
	}
	// The declared type, taken from the driver rather than from the values.
	if got := deltaTypeName(kinds[col("amt")]); got != "decimal(12,3)" {
		t.Errorf("amt mirrors as %q, want decimal(12,3)", got)
	}
	// MONEY reports no DecimalSize, so it has to be named explicitly or it
	// falls through to a string.
	if got := deltaTypeName(kinds[col("fee")]); got != "decimal(19,4)" {
		t.Errorf("fee (MONEY) mirrors as %q, want decimal(19,4)", got)
	}

	pq, err := encodeParquet(tbl, kinds)
	if err != nil {
		t.Fatal(err)
	}
	back, err := readParquet(pq)
	if err != nil {
		t.Fatal(err)
	}
	// The read-back table's own column order, not the source table's:
	// encodeParquet builds a parquet.Group, which is a map, so the written
	// schema is ordered by NAME. Indexing the result with the source positions
	// reads a different column and the mistake surfaces as a type panic.
	amt, sku := columnIndex(back, "amt"), columnIndex(back, "sku")
	got := map[string]string{}
	for _, r := range back.Rows {
		d, ok := r[amt].(Decimal)
		if !ok {
			t.Fatalf("amt round-tripped as %T (%v); want Decimal", r[amt], r[amt])
		}
		key, ok := r[sku].(string)
		if !ok {
			t.Fatalf("sku round-tripped as %T; want string", r[sku])
		}
		got[key] = d.String()
	}
	if got["a"] != "1234.567" || got["b"] != "-0.500" {
		t.Errorf("decimal round-trip = %v, want a=1234.567 b=-0.500", got)
	}
}

// nestedRow mixes nested columns with flat ones, and puts a flat column AFTER
// the nested ones — which is where the old reader did its worst damage.
type nestedLine struct {
	LineNo    int32  `parquet:"line_no"`
	ProductID string `parquet:"product_id"`
	Quantity  int32  `parquet:"quantity"`
}
type nestedAddr struct {
	Country string `parquet:"country"`
	No      string `parquet:"no"`
}
type nestedRow struct {
	Flat  string            `parquet:"flat"`
	Lines []nestedLine      `parquet:"lines"`
	Addr  nestedAddr        `parquet:"addr"`
	Tags  map[string]string `parquet:"tags"`
	After int64             `parquet:"after_flat"`
}

// TestNestedColumnsAreOmittedNotFabricated.
//
// Reported from contoso-data-platform after the date fix: a lakehouse holding a
// nested column reflected garbage, silently. Measured before this fix, on a
// table of flat/lines/addr/tags/after_flat:
//
//	flat       -> "control"   (correct, it is leaf 0)
//	lines      -> 8           (lines.line_no of the SECOND element)
//	addr       -> "P-200"     (lines.product_id)
//	tags       -> 4           (lines.quantity)
//	after_flat -> "SG"        (addr.country) — and its real 999 was DROPPED
//
// The reader assigned parquet LEAF values by position into a slice sized by
// TOP-LEVEL field count, so one nested column shifted every column after it.
// Nothing raised; a SELECT returned plausible values. Unlike the date bug there
// was no loud half at all.
//
// Fabric does not represent these types: "Types that aren't listed in the table
// aren't represented as the table columns in the SQL analytics endpoint", and
// "Some columns that exist in the Spark Delta tables might not be available".
// So the column is dropped and everything else stays correct.
func TestNestedColumnsAreOmittedNotFabricated(t *testing.T) {
	var buf bytes.Buffer
	w := parquet.NewGenericWriter[nestedRow](&buf)
	if _, err := w.Write([]nestedRow{{
		Flat: "control",
		Lines: []nestedLine{
			{LineNo: 7, ProductID: "P-100", Quantity: 3},
			{LineNo: 8, ProductID: "P-200", Quantity: 4},
		},
		Addr:  nestedAddr{Country: "SG", No: "1"},
		Tags:  map[string]string{"k": "v"},
		After: 999,
	}}); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	tbl, err := readParquet(buf.Bytes())
	if err != nil {
		t.Fatalf("a nested schema must read, not error: %v", err)
	}

	// The nested columns are gone, and NAMED so a reader can find out why.
	if got := strings.Join(tbl.Columns, ","); got != "flat,after_flat" {
		t.Fatalf("columns = %q; want only the flat ones", got)
	}
	if got := strings.Join(tbl.Skipped, ","); got != "lines,addr,tags" {
		t.Errorf("skipped = %q; want lines,addr,tags recorded by name", got)
	}

	// The decisive assertion: the flat column AFTER the nested ones carries its
	// OWN value. This is what the old reader destroyed — it read "SG".
	after := columnIndex(tbl, "after_flat")
	if got := tbl.Rows[0][after]; got != int64(999) {
		t.Errorf("after_flat = %v (%T); want int64(999) — a nested column must "+
			"not displace the columns following it", got, got)
	}
	if got := sqlType(tbl, after); got != "BIGINT" {
		t.Errorf("after_flat reflects as %s; want BIGINT", got)
	}
	if got := tbl.Rows[0][columnIndex(tbl, "flat")]; got != "control" {
		t.Errorf("flat = %v; want \"control\"", got)
	}
}

// TestNestedColumnsStayOmittedThroughTheDeltaRoute.
//
// The test above proves the READER omits nested columns. It calls readParquet
// directly, and that is exactly the hole: on the real route ReadDeltaTable
// re-projects the part onto the LOGICAL schema from the Delta log, and the
// logical schema still names the nested fields. project() re-added every one of
// them — with nils, since no part column maps to them — and built its output
// without carrying Skipped across. So on the served path the columns were
// PRESENT, typed varchar (sqlType never sees a non-null value), holding NULL,
// and the "not representable … omitted" log line never fired for precisely the
// tables that needed it.
//
// Measured by contoso-data-platform on the RELEASED v0.16.0 image, Delta
// written by a notebook on Sail:
//
//	probe_nested columns: [web_order_id lines addr tags]
//	values:               web_order_id="W-1"  lines=nil  addr=nil  tags=nil
//
// v0.16.0's release notes promised these columns would be ABSENT, and Fabric's
// own wording is "some columns … might not be available" — so NULL-valued
// varchar is the wrong behaviour, not merely undocumented behaviour.
//
// This is the same map-vs-route distinction the type-map probe was built for,
// biting inside the test suite: an assertion on readParquet's output cannot see
// what a later stage does to it.
func TestNestedColumnsStayOmittedThroughTheDeltaRoute(t *testing.T) {
	var buf bytes.Buffer
	w := parquet.NewGenericWriter[nestedRow](&buf)
	if _, err := w.Write([]nestedRow{{
		Flat:  "control",
		Lines: []nestedLine{{LineNo: 7, ProductID: "P-100", Quantity: 3}},
		Addr:  nestedAddr{Country: "SG", No: "1"},
		Tags:  map[string]string{"k": "v"},
		After: 999,
	}}); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	// The logical schema names all five, nested included — which is what a real
	// writer emits, and what makes the projection re-add them.
	schema := `{\"type\":\"struct\",\"fields\":[` +
		`{\"name\":\"flat\",\"type\":\"string\"},` +
		`{\"name\":\"lines\",\"type\":{\"type\":\"array\"}},` +
		`{\"name\":\"addr\",\"type\":{\"type\":\"struct\"}},` +
		`{\"name\":\"tags\",\"type\":{\"type\":\"map\"}},` +
		`{\"name\":\"after_flat\",\"type\":\"long\"}]}`

	st, wsID, itemID := seedLakehouse(t)
	put(t, st, wsID, itemID, "Tables/orders/part-0.parquet", buf.Bytes())
	put(t, st, wsID, itemID, "Tables/orders/_delta_log/00000000000000000000.json",
		[]byte(`{"metaData":{"schemaString":"`+schema+`"}}`+"\n"+
			`{"add":{"path":"part-0.parquet"}}`))

	tbl, err := ReadDeltaTable(st, itemID, "orders")
	if err != nil {
		t.Fatalf("a nested schema must read, not error: %v", err)
	}

	if got := strings.Join(tbl.Columns, ","); got != "flat,after_flat" {
		t.Fatalf("columns = %q; want only the flat ones — a nested column must "+
			"not be re-added by the projection onto the logical schema", got)
	}
	if got := strings.Join(tbl.Skipped, ","); got != "lines,addr,tags" {
		t.Errorf("skipped = %q; want lines,addr,tags — the projection must "+
			"carry it, or reflectTable's warning never fires", got)
	}
	// Still the decisive one: the flat column after the nested run keeps its own
	// value through the projection, not just through the reader.
	if got := tbl.Rows[0][columnIndex(tbl, "after_flat")]; got != int64(999) {
		t.Errorf("after_flat = %v (%T); want int64(999)", got, got)
	}
	if got := tbl.Rows[0][columnIndex(tbl, "flat")]; got != "control" {
		t.Errorf("flat = %v; want \"control\"", got)
	}
}

type flatOnlyRow struct {
	Flat  string `parquet:"flat"`
	After int64  `parquet:"after_flat"`
}

// TestNestedOmissionSurvivesSchemaEvolutionOrder.
//
// The nested set must come from the SCHEMA, not from whichever data file
// happens to be read first. After an evolution that adds a nested column, the
// OLDEST file — first in commit order — does not carry that column at all, so
// it skips nothing. Deciding the projection target from it would re-add the
// nested column for every later file, which is the original defect back again
// for one specific table history.
//
// Two files, oldest first: part-0 predates `lines`/`addr`/`tags`, part-1 has
// them. The metaData names all five.
func TestNestedOmissionSurvivesSchemaEvolutionOrder(t *testing.T) {
	var old bytes.Buffer
	ow := parquet.NewGenericWriter[flatOnlyRow](&old)
	if _, err := ow.Write([]flatOnlyRow{{Flat: "before", After: 1}}); err != nil {
		t.Fatal(err)
	}
	if err := ow.Close(); err != nil {
		t.Fatal(err)
	}

	var newer bytes.Buffer
	nw := parquet.NewGenericWriter[nestedRow](&newer)
	if _, err := nw.Write([]nestedRow{{
		Flat:  "after",
		Lines: []nestedLine{{LineNo: 7, ProductID: "P-100", Quantity: 3}},
		Addr:  nestedAddr{Country: "SG", No: "1"},
		Tags:  map[string]string{"k": "v"},
		After: 2,
	}}); err != nil {
		t.Fatal(err)
	}
	if err := nw.Close(); err != nil {
		t.Fatal(err)
	}

	schema := `{\"type\":\"struct\",\"fields\":[` +
		`{\"name\":\"flat\",\"type\":\"string\"},` +
		`{\"name\":\"lines\",\"type\":{\"type\":\"array\"}},` +
		`{\"name\":\"addr\",\"type\":{\"type\":\"struct\"}},` +
		`{\"name\":\"tags\",\"type\":{\"type\":\"map\"}},` +
		`{\"name\":\"after_flat\",\"type\":\"long\"}]}`

	st, wsID, itemID := seedLakehouse(t)
	put(t, st, wsID, itemID, "Tables/evolved/part-0.parquet", old.Bytes())
	put(t, st, wsID, itemID, "Tables/evolved/part-1.parquet", newer.Bytes())
	put(t, st, wsID, itemID, "Tables/evolved/_delta_log/00000000000000000000.json",
		[]byte(`{"add":{"path":"part-0.parquet"}}`))
	put(t, st, wsID, itemID, "Tables/evolved/_delta_log/00000000000000000001.json",
		[]byte(`{"metaData":{"schemaString":"`+schema+`"}}`+"\n"+
			`{"add":{"path":"part-1.parquet"}}`))

	tbl, err := ReadDeltaTable(st, itemID, "evolved")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(tbl.Columns, ","); got != "flat,after_flat" {
		t.Fatalf("columns = %q; want flat,after_flat — the nested set must come "+
			"from the schema, not from the first data file read", got)
	}
	// Both rows keep their own values, and neither is shifted by the other's
	// column count.
	if len(tbl.Rows) != 2 {
		t.Fatalf("rows = %d; want 2", len(tbl.Rows))
	}
	flat, after := columnIndex(tbl, "flat"), columnIndex(tbl, "after_flat")
	if tbl.Rows[0][flat] != "before" || tbl.Rows[0][after] != int64(1) {
		t.Errorf("row0 = %v; want before/1", tbl.Rows[0])
	}
	if tbl.Rows[1][flat] != "after" || tbl.Rows[1][after] != int64(2) {
		t.Errorf("row1 = %v; want after/2", tbl.Rows[1])
	}
}

type widthRow struct {
	Tiny  int8    `parquet:"c_tinyint"`
	Small int16   `parquet:"c_smallint"`
	Int   int32   `parquet:"c_int"`
	Long  int64   `parquet:"c_bigint"`
	Real  float32 `parquet:"c_real"`
	Doub  float64 `parquet:"c_double"`
}

// TestNumericWidthsMatchFabric.
//
// Fabric's Delta->SQL map distinguishes widths this reader collapsed:
//
//	TINYINT, BYTE, SMALLINT, SHORT -> smallint
//	INT, INTEGER                   -> int
//	LONG, BIGINT                   -> bigint
//	FLOAT, REAL                    -> real
//	DOUBLE                         -> float
//
// Measured before this fix, every one of these went one width too wide:
//
//	c_tinyint   INT32/INT(8,true)   -> INT     want SMALLINT
//	c_smallint  INT32/INT(16,true)  -> INT     want SMALLINT
//	c_real      FLOAT               -> FLOAT   want REAL
//
// Same shape as the date bug, and the same cause: the distinction lives only in
// the logical annotation (INT(16,true)) or in the physical kind (FLOAT vs
// DOUBLE), and the reader discarded it. `real` and `double` both reflecting as
// `float` is the quiet half — a 4-byte column silently 8 bytes wide, with
// nothing to notice until a client diffs the schema against Fabric's.
//
// Reported by contoso-data-platform off Microsoft's data-types page, and
// verified against that page directly before changing anything.
func TestNumericWidthsMatchFabric(t *testing.T) {
	var buf bytes.Buffer
	w := parquet.NewGenericWriter[widthRow](&buf)
	if _, err := w.Write([]widthRow{{Tiny: 1, Small: 2, Int: 3, Long: 4, Real: 1.5, Doub: 2.5}}); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	tbl, err := readParquet(buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct{ col, want string }{
		{"c_tinyint", "SMALLINT"},
		{"c_smallint", "SMALLINT"},
		{"c_int", "INT"},
		{"c_bigint", "BIGINT"},
		{"c_real", "REAL"},
		{"c_double", "FLOAT"},
	} {
		if got := sqlType(tbl, columnIndex(tbl, tc.col)); got != tc.want {
			t.Errorf("%s reflects as %s; want %s", tc.col, got, tc.want)
		}
	}

	// The VALUES survive the narrowing — a width fix that loses the number is
	// not a fix. int16 and float32 are what carry the distinction into sqlType,
	// so they are asserted by type as well as by value.
	if got := tbl.Rows[0][columnIndex(tbl, "c_smallint")]; got != int16(2) {
		t.Errorf("c_smallint = %v (%T); want int16(2)", got, got)
	}
	if got := tbl.Rows[0][columnIndex(tbl, "c_tinyint")]; got != int16(1) {
		t.Errorf("c_tinyint = %v (%T); want int16(1) — Fabric maps 8-bit to "+
			"smallint too, since T-SQL tinyint is unsupported for storage", got, got)
	}
	if got := tbl.Rows[0][columnIndex(tbl, "c_real")]; got != float32(1.5) {
		t.Errorf("c_real = %v (%T); want float32(1.5)", got, got)
	}
	if got := tbl.Rows[0][columnIndex(tbl, "c_double")]; got != float64(2.5) {
		t.Errorf("c_double = %v (%T); want float64(2.5)", got, got)
	}
	if got := tbl.Rows[0][columnIndex(tbl, "c_int")]; got != int32(3) {
		t.Errorf("c_int = %v (%T); want int32(3)", got, got)
	}

	// The bulk-copy encoder's integer arm accepts int/int32/int64/float32/
	// float64 and rejects the rest, so an int16 reaching it fails the whole
	// copy with "invalid type for int column: int16". Only a gated test
	// (WAREHOUSE_MSSQL_DSN) actually executes that encoder, so this pins the
	// widening here where it runs on any laptop.
	if got := bulkValue(int16(2)); got != int64(2) {
		t.Errorf("bulkValue(int16) = %v (%T); want int64(2) — the bulk encoder "+
			"has no int16 case and fails the copy outright", got, got)
	}
	// …and the widening must not leak back into the SQL type.
	if got := sqlType(tbl, columnIndex(tbl, "c_smallint")); got != "SMALLINT" {
		t.Errorf("c_smallint reflects as %s after the bulk widening; want SMALLINT", got)
	}
}

// TestDeltaStringReflectsAsVarchar: Fabric maps Delta STRING to varchar(8000),
// and says of nvarchar "there's no similar unicode data type in Parquet". We
// emitted NVARCHAR(4000), which was a plain divergence — and one this repo
// briefly documented as correct.
func TestDeltaStringReflectsAsVarchar(t *testing.T) {
	tbl, err := readParquet(writeEveryType(t, everyType{S: "x"}))
	if err != nil {
		t.Fatal(err)
	}
	if got := sqlType(tbl, columnIndex(tbl, "s")); got != "VARCHAR(8000)" {
		t.Errorf("Delta string reflected as %s; want VARCHAR(8000)", got)
	}
	// An all-null column falls back to the same type, not to nvarchar.
	empty := &Table{Columns: []string{"c"}, Rows: [][]any{{nil}}}
	if got := sqlType(empty, 0); got != "VARCHAR(8000)" {
		t.Errorf("the all-null default is %s; want VARCHAR(8000)", got)
	}
}

// decimalRoundTrip encodes one decimal through the mirror writer and reads it
// back with the reader, which is the only assertion that covers both halves of
// the encoding at once.
func decimalRoundTrip(t *testing.T, precision, scale int, in string) string {
	t.Helper()
	ct := colType{kind: kindDecimal, precision: precision, scale: scale}
	pq, err := encodeParquet(&Table{Columns: []string{"amt"}, Rows: [][]any{{in}}},
		[]colType{ct})
	if err != nil {
		t.Fatalf("encode decimal(%d,%d) %q: %v", precision, scale, in, err)
	}
	back, err := readParquet(pq)
	if err != nil {
		t.Fatalf("read decimal(%d,%d) %q: %v", precision, scale, in, err)
	}
	d, ok := back.Rows[0][0].(Decimal)
	if !ok {
		t.Fatalf("decimal(%d,%d) %q round-tripped as %T", precision, scale, in, back.Rows[0][0])
	}
	return d.String()
}

// TestWideDecimalsRoundTripIncludingNegatives covers the BYTE-ARRAY encoding,
// which only runs above 18 digits of precision — delta-rs picks the physical
// width by precision, so a decimal(12,3) never reaches it. The existing
// negative case was a decimal(12,3), so the two's-complement branch had never
// executed at all.
//
// A wrong encoding here is silent and it is money: the value reads back as a
// different number, not as an error.
func TestWideDecimalsRoundTripIncludingNegatives(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"negative, byte-array width", "-123456789012345678.123456", "-123456789012345678.123456"},
		{"positive, byte-array width", "123456789012345678.123456", "123456789012345678.123456"},
		{"negative, just past int64", "-9999999999999999999", "-9999999999999999999"},
		{"zero at byte-array width", "0", "0"},
		{"negative zero is zero", "-0", "0"},
		{"minus one", "-1", "-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scale := 0
			if i := strings.IndexByte(tc.in, '.'); i >= 0 {
				scale = len(tc.in) - i - 1
			}
			if got := decimalRoundTrip(t, 30, scale, tc.in); got != tc.want {
				t.Errorf("decimal(30,%d) %q round-tripped as %s", scale, tc.in, got)
			}
		})
	}
}

// TestPositiveDecimalWithAHighTopBitIsNotReadAsNegative.
//
// Two's complement is signed: an unscaled 200 is `0xC8`, whose top bit is set,
// so a reader takes it for -56 unless a `0x00` byte is prefixed. The value is
// positive, plausible, and wrong — no error anywhere.
func TestPositiveDecimalWithAHighTopBitIsNotReadAsNegative(t *testing.T) {
	// 200, 32768 and 8388608 are the first values at each byte width whose top
	// bit is set; each needs the pad.
	for _, in := range []string{"200", "32768", "8388608", "2147483648"} {
		if got := decimalRoundTrip(t, 30, 0, in); got != in {
			t.Errorf("positive %s round-tripped as %s — the sign pad is missing", in, got)
		}
	}
}

// TestDecimalUnscaledAcceptsWhatDriversActuallyReturn: the mirror path receives
// whatever the ODBC driver produced, which is not always a string.
func TestDecimalUnscaledAcceptsWhatDriversActuallyReturn(t *testing.T) {
	ct := colType{kind: kindDecimal, precision: 10, scale: 2}
	for _, tc := range []struct {
		name string
		in   any
		want any
	}{
		{"decimal string", "1.5", int64(150)},
		{"bytes, as some drivers return", []byte("2.25"), int64(225)},
		{"float64", 1.5, int64(150)},
		{"int64 scales up", int64(3), int64(300)},
		{"int32 scales up", int32(4), int64(400)},
		{"an already-decoded Decimal", Decimal{Unscaled: big.NewInt(175), Scale: 2}, int64(175)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := coerce(tc.in, ct); got != tc.want {
				t.Errorf("coerce(%v) = %v (%T); want %v", tc.in, got, got, tc.want)
			}
		})
	}
	// A value that is not a number at all becomes NULL rather than a wrong
	// number — the one place guessing would be worse than losing the cell.
	for _, bad := range []any{"not a number", "", []byte("x.y"), struct{}{}} {
		if got := coerce(bad, ct); got != nil {
			t.Errorf("coerce(%v) = %v; want nil rather than a fabricated number", bad, got)
		}
	}
}

// TestDecimalWithMoreScaleThanItsColumnTruncates pins what happens when a value
// carries MORE decimals than the column declares — the down-scaling branch,
// which nothing reached.
//
// It truncates toward zero rather than rounding, and it does so silently. That
// is worth pinning precisely because it is lossy: a change to rounding would be
// invisible in every aggregate until someone reconciled a total by hand.
func TestDecimalWithMoreScaleThanItsColumnTruncates(t *testing.T) {
	ct := colType{kind: kindDecimal, precision: 10, scale: 2}
	for _, tc := range []struct {
		in   string
		want int64
	}{
		{"1.239", 123}, // truncated, NOT rounded to 124
		{"1.231", 123},
		{"-1.239", -123}, // toward zero, not away from it
		{"1.2", 120},     // fewer decimals still pads
	} {
		if got := coerce(tc.in, ct); got != tc.want {
			t.Errorf("coerce(%q, decimal(10,2)) = %v; want %v", tc.in, got, tc.want)
		}
	}
	// And an already-decoded Decimal at a wider scale narrows the same way.
	wide := Decimal{Unscaled: big.NewInt(12345), Scale: 4} // 1.2345
	if got := coerce(wide, ct); got != int64(123) {
		t.Errorf("a Decimal at scale 4 into a scale-2 column = %v; want 123", got)
	}
}

// TestTimestampAndIdentifierRendering covers two small functions that only the
// SQL-Server-gated tests reached, so they were unexecuted on any machine
// without a sidecar — including every laptop.
//
// Both render a value INTO a SQL statement, which is why they earn a test of
// their own rather than being left to an integration path.
func TestTimestampAndIdentifierRendering(t *testing.T) {
	// A Timestamp renders in UTC, and to microseconds. Fabric maps Delta
	// TIMESTAMP to datetime2, whose documented precision is 6 fractional
	// digits — rendering local time would shift every instant by the host's
	// offset, which is invisible on a UTC CI runner and wrong everywhere else.
	tokyo := time.FixedZone("JST", 9*3600)
	ts := Timestamp{T: time.Date(2026, 7, 15, 20, 0, 0, 123456000, tokyo)}
	if got := ts.String(); got != "2026-07-15 11:00:00.123456" {
		t.Errorf("Timestamp.String() = %q; want the UTC instant to microseconds "+
			"— a local-time render is off by the host's offset", got)
	}
	// Trailing zeros are dropped by the format, which is fine for a literal.
	if got := (Timestamp{T: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}).String(); got != "2026-01-02 03:04:05" {
		t.Errorf("whole-second Timestamp = %q", got)
	}

	// quoteIdent is the only thing standing between a table name and the
	// statement it is spliced into. A name containing `]` closes the bracket
	// early unless it is doubled, so this is an escaping test, not a
	// formatting one.
	for _, c := range []struct{ in, want string }{
		{"plain", "[plain]"},
		{"with space", "[with space]"},
		{"bracket]inside", "[bracket]]inside]"},
		{"]", "[]]]"},
		{"a]]b", "[a]]]]b]"},
		{"", "[]"},
	} {
		if got := quoteIdent(c.in); got != c.want {
			t.Errorf("quoteIdent(%q) = %q; want %q", c.in, got, c.want)
		}
	}
	// The property that matters: after escaping, every `]` in the body is
	// doubled, so nothing can terminate the identifier early.
	body := quoteIdent("evil]; DROP TABLE t; --")
	if strings.Count(body, "]")%2 == 0 {
		t.Errorf("quoteIdent produced %q — the closing bracket must be the only "+
			"unpaired one, or the identifier can be escaped from", body)
	}
}

// byteArrayShapes is one column per BYTE_ARRAY annotation that a Delta table
// can carry, in the encodings parquet-go writes for each tag.
//
// Physically these are all BYTE_ARRAY or FIXED_LEN_BYTE_ARRAY, so the
// annotation is the ONLY thing separating a varchar column from a varbinary
// one. That is the whole reason goValue consults it.
type byteArrayShapes struct {
	Txt string   `parquet:"txt"`     // STRING  -> text
	Js  string   `parquet:"js,json"` // JSON    -> text
	En  string   `parquet:"en,enum"` // ENUM    -> text
	UU  [16]byte `parquet:"uu,uuid"` // UUID    -> BYTES
	Raw []byte   `parquet:"raw"`     // none    -> bytes
}

// TestByteArrayAnnotationDecidesTextOrBytes pins the question #339 found
// unanswerable: the byte-array branch promised to return text "only when the
// schema SAYS it is text" and then returned text for every non-nil annotation,
// so isTextAnnotation could not change an outcome and a mutation to it failed
// no test.
//
// Asserting the Go type is what makes the mutation visible. Asserting only the
// value would not: `string(b)` and `[]byte(b)` compare equal under a
// string()-conversion, so a test that reads the cell as text passes either way
// — the same "assert the substance, not something that co-occurs with it"
// failure this package has hit before.
//
// UUID and BSON are the cases that matter. Delta declares no such types, so a
// column annotated either way is `binary` in the Delta log, which docs/16
// measures against real Fabric as `varbinary`. Surfacing it as varchar is the
// permissive direction: locally a SELECT returns a plausible-looking string,
// and it diverges only on a real deploy.
func TestByteArrayAnnotationDecidesTextOrBytes(t *testing.T) {
	uu := [16]byte{0xde, 0xad, 0xbe, 0xef, 0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 0xfe, 0xff}
	var buf bytes.Buffer
	w := parquet.NewGenericWriter[byteArrayShapes](&buf)
	if _, err := w.Write([]byteArrayShapes{{
		Txt: "plain", Js: `{"a":1}`, En: "GREEN", UU: uu, Raw: []byte{0x00, 0xff},
	}}); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	tbl, err := readParquet(buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}

	// wantText says whether the ANNOTATION makes this column text; wantSQL is
	// what the endpoint must then surface, so the assertion spans the decision
	// and its user-visible consequence rather than stopping at the Go value.
	for _, c := range []struct {
		col      string
		wantText bool
		wantSQL  string
	}{
		{"txt", true, varcharType},
		{"js", true, varcharType},
		{"en", true, varcharType},
		{"uu", false, "VARBINARY(4000)"},
		{"raw", false, "VARBINARY(4000)"},
	} {
		idx := -1
		for i, name := range tbl.Columns {
			if name == c.col {
				idx = i
			}
		}
		if idx < 0 {
			t.Fatalf("column %q missing from %v", c.col, tbl.Columns)
		}
		got := tbl.Rows[0][idx]
		switch v := got.(type) {
		case string:
			if !c.wantText {
				t.Errorf("%s: reflected as string %q, want []byte — a binary "+
					"annotation surfaced as text", c.col, v)
			}
		case []byte:
			if c.wantText {
				t.Errorf("%s: reflected as []byte %v, want string", c.col, v)
			}
		default:
			t.Errorf("%s: reflected as %T, want string or []byte", c.col, got)
		}
		if sql := sqlType(tbl, idx); sql != c.wantSQL {
			t.Errorf("%s: sqlType = %s, want %s", c.col, sql, c.wantSQL)
		}
	}

	// The UUID's bytes must survive intact. A string round-trip through
	// invalid UTF-8 replaces bad sequences with U+FFFD, so this fails loudly
	// on the old behaviour rather than merely reporting the wrong type.
	idx := -1
	for i, name := range tbl.Columns {
		if name == "uu" {
			idx = i
		}
	}
	if b, ok := tbl.Rows[0][idx].([]byte); ok && !bytes.Equal(b, uu[:]) {
		t.Errorf("uuid bytes = % x, want % x", b, uu[:])
	}
}

// TestMirroredUniqueidentifierReadsBackAsTheGUID: a uniqueidentifier reaches
// the driver as 16 bytes in SQL Server's mixed-endian order. Mirrored as those
// bytes it is unreadable, so it has to come out as the GUID SQL Server shows.
// The value is chosen so that byte order matters: read in plain order it would
// print as FF19966F-868B-11D0-B42D-00C04FC964FF.
func TestMirroredUniqueidentifierReadsBackAsTheGUID(t *testing.T) {
	db := testsupport.OpenMSSQL(t)
	ctx := context.Background()
	if _, err := db.ExecContext(ctx,
		"CREATE TABLE [things] (id UNIQUEIDENTIFIER, parent UNIQUEIDENTIFIER, name NVARCHAR(10))"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx,
		"INSERT INTO things VALUES ('6F9619FF-8B86-D011-B42D-00C04FC964FF', NULL, 'a')"); err != nil {
		t.Fatal(err)
	}

	tbl, kinds, err := readSQLTable(ctx, db, "things")
	if err != nil {
		t.Fatal(err)
	}
	if got := tbl.Rows[0][0]; got != "6F9619FF-8B86-D011-B42D-00C04FC964FF" {
		t.Errorf("id = %q, want 6F9619FF-8B86-D011-B42D-00C04FC964FF", got)
	}
	if got := tbl.Rows[0][1]; got != nil {
		t.Errorf("NULL parent = %v, want nil", got)
	}
	if got := deltaTypeName(kinds[0]); got != "string" {
		t.Errorf("id mirrors as %q, want string", got)
	}
	if _, err := encodeParquet(tbl, kinds); err != nil {
		t.Fatalf("encodeParquet: %v", err)
	}
}
