package warehouse

// The file side of the lakehouse Load Table API: read CSV or Parquet files from
// OneLake and commit them as one Delta write.
//
// Every refusal here is a DataError, which the API reports as a failed
// operation. A load that cannot keep what a file says (a nested column, a type
// Delta cannot hold, an append whose columns differ) fails rather than writing
// something narrower under the same table name.

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/parquet-go/parquet-go"
	"github.com/parquet-go/parquet-go/format"

	"github.com/calvinchengx/fabric-emulator/internal/store"
)

// The file formats the Load Table API documents.
const (
	LoadCSV     = "Csv"
	LoadParquet = "Parquet"
)

// DataError is a load refused because of what the files or the target table
// hold, as opposed to the emulator failing.
type DataError struct{ Reason string }

func (e *DataError) Error() string { return e.Reason }

func dataErrf(format string, args ...any) error {
	return &DataError{Reason: fmt.Sprintf(format, args...)}
}

// LoadFile is one source file of a load.
type LoadFile struct {
	Path    string
	Content []byte
}

// LoadOptions says how to read the files.
type LoadOptions struct {
	Format    string // LoadCSV or LoadParquet
	Header    bool   // CSV: the first record names the columns
	Delimiter string // CSV: one character or more
}

// loaded is a table with the Delta type of each column.
type loaded struct {
	tbl   *Table
	kinds []colType
}

// LoadTable reads files and commits them to Tables/<name> in one Delta write.
// All files must carry the same columns and types; an append must also match the
// table that is already there.
func LoadTable(attr store.Attribution, st *store.Store, wsID, itemID, name, mode string, files []LoadFile, opts LoadOptions) error {
	if len(files) == 0 {
		return dataErrf("there is no file to load")
	}
	var all loaded
	for i, f := range files {
		part, err := readLoadFile(f, opts)
		if err != nil {
			return dataErrf("%s: %v", f.Path, err)
		}
		if i == 0 {
			all = part
			continue
		}
		if err := alignTo(&part, all.tbl.Columns, typeNames(all.kinds)); err != nil {
			return dataErrf("%s does not match %s: %v", f.Path, files[0].Path, err)
		}
		all.tbl.Rows = append(all.tbl.Rows, part.tbl.Rows...)
	}
	if mode == WriteAppend {
		existing, err := tableSchema(st, itemID, path.Join("Tables", name))
		if err != nil {
			return err
		}
		if existing != nil {
			// A partitioned table's files leave the partition columns out, so
			// comparing columns would give the wrong reason.
			if _, err := checkWritable(st, itemID, name, mode, all.tbl); err != nil {
				return err
			}
			if err := alignTo(&all, existing.names, existing.types); err != nil {
				return dataErrf("cannot append to table %q: %v", name, err)
			}
		}
	}
	return writeDelta(attr, st, wsID, itemID, name, mode, all.tbl, all.kinds)
}

func typeNames(kinds []colType) []string {
	out := make([]string, len(kinds))
	for i, k := range kinds {
		out[i] = deltaTypeName(k)
	}
	return out
}

// alignTo reorders part onto the named columns. Delta matches columns by name
// without regard to case; the sets must be equal and so must each type.
func alignTo(part *loaded, names, types []string) error {
	have := make(map[string]int, len(part.tbl.Columns))
	for i, c := range part.tbl.Columns {
		have[strings.ToLower(c)] = i
	}
	if len(part.tbl.Columns) != len(names) {
		return fmt.Errorf("%d columns (%s) against %d (%s)", len(part.tbl.Columns),
			strings.Join(part.tbl.Columns, ", "), len(names), strings.Join(names, ", "))
	}
	order := make([]int, len(names))
	kinds := make([]colType, len(names))
	got := typeNames(part.kinds)
	for i, n := range names {
		j, ok := have[strings.ToLower(n)]
		if !ok {
			return fmt.Errorf("column %q is missing", n)
		}
		if got[j] != types[i] {
			return fmt.Errorf("column %q is %s here and %s there", n, got[j], types[i])
		}
		order[i], kinds[i] = j, part.kinds[j]
	}
	for r, row := range part.tbl.Rows {
		vals := make([]any, len(order))
		for i, j := range order {
			vals[i] = row[j]
		}
		part.tbl.Rows[r] = vals
	}
	part.tbl.Columns = append([]string(nil), names...)
	part.kinds = kinds
	return nil
}

type existingTable struct {
	names, types []string
}

