package dbq

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/ashis05/modulo/contracts"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// MaxOffset is the deepest page the table browser will skip to.
const MaxOffset = 50000

// query runs a catalog query with text parameters and returns its rows as text
// (NULL becomes "").
func (st *pgState) query(sql string, params ...string) ([][]string, error) {
	pv := make([][]byte, len(params))
	for i, p := range params {
		pv[i] = []byte(p)
	}
	r := st.conn.ExecParams(context.Background(), sql, pv, nil, nil, nil).Read()
	if r.Err != nil {
		return nil, r.Err
	}
	rows := make([][]string, len(r.Rows))
	for i, row := range r.Rows {
		rows[i] = make([]string, len(row))
		for j, v := range row {
			rows[i][j] = string(v)
		}
	}
	return rows, nil
}

const hiddenSchemas = `n.nspname NOT IN ('pg_catalog','information_schema') AND n.nspname !~ '^pg_(toast|temp)'`

type tableInfo struct {
	oid  string
	kind string
	cols []contracts.DbColumn
	pk   []string
}

func kindName(k string) string {
	switch k {
	case "v":
		return "view"
	case "m":
		return "matview"
	case "f":
		return "foreign"
	case "p":
		return "partitioned"
	}
	return "table"
}

// badRequest answers with a fixed code and stops the operation.
type userErr struct{ code, msg string }

func (e userErr) Error() string { return e.code }

// lookupTable confirms the schema and table exist and are visible and reads the
// visible columns and primary key from pg_catalog.
func (st *pgState) lookupTable(schema, table string) (*tableInfo, error) {
	rows, err := st.query(`SELECT c.oid::text, c.relkind::text
FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
WHERE n.nspname = $1 AND c.relname = $2 AND c.relkind IN ('r','v','m','p','f')
  AND `+hiddenSchemas+` AND pg_catalog.has_table_privilege(c.oid, 'SELECT')`, schema, table)
	if err != nil {
		return nil, err
	}
	if len(rows) != 1 {
		return nil, userErr{contracts.DbErrBadRequest, "no such table"}
	}
	ti := &tableInfo{oid: rows[0][0], kind: rows[0][1]}
	cols, err := st.query(`SELECT a.attname, pg_catalog.format_type(a.atttypid, a.atttypmod)
FROM pg_catalog.pg_attribute a
WHERE a.attrelid = $1::oid AND a.attnum > 0 AND NOT a.attisdropped
  AND pg_catalog.has_column_privilege(a.attrelid, a.attnum, 'SELECT')
ORDER BY a.attnum`, ti.oid)
	if err != nil {
		return nil, err
	}
	for _, c := range cols {
		ti.cols = append(ti.cols, contracts.DbColumn{Name: c[0], Type: c[1]})
	}
	if len(ti.cols) == 0 {
		return nil, userErr{contracts.DbErrBadRequest, "no readable columns"}
	}
	pk, err := st.query(`SELECT a.attname FROM pg_catalog.pg_index i
CROSS JOIN LATERAL unnest(i.indkey::int2[]) WITH ORDINALITY AS k(attnum, ord)
JOIN pg_catalog.pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = k.attnum
WHERE i.indrelid = $1::oid AND i.indisprimary ORDER BY k.ord`, ti.oid)
	if err != nil {
		return nil, err
	}
	for _, r := range pk {
		ti.pk = append(ti.pk, r[0])
	}
	return ti, nil
}

func (ti *tableInfo) has(col string) bool {
	for _, c := range ti.cols {
		if c.Name == col {
			return true
		}
	}
	return false
}

func ident(parts ...string) string { return pgx.Identifier(parts).Sanitize() }

