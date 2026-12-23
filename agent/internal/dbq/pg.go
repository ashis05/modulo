package dbq

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"

	"github.com/ashis05/modulo/contracts"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgtype"
)

// maxMessage is the largest backend message the helper will hold in memory
// (the container has 96 MB). A bigger row is refused as too_large instead of
// being read into memory; the table browser never asks for whole big cells.
const maxMessage = 16 << 20

type pgState struct {
	conn *pgconn.PgConn
	tm   *pgtype.Map
}

func connectPG(ctx context.Context, req *contracts.DbqRequest) (*pgconn.PgConn, error) {
	cfg, err := pgconn.ParseConfig("sslmode=disable")
	if err != nil {
		return nil, err
	}
	cfg.Host = req.Host
	cfg.Port = uint16(req.Port)
	cfg.Database = req.Database
	cfg.User = req.User
	cfg.Password = req.Password
	cfg.TLSConfig = nil
	cfg.Fallbacks = nil
	cfg.ConnectTimeout = 5 * time.Second
	cfg.RuntimeParams = map[string]string{"application_name": "modulo-dbq"}
	cfg.BuildFrontend = func(r io.Reader, w io.Writer) *pgproto3.Frontend {
		f := pgproto3.NewFrontend(r, w)
		f.SetMaxBodyLen(maxMessage)
		return f
	}
	return pgconn.ConnectConfig(ctx, cfg)
}

// mapErr turns a database error into a fixed code and, for SQL errors, the text
// that goes only into the encrypted result.
func (s *sess) mapErr(err error) (code string, e *contracts.DbError) {
	if c := s.aborted(); c != "" {
		return c, &contracts.DbError{Message: "stopped: " + c}
	}
	var ce *pgconn.ConnectError
	if errors.As(err, &ce) {
		return contracts.DbErrUnreachable, &contracts.DbError{Message: "could not connect to the database"}
	}
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		msg := pe.Message
		if pe.Detail != "" {
			msg += "\n" + pe.Detail
		}
		if pe.Hint != "" {
			msg += "\n" + pe.Hint
		}
		de := &contracts.DbError{SQLState: pe.Code, Message: msg, Position: int(pe.Position)}
		switch {
		case pe.Code == "57014":
			return contracts.DbErrTimeout, &contracts.DbError{SQLState: pe.Code, Message: "the query was cancelled or timed out"}
		case strings.HasPrefix(pe.Code, "28"):
			return contracts.DbErrUnreachable, &contracts.DbError{Message: "could not log in to the database"}
		}
		return "sqlstate:" + pe.Code, de
	}
	var ex *pgproto3.ExceededMaxBodyLenErr
	if errors.As(err, &ex) {
		return contracts.DbErrTooLarge, &contracts.DbError{Message: "a row is too large to read; select part of it, for example left(col, 100)"}
	}
	var ne net.Error
	if errors.As(err, &ne) || errors.Is(err, context.DeadlineExceeded) || pgconn.Timeout(err) {
		return contracts.DbErrUnreachable, &contracts.DbError{Message: "lost the connection to the database"}
	}
	return contracts.DbErrUnreachable, &contracts.DbError{Message: "lost the connection to the database"}
}

func (s *sess) failWith(err error) {
	code, e := s.mapErr(err)
	s.o.final(contracts.DbqLine{T: "err", Code: code, Error: e, MS: s.ms()})
}

// runPG dispatches a Postgres operation.
func (s *sess) runPG() {
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	conn, err := connectPG(ctx, s.req)
	cancel()
	if err != nil {
		s.failWith(err)
		return
	}
	defer func() {
		c, cc := ctx2s()
		_ = conn.Close(c)
		cc()
	}()
	st := &pgState{conn: conn, tm: pgtype.NewMap()}
	s.cancelFn.Store(func() {
		c, cc := ctx2s()
		defer cc()
		_ = conn.CancelRequest(c)
	})
	s.killFn.Store(func() { s.terminateBackend(conn.PID()) })

	in := s.req.Input
	switch in.Op {
	case contracts.DbOpPgQuery:
		s.pgConsole(st, false)
	case contracts.DbOpPgExec:
		s.pgConsole(st, true)
	case contracts.DbOpPgSchema:
		s.pgReadTx(st, s.pgSchema)
	case contracts.DbOpPgRows:
		s.pgReadTx(st, s.pgRows)
	case contracts.DbOpPgCount:
		s.pgReadTx(st, s.pgCount)
	default:
		s.fatal(contracts.DbErrBadRequest, "unknown operation")
	}
}

