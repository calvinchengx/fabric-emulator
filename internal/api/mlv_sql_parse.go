package api

// The Spark SQL statements Fabric defines materialized lake views with, as
// "Spark SQL reference for materialized lake views"
// (learn.microsoft.com/fabric/data-engineering/materialized-lake-views/create-materialized-lake-view,
// ms.date 2026-09-30) documents them and issue #762 reports them accepted by a
// real tenant. A clause that page describes and the emulator does not model is
// refused by name; a spelling it does not describe is not accepted.

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/calvinchengx/fabric-emulator/internal/store"
)

const (
	mlvCreate         = "create"
	mlvDrop           = "drop"
	mlvRefresh        = "refresh"
	mlvShowProperties = "show-tblproperties"
	mlvRename         = "rename"
)

// mlvStatement is one parsed statement. Name parts are lower-cased, as Fabric
// stores them.
type mlvStatement struct {
	verb          string
	workspace     string // "" unless four parts were written
	lakehouse     string // "" unless three or four parts were written
	name          string // "view" or "schema.view"
	orReplace     bool
	ifNotExists   bool
	constraints   []store.MLVConstraint
	partitionedBy []string
	comment       string
	properties    map[string]string
	propertyKey   string // SHOW TBLPROPERTIES name ('key')
	newName       string // ALTER … RENAME TO, in the old name's schema if unqualified
	query         string
}

type sqlTok struct {
	kind       byte // 'w' word, 'q' `identifier`, 's' string, 'p' punctuation
	text       string
	start, end int
}

// sqlTokens splits Spark SQL far enough to read a statement's head. Comments
// are dropped; an unterminated literal or comment runs to the end.
func sqlTokens(src string) []sqlTok {
	var out []sqlTok
	word := func(c byte) bool {
		return c == '_' || c >= 0x80 || ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z') || ('0' <= c && c <= '9')
	}
	for i := 0; i < len(src); {
		c, start := src[i], i
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			i++
		case strings.HasPrefix(src[i:], "--"):
			for i < len(src) && src[i] != '\n' {
				i++
			}
		case strings.HasPrefix(src[i:], "/*"):
			if n := strings.Index(src[i+2:], "*/"); n >= 0 {
				i += n + 4
			} else {
				i = len(src)
			}
		case c == '\'' || c == '"' || c == '`':
			var b strings.Builder
			for i++; i < len(src); i++ {
				if src[i] == '\\' && c != '`' && i+1 < len(src) {
					i++
				} else if src[i] == c {
					if i+1 >= len(src) || src[i+1] != c {
						i++
						break
					}
					i++
				}
				b.WriteByte(src[i])
			}
			kind := byte('s')
			if c == '`' {
				kind = 'q'
			}
			out = append(out, sqlTok{kind, b.String(), start, i})
		case word(c):
			for i < len(src) && word(src[i]) {
				i++
			}
			out = append(out, sqlTok{'w', src[start:i], start, i})
		default:
			i++
			out = append(out, sqlTok{'p', src[start:i], start, i})
		}
	}
	return out
}

// sqlCursor reads tokens in order.
type sqlCursor struct {
	src  string
	toks []sqlTok
	i    int
}

// words consumes the given keywords if all of them come next.
func (c *sqlCursor) words(ws ...string) bool {
	for n, w := range ws {
		j := c.i + n
		if j >= len(c.toks) || c.toks[j].kind != 'w' || !strings.EqualFold(c.toks[j].text, w) {
			return false
		}
	}
	c.i += len(ws)
	return true
}

func (c *sqlCursor) punct(p string) bool {
	if c.i < len(c.toks) && c.toks[c.i].kind == 'p' && c.toks[c.i].text == p {
		c.i++
		return true
	}
	return false
}

// next returns the next token when it is one of the kinds.
func (c *sqlCursor) next(kinds string) (sqlTok, bool) {
	if c.i >= len(c.toks) || !strings.Contains(kinds, string(c.toks[c.i].kind)) {
		return sqlTok{}, false
	}
	c.i++
	return c.toks[c.i-1], true
}

// ended reports whether only semicolons remain.
func (c *sqlCursor) ended() bool {
	for c.punct(";") {
	}
	return c.i >= len(c.toks)
}

var mlvIdent = regexp.MustCompile(`^[A-Za-z0-9_]+$`)