func likeEscape(v string) string {
	v = strings.ReplaceAll(v, `\`, `\\`)
	v = strings.ReplaceAll(v, `%`, `\%`)
	return strings.ReplaceAll(v, `_`, `\_`)
}

// where builds the filter clause. Every value is a bound parameter sent as
// text, so the server infers its type; a column is only ever an identifier
// that was found in pg_catalog.
func (ti *tableInfo) where(filters []contracts.DbFilter) (clause string, params []string, err error) {
	if len(filters) > contracts.DbMaxFilters {
		return "", nil, userErr{contracts.DbErrBadRequest, "too many filters"}
	}
	var parts []string
	add := func(v string) string {
		params = append(params, v)
		return "$" + strconv.Itoa(len(params))
	}
	for _, f := range filters {
		if !ti.has(f.Column) {
			return "", nil, userErr{contracts.DbErrBadRequest, "no such column in a filter"}
		}
		col := ident(f.Column)
		val := func() (string, error) {
			if f.Value == nil || len(*f.Value) > contracts.DbMaxParamBytes {
				return "", userErr{contracts.DbErrBadValue, "a filter value is missing or too long"}
			}
			return *f.Value, nil
		}
		cmp := map[contracts.DbFilterOp]string{
			contracts.DbFilterEq: "=", contracts.DbFilterNe: "<>", contracts.DbFilterLt: "<",
			contracts.DbFilterLe: "<=", contracts.DbFilterGt: ">", contracts.DbFilterGe: ">=",
		}
		switch f.Op {
		case contracts.DbFilterEq, contracts.DbFilterNe, contracts.DbFilterLt, contracts.DbFilterLe, contracts.DbFilterGt, contracts.DbFilterGe:
			v, e := val()
			if e != nil {
				return "", nil, e
			}
			parts = append(parts, col+" "+cmp[f.Op]+" "+add(v))
		case contracts.DbFilterContains, contracts.DbFilterStartsWith:
			v, e := val()
			if e != nil {
				return "", nil, e
			}
			p := "%" + likeEscape(v) + "%"
			if f.Op == contracts.DbFilterStartsWith {
				p = likeEscape(v) + "%"
			}
			parts = append(parts, col+"::text ILIKE "+add(p))
		case contracts.DbFilterIsNull:
			parts = append(parts, col+" IS NULL")
		case contracts.DbFilterNotNull:
			parts = append(parts, col+" IS NOT NULL")
		case contracts.DbFilterIn:
			if len(f.Values) == 0 || len(f.Values) > contracts.DbMaxInValues {
				return "", nil, userErr{contracts.DbErrBadRequest, "an in filter takes 1 to 20 values"}
			}
			var ors []string
			for _, v := range f.Values {
				if len(v) > contracts.DbMaxParamBytes {
					return "", nil, userErr{contracts.DbErrBadValue, "a filter value is too long"}
				}
				ors = append(ors, col+" = "+add(v))
			}
			parts = append(parts, "("+strings.Join(ors, " OR ")+")")
		default:
			return "", nil, userErr{contracts.DbErrBadRequest, "unknown filter operator"}
		}
	}
	if len(parts) > 0 {
		clause = " WHERE " + strings.Join(parts, " AND ")
	}
	return clause, params, nil
}

func (ti *tableInfo) orderBy(sorts []contracts.DbSort) (string, error) {
	if len(sorts) > contracts.DbMaxSorts {
		return "", userErr{contracts.DbErrBadRequest, "too many sort keys"}
	}
	var parts []string
	used := map[string]bool{}
	for _, so := range sorts {
		if !ti.has(so.Column) {
			return "", userErr{contracts.DbErrBadRequest, "no such column to sort by"}
		}
		dir := "ASC"
		switch strings.ToLower(so.Dir) {
		case "asc", "":
		case "desc":
			dir = "DESC"
		default:
			return "", userErr{contracts.DbErrBadRequest, "bad sort direction"}
		}
		parts = append(parts, ident(so.Column)+" "+dir+" NULLS LAST")
		used[so.Column] = true
	}
	if len(ti.pk) > 0 {
		for _, c := range ti.pk {
			if !used[c] {
				parts = append(parts, ident(c))
			}
		}
	} else if ti.kind == "r" || ti.kind == "m" || ti.kind == "p" {
		parts = append(parts, "ctid")
	}
	if len(parts) == 0 {
		return "", nil
	}
	return " ORDER BY " + strings.Join(parts, ", "), nil
}

// respond turns a userErr into the final err line; other errors fall through.
func (s *sess) respond(err error) error {
	var ue userErr
	if errors.As(err, &ue) {
		s.o.final(errLine(ue.code, ue.msg))
		return nil
	}
	return err
}

func (s *sess) pgRows(st *pgState) error {
	in := s.req.Input
	ok := false
	for _, p := range contracts.DbPageSizes {
		ok = ok || p == in.PageSize
	}
	if !ok || in.Page < 0 || in.Page*in.PageSize > MaxOffset {
		s.fatal(contracts.DbErrBadRequest, "bad page or page size (deepest offset is 50000)")
		return nil
	}
	ti, err := st.lookupTable(in.Schema, in.Table)
	if err != nil {
		return s.respond(err)
	}
	clause, params, err := ti.where(in.Filters)
	if err != nil {
		return s.respond(err)
	}
	order, err := ti.orderBy(in.Sort)
	if err != nil {
		return s.respond(err)
	}
	sel := make([]string, len(ti.cols))
	for i, c := range ti.cols {
		// left(..., 8193) keeps a huge cell from being read whole; the helper cuts at 8 KiB.
		sel[i] = "left(" + ident(c.Name) + "::text, 8193)"
	}
	sql := "SELECT " + strings.Join(sel, ", ") + " FROM " + ident(in.Schema, in.Table) + clause + order +
		fmt.Sprintf(" LIMIT %d OFFSET %d", in.PageSize+1, in.Page*in.PageSize)
	// The query asks for one row more than the page; stream stops emitting at
	// pageSize and sets Truncated when that extra row (or the byte cap) shows up,
	// so Truncated on a rows answer means "there is a next page".
	res, err := s.stream(st, sql, params, ti.cols, in.PageSize, false)
	if err != nil {
		return s.badValue(err)
	}
	n := res.rows
	s.o.final(contracts.DbqLine{T: "foot", Truncated: res.truncated, RowCount: &n, MS: s.ms()})
	return nil
}

// badValue maps a failed cast of a filter value (SQLSTATE class 22 or 42804) to bad_value.
func (s *sess) badValue(err error) error {
	var pe *pgconn.PgError
	if errors.As(err, &pe) && (strings.HasPrefix(pe.Code, "22") || pe.Code == "42804" || pe.Code == "42883") {
		s.o.final(contracts.DbqLine{T: "err", Code: contracts.DbErrBadValue, Error: &contracts.DbError{SQLState: pe.Code, Message: pe.Message}, MS: s.ms()})
		return nil
	}
	return err
}

func (s *sess) pgCount(st *pgState) error {
	in := s.req.Input
	ti, err := st.lookupTable(in.Schema, in.Table)
	if err != nil {
		return s.respond(err)
	}
	clause, params, err := ti.where(in.Filters)
	if err != nil {
		return s.respond(err)
	}
	if err := st.simple(context.Background(), "SET LOCAL statement_timeout = '5s'"); err != nil {
		return err
	}
	rows, err := st.query("SELECT count(*)::text FROM "+ident(in.Schema, in.Table)+clause, params...)
	if err != nil {
		var pe *pgconn.PgError
		if errors.As(err, &pe) && pe.Code == "57014" && s.aborted() == "" {
			// over 5 s: the table list's estimate has to do
			s.o.final(contracts.DbqLine{T: "foot", Truncated: true, MS: s.ms()})
			return nil
		}
		return s.badValue(err)
	}
	n, _ := strconv.ParseInt(rows[0][0], 10, 64)
	s.o.final(contracts.DbqLine{T: "foot", RowCount: &n, MS: s.ms()})
	return nil
}

func (s *sess) pgSchema(st *pgState) error {
	tabs, err := st.query(`SELECT c.oid::text, n.nspname, c.relname, c.relkind::text,
  CASE WHEN c.reltuples < 0 THEN '' ELSE c.reltuples::bigint::text END
FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
WHERE c.relkind IN ('r','v','m','p','f') AND ` + hiddenSchemas + ` AND pg_catalog.has_table_privilege(c.oid, 'SELECT')
ORDER BY n.nspname, c.relname LIMIT 3000`)
	if err != nil {
		return err
	}
	cols, err := st.query(`SELECT a.attrelid::text, a.attname, pg_catalog.format_type(a.atttypid, a.atttypmod)
FROM pg_catalog.pg_attribute a JOIN pg_catalog.pg_class c ON c.oid = a.attrelid
JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
WHERE c.relkind IN ('r','v','m','p','f') AND ` + hiddenSchemas + ` AND a.attnum > 0 AND NOT a.attisdropped
  AND pg_catalog.has_column_privilege(a.attrelid, a.attnum, 'SELECT')
ORDER BY a.attrelid, a.attnum LIMIT 60000`)
	if err != nil {
		return err
	}
	pks, err := st.query(`SELECT i.indrelid::text, a.attname FROM pg_catalog.pg_index i
CROSS JOIN LATERAL unnest(i.indkey::int2[]) WITH ORDINALITY AS k(attnum, ord)
JOIN pg_catalog.pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = k.attnum
JOIN pg_catalog.pg_class c ON c.oid = i.indrelid JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
WHERE i.indisprimary AND ` + hiddenSchemas + ` ORDER BY i.indrelid, k.ord LIMIT 20000`)
	if err != nil {
		return err
	}
	byOid := map[string]*contracts.DbSchemaTable{}
	var list []contracts.DbSchemaTable
	for _, t := range tabs {
		e := contracts.DbSchemaTable{Schema: t[1], Name: t[2], Kind: kindName(t[3]), Columns: []contracts.DbColumn{}}
		if t[4] != "" {
			if n, perr := strconv.ParseInt(t[4], 10, 64); perr == nil {
				e.Rows = &n
			}
		}
		list = append(list, e)
	}
	for i := range list {
		byOid[tabs[i][0]] = &list[i]
	}
	for _, c := range cols {
		if t := byOid[c[0]]; t != nil {
			t.Columns = append(t.Columns, contracts.DbColumn{Name: c[1], Type: c[2]})
		}
	}
	for _, p := range pks {
		if t := byOid[p[0]]; t != nil {
			t.PrimaryKey = append(t.PrimaryKey, p[1])
		}
	}
	body := contracts.DbResultBody{Schema: list}
	for {
		b, _ := json.Marshal(body)
		if len(b) <= resultBudget || len(body.Schema) == 0 {
			break
		}
		body.Schema = body.Schema[:len(body.Schema)*3/4]
		body.Truncated = true
	}
	s.o.final(contracts.DbqLine{T: "foot", Body: &body, MS: s.ms()})
	return nil
}