// terminateBackend ends the stuck backend from a second connection of the same
// login (a role may end its own sessions). Used only when a query ignored cancel.
func (s *sess) terminateBackend(pid uint32) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	c2, err := connectPG(ctx, s.req)
	if err != nil {
		return
	}
	defer func() { _ = c2.Close(context.Background()) }()
	_, _ = c2.Exec(ctx, "RESET ROLE").ReadAll()
	_ = c2.ExecParams(ctx, "SELECT pg_terminate_backend($1::int)", [][]byte{[]byte(fmt.Sprint(pid))}, nil, nil, nil).Read()
}

func (st *pgState) simple(ctx context.Context, sql string) error {
	_, err := st.conn.Exec(ctx, sql).ReadAll()
	return err
}

// pgReadTx runs fn inside the helper-owned read-only transaction. SELECT 1 is
// mandatory: without a first statement SET TRANSACTION READ WRITE succeeds
// (observed on real Postgres); with it, it is refused. The transaction is always rolled back.
func (s *sess) pgReadTx(st *pgState, fn func(*pgState) error) {
	bg := context.Background()
	if err := st.simple(bg, "BEGIN READ ONLY"); err != nil {
		s.failWith(err)
		return
	}
	var err error
	if err = st.simple(bg, "SELECT 1"); err == nil {
		err = fn(st)
	}
	s.rollback(st)
	if err != nil {
		s.failWith(err)
	}
}

func (s *sess) rollback(st *pgState) {
	if st.conn.IsClosed() {
		return
	}
	c, cc := ctx2s()
	defer cc()
	_ = st.simple(c, "ROLLBACK")
}

// pgConsole runs the statements of one console request.
//
// Read mode: EVERY statement gets its own "BEGIN READ ONLY; SELECT 1; stmt;
// ROLLBACK", so a user COMMIT (or COMMIT AND CHAIN) can never leave a later
// statement in a writable transaction. The connection's transaction status is
// checked to be "in transaction" before the statement and "idle" after the
// rollback; anything else stops the run.
// Write mode: one "BEGIN; all statements; COMMIT". Any error rolls everything
// back. Transaction control is refused up front (Refusal).
func (s *sess) pgConsole(st *pgState, write bool) {
	in := s.req.Input
	if len(in.Batch) > 0 {
		if !write {
			s.fatal(contracts.DbErrRefused, "a batch is a write")
			return
		}
		s.pgBatch(st)
		return
	}
	if strings.TrimSpace(in.SQL) == "" {
		s.fatal(contracts.DbErrBadRequest, "empty statement")
		return
	}
	stmts, err := Split(in.SQL)
	if err != nil {
		s.fatal(contracts.DbErrRefused, err.Error())
		return
	}
	if len(stmts) == 0 {
		s.fatal(contracts.DbErrBadRequest, "empty statement")
		return
	}
	if msg := Refusal(stmts, write, len(in.Params)); msg != "" {
		s.fatal(contracts.DbErrRefused, msg)
		return
	}
	if s.classify && !write {
		for i, q := range stmts {
			if cl := Classify(q); cl.Write {
				s.fatal(contracts.DbErrRefused, fmt.Sprintf("statement %d looks like a write (%s); turn on writes to run it", i+1, cl.Verb))
				return
			}
		}
	}
	maxRows := in.MaxRows
	if maxRows <= 0 || maxRows > contracts.DbMaxConsoleRows {
		maxRows = contracts.DbMaxConsoleRows
	}
	s.multi.Store(len(stmts) > 1)
	if write {
		s.consoleWrite(st, stmts, maxRows)
	} else {
		s.consoleRead(st, stmts, maxRows)
	}
}

