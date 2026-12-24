package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"slices"
	"strconv"
	"time"
)

// A hosted cell may have several call servers (KY_CALL_SERVERS_FILE), one of them active. The
// call_server_state row decides: only while it is open may a room be opened, a seat taken or a
// ticket issued, and only on its server in its generation. Those transactions share
// a lock (shareCallServerTx) that a switch takes for itself, so none can straddle one.
// The generation rises with every successful command, and each command names the one it follows:
// a late command is refused, a repeated one finds its own result.

// Call server states.
const (
	CallServerClosed  = "closed"
	CallServerTesting = "testing" // for test calls only
	CallServerOpen    = "open"
)

// callServerTestValid is how long a passed test call lets its generation open.
const callServerTestValid = 10 * time.Minute

// ErrCallServerClosed: the call's server takes nobody now, or the call belongs to an earlier
// generation.
var ErrCallServerClosed = errors.New("store: the call server is closed")

// CallServerRefused is a switch command that did not apply, with the reason for the operator.
type CallServerRefused struct{ Reason string }

func (e *CallServerRefused) Error() string { return e.Reason }

func callServerRefused(format string, args ...any) error {
	return &CallServerRefused{Reason: fmt.Sprintf(format, args...)}
}

// CallServerState is the call_server_state row. Server is empty until the first prepare.
type CallServerState struct {
	Server, State    string
	Generation       int64
	Command          string // the command that led to Generation
	TestedGeneration int64
	TestedAt         int64 // Unix ms, the database clock
}

// Takes reports whether an SFU call on server in generation may take people now.
func (s CallServerState) Takes(server string, generation int64) bool {
	return s.State == CallServerOpen && s.Server == server && s.Generation == generation
}

const callServerColumns = `server,state,generation,command,tested_generation,tested_at`

func scanCallServer(row *sql.Row) (st CallServerState, err error) {
	err = row.Scan(&st.Server, &st.State, &st.Generation, &st.Command, &st.TestedGeneration, &st.TestedAt)
	return st, err
}

// CallServer reads which call server is active, on the primary database.
func (c *chatStore) CallServer(ctx context.Context) (CallServerState, error) {
	return scanCallServer(c.store.db.QueryRowContext(ctx, `SELECT `+callServerColumns+` FROM call_server_state WHERE id=1`))
}

// callServerLock is the advisory lock between seats and switches on PostgreSQL. Its waiters queue,
// so people who keep joining can't hold up a switch, as they could with a shared lock on the row.
// Only ever until the transaction ends (_xact_): PgBouncer may give the next one another connection.
const callServerLock = `hashtext('kymessages:call-servers:' || current_schema())`

