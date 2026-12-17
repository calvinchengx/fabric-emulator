package tsql

import (
	"errors"
	"strings"
	"testing"
)

func TestCheckStrictSystemAndUserTables(t *testing.T) {
	refused := map[string]string{
		"join":                 "select c.name from dbo.customer c join sys.tables t on t.name = c.name",
		"comma join":           "select 1 x from sys.tables s, dbo.customer",
		"comma join with hint": "select 1 x from sys.tables s with (nolock), dbo.customer c",
		"three part names":     "select 1 x from db.sys.tables s join db.dbo.t u on 1 = 1",
		"information schema":   "select * from INFORMATION_SCHEMA.TABLES i join t on t.n = i.TABLE_NAME",
		"bracketed":            "select * from [sys].[tables] s join [dbo].[t] t on 1 = 1",
		"subquery":             "select * from dbo.t where n in (select name from sys.tables)",
		"derived table":        "select * from (select name from sys.tables) x join dbo.t t on t.n = x.name",
		"union":                "select name from sys.tables union all select n from dbo.t",
		"cte over catalog":     "with s as (select name from sys.tables) select * from s join dbo.t t on t.n = s.name",
		"cte then insert":      "with s as (select name from sys.tables) insert into dbo.t select name from s",
		"ctas":                 "create table dbo.cols as select name from sys.all_columns",
		"insert":               "insert into dbo.cols (name) select name from sys.all_columns",
		"select into":          "select name into dbo.cols from sys.all_columns",
		"update":               "update dbo.t set n = s.name from dbo.t join sys.tables s on 1 = 1",
		"update by alias":      "update a set n = s.name from dbo.t a join sys.tables s on 1 = 1",
		"delete":               "delete from dbo.t where n in (select name from sys.tables)",
		"merge":                "merge into dbo.t as a using sys.tables as s on a.n = s.name when matched then update set n = s.name;",
		"view":                 "create view dbo.v as select * from sys.tables s join dbo.t t on 1 = 1",
		"create or alter view": "create or alter view dbo.v as select * from sys.tables s join dbo.t t on 1 = 1",
		"after a statement":    "use [wh]; select * from sys.tables s join dbo.t t on 1 = 1",
		"delete from alias":    "delete from a from dbo.t a join sys.tables s on s.name = a.n",
		"delete top":           "delete top (1) from dbo.t where n in (select name from sys.tables)",
		"omitted schema":       "select * from wh..t join sys.tables s on 1 = 1",
		"catalog, no schema":   "select * from dbo.t join master..sys.objects o on 1 = 1",
		"dbt's EXEC":           "/* {\"app\": \"dbt\"} */ USE [wh]; EXEC('create table dbo.c as select name from sys.columns');",
	}
	for name, sql := range refused {
		var ue *UnsupportedError
		if err := CheckStrict(sql); !errors.As(err, &ue) || ue.Feature != "system-user-tables" {
			t.Errorf("%s: CheckStrict(%q) = %v, want system-user-tables", name, sql, err)
		}
	}

	allowed := map[string]string{
		"catalog only":           "select * from sys.tables t join sys.schemas s on s.schema_id = t.schema_id",
		"dbt's relation listing": "with base as (select name from sys.tables union all select name from sys.views) select * from base",
		"user tables only":       "select * from dbo.a join dbo.b on a.n = b.n",
		"column named sys":       "select sys.n from dbo.t as sys",
		"literal":                "select 'join sys.tables' as s from dbo.t",
		"comment":                "select n from dbo.t -- join sys.tables",
		"trim FROM a column":     "select trim(' ' from name) from sys.tables",
		"is distinct from":       "select name from sys.tables where name is distinct from type_desc",
		"table function":         "select * from sys.tables s cross apply string_split(s.name, '_') p",
		"temp target":            "select name into #t from sys.tables",
		"insert into temp":       "insert into #t select name from sys.tables",
		"update of a temp":       "update a set n = s.name from #t a join sys.tables s on 1 = 1",
		"view over catalog":      "create view dbo.v as select * from sys.tables",
		"two statements":         "select * from sys.tables; select * from dbo.t",
		"no semicolon":           "select * from sys.tables select * from dbo.t",
		"no semicolon, write":    "select * from sys.tables drop table dbo.t",
		"insert then select":     "insert into dbo.t select 1 select * from sys.tables",
		"guarded create":         "if not exists (select * from sys.tables where name = 't') create table dbo.t (n int)",
		"guard then read":        "if exists (select * from sys.tables) select * from dbo.t",
		"not a table statement":  "create procedure dbo.p as select * from sys.tables join dbo.t on 1 = 1",
		"exec of a procedure":    "exec sp_rename 'dbo.a', 'b'",
		"exec of a variable":     "exec(@sql)",
		"exec unreadable inner":  "exec('select [')",
		"nested exec":            "exec('exec(''select * from sys.tables join dbo.t on 1 = 1'')')",
		"delete from temp alias": "delete from a from #t a join sys.tables s on 1 = 1",
		"delete top temp alias":  "delete top (1) from a from #t a join sys.tables s on 1 = 1",
		"tempdb temp table":      "select * from tempdb..#t t join sys.tables s on s.name = t.n",
		"bracketed tempdb temp":  "select * from [tempdb]..[#t] join sys.tables s on 1 = 1",
		"empty":                  ";",
	}
	for name, sql := range allowed {
		var ue *UnsupportedError
		if err := CheckStrict(sql); errors.As(err, &ue) && ue.Feature == "system-user-tables" {
			t.Errorf("%s: CheckStrict(%q) = %v, want it allowed", name, sql, err)
		}
	}
}

// `db..table` omits the schema. The name is still three parts, so the object is
// read as the table and not the database.
func TestScanNamePartsOmittedSchema(t *testing.T) {
	for sql, want := range map[string]string{
		"wh..t":   "wh||t",
		"srv...t": "srv|||t",
		"a.b.c":   "a|b|c",
		"a.":      "a",
		"a..":     "a",
		"a.(":     "a",
	} {
		toks, err := Tokenize(sql)
		if err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		parts, _, ok := scanNameParts(significant(toks), 0)
		if got := strings.Join(parts, "|"); !ok || got != want {
			t.Errorf("scanNameParts(%q) = %q, %v, want %q", sql, got, ok, want)
		}
	}
	flows := DataFlows("insert into wh..t select n from lake..src")
	if len(flows) != 1 || strings.Join(flows[0].Target, "|") != "wh||t" ||
		len(flows[0].Sources) != 1 || strings.Join(flows[0].Sources[0], "|") != "lake||src" {
		t.Errorf("flows = %+v", flows)
	}
}