// failAt ends the run with an error that belongs to statement i (-1: none, for
// example the COMMIT). applied says what a write run left behind.
func (s *sess) failAt(multi bool, i int, applied string, err error) {
	code, e := s.mapErr(err)
	l := contracts.DbqLine{T: "err", Code: code, Error: e, MS: s.ms()}
	if multi {
		l.Applied = applied
		if i >= 0 {
			l.Index = &i
		}
	}
	s.o.final(l)
}

func (s *sess) stopAt(multi bool, i int, code, msg, applied string) {
	l := contracts.DbqLine{T: "err", Code: code, Error: &contracts.DbError{Message: msg}, MS: s.ms()}
	if multi {
		l.Applied = applied
		if i >= 0 {
			l.Index = &i
		}
	}
	s.o.final(l)
}

// stopIfAborted ends the run when the deadline or a cancel arrived between
// statements (a cancel with no query running does nothing in Postgres). Nothing
// was committed yet, so a write is rolled back.
func (s *sess) stopIfAborted(st *pgState, multi bool, i int) bool {
	c := s.aborted()
	if c == "" {
		return false
	}
	s.rollback(st)
	s.stopAt(multi, i, c, "stopped: "+c, "none")
	return true
}

func (s *sess) stmtStart(multi bool, i int) {
	s.curStmt.Store(int32(i))
	if multi {
		s.o.line(contracts.DbqLine{T: "stmt", Index: &i})
	}
}

func (s *sess) stmtEnd(multi bool, i int, res streamRes) {
	if multi {
		s.o.line(contracts.DbqLine{T: "end", Index: &i, Truncated: res.truncated, RowCount: &res.rows, Command: res.tag})
	}
}

func (s *sess) consoleRead(st *pgState, stmts []string, maxRows int) {
	in := s.req.Input
	multi := len(stmts) > 1
	bg := context.Background()
	var last streamRes
	anyTrunc := false
	for i, q := range stmts {
		s.curStmt.Store(int32(i))
		if s.stopIfAborted(st, multi, i) {
			return
		}
		if err := st.simple(bg, "BEGIN READ ONLY"); err != nil {
			s.failAt(multi, i, "none", err)
			return
		}
		if err := st.simple(bg, "SELECT 1"); err != nil {
			s.rollback(st)
			s.failAt(multi, i, "none", err)
			return
		}
		if st.conn.TxStatus() != 'T' {
			s.rollback(st)
			s.stopAt(multi, i, CodeInternal, "the connection was not in a read-only transaction; stopped", "none")
			return
		}
		s.stmtStart(multi, i)
		// Cancel-on-cap could land on a later statement, so only the last one uses it.
		res, err := s.stream(st, q, in.Params, nil, maxRows, !multi || i == len(stmts)-1)
		if err != nil {
			s.rollback(st)
			s.failAt(multi, i, "none", err)
			return
		}
		if err := st.simple(bg, "ROLLBACK"); err != nil {
			s.failAt(multi, i, "none", err)
			return
		}
		if st.conn.TxStatus() != 'I' {
			s.stopAt(multi, i, CodeInternal, "the connection is not idle after the read-only transaction; stopped", "none")
			return
		}
		s.stmtEnd(multi, i, res)
		last = res
		anyTrunc = anyTrunc || res.truncated
	}
	if multi {
		s.o.final(contracts.DbqLine{T: "foot", Truncated: anyTrunc, MS: s.ms()})
		return
	}
	s.o.final(contracts.DbqLine{T: "foot", Truncated: last.truncated, RowCount: &last.rows, Command: last.tag, MS: s.ms()})
}