// tableSchema is the latest metaData of the Delta log under root, or nil when no
// table is there yet.
func tableSchema(st *store.Store, itemID, root string) (*existingTable, error) {
	state, err := latestMetaData(st, itemID, root)
	if err != nil {
		return nil, err
	}
	if state.commits == 0 {
		if state.entries > 0 {
			return nil, dataErrf("the Delta log under %s holds no JSON commit, so its schema cannot be read", root)
		}
		return nil, nil
	}
	var schemaString string
	if state.meta != nil {
		schemaString = state.meta.SchemaString
	}
	var schema struct {
		Fields []struct {
			Name string          `json:"name"`
			Type json.RawMessage `json:"type"`
		} `json:"fields"`
	}
	if err := json.Unmarshal([]byte(schemaString), &schema); err != nil || len(schema.Fields) == 0 {
		return nil, dataErrf("the Delta log under %s records no readable schema", root)
	}
	out := &existingTable{}
	for _, f := range schema.Fields {
		// A primitive's type is a JSON string; a nested one is an object, kept
		// verbatim so it can never equal a loaded column's type.
		var typ string
		if json.Unmarshal(f.Type, &typ) != nil {
			typ = string(f.Type)
		}
		out.names = append(out.names, f.Name)
		out.types = append(out.types, typ)
	}
	return out, nil
}

func readLoadFile(f LoadFile, opts LoadOptions) (loaded, error) {
	var (
		out loaded
		err error
	)
	switch opts.Format {
	case LoadParquet:
		out, err = readLoadParquet(f.Content)
	case LoadCSV:
		out, err = readLoadCSV(f.Content, opts)
	default:
		err = fmt.Errorf("unknown format %q", opts.Format)
	}
	if err != nil {
		return loaded{}, err
	}
	if out.tbl.Columns, err = loadColumnNames(out.tbl.Columns); err != nil {
		return loaded{}, err
	}
	return out, nil
}

// loadColumnNames applies the documented rule: letters, digits and underscores
// of any script, up to 128 characters; anything else becomes an underscore, and
// a load that cannot produce a usable name fails.
func loadColumnNames(in []string) ([]string, error) {
	out := make([]string, len(in))
	seen := map[string]string{}
	for i, raw := range in {
		name := strings.Map(func(r rune) rune {
			if r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r) {
				return r
			}
			return '_'
		}, raw)
		if name == "" {
			return nil, fmt.Errorf("column %d has no name", i+1)
		}
		if utf8.RuneCountInString(name) > 128 {
			return nil, fmt.Errorf("column %d's name is longer than 128 characters", i+1)
		}
		if first, dup := seen[strings.ToLower(name)]; dup {
			return nil, fmt.Errorf("columns %q and %q are both named %q once made valid", first, raw, name)
		}
		seen[strings.ToLower(name)] = raw
		out[i] = name
	}
	return out, nil
}

// readLoadCSV reads a CSV file with every column a string. Fabric's inference is
// not documented, so no type is invented; an empty field is NULL.
func readLoadCSV(content []byte, opts LoadOptions) (loaded, error) {
	content = bytes.TrimPrefix(content, []byte("\ufeff"))
	if !utf8.Valid(content) {
		return loaded{}, errors.New("the file is not UTF-8")
	}
	comma, n := utf8.DecodeRuneInString(opts.Delimiter)
	if n != len(opts.Delimiter) {
		// A longer delimiter becomes one rune the file does not contain, so
		// encoding/csv still owns quoting, line endings and every error.
		content, comma = singleRuneDelimiter(content, opts.Delimiter)
	}
	cr := csv.NewReader(bytes.NewReader(content))
	cr.Comma = comma
	var recs [][]string
	for {
		rec, err := cr.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return loaded{}, fmt.Errorf("invalid CSV: %w", err)
		}
		recs = append(recs, rec)
	}
	if len(recs) == 0 {
		return loaded{}, errors.New("the file is empty")
	}
	tbl := &Table{}
	if opts.Header {
		tbl.Columns, recs = recs[0], recs[1:]
	} else {
		for i := range recs[0] {
			tbl.Columns = append(tbl.Columns, fmt.Sprintf("_c%d", i))
		}
	}
	for _, rec := range recs {
		row := make([]any, len(rec))
		for i, v := range rec {
			if v != "" {
				row[i] = v
			}
		}
		tbl.Rows = append(tbl.Rows, row)
	}
	return loaded{tbl: tbl, kinds: make([]colType, len(tbl.Columns))}, nil // the zero colType is string
}

// singleRuneDelimiter rewrites every delim that separates fields as a private-use
// rune content does not hold, and returns that rune. A delim inside a quoted field
// is data and stays. A quote opens a quoted field only where a field starts, and
// "" inside one is an escaped quote, as in encoding/csv; a quote anywhere else is
// left for encoding/csv to refuse. Line breaks are not touched, so the line
// numbers its errors give still point into the file.
func singleRuneDelimiter(content []byte, delim string) ([]byte, rune) {
	sentinel := rune(0xE000)
	for bytes.ContainsRune(content, sentinel) {
		sentinel++
	}
	d := []byte(delim)
	out := make([]byte, 0, len(content))
	inQuote, fieldStart := false, true
	for i := 0; i < len(content); {
		c := content[i]
		switch {
		case inQuote:
			if c == '"' && i+1 < len(content) && content[i+1] == '"' {
				out = append(out, '"', '"')
				i += 2
				continue
			}
			inQuote = c != '"'
			out = append(out, c)
		case c == '"' && fieldStart:
			inQuote, fieldStart = true, false
			out = append(out, c)
		case bytes.HasPrefix(content[i:], d):
			out = utf8.AppendRune(out, sentinel)
			fieldStart = true
			i += len(d)
			continue
		default:
			fieldStart = c == '\n'
			out = append(out, c)
		}
		i++
	}
	return out, sentinel
}