// viewName reads [[workspace.]lakehouse.][schema.]view. The schema and view
// become folders under Tables/, so they are held to identifier characters.
func (c *sqlCursor) viewName(st *mlvStatement) error {
	var parts []string
	for {
		t, ok := c.next("wq")
		if !ok {
			return errors.New("expected a view name")
		}
		parts = append(parts, t.text)
		if !c.punct(".") {
			break
		}
	}
	if len(parts) > 4 {
		return errors.New("a view name has at most four parts: workspace.lakehouse.schema.view")
	}
	if len(parts) == 4 {
		st.workspace, parts = parts[0], parts[1:]
	}
	if len(parts) == 3 {
		st.lakehouse, parts = parts[0], parts[1:]
	}
	for _, p := range parts {
		if !mlvIdent.MatchString(p) {
			return fmt.Errorf("%q is not a schema or view name: use letters, digits and _", p)
		}
	}
	if len(parts) == 2 && parts[0] == strings.ToUpper(parts[0]) && parts[0] != strings.ToLower(parts[0]) {
		return fmt.Errorf("all-uppercase schema names such as %q are not supported", parts[0])
	}
	st.name = strings.ToLower(strings.Join(parts, "."))
	return nil
}

// group consumes a parenthesised group and returns the source text inside it.
func (c *sqlCursor) group() (string, bool) {
	if !c.punct("(") {
		return "", false
	}
	from, depth := c.toks[c.i-1].end, 1
	for ; c.i < len(c.toks); c.i++ {
		if t := c.toks[c.i]; t.kind == 'p' && t.text == "(" {
			depth++
		} else if t.kind == 'p' && t.text == ")" {
			if depth--; depth == 0 {
				c.i++
				return c.src[from:t.start], true
			}
		}
	}
	return "", false
}

// parseMLVStatement returns nil, nil for any statement that is not about a
// materialized lake view, which the engine then runs unchanged.
func parseMLVStatement(code string) (*mlvStatement, error) {
	c := &sqlCursor{src: code, toks: sqlTokens(code)}
	st := &mlvStatement{}
	switch {
	case c.words("create", "materialized", "lake", "view"):
		st.verb = mlvCreate
	case c.words("create", "or", "replace", "materialized", "lake", "view"):
		st.verb, st.orReplace = mlvCreate, true
	case c.words("drop", "materialized", "lake", "view"):
		st.verb = mlvDrop
	case c.words("refresh", "materialized", "lake", "view"):
		st.verb = mlvRefresh
	case c.words("show", "tblproperties"):
		st.verb = mlvShowProperties
	case c.words("alter", "materialized", "lake", "view"):
		st.verb = mlvRename
	case c.words("show", "materialized", "lake"), c.words("show", "create", "materialized", "lake"):
		return nil, errors.New("the emulator does not model this materialized lake view statement; " +
			"it models CREATE, DROP, REFRESH … FULL, ALTER … RENAME TO and SHOW TBLPROPERTIES")
	default:
		return nil, nil
	}

	if st.verb == mlvCreate && c.words("if", "not", "exists") {
		if st.orReplace {
			return nil, errors.New("OR REPLACE and IF NOT EXISTS cannot be combined")
		}
		st.ifNotExists = true
	}
	if err := c.viewName(st); err != nil {
		// SHOW TBLPROPERTIES of something that is no view name is the engine's.
		if st.verb == mlvShowProperties {
			return nil, nil
		}
		return nil, err
	}

	switch st.verb {
	case mlvDrop:
		if !c.ended() {
			return nil, errors.New("expected DROP MATERIALIZED LAKE VIEW name")
		}
	case mlvRefresh:
		if !c.words("full") || !c.ended() {
			return nil, errors.New("expected REFRESH MATERIALIZED LAKE VIEW name FULL")
		}
	case mlvRename:
		if err := c.renameTo(st); err != nil {
			return nil, err
		}
	case mlvShowProperties:
		if _, ok := c.group(); ok {
			key := c.toks[c.i-2]
			st.propertyKey = key.text
		}
		if !c.ended() {
			return nil, nil
		}
	case mlvCreate:
		if err := c.createClauses(st); err != nil {
			return nil, err
		}
	}
	return st, nil
}

