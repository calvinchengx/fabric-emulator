package tds

import (
	"net"

	"github.com/calvinchengx/fabric-emulator/internal/tsql"
)

// spliceSession byte-forwards a client's post-login TDS session to an
// already-authenticated backend connection, one request/response at a time. TDS
// without MARS is strictly request→response on a single session, so a
// synchronous loop — read a full client message, forward it, read the full
// backend response, forward it back — is faithful and keeps a single writer on
// each side (no interleaving). The backend (a real SQL Server) generates every
// response token itself: transactions, type-info metadata, native column types.
//
// The only interception is the read-only guard: on a read-only surface (a
// lakehouse SQL analytics endpoint, or a Viewer) a write SQL batch is answered
// with an error and never forwarded, so the reflected mirror can't be mutated.
// A client's reset bit (packet.go) is carried onto the next request the engine
// sees, so a pooled connection is wiped as it would be without the splice.
//
// observe, when set, is told about each write the backend accepted, so the
// warehouse half of a data flow is recorded (see observe.go). It is called
// after the client already has its response, so watching cannot slow a query,
// and only once the write is committed.
func spliceSession(client, backend net.Conn, refuse func(string) string, strict bool, obs Observer, database string, timeTravel tsql.TimeTravelResolver) error {
	observer := sessionObserver{obs: obs, database: database}
	var reset byte // asked for by the client, not yet passed to the engine
	for {
		typ, status, data, err := readMessageBounded(client, maxMessageBytes.Load())
		if err != nil {
			return nil // client closed the connection
		}
		traceRequest(typ, data)
		reset |= status & (statusReset | statusResetKeepTran)
		if typ == PktSQLBatch {
			if msg := refusal(refuse, sqlBatchQuery(data)); msg != "" {
				if err := WriteMessage(client, PktTabular, readOnlyReject(msg)); err != nil {
					return err
				}
				continue
			}
		}
		// Adapt the statement's dialect where Fabric and the sidecar disagree:
		// a nested CTE is flattened, anything Fabric itself refuses is rejected
		// here rather than executed (docs/29-tsql-parity.md).
		fixed, reject := dialectFix(typ, data, strict, timeTravel)
		if reject != "" {
			if err := WriteMessage(client, PktTabular, dialectReject(reject)); err != nil {
				return err
			}
			continue
		}
		// Only a request may carry the bit; an attention waits for the next one.
		var forwarded byte
		if typ != PktAttention {
			forwarded, reset = reset, 0
		}
		if err := writeMessageStatus(backend, typ, forwarded, fixed); err != nil {
			return err
		}
		rtyp, rdata, err := ReadMessage(backend)
		if err != nil {
			return err // backend closed/broke: end the session
		}
		if err := WriteMessage(client, rtyp, rdata); err != nil {
			return err
		}
		observer.reset(forwarded)
		observer.after(typ, fixed, rdata)
	}
}
