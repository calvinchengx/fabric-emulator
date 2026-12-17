package tsql

import "strings"

// checkSystemUserMix rejects one statement that touches both a system view
// (sys.*, INFORMATION_SCHEMA.*) and a user table. Microsoft lists "Queries
// targeting system and user tables" as unsupported and says no more; the
// sidecar, being one SQL Server, joins the two happily.
//
// READING THE SENTENCE IS AN INTERPRETATION. It is taken as "both in one
// statement": a join, a subquery, a UNION, or a CTAS, SELECT … INTO or INSERT
// that fills a user table from the catalog. A query over the catalog alone, or
// over user tables alone, is ordinary.
//
// Statements are split at semicolons, which T-SQL does not require. A piece
// that may hold two statements is not judged, so that a catalog read followed
// by an unterminated query is never refused. For the same reason nothing led by
// IF, DECLARE, SET and the like is judged, and temp tables and table variables
// count as neither side.
func checkSystemUserMix(sig []Token) error {
	return mixIn(sig, 0)
}

// mixIn walks a batch statement by statement; level bounds EXEC('…'), which is
// how dbt-fabric sends a CTAS.
func mixIn(sig []Token, level int) error {
	for len(sig) > 0 {
		stmt, rest := splitStatement(sig)
		sig = rest
		if inner, ok := execLiteral(stmt); ok && level == 0 {
			if err := mixIn(inner, level+1); err != nil {
				return err
			}
			continue
		}
		if !oneStatement(stmt) {
			continue
		}
		if system, user := tablesTouched(stmt); system && user {
			return &UnsupportedError{"system-user-tables",
				"a query cannot target both system views and user tables"}
		}
	}
	return nil
}

// execLiteral returns the statements inside EXEC('…').
func execLiteral(stmt []Token) ([]Token, bool) {
	if len(stmt) != 4 || (!wordIs(stmt[0], "exec") && !wordIs(stmt[0], "execute")) ||
		!punctIs(stmt[1], "(") || stmt[2].Kind != String || !punctIs(stmt[3], ")") {
		return nil, false
	}
	// A String token is quoted by construction; an unquote that failed would
	// leave inner empty, which holds no statement.
	inner, _, _ := unquoteSQLString(stmt[2].Text)
	toks, err := Tokenize(inner)
	if err != nil {
		return nil, false
	}
	return significant(toks), true
}

// newStatementWords are words that, outside parentheses, start a statement.
var newStatementWords = map[string]bool{
	"select": true, "insert": true, "update": true, "delete": true, "merge": true,
	"declare": true, "if": true, "while": true, "exec": true, "execute": true,
	"create": true, "alter": true, "drop": true, "truncate": true, "use": true,
	"print": true, "return": true,
}

// oneStatement reports whether stmt is a query or a write of a shape this check
// reads, holding nothing that could be a second, unterminated statement.
func oneStatement(stmt []Token) bool {
	if len(stmt) == 0 || stmt[0].Kind != Word {
		return false
	}
	lead := strings.ToLower(stmt[0].Text)
	switch lead {
	case "select", "with", "insert", "update", "delete", "merge":
	case "create", "alter":
		if !containsSeq(stmt, "table") && !containsSeq(stmt, "view") {
			return false
		}
	default:
		return false
	}
	// How many SELECTs the statement itself owns: none beyond the first word
	// for a SELECT, one as the body or verb of the rest, none for UPDATE and
	// DELETE. A set operator brings its own.
	selects := 0
	if lead == "insert" || lead == "with" || lead == "create" || lead == "alter" {
		selects = 1
	}
	verbs := 0
	if lead == "with" {
		verbs = 1 // WITH … INSERT/UPDATE/DELETE
	}
	depth := 0
	for i := 1; i < len(stmt); i++ {
		t := stmt[i]
		if punctIs(t, "(") {
			depth++
		}
		if punctIs(t, ")") {
			depth--
		}
		if depth > 0 || t.Kind != Word {
			continue
		}
		w := strings.ToLower(t.Text)
		if !newStatementWords[w] {
			continue
		}
		prev := stmt[i-1]
		switch {
		case w == "select" && (wordIs(prev, "union") || wordIs(prev, "all") ||
			wordIs(prev, "except") || wordIs(prev, "intersect")):
		case w == "select" && selects > 0:
			selects--
		case w == "alter" && wordIs(prev, "or"):
		case lead == "merge" && wordIs(prev, "then"):
		case verbs > 0 && (w == "insert" || w == "update" || w == "delete"):
			verbs--
			if w == "insert" {
				selects = 1
			}
		default:
			return false
		}
	}
	return true
}

// tablesTouched reports whether the statement names a system view and whether
// it names a user table, as a source or as the target of a write. A view's own
// name is neither: defining one reads nothing into a table.
func tablesTouched(stmt []Token) (system, user bool) {
	cte := map[string]bool{}
	for i := range stmt {
		if wordIs(stmt[i], "with") {
			collectCTENames(stmt[i:], cte)
		}
	}
	see := func(name []string) {
		switch {
		case systemObject(name):
			system = true
		case tempObject(name), len(name) == 1 && cte[strings.ToLower(name[0])]:
		default:
			user = true
		}
	}

	// The FROM of DELETE [TOP (n)] FROM x names the target, which may be an
	// alias of a table in a second FROM. classify resolves it below.
	targetFrom := -1
	for i := range stmt {
		if wordIs(stmt[i], "delete") {
			if j := skipTop(stmt, i+1); j < len(stmt) && wordIs(stmt[j], "from") {
				targetFrom = j
			}
		}
	}

	// FROM inside a function call — TRIM(' ' FROM name) — names a column, so a
	// FROM counts only at the top or inside parentheses that hold a SELECT.
	query := []bool{true}
	for i := 0; i < len(stmt); i++ {
		t := stmt[i]
		switch {
		case punctIs(t, "("):
			query = append(query, false)
		case punctIs(t, ")") && len(query) > 1:
			query = query[:len(query)-1]
		case wordIs(t, "select"):
			query[len(query)-1] = true
		}
		source := wordIs(t, "from") || wordIs(t, "join") ||
			(wordIs(t, "using") && wordIs(stmt[0], "merge"))
		if !source || i == targetFrom || !query[len(query)-1] || (i > 0 && wordIs(stmt[i-1], "distinct")) {
			continue
		}
		// One name, or a comma-separated list of them.
		for j := i + 1; ; {
			name, k, ok := scanNameParts(stmt, j)
			if !ok || (k < len(stmt) && punctIs(stmt[k], "(")) {
				break // a derived table or a table-valued function
			}
			see(name)
			_, k = scanOptionalAlias(stmt, k)
			if k = skipTableHint(stmt, k); k >= len(stmt) || !punctIs(stmt[k], ",") {
				break
			}
			j = k + 1
		}
	}

	switch {
	case startsWith(stmt, "create", "view"), startsWith(stmt, "create", "or"), startsWith(stmt, "alter", "view"):
	case startsWith(stmt, "select"):
		for _, f := range selectIntoFlow(stmt) {
			see(f.Target)
		}
	default:
		for _, f := range classify(stmt, 1) {
			see(f.Target)
		}
	}
	return system, user
}