func (s *sess) consoleWrite(st *pgState, stmts []string, maxRows int) {
	in := s.req.Input
	multi := len(stmts) > 1
	bg := context.Background()
	if err := st.simple(bg, "BEGIN"); err != nil {
		s.failAt(multi, -1, "none", err)
		return
	}
	var last streamRes
	anyTrunc := false
	for i, q := range stmts {
		if s.stopIfAborted(st, multi, i) {
			return
		}
		s.stmtStart(multi, i)
		res, err := s.stream(st, q, in.Params, nil, maxRows, false)
		if err != nil {
			s.rollback(st)
			s.failAt(multi, i, "none", err)
			return
		}
		if st.conn.TxStatus() != 'T' {
			s.rollback(st)
			s.stopAt(multi, i, contracts.DbErrInterrupted,
				fmt.Sprintf("statement %d ended the transaction early; changes made before it may have been applied: check the data", i+1), "maybe")
			return
		}
		s.stmtEnd(multi, i, res)
		last = res
		anyTrunc = anyTrunc || res.truncated
	}
	if s.stopIfAborted(st, multi, -1) {
		return
	}
	s.commitSent.Store(true)
	if err := st.simple(bg, "COMMIT"); err != nil {
		s.rollback(st)
		applied := "maybe"
		var pe *pgconn.PgError
		if errors.As(err, &pe) && s.aborted() == "" {
			applied = "none"
		}
		s.failAt(multi, -1, applied, err)
		return
	}
	if multi {
		s.o.final(contracts.DbqLine{T: "foot", Truncated: anyTrunc, MS: s.ms()})
		return
	}
	s.o.final(contracts.DbqLine{T: "foot", Truncated: last.truncated, RowCount: &last.rows, Command: last.tag, MS: s.ms()})
}

type streamRes struct {
	rows      int64
	tag       string
	truncated bool
}

// stream runs one statement in the extended protocol with text parameters (the
// server infers their types, and a second statement is a protocol error), and
// writes head and row lines as they arrive. It stops reading rows at maxRows or
// the byte budget; stopOnCap cancels the query then (read mode), otherwise the
// rest is read and dropped so a write is not rolled back by our own cap.
// colsOverride replaces the column list (table browser).
func (s *sess) stream(st *pgState, sql string, params []string, colsOverride []contracts.DbColumn, maxRows int, stopOnCap bool) (streamRes, error) {
	pv := make([][]byte, len(params))
	for i, p := range params {
		pv[i] = []byte(p)
	}
	rr := st.conn.ExecParams(context.Background(), sql, pv, nil, nil, nil)
	var res streamRes
	headDone := false
	capped := false
	head := func() {
		if headDone {
			return
		}
		headDone = true
		cols := colsOverride
		if cols == nil {
			cols = st.columns(s, rr.FieldDescriptions())
		}
		if len(cols) > 0 && !s.o.lineIfFits(contracts.DbqLine{T: "head", Columns: cols}, resultBudget) {
			// No room even for the column list: the result is cut here.
			capped = true
			res.truncated = true
			if stopOnCap {
				if f, ok := s.cancelFn.Load().(func()); ok {
					go f()
				}
			}
		}
	}
	for rr.NextRow() {
		head()
		if capped {
			continue
		}
		vals := rr.Values()
		cells := make([]contracts.DbCell, len(vals))
		for i, v := range vals {
			cells[i] = cell(v)
		}
		sz := rowSize(cells)
		if int(res.rows) >= maxRows || s.o.size()+sz > resultBudget {
			capped = true
			res.truncated = true
			if stopOnCap {
				if f, ok := s.cancelFn.Load().(func()); ok {
					go f()
				}
			}
			continue
		}
		res.rows++
		s.o.line(contracts.DbqLine{T: "row", Cells: cells})
	}
	tag, err := rr.Close()
	if err != nil {
		var pe *pgconn.PgError
		if capped && stopOnCap && errors.As(err, &pe) && pe.Code == "57014" {
			err = nil
		}
		if err != nil {
			return res, err
		}
	}
	head()
	res.tag = tag.String()
	return res, nil
}

// columns names result columns, with type names from the built-in map and, for
// other OIDs, the number.
func (st *pgState) columns(_ *sess, fds []pgconn.FieldDescription) []contracts.DbColumn {
	cols := make([]contracts.DbColumn, len(fds))
	for i, fd := range fds {
		name := fmt.Sprintf("oid:%d", fd.DataTypeOID)
		if t, ok := st.tm.TypeForOID(fd.DataTypeOID); ok {
			name = t.Name
		}
		cols[i] = contracts.DbColumn{Name: fd.Name, Type: name}
	}
	return cols
}