// renameTo reads RENAME TO name, the one change the reference page gives ALTER.
// Whether it may move a view to another schema the page does not say, so that
// is refused.
func (c *sqlCursor) renameTo(st *mlvStatement) error {
	bad := errors.New("expected ALTER MATERIALIZED LAKE VIEW name RENAME TO new_name")
	if !c.words("rename", "to") {
		return bad
	}
	to := &mlvStatement{}
	if err := c.viewName(to); err != nil {
		return err
	}
	if !c.ended() {
		return bad
	}
	if to.workspace != "" && !strings.EqualFold(to.workspace, st.workspace) ||
		to.lakehouse != "" && !strings.EqualFold(to.lakehouse, st.lakehouse) {
		return errors.New("a rename cannot move a view to another lakehouse")
	}
	st.newName = to.name
	schema, _, qualified := strings.Cut(st.name, ".")
	switch newSchema, _, newQualified := strings.Cut(to.name, "."); {
	case !newQualified && qualified:
		st.newName = schema + "." + to.name
	case newQualified && (!qualified || newSchema != schema):
		return errors.New("renaming a view into another schema is not modelled")
	}
	return nil
}

// createClauses reads what follows the name, in the documented order.
func (c *sqlCursor) createClauses(st *mlvStatement) error {
	if c.punct("(") {
		if err := c.constraints(st); err != nil {
			return err
		}
	}
	if c.punct("(") || c.words("refresh_hint") {
		return errors.New("REFRESH_HINT is not modelled")
	}
	if c.words("using") {
		return errors.New("file ingestion (USING … OPTIONS) is not modelled")
	}
	if c.words("partitioned", "by") {
		if !c.punct("(") {
			return errors.New("expected PARTITIONED BY (column, …)")
		}
		for {
			t, ok := c.next("wq")
			if !ok {
				return errors.New("expected a partition column")
			}
			st.partitionedBy = append(st.partitionedBy, t.text)
			if !c.punct(",") {
				break
			}
		}
		if !c.punct(")") {
			return errors.New("expected ) after the partition columns")
		}
	}
	if c.words("comment") {
		t, ok := c.next("s")
		if !ok {
			return errors.New("expected COMMENT 'text'")
		}
		st.comment = t.text
	}
	if c.words("tblproperties") {
		if err := c.tblProperties(st); err != nil {
			return err
		}
	}
	if !c.words("as") || c.i >= len(c.toks) {
		return errors.New("expected AS followed by a query")
	}
	st.query = strings.TrimRight(c.src[c.toks[c.i].start:], "; \t\r\n")
	return nil
}

// constraints reads CONSTRAINT n CHECK (expr) [ON MISMATCH DROP|FAIL], …)
// after the opening parenthesis.
func (c *sqlCursor) constraints(st *mlvStatement) error {
	if c.words("refresh_hint") {
		return errors.New("REFRESH_HINT is not modelled")
	}
	for {
		if !c.words("constraint") {
			return errors.New("expected CONSTRAINT")
		}
		name, ok := c.next("wq")
		if !ok || !c.words("check") {
			return errors.New("expected CONSTRAINT name CHECK (condition)")
		}
		cond, ok := c.group()
		if !ok || strings.TrimSpace(cond) == "" {
			return fmt.Errorf("constraint %s: expected CHECK (condition)", name.text)
		}
		k := store.MLVConstraint{Name: name.text, Check: strings.TrimSpace(cond), OnMismatch: "FAIL"}
		if c.words("on", "mismatch") {
			switch {
			case c.words("drop"):
				k.OnMismatch = "DROP"
			case c.words("fail"):
			default:
				return fmt.Errorf("constraint %s: ON MISMATCH takes DROP or FAIL", k.Name)
			}
		}
		st.constraints = append(st.constraints, k)
		if !c.punct(",") {
			break
		}
	}
	if !c.punct(")") {
		return errors.New("expected ) after the constraints")
	}
	return nil
}

// tblProperties reads (key = value, …), either side quoted or not.
func (c *sqlCursor) tblProperties(st *mlvStatement) error {
	bad := errors.New("expected TBLPROPERTIES (key = value, …)")
	if !c.punct("(") {
		return bad
	}
	st.properties = map[string]string{}
	for {
		t, ok := c.next("ws")
		if !ok {
			return bad
		}
		key := t.text
		for t.kind == 'w' && (c.punct(".") || c.punct("-")) {
			sep := c.toks[c.i-1].text
			part, ok := c.next("w")
			if !ok {
				return bad
			}
			key += sep + part.text
		}
		if !c.punct("=") {
			return bad
		}
		v, ok := c.next("ws")
		if !ok {
			return bad
		}
		st.properties[key] = v.text
		if !c.punct(",") {
			break
		}
	}
	if !c.punct(")") {
		return bad
	}
	return nil
}
