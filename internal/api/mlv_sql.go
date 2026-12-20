package api

// The SQL front door onto the materialized lake view model (mlv.go), for a
// Livy `sql` statement run through the native agent.

import (
	"errors"
	"fmt"
	"log"
	"path"
	"slices"
	"sort"
	"strings"

	"github.com/calvinchengx/fabric-emulator/internal/auth"
	"github.com/calvinchengx/fabric-emulator/internal/compute"
	"github.com/calvinchengx/fabric-emulator/internal/store"
)

// mlvDependsOnProperty declares a view's sources inside its own DDL. It is a
// table property so that the statement stays one real Fabric accepts.
const mlvDependsOnProperty = "fabric-emulator.dependsOn"

// mlvSQL runs code when it is a materialized lake view statement. handled is
// false for everything else, which the caller sends to the engine.
func (a *API) mlvSQL(session, wid, lid string, p *auth.Principal, kind, code string) (out map[string]any, handled bool) {
	if kind != "sql" {
		return nil, false
	}
	st, err := parseMLVStatement(code)
	if err != nil {
		return sqlError("ParseException", err), true
	}
	if st == nil {
		return nil, false
	}
	// A Viewer may run a query; defining or recomputing a view writes.
	return a.mlvStatementRun(session, wid, lid, st, func() map[string]any {
		role, err := a.Store.RoleOf(wid, p.ID)
		if err != nil {
			return sqlError("InternalError", err)
		}
		if store.RoleRank(role) < store.RoleRank(store.RoleContributor) {
			return sqlError("AccessControlException", fmt.Errorf(
				"the caller requires at least the %s role on the workspace", store.RoleContributor))
		}
		return nil
	})
}

// mlvNotebookCell is the same front door for a notebook run's `%%sql` cell.
//
// A run carries no principal: submitting it took Contributor on the notebook's
// workspace, and that is the whole authority it has here, so a view in another
// workspace's lakehouse is refused.
func (a *API) mlvNotebookCell(session, wid string, b compute.Binding, code string) (map[string]any, bool) {
	st, err := parseMLVStatement(code)
	if err != nil {
		return sqlError("ParseException", err), true
	}
	if st == nil {
		return nil, false
	}
	if b.LakehouseID == "" {
		return sqlError("AnalysisException", errors.New(
			"a materialized lake view needs a default lakehouse, and this notebook has none")), true
	}
	return a.mlvStatementRun(session, b.WorkspaceID, b.LakehouseID, st, func() map[string]any {
		if b.WorkspaceID != wid {
			return sqlError("AccessControlException", errors.New(
				"the emulator changes a view from a notebook only in the notebook's own workspace"))
		}
		return nil
	})
}

// mlvStatementRun runs a parsed statement against a lakehouse. mayWrite returns
// the refusal, or nil, for a statement that changes something.
func (a *API) mlvStatementRun(session, wid, lid string, st *mlvStatement,
	mayWrite func() map[string]any) (map[string]any, bool) {
	var err error
	var existing *store.MaterializedLakeView
	if st.lakehouse == "" || a.isLakehouse(wid, lid, st) {
		if v, err := a.Store.GetMaterializedLakeView(lid, st.name); err == nil {
			existing = v
		} else if !errors.Is(err, store.ErrNotFound) {
			return sqlError("InternalError", err), true
		}
	} else if st.verb != mlvShowProperties {
		return sqlError("AnalysisException", errors.New(
			"the emulator defines a view only in the session's own lakehouse")), true
	}

	if st.verb == mlvShowProperties {
		if existing == nil {
			return nil, false // an ordinary table's properties are the engine's
		}
		return mlvPropertiesResult(existing, st.propertyKey), true
	}

	if refusal := mayWrite(); refusal != nil {
		return refusal, true
	}
	if existing == nil && st.verb != mlvCreate {
		return sqlError("AnalysisException",
			fmt.Errorf("materialized lake view %q was not found", st.name)), true
	}

	switch st.verb {
	case mlvDrop:
		// The definition only, as the REST delete does: the rows stay.
		err = a.Store.DeleteMaterializedLakeView(lid, st.name)
	case mlvRename:
		err = a.renameMLV(session, existing, st.newName)
	case mlvRefresh:
		err = a.RefreshMaterializedLakeView(existing)
	case mlvCreate:
		if existing != nil && st.ifNotExists {
			return sqlOK(), true
		}
		if existing != nil && !st.orReplace {
			return sqlError("AnalysisException", store.ErrDuplicateMLV), true
		}
		err = a.createMLVFromSQL(wid, lid, st, existing)
	}
	if err != nil {
		return sqlError("MaterializedLakeViewError", err), true
	}
	// The statement wrote or replaced a table this session's catalog must see.
	a.registerLakehouseTables(session, wid, lid)
	return sqlOK(), true
}

// isLakehouse reports whether the statement's qualifiers name the session's own
// workspace and lakehouse, by display name or id.
func (a *API) isLakehouse(wid, lid string, st *mlvStatement) bool {
	it, err := a.Store.GetItem(wid, lid)
	if err != nil || (!strings.EqualFold(st.lakehouse, it.DisplayName) && !strings.EqualFold(st.lakehouse, lid)) {
		return false
	}
	if st.workspace == "" {
		return true
	}
	ws, err := a.Store.GetWorkspace(wid)
	return err == nil && (strings.EqualFold(st.workspace, ws.DisplayName) || strings.EqualFold(st.workspace, wid))
}

