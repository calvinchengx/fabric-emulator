package warehouse

import (
	"bytes"
	"encoding/csv"
	"errors"
	"math"
	"math/rand/v2"
	"path"
	"reflect"
	"strings"
	"testing"

	"github.com/parquet-go/parquet-go"

	"github.com/calvinchengx/fabric-emulator/internal/clock"
	"github.com/calvinchengx/fabric-emulator/internal/store"
)

func loadFixture(t *testing.T) (*store.Store, string, string) {
	t.Helper()
	st, err := store.Open("", clock.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ws := &store.Workspace{DisplayName: "w"}
	if err := st.CreateWorkspace(ws, store.Principal{ID: "p", Type: "User"}); err != nil {
		t.Fatal(err)
	}
	it := &store.Item{WorkspaceID: ws.ID, Type: "Lakehouse", DisplayName: "lh"}
	if err := st.CreateItem(it, nil); err != nil {
		t.Fatal(err)
	}
	return st, ws.ID, it.ID
}

var csvOpts = LoadOptions{Format: LoadCSV, Header: true, Delimiter: ","}

func load(st *store.Store, ws, it, name, mode string, opts LoadOptions, contents ...string) error {
	var files []LoadFile
	for i, c := range contents {
		files = append(files, LoadFile{Path: "Files/f" + string(rune('a'+i)), Content: []byte(c)})
	}
	return LoadTable(store.Attribution{}, st, ws, it, name, mode, files, opts)
}

func readBack(t *testing.T, st *store.Store, it, name string) *Table {
	t.Helper()
	tbl, err := ReadDeltaTable(st, it, name)
	if err != nil {
		t.Fatal(err)
	}
	return tbl
}

func refused(t *testing.T, err error, want string) {
	t.Helper()
	var d *DataError
	if !errors.As(err, &d) {
		t.Fatalf("err = %v, want a DataError about %q", err, want)
	}
	if !strings.Contains(d.Error(), want) {
		t.Fatalf("reason %q does not mention %q", d.Reason, want)
	}
}

func TestLoadCSVWritesStringsAndNulls(t *testing.T) {
	st, ws, it := loadFixture(t)
	if err := load(st, ws, it, "t", WriteOverwrite, csvOpts, "\ufeffid,unit price,名前\n1,,é\n2,3.50,b\n"); err != nil {
		t.Fatal(err)
	}
	got := readBack(t, st, it, "t")
	if want := []string{"id", "unit_price", "名前"}; !reflect.DeepEqual(got.Columns, want) {
		t.Fatalf("columns = %v, want %v", got.Columns, want)
	}
	if want := [][]any{{"1", nil, "é"}, {"2", "3.50", "b"}}; !reflect.DeepEqual(got.Rows, want) {
		t.Fatalf("rows = %v, want %v", got.Rows, want)
	}
}

func TestLoadCSVWithoutHeaderAndWithADelimiter(t *testing.T) {
	st, ws, it := loadFixture(t)
	opts := LoadOptions{Format: LoadCSV, Delimiter: "|"}
	if err := load(st, ws, it, "t", WriteOverwrite, opts, "a|b\nc|d\n"); err != nil {
		t.Fatal(err)
	}
	got := readBack(t, st, it, "t")
	if !reflect.DeepEqual(got.Columns, []string{"_c0", "_c1"}) || len(got.Rows) != 2 {
		t.Fatalf("got %v %v", got.Columns, got.Rows)
	}
}

func TestLoadCSVWithAMultiCharacterDelimiter(t *testing.T) {
	st, ws, it := loadFixture(t)
	opts := LoadOptions{Format: LoadCSV, Header: true, Delimiter: "||"}
	// Inside quotes the delimiter is data, and "" is a quote; an empty field is NULL.
	if err := load(st, ws, it, "t", WriteOverwrite, opts, "a||b||c\r\n\"x||y\"||\"q\"\"z\"||\n1||||3\n"); err != nil {
		t.Fatal(err)
	}
	got := readBack(t, st, it, "t")
	want := [][]any{{"x||y", `q"z`, nil}, {"1", nil, "3"}}
	if !reflect.DeepEqual(got.Columns, []string{"a", "b", "c"}) || !reflect.DeepEqual(got.Rows, want) {
		t.Fatalf("got %v %v, want %v", got.Columns, got.Rows, want)
	}
	// encoding/csv still decides what is malformed, and says on which line.
	for body, want := range map[string]string{
		"a||b\n1||x\"y\n": `bare " in non-quoted-field`,
		"a||b\n1||2||3\n": "wrong number of fields",
		"a||b\n\"1||2\n":  `extraneous or missing " in quoted-field`,
	} {
		err := load(st, ws, it, "t", WriteOverwrite, opts, body)
		if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "line 2") {
			t.Errorf("%q: err = %v, want %q on line 2", body, err, want)
		}
	}
}

