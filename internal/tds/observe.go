package tds

// Warehouse write observation (docs/31-flow-observability.md).
//
// The TDS front already parses every statement for dialect adaptation, so it
// can also say what a statement moved: this file reports the statement text of
// a write the engine ACCEPTED, and the caller (internal/server) turns that into
// lineage. Gold is built by dbt over TDS, so without this the flow graph stops
// at silver — the warehouse half of a medallion moves bytes the emulator can
// see but was not recording.
//
// Two rules keep this an observation rather than a guess:
//
//   - the statement is the one the client actually sent (post-dialect-fix, so
//     it is also the one the engine ran);
//   - it is reported only when the engine's response carries no error and the
//     response is one this file fully understands. A statement that failed, or
//     whose outcome cannot be read, produces nothing. Recording an edge for a
//     movement that never happened is the one failure mode worth being
//     conservative about.

import (
	"encoding/binary"
	"strings"

	"github.com/calvinchengx/fabric-emulator/internal/tsql"
)

// Observer is notified of the data movements a statement performed, once the
// backend has accepted it. database is the resolved backend database (a Fabric
// item id — see server.warehouseRoute).
//
// It receives parsed flows rather than SQL so the statement is parsed exactly
// once, here, where the token stream is already in hand.
//
// It is called synchronously on the session goroutine, after the response has
// already been forwarded to the client, so a slow observer delays only the next
// statement on that one connection and never the client's result.
type Observer func(database string, flows []tsql.Flow)

// TDS response token types this file needs to size or recognise.
const (
	tokError      byte = 0xAA
	tokInfo       byte = 0xAB
	tokEnvChange  byte = 0xE3
	tokReturnStat byte = 0x79
	tokOrder      byte = 0xA9
	tokDone       byte = 0xFD
	tokDoneProc   byte = 0xFE
	tokDoneInProc byte = 0xFF
)

// accepted reports whether a response stream says the batch succeeded.
//
// understood is false when the walk meets a token it cannot size (a result set,
// most often) — the outcome is then unknown, and unknown is not success.
func accepted(data []byte) (ok bool, understood bool) {
	for i := 0; i < len(data); {
		switch data[i] {
		case tokError:
			return false, true // the engine rejected it; nothing moved
		case tokInfo, tokEnvChange, tokOrder:
			if i+3 > len(data) {
				return false, false
			}
			i += 3 + int(binary.LittleEndian.Uint16(data[i+1:]))
		case tokReturnStat:
			i += 5 // token + 4-byte value
		case tokDone, tokDoneProc, tokDoneInProc:
			// Status(2) CurCmd(2) DoneRowCount(8).
			if i+13 > len(data) {
				return false, false
			}
			// The error bit (0x0002) is the other way a failure is reported.
			if binary.LittleEndian.Uint16(data[i+1:])&0x0002 != 0 {
				return false, true
			}
			i += 13
		default:
			// A token this file cannot size — a result set, say. The rest of the
			// stream is unreadable from here, so the outcome is unknown.
			return false, false
		}
	}
	return true, true
}

// A write inside a transaction is not reported until the transaction commits,
// and never if it rolls back. Beyond being untrue until then, reporting it
// early deadlocks: the observer reads the written table on another connection,
// which waits on the session's uncommitted locks, while the COMMIT that would
// release them waits behind the observer on this goroutine. SQL Server sees
// only one side of that wait and cannot break it.

// sessionObserver holds one session's writes while its transaction is open.
type sessionObserver struct {
	obs      Observer
	database string
	inTx     bool
	pending  []tsql.Flow
}

// reset forgets the open transaction when the request carried a full reset: the
// engine rolled it back before running the request, so none of it happened.
func (s *sessionObserver) reset(status byte) {
	if status&statusReset != 0 {
		s.inTx, s.pending = false, nil
	}
}

// after is called with each request the backend answered, and the answer.
func (s *sessionObserver) after(typ byte, payload, response []byte) {
	if s.obs == nil || s.database == "" {
		return
	}
	flows := batchFlows(typ, payload, response)
	switch lastTransactionChange(response) {
	case envBeginTran:
		s.inTx = true
	case envCommitTran:
		s.inTx = false
	case envRollbackTran:
		s.inTx, s.pending, flows = false, nil, nil
	}
	s.pending = append(s.pending, flows...)
	if s.inTx || len(s.pending) == 0 {
		return
	}
	flows, s.pending = s.pending, nil
	s.obs(s.database, flows)
}

// ENVCHANGE types for a transaction's start and end (MS-TDS 2.2.7.9).
const (
	envBeginTran    byte = 8
	envCommitTran   byte = 9
	envRollbackTran byte = 10
)

