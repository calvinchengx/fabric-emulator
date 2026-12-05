package warehouse

// What an existing Delta table asks of whoever writes to it. This emulator's
// writer knows logical column names, no partitioning and no constraints, so a
// table that relies on any of those is refused rather than written to wrongly.

import (
	"bytes"
	"encoding/json"
	"path"
	"sort"
	"strings"

	"github.com/calvinchengx/fabric-emulator/internal/store"
)

// deltaMetaData is the part of a metaData action a write has to honour.
type deltaMetaData struct {
	SchemaString     string            `json:"schemaString"`
	PartitionColumns []string          `json:"partitionColumns"`
	Configuration    map[string]string `json:"configuration"`
}

// latestMetaData replays the Delta log under root. commits counts the JSON
// commits, entries everything in the log directory; meta is nil when no commit
// carries one.
func latestMetaData(st *store.Store, itemID, root string) (meta *deltaMetaData, commits, entries int, err error) {
	listed, err := st.ListOneLakePaths(itemID, path.Join(root, "_delta_log"), false)
	if err != nil {
		return nil, 0, 0, err
	}
	var names []string
	for _, e := range listed {
		if strings.HasSuffix(e.RelPath, ".json") {
			names = append(names, e.RelPath)
		}
	}
	sort.Strings(names)
	for _, c := range names {
		p, err := st.GetOneLakePath(itemID, c)
		if err != nil {
			return nil, 0, 0, err
		}
		for _, line := range bytes.Split(p.Content, []byte("\n")) {
			if len(bytes.TrimSpace(line)) == 0 {
				continue
			}
			var action struct {
				MetaData *deltaMetaData `json:"metaData"`
			}
			if err := json.Unmarshal(line, &action); err != nil {
				return nil, 0, 0, dataErrf("%s is not a Delta commit: %v", c, err)
			}
			if action.MetaData != nil {
				meta = action.MetaData
			}
		}
	}
	return meta, len(names), len(listed), nil
}

// checkWritable refuses a write of tbl that the table's own metadata forbids.
//
// An overwrite restates the table's definition, so only append-only stands in
// its way. An append lives under the definition already there, and has to be
// able to honour all of it.
func checkWritable(st *store.Store, itemID, name, mode string, tbl *Table) error {
	meta, _, _, err := latestMetaData(st, itemID, path.Join("Tables", name))
	if err != nil || meta == nil {
		return err
	}
	if mode == WriteOverwrite {
		if strings.EqualFold(meta.Configuration["delta.appendOnly"], "true") {
			return dataErrf("table %q is append-only (delta.appendOnly), so it cannot be overwritten", name)
		}
		return nil
	}
	refuse := func(why string, args ...any) error {
		return dataErrf("cannot append to table %q: "+why, append([]any{name}, args...)...)
	}
	if len(meta.PartitionColumns) > 0 {
		return refuse("it is partitioned by %s, and appending to a partitioned table is not implemented",
			strings.Join(meta.PartitionColumns, ", "))
	}
	if m := meta.Configuration["delta.columnMapping.mode"]; m != "" && m != "none" {
		return refuse("it uses column mapping (%s), which is not implemented", m)
	}
	var constraints []string
	for k := range meta.Configuration {
		if c, ok := strings.CutPrefix(k, "delta.constraints."); ok {
			constraints = append(constraints, c)
		}
	}
	if len(constraints) > 0 {
		sort.Strings(constraints)
		return refuse("it has CHECK constraints (%s), which are not evaluated here", strings.Join(constraints, ", "))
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
			return refuse("its schema cannot be read: %v", err)
		}
	}
	for _, f := range schema.Fields {
		for key, what := range map[string]string{
			"delta.invariants":           "an invariant",
			"delta.generationExpression": "a generation expression",
			"delta.identity.start":       "an identity",
		} {
			if _, ok := f.Metadata[key]; ok {
				return refuse("column %q has %s, which is not implemented", f.Name, what)
			}
		}
		if f.Nullable != nil && !*f.Nullable && hasNull(tbl, f.Name) {
			return refuse("column %q is not nullable, and the new rows leave it empty", f.Name)
		}
	}
	return nil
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