// TestMultiCharacterDelimiterAgreesWithEncodingCSV is the witness for the
// rewrite: random text over an alphabet of quotes, line breaks and the delimiter
// "<>" must parse, or fail, exactly as encoding/csv parses the same text with
// ";" in its place. Only a "<>" inside quotes may differ, and it maps back.
func TestMultiCharacterDelimiterAgreesWithEncodingCSV(t *testing.T) {
	tokens := []string{"a", "b", " ", `"`, `""`, "\n", "\r\n", "\r", "<>", "é"}
	rng := rand.New(rand.NewPCG(1, 2))
	parse := func(text []byte, comma rune) ([][]string, error) {
		cr := csv.NewReader(bytes.NewReader(text))
		cr.Comma = comma
		return cr.ReadAll()
	}
	agreedOK := 0
	for range 20000 {
		var b strings.Builder
		for range rng.IntN(24) {
			b.WriteString(tokens[rng.IntN(len(tokens))])
		}
		text := b.String()
		rewritten, sentinel := singleRuneDelimiter([]byte(text), "<>")
		got, gotErr := parse(rewritten, sentinel)
		want, wantErr := parse([]byte(strings.ReplaceAll(text, "<>", ";")), ';')
		if (gotErr == nil) != (wantErr == nil) {
			t.Fatalf("%q: err = %v, encoding/csv says %v", text, gotErr, wantErr)
		}
		if gotErr != nil {
			continue
		}
		for _, rec := range got {
			for i := range rec {
				rec[i] = strings.ReplaceAll(rec[i], "<>", ";")
			}
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%q: got %q, encoding/csv says %q", text, got, want)
		}
		agreedOK++
	}
	// Not vacuous: a good share of the cases are valid CSV with records in them.
	if agreedOK < 2000 {
		t.Fatalf("only %d of the cases parsed; the alphabet is not exercising the parser", agreedOK)
	}
}

func TestSingleRuneDelimiterAvoidsRunesInTheFile(t *testing.T) {
	out, r := singleRuneDelimiter([]byte("\uE000\uE001<>x"), "<>")
	if r != 0xE002 || string(out) != "\uE000\uE001\uE002x" {
		t.Fatalf("= %q %U", out, r)
	}
}

