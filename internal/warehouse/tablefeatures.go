package warehouse

// What an existing Delta table asks of whoever writes to it. This emulator's
// writer knows logical column names, no partitioning and no constraints, so a
// table that relies on any of those is refused rather than written to wrongly.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path"
	"sort"
	"strings"

	"github.com/calvinchengx/fabric-emulator/internal/store"
)

// deltaMetaData is the part of a metaData action a write has to honour.
type deltaMetaData struct {
	ID               string            `json:"id"`
	SchemaString     string            `json:"schemaString"`
	PartitionColumns []string          `json:"partitionColumns"`
	Configuration    map[string]string `json:"configuration"`
	CreatedTime      *int64            `json:"createdTime"`
}

// deltaProtocol is a protocol action: what a reader and a writer must support.
type deltaProtocol struct {
	MinWriterVersion int      `json:"minWriterVersion"`
	WriterFeatures   []string `json:"writerFeatures"`
}

// deltaLogState is what replaying a Delta log's JSON commits leaves behind.
// commits counts the JSON commits, entries everything in the log directory;
// meta and protocol are nil when no commit carries one.
type deltaLogState struct {
	meta             *deltaMetaData
	protocol         *deltaProtocol
	commits, entries int
}

// latestMetaData replays the Delta log under root.
func latestMetaData(st *store.Store, itemID, root string) (deltaLogState, error) {
	listed, err := st.ListOneLakePaths(itemID, path.Join(root, "_delta_log"), false)
	if err != nil {
		return deltaLogState{}, err
	}
	var names []string
	for _, e := range listed {
		if strings.HasSuffix(e.RelPath, ".json") {
			names = append(names, e.RelPath)
		}
	}
	sort.Strings(names)
	out := deltaLogState{commits: len(names), entries: len(listed)}
	for _, c := range names {
		p, err := st.GetOneLakePath(itemID, c)
		if err != nil {
			return deltaLogState{}, err
		}
		for _, line := range bytes.Split(p.Content, []byte("\n")) {
			if len(bytes.TrimSpace(line)) == 0 {
				continue
			}
			var action struct {
				MetaData *deltaMetaData `json:"metaData"`
				Protocol *deltaProtocol `json:"protocol"`
			}
			if err := json.Unmarshal(line, &action); err != nil {
				return deltaLogState{}, dataErrf("%s is not a Delta commit: %v", c, err)
			}
			if action.MetaData != nil {
				out.meta = action.MetaData
			}
			if action.Protocol != nil {
				out.protocol = action.Protocol
			}
		}
	}
	return out, nil
}

// maxWriterVersion is the highest Delta writer version there is: 7 names its
// features one by one instead of implying them.
const maxWriterVersion = 7

// writerFeatures are the table features this writer can write under: each is
// either honoured (appendOnly, changeDataFeed's inferred changes), irrelevant to
// a writer that never vacuums, or refused by checkWritable when a table uses it.
// A writer must not commit to a table whose protocol names a feature it does not
// support, so anything else is refused outright.
var writerFeatures = map[string]bool{
	"appendOnly":          true,
	"invariants":          true,
	"checkConstraints":    true,
	"changeDataFeed":      true,
	"generatedColumns":    true,
	"columnMapping":       true,
	"identityColumns":     true,
	"vacuumProtocolCheck": true,
}

// checkProtocol refuses a write to a table whose protocol asks more of a writer
// than this one supports.
func checkProtocol(p *deltaProtocol) error {
	if p == nil {
		return nil
	}
	if p.MinWriterVersion > maxWriterVersion {
		return fmt.Errorf("it requires Delta writer version %d, and %d is the highest implemented", p.MinWriterVersion, maxWriterVersion)
	}
	var missing []string
	for _, f := range p.WriterFeatures {
		if !writerFeatures[f] {
			missing = append(missing, f)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return fmt.Errorf("it requires the writer features %s, which are not implemented", strings.Join(missing, ", "))
	}
	return nil
}

// checkWritable refuses a write of tbl that the table's own metadata forbids,
// and returns that metadata (nil for a new table) so the commit can keep the
// table's identity.
//
// An overwrite restates the table's columns, so partitioning, column mapping and
// nullability do not stand in its way; append-only, the protocol, and what the
// definition computes or checks (constraints, invariants, generated and identity
// columns) do, since restating would drop them silently. An append lives under
// the definition already there, and has to be able to honour all of it.
func checkWritable(st *store.Store, itemID, name, mode string, tbl *Table) (*deltaMetaData, error) {
	state, err := latestMetaData(st, itemID, path.Join("Tables", name))
	if err != nil {
		return nil, err
	}
	meta := state.meta
	verb := "append to"
	if mode == WriteOverwrite {
		verb = "overwrite"
	}
	refuse := func(why string, args ...any) error {
		return dataErrf("cannot %s table %q: "+why, append([]any{verb, name}, args...)...)
	}
	if err := checkProtocol(state.protocol); err != nil {
		return nil, refuse("%v", err)
	}
	if meta == nil {
		return nil, nil
	}
	if mode == WriteOverwrite && strings.EqualFold(meta.Configuration["delta.appendOnly"], "true") {
		return nil, dataErrf("table %q is append-only (delta.appendOnly), so it cannot be overwritten", name)
	}
	var constraints []string
	for k := range meta.Configuration {
		if c, ok := strings.CutPrefix(k, "delta.constraints."); ok {
			constraints = append(constraints, c)
		}
	}
	if len(constraints) > 0 {
		sort.Strings(constraints)
		return nil, refuse("it has CHECK constraints (%s), which are not evaluated here", strings.Join(constraints, ", "))
	}
	var schema struct {
		Fields []struct {
			Name     string                     `json:"name"`
			Nullable *bool                      `json:"nullable"`
			Metadata map[string]json.RawMessage `json:"metadata"`
		} `json:"fields"`
	}
	if meta.SchemaString != "" {
		if err := json.Unmarshal([]byte(meta.SchemaString), &schema); err != nil {
			return nil, refuse("its schema cannot be read: %v", err)
		}
	}
	for _, f := range schema.Fields {
		for _, k := range []struct{ key, what string }{
			{"delta.invariants", "an invariant"},
			{"delta.generationExpression", "a generation expression"},
			{"delta.identity.start", "an identity"},
		} {
			if _, ok := f.Metadata[k.key]; ok {
				return nil, refuse("column %q has %s, which is not implemented", f.Name, k.what)
			}
		}
	}
	if mode == WriteOverwrite {
		return meta, nil
	}
	if len(meta.PartitionColumns) > 0 {
		return nil, refuse("it is partitioned by %s, and appending to a partitioned table is not implemented",
			strings.Join(meta.PartitionColumns, ", "))
	}
	if m := meta.Configuration["delta.columnMapping.mode"]; m != "" && m != "none" {
		return nil, refuse("it uses column mapping (%s), which is not implemented", m)
	}
	for _, f := range schema.Fields {
		if f.Nullable != nil && !*f.Nullable && hasNull(tbl, f.Name) {
			return nil, refuse("column %q is not nullable, and the new rows leave it empty", f.Name)
		}
	}
	return meta, nil
}

// hasNull reports whether some row of tbl has no value for the column, either
// because it is null or because tbl does not carry the column.
func hasNull(tbl *Table, column string) bool {
	at := -1
	for i, c := range tbl.Columns {
		if strings.EqualFold(c, column) {
			at = i
		}
	}
	for _, row := range tbl.Rows {
		if at < 0 || at >= len(row) || row[at] == nil {
			return true
		}
	}
	return false
}
