package dbq

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/ashis05/modulo/contracts"
	"github.com/jackc/pgx/v5/pgconn"
)

// Batches: the Tables grid's Apply. One request carries up to 50 INSERT, UPDATE or
// DELETE statements, each with its own parameters and the number of rows it must
// touch. They run in ONE transaction. A statement that fails, or that touches a
// different number of rows than it expects (a stale old-value guard matches 0), rolls
// the whole batch back. Nothing here writes SQL, parameters or row data anywhere but
// the encrypted result.

// RowChanged is the fixed error code of a batch whose row count did not match.
const RowChanged = "row_changed"

// BatchProblem checks the shape of a batch and returns "" when it may run. It needs no
// database, so the agent's handler calls it before a helper is started and the helper
// calls it again. Every statement must be exactly one INSERT, UPDATE or DELETE that
// Classify does not call destructive (so an UPDATE or DELETE has a WHERE).
func BatchProblem(in *contracts.DbRequestInput) string {
	if len(in.Batch) == 0 {
		return "empty batch"
	}
	if in.Op != contracts.DbOpPgExec {
		return "a batch is a pg.exec request"
	}
	if strings.TrimSpace(in.SQL) != "" || len(in.Params) > 0 {
		return "a batch carries its statements in the batch, not in sql or params"
	}
	if len(in.Batch) > contracts.DbMaxBatchStmts {
		return fmt.Sprintf("at most %d row edits can be applied at once; this has %d", contracts.DbMaxBatchStmts, len(in.Batch))
	}
	ck := in.Check
	if ck == nil || ck.Schema == "" || ck.Table == "" || len(ck.PrimaryKey) == 0 {
		return "a batch needs the table and its primary key"
	}
	if len(ck.PrimaryKey) > contracts.DbMaxBatchCheckNames || len(ck.WriteColumns) > contracts.DbMaxBatchCheckNames {
		return "too many columns in the batch"
	}
	total := 0
	for i, b := range in.Batch {
		if b.ExpectedRows < 0 || b.ExpectedRows > contracts.DbMaxBatchStmts*1000 {
			return fmt.Sprintf("statement %d: bad expected row count", i+1)
		}
		if len(b.Params) > contracts.DbMaxBatchStmtParams {
			return fmt.Sprintf("statement %d: too many parameters", i+1)
		}
		total += len(b.SQL)
		for _, p := range b.Params {
			if p == nil {
				continue
			}
			if len(*p) > contracts.DbMaxBatchParamBytes {
				return fmt.Sprintf("statement %d: a value is too large (at most %d KiB)", i+1, contracts.DbMaxBatchParamBytes>>10)
			}
			total += len(*p)
		}
		parts, err := Split(b.SQL)
		if err != nil {
			return fmt.Sprintf("statement %d: %s", i+1, err)
		}
		if len(parts) != 1 {
			return fmt.Sprintf("statement %d must be a single statement", i+1)
		}
		cl := Classify(b.SQL)
		switch cl.Verb {
		case "INSERT", "UPDATE", "DELETE":
		default:
			return fmt.Sprintf("statement %d: a batch only runs INSERT, UPDATE and DELETE (this is %s)", i+1, strings.ToLower(cl.Verb))
		}
		if cl.Destructive || cl.Multi {
			return fmt.Sprintf("statement %d: a batch does not run unguarded or compound statements", i+1)
		}
	}
	if total > contracts.DbMaxBatchBytes {
		return "the batch is too large"
	}
	return ""
}

// batchReason maps a Postgres error class to the fixed word the panel shows.
func batchReason(code string) string {
	switch code {
	case "23505":
		return "duplicate_key"
	case "23503":
		return "foreign_key"
	case "23502":
		return "not_null"
	case "23514":
		return "check"
	case "428C9", "42P10":
		return "generated_column"
	case "42501":
		return "no_permission"
	}
	return "other"
}