// lastTransactionChange is the last transaction start or end a response
// reports, or 0 for none. SQL Server sends these for the outermost transaction
// only, whether it was driven by T-SQL or by a transaction manager request.
//
// It searches for the token's bytes instead of walking the stream, because a
// response that carries rows cannot be walked and a missed COMMIT would hold a
// session's writes for ever. The token is fixed: length 11, then the type, then
// an 8-byte transaction id as the new value (begin) or the old one.
func lastTransactionChange(data []byte) byte {
	var last byte
	for i := 0; i+14 <= len(data); i++ {
		if data[i] != tokEnvChange || data[i+1] != 11 || data[i+2] != 0 {
			continue
		}
		switch typ := data[i+3]; {
		case typ == envBeginTran && data[i+4] == 8 && data[i+13] == 0,
			(typ == envCommitTran || typ == envRollbackTran) && data[i+4] == 0 && data[i+5] == 8:
			last = typ
			i += 13
		}
	}
	return last
}

// batchFlows is the movements of a statement the backend accepted.
func batchFlows(typ byte, payload, response []byte) []tsql.Flow {
	var moving []string
	for _, sql := range statementTexts(typ, payload) {
		if mightMove(sql) {
			moving = append(moving, sql)
		}
	}
	if len(moving) == 0 {
		return nil
	}
	if ok, understood := accepted(response); !ok || !understood {
		return nil
	}
	var flows []tsql.Flow
	for _, sql := range moving {
		flows = append(flows, tsql.DataFlows(sql)...)
	}
	return flows
}

// mightMove is the cheap prefilter that keeps the tokenizer off the hot path:
// an ordinary SELECT is the overwhelming majority of statements on this wire
// and moves nothing.
//
// SELECT and WITH are not simply excluded, because SELECT … INTO *is* a write —
// it is what the CTAS rewrite emits, so excluding it would drop precisely the
// statements this file exists to see. They are admitted only when the text
// contains "into" at all, which is a substring test rather than a parse.
//
// What the leading keyword IS, though, has to be found rather than assumed.
// Measured against dbt-fabric, every statement it sends arrives as
//
//	/* {"app": "dbt", …} */
//	USE [<database>];
//	EXEC('CREATE TABLE … AS SELECT …');
//
// so "the first keyword" was `/*` or `USE`, neither of which is a write, and
// the entire warehouse build was filtered out before it could be parsed. The
// tokenizer downstream splits the batch and handles each statement; this
// prefilter simply has to look past the preamble to find the one that matters.
func mightMove(sql string) bool {
	for range 8 { // bounded: a preamble, not an arbitrary script
		switch leadingKeyword(sql) {
		case "CREATE", "INSERT", "UPDATE", "DELETE", "TRUNCATE", "MERGE", "DROP", "ALTER", "EXEC", "EXECUTE", "SP_RENAME":
			return true
		case "SELECT", "WITH":
			return strings.Contains(strings.ToLower(sql), "into")
		case "USE", "SET", "DECLARE":
			// A preamble statement: skip it and judge what follows.
			_, rest, found := strings.Cut(sql, ";")
			if !found {
				return false
			}
			sql = rest
		default:
			return false
		}
	}
	return false
}

// leadingKeyword returns the upper-cased first SQL word, skipping whitespace
// and both comment forms. firstKeyword (server.go) skips only `--`, which is
// enough for the read-only guard it serves and not enough here: dbt opens every
// statement with a `/* … */` metadata comment.
func leadingKeyword(sql string) string {
	for {
		sql = strings.TrimLeft(sql, " \t\r\n")
		switch {
		case strings.HasPrefix(sql, "--"):
			_, rest, found := strings.Cut(sql, "\n")
			if !found {
				return ""
			}
			sql = rest
		case strings.HasPrefix(sql, "/*"):
			_, rest, found := strings.Cut(sql[2:], "*/")
			if !found {
				return ""
			}
			sql = rest
		default:
			end := strings.IndexFunc(sql, func(r rune) bool {
				return r != '_' && r != '@' && r != '#' &&
					(r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9')
			})
			if end < 0 {
				end = len(sql)
			}
			return strings.ToUpper(sql[:end])
		}
	}
}

// statementTexts pulls the candidate SQL out of whichever message shape carries
// it: a plain batch, or the text parameters of the sp_executesql/sp_prepexec
// family the ODBC driver prefers (the same procs dialectFix rewrites through).
//
// EVERY text parameter is returned, not the first. sp_prepexec's parameter
// order is (@handle, @params, @stmt), so "the first text parameter" is the
// parameter DECLARATION — `@P1 int` — and taking it meant dbt's entire
// warehouse build went unobserved while a plain batch through the same front
// worked fine. dialectFix already iterates for exactly this reason.
func statementTexts(typ byte, data []byte) []string {
	switch typ {
	case PktSQLBatch:
		if q := sqlBatchQuery(data); q != "" {
			return []string{q}
		}
	case PktRPC:
		proc, _ := rpcProc(data)
		if !procsCarryingSQL[proc] {
			return nil
		}
		req, err := parseRPC(data)
		if err != nil {
			return nil
		}
		var out []string
		for _, p := range req.params {
			if p.isText && p.text != "" {
				out = append(out, p.text)
			}
		}
		return out
	}
	return nil
}