func TestLoadModes(t *testing.T) {
	st, ws, it := loadFixture(t)
	// An append to a table that does not exist creates it.
	if err := load(st, ws, it, "t", WriteAppend, csvOpts, "a,b\n1,2\n"); err != nil {
		t.Fatal(err)
	}
	// Columns match by name, whatever their order and case; a folder's files too.
	if err := load(st, ws, it, "t", WriteAppend, csvOpts, "B,A\n4,3\n", "a,b\n5,6\n"); err != nil {
		t.Fatal(err)
	}
	got := readBack(t, st, it, "t")
	if want := [][]any{{"1", "2"}, {"3", "4"}, {"5", "6"}}; !reflect.DeepEqual(got.Columns, []string{"a", "b"}) || !reflect.DeepEqual(got.Rows, want) {
		t.Fatalf("after append: %v %v", got.Columns, got.Rows)
	}
	refused(t, load(st, ws, it, "t", WriteAppend, csvOpts, "a\n1\n"), `cannot append to table "t": 1 columns`)
	refused(t, load(st, ws, it, "t", WriteAppend, csvOpts, "a,c\n1,2\n"), `column "b" is missing`)
	if n := len(readBack(t, st, it, "t").Rows); n != 3 {
		t.Fatalf("a refused append wrote: %d rows", n)
	}
	// An overwrite replaces both the rows and the schema.
	if err := load(st, ws, it, "t", WriteOverwrite, csvOpts, "z\n9\n"); err != nil {
		t.Fatal(err)
	}
	got = readBack(t, st, it, "t")
	if !reflect.DeepEqual(got.Columns, []string{"z"}) || !reflect.DeepEqual(got.Rows, [][]any{{"9"}}) {
		t.Fatalf("after overwrite: %v %v", got.Columns, got.Rows)
	}
}

// putCommit writes a Delta commit by hand, for logs this package would not write.
func putCommit(t *testing.T, st *store.Store, ws, it, name, file, content string) {
	t.Helper()
	err := st.CreateOneLakePath(&store.OneLakePath{WorkspaceID: ws, ItemID: it,
		RelPath: path.Join("Tables", name, "_delta_log", file), Content: []byte(content)}, false)
	if err != nil {
		t.Fatal(err)
	}
}

// An overwrite of a table whose files were all removed must still restate the
// schema: the log's old one would otherwise name columns the new rows lack.
func TestOverwriteOfAnEmptiedTableReplacesTheSchema(t *testing.T) {
	st, ws, it := loadFixture(t)
	putCommit(t, st, ws, it, "t", commitFileName(0),
		`{"metaData":{"schemaString":"{\"type\":\"struct\",\"fields\":[{\"name\":\"old\",\"type\":\"string\"}]}"}}`)
	if err := load(st, ws, it, "t", WriteOverwrite, csvOpts, "new\n1\n"); err != nil {
		t.Fatal(err)
	}
	got := readBack(t, st, it, "t")
	if !reflect.DeepEqual(got.Columns, []string{"new"}) || !reflect.DeepEqual(got.Rows, [][]any{{"1"}}) {
		t.Fatalf("got %v %v", got.Columns, got.Rows)
	}
}

func TestAppendRefusesALogItCannotMatch(t *testing.T) {
	schema := func(fields, partitions string) string {
		return `{"metaData":{"schemaString":"{\"type\":\"struct\",\"fields\":[` + fields + `]}","partitionColumns":[` + partitions + `]}}` + "\n\n"
	}
	for _, c := range []struct{ name, file, commit, want string }{
		{"partitioned", commitFileName(0), schema(`{\"name\":\"a\",\"type\":\"string\"}`, `"a"`), "partitioned by a"},
		{"typed", commitFileName(0), schema(`{\"name\":\"a\",\"type\":\"long\"}`, ""), `column "a" is string here and long there`},
		{"nested", commitFileName(0), schema(`{\"name\":\"a\",\"type\":{\"type\":\"array\"}}`, ""), `and {"type":"array"} there`},
		{"checkpoint only", "00000000000000000000.checkpoint.parquet", "x", "holds no JSON commit"},
		{"not json", commitFileName(0), "nonsense", "is not a Delta commit"},
		{"no schema", commitFileName(0), `{"commitInfo":{}}`, "records no readable schema"},
	} {
		t.Run(c.name, func(t *testing.T) {
			st, ws, it := loadFixture(t)
			putCommit(t, st, ws, it, "t", c.file, c.commit)
			refused(t, load(st, ws, it, "t", WriteAppend, csvOpts, "a\n1\n"), c.want)
		})
	}
}

