package warehouse

import (
	"bytes"
	"encoding/json"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/parquet-go/parquet-go"
	"github.com/parquet-go/parquet-go/deprecated"

	"github.com/calvinchengx/fabric-emulator/internal/store"
)

// int96_pyarrow.parquet was written by pyarrow 26.0.1 with
// use_deprecated_int96_timestamps=True, so the bytes are a third party's: the
// wanted instants are what was handed to pyarrow, not what this package encodes.
var int96Wanted = []any{
	time.Date(2024, 3, 5, 13, 45, 6, 123456000, time.UTC),
	time.Date(1969, 12, 31, 23, 59, 59, 500000000, time.UTC),
	nil,
	time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC),
}

func timesOf(tbl *Table, col int) []any {
	var out []any
	for _, row := range tbl.Rows {
		if ts, ok := row[col].(Timestamp); ok {
			out = append(out, ts.T)
		} else {
			out = append(out, row[col])
		}
	}
	return out
}

func TestInt96IsATimestamp(t *testing.T) {
	file, err := os.ReadFile("testdata/int96_pyarrow.parquet")
	if err != nil {
		t.Fatal(err)
	}
	// The reflection path, which serves a table Spark wrote.
	read, err := readParquet(file)
	if err != nil {
		t.Fatal(err)
	}
	if got := timesOf(read, 1); !reflect.DeepEqual(got, int96Wanted) {
		t.Fatalf("read %v, want %v", got, int96Wanted)
	}
	// And Load Table, which rewrites it as a Delta timestamp.
	st, ws, it := loadFixture(t)
	if err := LoadTable(store.Attribution{}, st, ws, it, "t", WriteOverwrite,
		[]LoadFile{{Path: "Files/p", Content: file}}, LoadOptions{Format: LoadParquet}); err != nil {
		t.Fatal(err)
	}
	schema, err := tableSchema(st, it, "Tables/t")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(schema.types, []string{"integer", "timestamp"}) {
		t.Fatalf("types = %v", schema.types)
	}
	if got := timesOf(readBack(t, st, it, "t"), 1); !reflect.DeepEqual(got, int96Wanted) {
		t.Fatalf("loaded %v, want %v", got, int96Wanted)
	}
}