// readLoadParquet reads a Parquet file, taking each column's type from the file
// rather than from its values: an all-null int column stays an int.
func readLoadParquet(data []byte) (loaded, error) {
	pf, err := parquet.OpenFile(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return loaded{}, fmt.Errorf("not a Parquet file: %w", err)
	}
	fields := pf.Schema().Fields()
	kinds := make([]colType, len(fields))
	unsigned32 := make([]bool, len(fields))
	for i, f := range fields {
		if !f.Leaf() || f.Repeated() {
			return loaded{}, fmt.Errorf("column %q is nested or repeated, which is not implemented", f.Name())
		}
		kinds[i], unsigned32[i], err = parquetColType(f.Type())
		if err != nil {
			return loaded{}, fmt.Errorf("column %q: %w", f.Name(), err)
		}
	}
	tbl, err := readParquet(data)
	if err != nil {
		return loaded{}, err
	}
	// readParquet ends a row group on any read error, so a damaged page would
	// otherwise load as a shorter table.
	if int64(len(tbl.Rows)) != pf.NumRows() {
		return loaded{}, fmt.Errorf("read %d of the %d rows the file declares", len(tbl.Rows), pf.NumRows())
	}
	for _, row := range tbl.Rows {
		for i := range row {
			switch v := row[i].(type) {
			case int32:
				if unsigned32[i] {
					row[i] = int64(uint32(v))
				}
			}
		}
	}
	if err := checkInt96Calendar(pf, tbl); err != nil {
		return loaded{}, err
	}
	return loaded{tbl: tbl, kinds: kinds}, nil
}

// checkInt96Calendar refuses the INT96 values that cannot be taken at face
// value: Spark marks a file it wrote in the old hybrid calendar, and its
// timestamps before 1900 then need a rebase that is not implemented.
func checkInt96Calendar(pf *parquet.File, tbl *Table) error {
	if _, legacy := pf.Lookup("org.apache.spark.legacyINT96"); !legacy {
		return nil
	}
	for i, f := range pf.Schema().Fields() {
		if f.Type().Kind() != parquet.Int96 {
			continue
		}
		for _, row := range tbl.Rows {
			if ts, ok := row[i].(Timestamp); ok && ts.T.Year() < 1900 {
				return fmt.Errorf("column %q holds a timestamp before 1900 in Spark's legacy calendar, and rebasing it is not implemented", f.Name())
			}
		}
	}
	return nil
}

// parquetColType maps a Parquet leaf onto the Delta type that holds all of its
// values. unsigned32 marks a uint32, whose values need reinterpreting.
func parquetColType(t parquet.Type) (out colType, unsigned32 bool, err error) {
	if lt := t.LogicalType(); lt != nil {
		switch l := lt.Value.(type) {
		case *format.DecimalType:
			if l.Precision > 38 {
				return out, false, fmt.Errorf("decimal precision %d is beyond Delta's 38", l.Precision)
			}
			return colType{kind: kindDecimal, precision: int(l.Precision), scale: int(l.Scale)}, false, nil
		case *format.DateType:
			return colType{kind: kindDate}, false, nil
		case *format.TimestampType:
			return colType{kind: kindTimestamp}, false, nil
		case *format.TimeType:
			return out, false, errors.New("there is no time-of-day type in Delta")
		case *format.IntType:
			switch {
			case l.BitWidth == 64 && !l.IsSigned:
				return out, false, errors.New("an unsigned 64-bit integer does not fit any Delta type")
			case l.BitWidth == 64:
				return colType{kind: kindLong}, false, nil
			case l.BitWidth == 32 && !l.IsSigned:
				return colType{kind: kindLong}, true, nil
			case l.IsSigned && l.BitWidth <= 16:
				return colType{kind: kindShort}, false, nil
			}
			return colType{kind: kindInt}, false, nil
		}
	}
	switch t.Kind() {
	case parquet.Boolean:
		return colType{kind: kindBool}, false, nil
	case parquet.Int32:
		return colType{kind: kindInt}, false, nil
	case parquet.Int64:
		return colType{kind: kindLong}, false, nil
	case parquet.Int96:
		return colType{kind: kindTimestamp}, false, nil
	case parquet.Float:
		return colType{kind: kindFloat}, false, nil
	case parquet.Double:
		return colType{kind: kindDouble}, false, nil
	case parquet.ByteArray, parquet.FixedLenByteArray:
		if isTextAnnotation(t.LogicalType()) {
			return colType{kind: kindString}, false, nil
		}
		return colType{kind: kindBinary}, false, nil
	}
	return out, false, fmt.Errorf("the Parquet type %s is not implemented", t.Kind())
}