func TestLoadRefusals(t *testing.T) {
	for _, c := range []struct {
		name     string
		opts     LoadOptions
		contents []string
		want     string
	}{
		{"no files", csvOpts, nil, "no file to load"},
		{"empty", csvOpts, []string{""}, "the file is empty"},
		{"ragged", csvOpts, []string{"a,b\n1\n"}, "invalid CSV"},
		{"not utf-8", csvOpts, []string{"a\n\xff\n"}, "not UTF-8"},
		{"unnamed column", csvOpts, []string{"a,\n1,2\n"}, "column 2 has no name"},
		{"long name", csvOpts, []string{strings.Repeat("a", 129) + "\n"}, "longer than 128"},
		{"colliding names", csvOpts, []string{"a b,A_B\n"}, "once made valid"},
		{"files disagree", csvOpts, []string{"a\n1\n", "b\n1\n"}, `Files/fb does not match Files/fa: column "a" is missing`},
		{"unknown format", LoadOptions{Format: "Json"}, []string{"{}"}, `unknown format "Json"`},
		{"not parquet", LoadOptions{Format: LoadParquet}, []string{"a,b"}, "not a Parquet file"},
	} {
		t.Run(c.name, func(t *testing.T) {
			st, ws, it := loadFixture(t)
			refused(t, load(st, ws, it, "t", WriteOverwrite, c.opts, c.contents...), c.want)
			if _, err := ReadDeltaTable(st, it, "t"); err == nil {
				t.Fatal("a refused load left a table behind")
			}
		})
	}
}