func int96File(t *testing.T, julian uint32, options ...parquet.WriterOption) []byte {
	t.Helper()
	var buf bytes.Buffer
	schema := parquet.NewSchema("s", parquet.Group{"a": parquet.Leaf(parquet.Int32Type), "b": parquet.Leaf(parquet.Int96Type)})
	w := parquet.NewWriter(&buf, append([]parquet.WriterOption{schema}, options...)...)
	row := parquet.Row{
		parquet.Int32Value(1).Level(0, 0, 0),
		parquet.Int96Value(deprecated.Int96{0, 0, julian}).Level(0, 0, 1),
	}
	if _, err := w.WriteRows([]parquet.Row{row}); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestInt96InSparksLegacyCalendar(t *testing.T) {
	legacy := parquet.KeyValueMetadata("org.apache.spark.legacyINT96", "")
	const old, recent = 2000000, julianUnixEpoch // 763 and 1970
	for _, c := range []struct {
		name    string
		file    []byte
		refused bool
	}{
		{"legacy and old", int96File(t, old, legacy), true},
		{"legacy and recent", int96File(t, recent, legacy), false},
		{"proleptic and old", int96File(t, old), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			st, ws, it := loadFixture(t)
			err := LoadTable(store.Attribution{}, st, ws, it, "t", WriteOverwrite,
				[]LoadFile{{Path: "Files/p", Content: c.file}}, LoadOptions{Format: LoadParquet})
			if c.refused {
				refused(t, err, `column "b" holds a timestamp before 1900`)
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
}

// tableWith is a Delta log as another engine would leave it: one string column
// "a", with the given field and table properties.
func tableWith(t *testing.T, st *store.Store, ws, it string, field, configuration map[string]any) {
	t.Helper()
	f := map[string]any{"name": "a", "type": "string", "nullable": true, "metadata": map[string]any{}}
	for k, v := range field {
		f[k] = v
	}
	schema, err := json.Marshal(map[string]any{"type": "struct", "fields": []any{f}})
	if err != nil {
		t.Fatal(err)
	}
	commit, err := json.Marshal(map[string]any{"metaData": map[string]any{
		"schemaString": string(schema), "partitionColumns": []string{}, "configuration": configuration,
	}})
	if err != nil {
		t.Fatal(err)
	}
	putCommit(t, st, ws, it, "t", commitFileName(0), string(commit))
}

func TestWriteHonoursTheTablesOwnMetadata(t *testing.T) {
	meta := func(key string) map[string]any { return map[string]any{"metadata": map[string]any{key: "x"}} }
	required := map[string]any{"nullable": false}
	for _, c := range []struct {
		name          string
		field, config map[string]any
		mode, csv     string
		want          string // empty: the write succeeds
	}{
		{"column mapping by name", nil, map[string]any{"delta.columnMapping.mode": "name"}, WriteAppend, "a\n1\n", "column mapping (name)"},
		{"column mapping by id", nil, map[string]any{"delta.columnMapping.mode": "id"}, WriteAppend, "a\n1\n", "column mapping (id)"},
		{"column mapping off", nil, map[string]any{"delta.columnMapping.mode": "none"}, WriteAppend, "a\n1\n", ""},
		{"check constraints", nil, map[string]any{"delta.constraints.b": "a > 0", "delta.constraints.a": "a < 9"}, WriteAppend, "a\n1\n", "CHECK constraints (a, b)"},
		{"invariant", meta("delta.invariants"), nil, WriteAppend, "a\n1\n", "has an invariant"},
		{"generated", meta("delta.generationExpression"), nil, WriteAppend, "a\n1\n", "has a generation expression"},
		{"identity", meta("delta.identity.start"), nil, WriteAppend, "a\n1\n", "has an identity"},
		{"null in a required column", required, nil, WriteAppend, "a\n\"\"\n", "is not nullable"},
		{"required column filled", required, nil, WriteAppend, "a\n1\n", ""},
		{"append to append-only", nil, map[string]any{"delta.appendOnly": "true"}, WriteAppend, "a\n1\n", ""},
		{"overwrite of append-only", nil, map[string]any{"delta.appendOnly": "TRUE"}, WriteOverwrite, "a\n1\n", "append-only"},
		{"overwrite of column mapping", nil, map[string]any{"delta.columnMapping.mode": "name"}, WriteOverwrite, "a\n1\n", ""},
		{"overwrite of check constraints", nil, map[string]any{"delta.constraints.c": "a > 0"}, WriteOverwrite, "a\n1\n", "cannot overwrite table \"t\": it has CHECK constraints (c)"},
		{"overwrite of invariant", meta("delta.invariants"), nil, WriteOverwrite, "a\n1\n", "cannot overwrite table \"t\": column \"a\" has an invariant"},
		{"overwrite of generated", meta("delta.generationExpression"), nil, WriteOverwrite, "a\n1\n", "has a generation expression"},
		{"overwrite of identity", meta("delta.identity.start"), nil, WriteOverwrite, "a\n1\n", "has an identity"},
		{"overwrite of required leaves it empty", required, nil, WriteOverwrite, "a\n\"\"\n", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			// Load Table.
			st, ws, it := loadFixture(t)
			tableWith(t, st, ws, it, c.field, c.config)
			err := load(st, ws, it, "t", c.mode, csvOpts, c.csv)
			if c.want != "" {
				refused(t, err, c.want)
				if v, err := nextCommitVersion(st, it, "Tables/t"); err != nil || v != 1 {
					t.Fatalf("a refused write left commit %d (%v)", v, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

// The activities that write tables (Copy, REST, Eventstream) take the same
// refusals as Load Table: they share the writer.
func TestActivityWritesHonourTheTablesOwnMetadata(t *testing.T) {
	for _, c := range []struct {
		name   string
		config map[string]any
		field  map[string]any
		tbl    *Table
		want   string
	}{
		{"column mapping", map[string]any{"delta.columnMapping.mode": "name"}, nil,
			&Table{Columns: []string{"a"}, Rows: [][]any{{"1"}}}, "column mapping"},
		{"required column left out", nil, map[string]any{"nullable": false},
			&Table{Columns: []string{"other"}, Rows: [][]any{{"1"}}}, "is not nullable"},
		{"required column short row", nil, map[string]any{"nullable": false},
			&Table{Columns: []string{"A"}, Rows: [][]any{{}}}, "is not nullable"},
	} {
		t.Run(c.name, func(t *testing.T) {
			st, ws, it := loadFixture(t)
			tableWith(t, st, ws, it, c.field, c.config)
			refused(t, WriteDeltaTableAs(store.Attribution{}, st, ws, it, "t", WriteAppend, c.tbl), c.want)
		})
	}
}

func TestWriteRefusesASchemaItCannotRead(t *testing.T) {
	st, ws, it := loadFixture(t)
	putCommit(t, st, ws, it, "t", commitFileName(0), `{"metaData":{"schemaString":"nonsense"}}`)
	refused(t, WriteDeltaTableAs(store.Attribution{}, st, ws, it, "t", WriteAppend,
		&Table{Columns: []string{"a"}}), "its schema cannot be read")
}

// protocolTable is a Delta log whose first commit carries protocol and a
// one-column metaData, as another engine would leave it.
func protocolTable(t *testing.T, st *store.Store, ws, it string, protocol map[string]any) {
	t.Helper()
	p, err := json.Marshal(map[string]any{"protocol": protocol})
	if err != nil {
		t.Fatal(err)
	}
	m := `{"metaData":{"id":"t-id","schemaString":"{\"type\":\"struct\",\"fields\":[{\"name\":\"a\",\"type\":\"string\",\"nullable\":true,\"metadata\":{}}]}","partitionColumns":[],"configuration":{}}}`
	putCommit(t, st, ws, it, "t", commitFileName(0), string(p)+"\n"+m+"\n")
}

func TestWriteHonoursTheTablesProtocol(t *testing.T) {
	for _, c := range []struct {
		name     string
		protocol map[string]any
		want     string // empty: the write succeeds
	}{
		{"legacy writer version", map[string]any{"minReaderVersion": 2, "minWriterVersion": 6}, ""},
		{"supported features", map[string]any{"minReaderVersion": 3, "minWriterVersion": 7,
			"writerFeatures": []string{"appendOnly", "changeDataFeed", "vacuumProtocolCheck"}}, ""},
		{"unsupported features", map[string]any{"minReaderVersion": 3, "minWriterVersion": 7,
			"writerFeatures": []string{"rowTracking", "appendOnly", "deletionVectors"}},
			"requires the writer features deletionVectors, rowTracking"},
		{"future writer version", map[string]any{"minReaderVersion": 3, "minWriterVersion": 8}, "requires Delta writer version 8"},
	} {
		for _, mode := range []string{WriteAppend, WriteOverwrite} {
			t.Run(c.name+"/"+mode, func(t *testing.T) {
				// Load Table, and the activities' writer behind it.
				st, ws, it := loadFixture(t)
				protocolTable(t, st, ws, it, c.protocol)
				err := load(st, ws, it, "t", mode, csvOpts, "a\n1\n")
				if c.want == "" {
					if err != nil {
						t.Fatal(err)
					}
					return
				}
				refused(t, err, c.want)
				refused(t, WriteDeltaTableAs(store.Attribution{}, st, ws, it, "t", mode,
					&Table{Columns: []string{"a"}, Rows: [][]any{{"1"}}}), c.want)
				if v, err := nextCommitVersion(st, it, "Tables/t"); err != nil || v != 1 {
					t.Fatalf("a refused write left commit %d (%v)", v, err)
				}
			})
		}
	}
}

func TestOverwriteKeepsTheTablesIdentity(t *testing.T) {
	st, ws, it := loadFixture(t)
	putCommit(t, st, ws, it, "t", commitFileName(0), `{"metaData":{"id":"spark-table","createdTime":1700000000000,`+
		`"schemaString":"{\"type\":\"struct\",\"fields\":[{\"name\":\"a\",\"type\":\"string\",\"nullable\":true,\"metadata\":{}}]}",`+
		`"partitionColumns":["a"],"configuration":{"delta.enableChangeDataFeed":"true","delta.columnMapping.mode":"name","delta.columnMapping.maxColumnId":"1"}}}`)
	if err := load(st, ws, it, "t", WriteOverwrite, csvOpts, "b\n1\n"); err != nil {
		t.Fatal(err)
	}
	state, err := latestMetaData(st, it, "Tables/t")
	if err != nil {
		t.Fatal(err)
	}
	m := state.meta
	if m.ID != "spark-table" || m.CreatedTime == nil || *m.CreatedTime != 1700000000000 {
		t.Fatalf("id %q created %v: the overwrite made a new table", m.ID, m.CreatedTime)
	}
	if want := map[string]string{"delta.enableChangeDataFeed": "true"}; !reflect.DeepEqual(m.Configuration, want) {
		t.Fatalf("configuration = %v, want %v", m.Configuration, want)
	}
	if len(m.PartitionColumns) != 0 {
		t.Fatalf("partitioned by %v after an overwrite that restated the columns", m.PartitionColumns)
	}
	if got := readBack(t, st, it, "t"); !reflect.DeepEqual(got.Columns, []string{"b"}) {
		t.Fatalf("columns = %v", got.Columns)
	}
	// A new table still gets an id of its own.
	if err := load(st, ws, it, "u", WriteOverwrite, csvOpts, "b\n1\n"); err != nil {
		t.Fatal(err)
	}
	if state, err := latestMetaData(st, it, "Tables/u"); err != nil || state.meta.ID == "" || state.meta.ID == "spark-table" {
		t.Fatalf("new table id %q (%v)", state.meta.ID, err)
	}
}

// A versioned warehouse table restates its metaData on every commit, and it
// stays one table throughout.
func TestVersionCommitsKeepTheTablesIdentity(t *testing.T) {
	st, ws, it := loadFixture(t)
	tbl := &Table{Columns: []string{"a"}, Rows: [][]any{{int64(1)}}}
	var ids []string
	for range 3 {
		if err := commitVersion(st, ws, it, "t", tbl, inferKinds(tbl)); err != nil {
			t.Fatal(err)
		}
		state, err := latestMetaData(st, it, "Tables/t")
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, state.meta.ID)
	}
	if ids[0] == "" || ids[1] != ids[0] || ids[2] != ids[0] {
		t.Fatalf("ids across commits = %v", ids)
	}
}