// pgBatch runs in.Batch in one transaction. Answers always carry stmt and end lines
// (even for one statement), so the panel reads statements[i].command ("UPDATE 1").
func (s *sess) pgBatch(st *pgState) {
	in := s.req.Input
	if msg := BatchProblem(&in); msg != "" {
		s.fatal(contracts.DbErrRefused, msg)
		return
	}
	s.multi.Store(true)
	bg := context.Background()
	if err := st.simple(bg, "BEGIN"); err != nil {
		s.failBatch(-1, err)
		return
	}
	if msg, err := s.batchCheck(st, in.Check); err != nil {
		s.rollback(st)
		s.failBatch(-1, err)
		return
	} else if msg != "" {
		s.rollback(st)
		s.stopAt(true, -1, contracts.DbErrRefused, msg, "none")
		return
	}
	for i, b := range in.Batch {
		if s.stopIfAborted(st, true, i) {
			return
		}
		s.stmtStart(true, i)
		pv := make([][]byte, len(b.Params))
		for j, p := range b.Params {
			if p != nil {
				pv[j] = []byte(*p) // a nil slice is SQL NULL
			}
		}
		res := st.conn.ExecParams(bg, b.SQL, pv, nil, nil, nil).Read()
		if res.Err != nil {
			s.rollback(st)
			s.failBatch(i, res.Err)
			return
		}
		if st.conn.TxStatus() != 'T' {
			s.rollback(st)
			s.stopAt(true, i, contracts.DbErrInterrupted,
				fmt.Sprintf("statement %d ended the transaction early; check the data", i+1), "maybe")
			return
		}
		got := res.CommandTag.RowsAffected()
		if got != int64(b.ExpectedRows) {
			s.rollback(st)
			idx := i
			s.o.final(contracts.DbqLine{
				T: "err", Code: RowChanged, MS: s.ms(), Index: &idx, Applied: "none",
				Error: &contracts.DbError{
					Reason:  "row_changed",
					Message: fmt.Sprintf("statement %d changed %d rows, expected %d: the row changed or was removed since it was loaded", i+1, got, b.ExpectedRows),
				},
			})
			return
		}
		s.stmtEnd(true, i, streamRes{tag: res.CommandTag.String()})
	}
	if s.stopIfAborted(st, true, -1) {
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
		code, e := s.mapErr(err)
		s.o.final(contracts.DbqLine{T: "err", Code: code, Error: e, MS: s.ms(), Applied: applied})
		return
	}
	s.o.final(contracts.DbqLine{T: "foot", MS: s.ms()})
}

// failBatch ends the run with a database error that belongs to statement i (-1: none).
func (s *sess) failBatch(i int, err error) {
	code, e := s.mapErr(err)
	if e != nil && e.SQLState != "" {
		e.Reason = batchReason(e.SQLState)
	}
	l := contracts.DbqLine{T: "err", Code: code, Error: e, MS: s.ms(), Applied: "none"}
	if i >= 0 {
		l.Index = &i
	}
	s.o.final(l)
}

// catalogRows runs one catalog query with text parameters inside the batch's
// transaction and returns the first columns of every row as strings.
func catalogRows(st *pgState, sql string, params ...string) ([][]string, error) {
	pv := make([][]byte, len(params))
	for i, p := range params {
		pv[i] = []byte(p)
	}
	res := st.conn.ExecParams(context.Background(), sql, pv, nil, nil, nil).Read()
	if res.Err != nil {
		return nil, res.Err
	}
	out := make([][]string, len(res.Rows))
	for i, r := range res.Rows {
		out[i] = make([]string, len(r))
		for j, v := range r {
			out[i][j] = string(v)
		}
	}
	return out, nil
}

// batchCheck verifies what the batch assumes about its table, against the catalog.
// It returns a message (and nil error) when the batch must be refused.
func (s *sess) batchCheck(st *pgState, ck *contracts.DbBatchCheck) (string, error) {
	rel, err := catalogRows(st, `SELECT c.oid::text, c.relkind::text FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = $1 AND c.relname = $2`, ck.Schema, ck.Table)
	if err != nil {
		return "", err
	}
	if len(rel) != 1 {
		return "the table does not exist any more", nil
	}
	oid, kind := rel[0][0], rel[0][1]
	if kind != "r" && kind != "p" {
		return "only tables can be edited here", nil
	}
	cols, err := catalogRows(st, `SELECT a.attname::text, a.attgenerated::text, a.attidentity::text FROM pg_attribute a WHERE a.attrelid = $1::oid AND a.attnum > 0 AND NOT a.attisdropped`, oid)
	if err != nil {
		return "", err
	}
	byName := make(map[string][2]string, len(cols))
	for _, c := range cols {
		byName[c[0]] = [2]string{c[1], c[2]}
	}
	for _, name := range ck.WriteColumns {
		info, ok := byName[name]
		switch {
		case !ok:
			return fmt.Sprintf("column %q does not exist in the table", name), nil
		case info[0] != "":
			return fmt.Sprintf("column %q is generated and can't be written", name), nil
		case info[1] == "a":
			return fmt.Sprintf("column %q is GENERATED ALWAYS AS IDENTITY and can't be written", name), nil
		}
	}
	pkRows, err := catalogRows(st, `SELECT a.attname::text FROM pg_index i JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = ANY(i.indkey) WHERE i.indrelid = $1::oid AND i.indisprimary`, oid)
	if err != nil {
		return "", err
	}
	real := make([]string, len(pkRows))
	for i, r := range pkRows {
		real[i] = r[0]
	}
	want := append([]string(nil), ck.PrimaryKey...)
	sort.Strings(real)
	sort.Strings(want)
	if strings.Join(real, "\x00") != strings.Join(want, "\x00") {
		return "the table's primary key is not what the page was loaded with: reload the page", nil
	}
	return "", nil
}