func parquetFile(t *testing.T, schema parquet.Group, rows ...parquet.Row) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := parquet.NewWriter(&buf, parquet.NewSchema("s", schema))
	if len(rows) > 0 {
		if _, err := w.WriteRows(rows); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// Every column keeps the type the file declares, including the ones whose
// values would suggest another (an all-null int, a narrow int, a float).
func TestLoadParquetKeepsTheDeclaredTypes(t *testing.T) {
	st, ws, it := loadFixture(t)
	columns := []struct {
		name string
		node parquet.Node
		v    parquet.Value
		typ  string
		want any
	}{
		{"a_bool", parquet.Leaf(parquet.BooleanType), parquet.ValueOf(true), "boolean", true},
		{"b_short", parquet.Int(16), parquet.ValueOf(int32(-7)), "short", int16(-7)},
		{"c_int", parquet.Leaf(parquet.Int32Type), parquet.ValueOf(int32(8)), "integer", int32(8)},
		{"d_uint16", parquet.Uint(16), parquet.ValueOf(int32(65535)), "integer", int32(65535)},
		{"e_uint32", parquet.Uint(32), parquet.ValueOf(uint32(math.MaxUint32)), "long", int64(math.MaxUint32)},
		{"f_int64", parquet.Int(64), parquet.ValueOf(int64(9)), "long", int64(9)},
		{"g_long", parquet.Leaf(parquet.Int64Type), parquet.ValueOf(int64(10)), "long", int64(10)},
		{"h_float", parquet.Leaf(parquet.FloatType), parquet.ValueOf(float32(1.5)), "float", float32(1.5)},
		{"i_double", parquet.Leaf(parquet.DoubleType), parquet.ValueOf(2.5), "double", 2.5},
		{"j_text", parquet.String(), parquet.ValueOf("x"), "string", "x"},
		{"k_bytes", parquet.Leaf(parquet.ByteArrayType), parquet.ValueOf([]byte{1}), "binary", []byte{1}},
		{"l_null", parquet.Int(32), parquet.NullValue(), "integer", nil},
		{"m_date", parquet.Date(), parquet.ValueOf(int32(1)), "date", Date{T: epochDay.AddDate(0, 0, 1)}},
		{"n_time", parquet.Timestamp(parquet.Microsecond), parquet.ValueOf(int64(1000000)), "timestamp", nil},
		{"o_dec", parquet.Decimal(2, 9, parquet.Int32Type), parquet.ValueOf(int32(150)), "decimal(9,2)", nil},
	}
	group := parquet.Group{}
	row := parquet.Row{}
	for i, c := range columns { // names sort in declaration order
		group[c.name] = parquet.Optional(c.node)
		level := 1
		if c.v.IsNull() {
			level = 0
		}
		row = append(row, c.v.Level(0, level, i))
	}
	file := parquetFile(t, group, row)
	opts := LoadOptions{Format: LoadParquet}
	for _, mode := range []string{WriteOverwrite, WriteAppend} { // the append proves the types match themselves
		if err := LoadTable(store.Attribution{}, st, ws, it, "t", mode, []LoadFile{{Path: "Files/p", Content: file}}, opts); err != nil {
			t.Fatal(err)
		}
	}
	schema, err := tableSchema(st, it, "Tables/t")
	if err != nil {
		t.Fatal(err)
	}
	got := readBack(t, st, it, "t")
	if len(got.Rows) != 2 {
		t.Fatalf("rows = %d", len(got.Rows))
	}
	at := map[string]int{}
	for i, n := range got.Columns {
		at[n] = i
	}
	for i, c := range columns {
		if schema.types[i] != c.typ {
			t.Errorf("%s is %s, want %s", c.name, schema.types[i], c.typ)
		}
		v := got.Rows[1][at[c.name]]
		switch c.name {
		case "n_time":
			if ts, ok := v.(Timestamp); !ok || ts.T.Unix() != 1 {
				t.Errorf("timestamp = %v", v)
			}
		case "o_dec":
			if d, ok := v.(Decimal); !ok || d.String() != "1.50" {
				t.Errorf("decimal = %v", v)
			}
		default:
			if !reflect.DeepEqual(v, c.want) {
				t.Errorf("%s = %#v, want %#v", c.name, v, c.want)
			}
		}
	}
}

func TestLoadParquetRefusals(t *testing.T) {
	for _, c := range []struct {
		name string
		node parquet.Node
		want string
	}{
		{"nested", parquet.Group{"x": parquet.Int(32)}, "nested or repeated"},
		{"repeated", parquet.Repeated(parquet.Int(32)), "nested or repeated"},
		{"time of day", parquet.Time(parquet.Microsecond), "no time-of-day type in Delta"},
		{"uint64", parquet.Uint(64), "unsigned 64-bit"},
		{"wide decimal", parquet.Decimal(2, 40, parquet.ByteArrayType), "beyond Delta's 38"},
	} {
		t.Run(c.name, func(t *testing.T) {
			st, ws, it := loadFixture(t)
			file := parquetFile(t, parquet.Group{"c": c.node})
			refused(t, LoadTable(store.Attribution{}, st, ws, it, "t", WriteOverwrite,
				[]LoadFile{{Path: "Files/p", Content: file}}, LoadOptions{Format: LoadParquet}), c.want)
		})
	}
}

func TestLoadParquetRefusesADamagedPage(t *testing.T) {
	st, ws, it := loadFixture(t)
	file := parquetFile(t, parquet.Group{"c": parquet.String()}, parquet.Row{parquet.ValueOf("abcdefgh").Level(0, 0, 0)})
	// The first page header follows the 4-byte magic; the footer stays intact.
	for i := 4; i < 12; i++ {
		file[i] = 0xff
	}
	err := LoadTable(store.Attribution{}, st, ws, it, "t", WriteOverwrite,
		[]LoadFile{{Path: "Files/p", Content: file}}, LoadOptions{Format: LoadParquet})
	refused(t, err, "of the 1 rows the file declares")
}

// A store that cannot be read is the emulator failing, not the caller's data.
func TestLoadStoreFailureIsNotADataError(t *testing.T) {
	st, ws, it := loadFixture(t)
	_ = st.Close()
	err := load(st, ws, it, "t", WriteAppend, csvOpts, "a\n1\n")
	var d *DataError
	if err == nil || errors.As(err, &d) {
		t.Fatalf("err = %v, want a store failure", err)
	}
}