// shareCallServerTx keeps a switch waiting until tx, which writes cs or a seat of it, ends. Take it
// before any row, as a switch does: whoever waits for it then holds nothing that a removal, which
// the switch may be waiting for, still wants. SQLite has one writer.
func (c *chatStore) shareCallServerTx(ctx context.Context, tx *sql.Tx, cs *CallSession) error {
	if c.store.driver != "postgres" || cs.Mode != CallModeSFULiveKit || cs.SFUServer == "" {
		return nil
	}
	_, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(`+callServerLock+`)`)
	return err
}

// callServerOpenTx refuses to write an SFU call whose server and generation are not the open
// ones. A call without a server (one configured LiveKit) passes. It needs shareCallServerTx.
func (c *chatStore) callServerOpenTx(ctx context.Context, tx *sql.Tx, cs *CallSession) error {
	if cs.Mode != CallModeSFULiveKit || cs.SFUServer == "" {
		return nil
	}
	st, err := scanCallServer(tx.QueryRowContext(ctx, `SELECT `+callServerColumns+` FROM call_server_state WHERE id=1`))
	if err != nil {
		return err
	}
	if !st.Takes(cs.SFUServer, cs.SFUGeneration) {
		return ErrCallServerClosed
	}
	return nil
}

// callRoomGoneSQL: the room of pending_call_evictions row p was opened on its server before a
// fence, so it went when that server was powered off or restarted.
const callRoomGoneSQL = `EXISTS(SELECT 1 FROM call_server_fences f WHERE f.server=p.sfu_server AND p.sfu_generation<f.generation)`

// PendingCallEvictionsOf is PendingCallEvictions for one call server ("" for none), with the
// rooms already gone from any server.
func (c *chatStore) PendingCallEvictionsOf(ctx context.Context, server, tenantID string, limit int) ([]CallEviction, error) {
	where, args := pendingCallEvictionsScope(tenantID, "")
	return c.pendingCallEvictions(ctx, where+` AND (p.sfu_server<>'' AND p.sfu_server=? OR `+callRoomGoneSQL+`)`, append(args, server), limit)
}

// CallServerCommand is one switch command. Op is "close", "prepare" or "open"; From is the
// generation it follows. A prepare names what ended the active server's rooms: Fenced, that other
// server's ID (powered off), or Restarted, Server itself; neither only for the very first one.
type CallServerCommand struct {
	Op, Server string
	From       int64
	Fenced     string
	Restarted  bool
}

func (cmd CallServerCommand) String() string {
	s := cmd.Op + " " + cmd.Server
	if cmd.Fenced != "" {
		s += " --fenced " + cmd.Fenced
	}
	if cmd.Restarted {
		s += " --restarted"
	}
	return s + " --from " + strconv.FormatInt(cmd.From, 10)
}

// SwitchCallServer applies cmd in one transaction with its audit entry (call.server_<op>) and
// returns the state after it. done is false when cmd was already applied and is still the latest
// command: then nothing changes. A command that does not fit the state is a *CallServerRefused.
//
// close shuts the active server for new people. prepare moves to a server whose rooms are known to
// be new, for test calls: each open call on the fenced server gets a new epoch and room name and
// loses its seats, and that server's queued room retirements are done, since its rooms are gone.
// open lets customers in, after a test call passed in this generation within callServerTestValid.
//
// Removals of people lock the same seats and calls in an order of their own: when PostgreSQL ends the
// switch to resolve a deadlock with one, it runs again. An erasure that waited only for retirements
// that a prepare dropped is complete then.
func (c *chatStore) SwitchCallServer(ctx context.Context, cmd CallServerCommand) (st CallServerState, done bool, err error) {
	for range 5 {
		if st, done, err = c.switchCallServer(ctx, cmd); ErrorCode(err) != "40P01" {
			break
		}
	}
	if err == nil && cmd.Op == "prepare" {
		if err := c.ClearPendingBlobDeletes(ctx, nil); err != nil {
			log.Printf("[CALL] completing erasures after a call server switch failed, the next clean-up does it: %v", err)
		}
	}
	return st, done, err
}

func (c *chatStore) switchCallServer(ctx context.Context, cmd CallServerCommand) (st CallServerState, done bool, err error) {
	if cmd.Server == "" || !slices.Contains([]string{"close", "prepare", "open"}, cmd.Op) ||
		cmd.Op != "prepare" && (cmd.Fenced != "" || cmd.Restarted) || cmd.Fenced != "" && cmd.Restarted {
		return st, false, ErrInvalidInput
	}
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return st, false, err
	}
	defer func() { _ = tx.Rollback() }()
	lock := `UPDATE call_server_state SET id=id WHERE id=1` // SQLite: this is the writer now
	if c.store.driver == "postgres" {
		lock = `SELECT pg_advisory_xact_lock(` + callServerLock + `)`
	}
	if _, err := tx.ExecContext(ctx, lock); err != nil {
		return st, false, err
	}
	if st, err = scanCallServer(tx.QueryRowContext(ctx, `SELECT `+callServerColumns+` FROM call_server_state WHERE id=1`)); err != nil {
		return st, false, err
	}
	if st.Generation == cmd.From+1 && st.Command == cmd.String() {
		return st, false, nil
	}
	if st.Generation != cmd.From {
		return st, false, callServerRefused("the generation is %d now, not %d", st.Generation, cmd.From)
	}
	if cmd.Op != "prepare" && st.Server != cmd.Server {
		return st, false, callServerRefused("the active call server is %q, not %q", st.Server, cmd.Server)
	}
	next := map[string]string{"close": CallServerClosed, "prepare": CallServerTesting, "open": CallServerOpen}[cmd.Op]
	details := ""
	switch cmd.Op {
	case "close":
		if st.State == CallServerClosed {
			return st, false, callServerRefused("%s is closed already", st.Server)
		}
	case "prepare":
		if st.State == CallServerOpen {
			return st, false, callServerRefused("%s is open: close it first", st.Server)
		}
		gone := cmd.Fenced
		if cmd.Restarted {
			gone = cmd.Server
		}
		switch {
		case gone != st.Server && st.Server == "":
			return st, false, callServerRefused("no call server was active yet: prepare the first one without --fenced or --restarted")
		case gone != st.Server:
			return st, false, callServerRefused("%s was the active call server: name it with --fenced once it is powered off, or --restarted if you restarted it", st.Server)
		case cmd.Fenced == cmd.Server && gone != "":
			return st, false, callServerRefused("a call server cannot be fenced and prepared: use --restarted")
		}
		if gone != "" {
			if details, err = c.fenceCallServerTx(ctx, tx, gone, cmd); err != nil {
				return st, false, err
			}
		}
	case "open":
		if st.State != CallServerTesting {
			return st, false, callServerRefused("%s is %s: prepare it first", st.Server, st.State)
		}
		var passed bool
		now := c.store.dbNowMillis()
		if err := tx.QueryRowContext(ctx, c.store.rebind(`SELECT tested_generation=generation AND tested_at>`+now+`-? AND tested_at<=`+now+` FROM call_server_state WHERE id=1`), callServerTestValid.Milliseconds()).Scan(&passed); err != nil {
			return st, false, err
		}
		if !passed {
			return st, false, callServerRefused("no test call passed for generation %d in the last %d minutes", st.Generation, int(callServerTestValid.Minutes()))
		}
	}
	st.Server, st.State, st.Generation, st.Command = cmd.Server, next, cmd.From+1, cmd.String()
	if _, err := tx.ExecContext(ctx, c.store.rebind(`UPDATE call_server_state SET server=?,state=?,generation=?,command=? WHERE id=1`), st.Server, st.State, st.Generation, st.Command); err != nil {
		return st, false, err
	}
	if _, err := tx.ExecContext(ctx, c.store.rebind(`INSERT INTO audit_records(user_id,action,resource,details,ip_address,created_at) VALUES(?,?,?,?,?,?)`),
		"system:call-server", "call.server_"+cmd.Op, cmd.Server, st.Command+details, "", time.Now().UTC()); err != nil {
		return st, false, err
	}
	return st, true, tx.Commit()
}

// fenceCallServerTx ends what server ran before cmd: its open calls are placed on cmd.Server in
// the coming generation, without seats, and the retirements queued for it are done.
func (c *chatStore) fenceCallServerTx(ctx context.Context, tx *sql.Tx, server string, cmd CallServerCommand) (details string, err error) {
	exec := func(q string, args ...any) (int64, error) {
		res, err := tx.ExecContext(ctx, c.store.rebind(q), args...)
		if err != nil {
			return 0, err
		}
		return res.RowsAffected()
	}
	generation := cmd.From + 1
	if _, err := exec(`INSERT INTO call_server_fences(server,generation) VALUES(?,?) ON CONFLICT(server) DO UPDATE SET generation=excluded.generation`, server, generation); err != nil {
		return "", err
	}
	const calls = `ended_at IS NULL AND mode='sfu_livekit' AND sfu_server=?`
	// Seats before sessions, as every seat removal.
	seats, err := exec(`DELETE FROM call_seats WHERE call_id IN (SELECT id FROM call_sessions WHERE `+calls+`)`, server)
	if err != nil {
		return "", err
	}
	moved, err := exec(`UPDATE call_sessions SET epoch=epoch+1,livekit_room='ky_' || id || '_e' || CAST(epoch+1 AS TEXT),sfu_server=?,sfu_generation=? WHERE `+calls, cmd.Server, generation, server)
	if err != nil {
		return "", err
	}
	jobs, err := exec(`DELETE FROM pending_call_evictions WHERE sfu_server=? AND sfu_generation<?`, server, generation)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf(" calls=%d seats=%d retirements=%d", moved, seats, jobs), nil
}

// RecordCallServerTest notes that a test call passed in generation, now. It counts only for the
// current generation, while the server is prepared or open.
func (c *chatStore) RecordCallServerTest(ctx context.Context, generation int64) error {
	res, err := c.store.db.ExecContext(ctx, c.store.rebind(`UPDATE call_server_state SET tested_generation=generation,tested_at=`+c.store.dbNowMillis()+` WHERE id=1 AND generation=? AND state IN ('testing','open')`), generation)
	if err := oneRow(res, err); errors.Is(err, ErrNotFound) {
		return ErrCallServerClosed
	} else if err != nil {
		return err
	}
	return nil
}

// CallServerLoad is what one call server has: calls and seats now, and rooms still to be ended.
// Server is empty for what names none: it dates from KY_LIVEKIT_URL, and no call server can end it.
type CallServerLoad struct {
	Server                    string
	Calls, Seats, Retirements int
}

// CallServerWork counts each call server's calls, seats and queued room retirements.
func (c *chatStore) CallServerWork(ctx context.Context) ([]CallServerLoad, error) {
	rows, err := c.store.db.QueryContext(ctx, `SELECT server,SUM(calls),SUM(seats),SUM(jobs) FROM (
 SELECT sfu_server AS server,1 AS calls,(SELECT COUNT(*) FROM call_seats s WHERE s.call_id=cs.id) AS seats,0 AS jobs FROM call_sessions cs WHERE ended_at IS NULL AND mode='sfu_livekit'
 UNION ALL SELECT p.sfu_server,0,0,1 FROM pending_call_evictions p WHERE NOT `+callRoomGoneSQL+`) w GROUP BY server ORDER BY server`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CallServerLoad
	for rows.Next() {
		var l CallServerLoad
		if err := rows.Scan(&l.Server, &l.Calls, &l.Seats, &l.Retirements); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}