// createMLVFromSQL materialises first and stores second, so a statement that
// fails leaves no new view and does not disturb the one it meant to replace.
func (a *API) createMLVFromSQL(wid, lid string, st *mlvStatement, existing *store.MaterializedLakeView) error {
	v := &store.MaterializedLakeView{
		ID: store.NewID(), WorkspaceID: wid, LakehouseID: lid, Name: st.name, Query: st.query,
		Constraints: st.constraints, PartitionedBy: st.partitionedBy,
		Comment: st.comment, Properties: st.properties,
	}
	for _, dep := range strings.Split(st.properties[mlvDependsOnProperty], ",") {
		if dep = strings.TrimSpace(dep); dep != "" {
			v.DependsOn = append(v.DependsOn, a.sourceSpelling(lid, dep))
		}
	}
	if existing != nil {
		v.ID = existing.ID
	}
	versions, err := a.materialiseMLV(v)
	if err != nil {
		return err
	}
	if existing != nil {
		err = a.Store.ReplaceMaterializedLakeView(v)
	} else {
		err = a.Store.CreateMaterializedLakeView(v)
	}
	if err != nil {
		return err
	}
	return a.Store.RecordMaterializedLakeViewRefresh(lid, v.Name, "Succeeded", "", versions)
}

// renameMLV moves the view and its table to the new name. Views that declare
// the old name as a source are left alone, as the reference page has the user
// update them, so they report it missing.
func (a *API) renameMLV(session string, v *store.MaterializedLakeView, name string) error {
	lid, from, to := v.LakehouseID, mlvTablePath(v.Name), mlvTablePath(name)
	// Spark takes a name in any case to be the same table, so a folder spelled
	// differently is in the way too.
	if other := a.sourceSpelling(lid, name); other != name {
		return fmt.Errorf("%s already exists", mlvTablePath(other))
	}
	// The move would overwrite whatever is at the destination.
	if _, err := a.Store.GetOneLakePath(lid, to); err == nil {
		return fmt.Errorf("%s already exists", to)
	}
	if taken, err := a.Store.HasOneLakeDescendants(lid, to); err != nil {
		return err
	} else if taken {
		return fmt.Errorf("%s already exists", to)
	}
	if err := a.Store.RenameMaterializedLakeView(lid, v.Name, name); err != nil {
		return err
	}
	// A view never refreshed has no table to move.
	if err := a.Store.RenameOneLakePath(lid, from, to); err != nil && !errors.Is(err, store.ErrNotFound) {
		return errors.Join(err, a.Store.RenameMaterializedLakeView(lid, name, v.Name))
	}
	// The session still lists the old name. Both halves are identifier
	// characters when DDL made them; a REST name is quoted for the rest.
	old := "`" + strings.ReplaceAll(strings.ReplaceAll(v.Name, "`", "``"), ".", "`.`") + "`"
	if _, err := a.agentPost("/statements", map[string]any{
		"session": session, "kind": "sql", "code": "DROP TABLE IF EXISTS " + old}); err != nil {
		log.Printf("livy: session %s still lists %s after its rename: %v", session, v.Name, err)
	}
	return nil
}

// sourceSpelling returns a declared source as its folders under Tables/ spell
// it: Spark resolves names whatever their case, and OneLake paths do not. A
// name that matches no folder is kept as written.
func (a *API) sourceSpelling(lid, name string) string {
	dir := "Tables"
	var found []string
	for _, part := range strings.Split(name, ".") {
		children, err := a.Store.ListOneLakePaths(lid, dir, false)
		if err != nil {
			return name
		}
		match := ""
		for _, c := range children {
			base := path.Base(c.RelPath)
			if base == part {
				match = base
				break
			}
			if strings.EqualFold(base, part) {
				match = base
			}
		}
		if match == "" {
			return name
		}
		dir, found = path.Join(dir, match), append(found, match)
	}
	return strings.Join(found, ".")
}

func sqlOK() map[string]any {
	return map[string]any{"status": "ok", "execution_count": 0, "data": map[string]any{}}
}

func sqlError(name string, err error) map[string]any {
	return map[string]any{"status": "error", "ename": name, "evalue": err.Error(), "traceback": []string{}}
}

// mlvPropertiesResult is SHOW TBLPROPERTIES in the shape the agent returns a
// Spark result set.
func mlvPropertiesResult(v *store.MaterializedLakeView, key string) map[string]any {
	keys := make([]string, 0, len(v.Properties))
	for k := range v.Properties {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if key != "" {
		keys = slices.DeleteFunc(keys, func(k string) bool { return k != key })
	}
	rows := [][]any{}
	for _, k := range keys {
		rows = append(rows, []any{k, v.Properties[k]})
	}
	field := func(name string) map[string]any {
		return map[string]any{"name": name, "type": "string", "nullable": false, "metadata": map[string]any{}}
	}
	return map[string]any{"status": "ok", "execution_count": 0, "data": map[string]any{
		"application/json": map[string]any{
			"schema": map[string]any{"type": "struct", "fields": []any{field("key"), field("value")}},
			"data":   rows,
		}}}
}
