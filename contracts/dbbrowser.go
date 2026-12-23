package contracts

// DbOp is the kind of database browser request. It mirrors the CHECK on db_requests.op.
type DbOp string

const (
	DbOpPgSchema    DbOp = "pg.schema"
	DbOpPgRows      DbOp = "pg.rows"
	DbOpPgCount     DbOp = "pg.count"
	DbOpPgQuery     DbOp = "pg.query"
	DbOpPgExec      DbOp = "pg.exec"
	DbOpRedisScan   DbOp = "redis.scan"
	DbOpRedisKey    DbOp = "redis.key"
	DbOpRedisDel    DbOp = "redis.del"
	DbOpRedisExpire DbOp = "redis.expire"
	// DbOpMigrationsRead is the applied-migration reader; it is a read and runs only
	// constant SQL chosen by the agent. Its request names the app (DbRequestInput.App).
	DbOpMigrationsRead DbOp = "migrations.read"
)

// IsWrite reports whether the op changes data (mode "write" in db_requests).
func (o DbOp) IsWrite() bool {
	return o == DbOpPgExec || o == DbOpRedisDel || o == DbOpRedisExpire
}

// DbRequestStatus mirrors the CHECK on db_requests.status.
type DbRequestStatus string

const (
	DbRequestQueued    DbRequestStatus = "queued"
	DbRequestRunning   DbRequestStatus = "running"
	DbRequestDone      DbRequestStatus = "done"
	DbRequestFailed    DbRequestStatus = "failed"
	DbRequestCancelled DbRequestStatus = "cancelled"
	DbRequestRefused   DbRequestStatus = "refused"
)

// Fixed error codes for db_requests.error_code (never a message). A Postgres
// error is "sqlstate:XXXXX"; its text only ever travels inside the encrypted result.
const (
	DbErrTimeout       = "timeout"
	DbErrBusy          = "busy"
	DbErrRefused       = "refused"
	DbErrForbidden     = "forbidden"
	DbErrInterrupted   = "interrupted"
	DbErrUnreachable   = "db_unreachable"
	DbErrNeedsConfirm  = "needs_confirm"
	DbErrBadRequest    = "bad_request"
	DbErrBadValue      = "bad_value"
	DbErrTooLarge      = "too_large"
	DbErrReadOnlyGuard = "read_only_guard"
)

// DbRequestPayload is the only job payload for db_read and db_write.
type DbRequestPayload struct {
	RequestID string `json:"request_id"`
}

// DbFilterOp is a filter operator in the table browser.
type DbFilterOp string

const (
	DbFilterEq         DbFilterOp = "eq"
	DbFilterNe         DbFilterOp = "ne"
	DbFilterLt         DbFilterOp = "lt"
	DbFilterLe         DbFilterOp = "le"
	DbFilterGt         DbFilterOp = "gt"
	DbFilterGe         DbFilterOp = "ge"
	DbFilterContains   DbFilterOp = "contains"
	DbFilterStartsWith DbFilterOp = "starts_with"
	DbFilterIsNull     DbFilterOp = "is_null"
	DbFilterNotNull    DbFilterOp = "not_null"
	DbFilterIn         DbFilterOp = "in"
)

// DbFilter is one filter. Values are always bound parameters, never SQL text.
type DbFilter struct {
	Column string     `json:"column"`
	Op     DbFilterOp `json:"op"`
	Value  *string    `json:"value,omitempty"`  // text; the server infers the type
	Values []string   `json:"values,omitempty"` // for "in", at most 20
}

// DbSort orders rows by one column.
type DbSort struct {
	Column string `json:"column"`
	Dir    string `json:"dir"` // "asc" | "desc"
}

// Limits on a request. The panel and the agent both enforce them.
const (
	DbMaxFilters      = 10
	DbMaxSorts        = 3
	DbMaxInValues     = 20
	DbMaxSQLBytes     = 64 * 1024
	DbMaxParams       = 50
	DbMaxParamBytes   = 1024
	DbMaxConsoleRows  = 1000
	DbMaxPatternBytes = 256
	DbMaxDelKeys      = 20
	// A pg.exec batch (the Tables grid's Apply): at most 50 row edits, one statement each,
	// run in one transaction. The panel and the agent both enforce these.
	DbMaxBatchStmts      = 50
	DbMaxBatchStmtParams = 200
	DbMaxBatchParamBytes = 8 * 1024
	DbMaxBatchBytes      = 96 * 1024 // SQL text and parameter values of the whole batch
	DbMaxBatchCheckNames = 256
	DbCellMaxBytes       = 8 * 1024
	DbResultMaxBytes     = 2 << 20
)

// DbPageSizes are the allowed page sizes.
var DbPageSizes = []int{25, 50, 100, 200}

// DbRequestInput is sealed to the agent's public key by the panel. Nothing in it
// is ever stored in plaintext.
type DbRequestInput struct {
	Op        DbOp       `json:"op"`
	ResultKey string     `json:"result_key"` // base64 X25519 public key; the agent seals the answer to it
	Schema    string     `json:"schema,omitempty"`
	Table     string     `json:"table,omitempty"`
	Filters   []DbFilter `json:"filters,omitempty"` // at most 10
	Sort      []DbSort   `json:"sort,omitempty"`    // at most 3
	Page      int        `json:"page,omitempty"`
	PageSize  int        `json:"page_size,omitempty"`  // 25 | 50 | 100 | 200
	SQL       string     `json:"sql,omitempty"`        // at most 64 KiB, at most 50 statements
	Params    []string   `json:"params,omitempty"`     // at most 50, each at most 1 KB
	MaxRows   int        `json:"max_rows,omitempty"`   // console, at most 1000
	Confirm   string     `json:"confirm,omitempty"`    // "simple" | "typed"
	TypedName string     `json:"typed_name,omitempty"` // must equal the database slug for destructive writes
	Pattern   string     `json:"pattern,omitempty"`    // redis.scan, at most 256 bytes
	Type      string     `json:"type,omitempty"`
	Cursor    string     `json:"cursor,omitempty"`
	Count     int        `json:"count,omitempty"`   // 100 to 1000
	Key       string     `json:"key,omitempty"`     // base64 when binary
	Keys      []string   `json:"keys,omitempty"`    // redis.del, 1 to 20
	Seconds   *int       `json:"seconds,omitempty"` // redis.expire; nil = persist
	// pg.exec only: a batch of row edits instead of SQL. SQL and Params must then be
	// empty. The agent runs the whole batch in one transaction and rolls it back when a
	// statement fails or affects a different number of rows than it expects.
	Batch []DbBatchStmt `json:"batch,omitempty"` // at most 50
	// Check is what the batch assumes about its table. The agent verifies it against the
	// catalog inside the transaction before running the first statement.
	Check *DbBatchCheck `json:"check,omitempty"`
	// App is the app (id) a migrations.read request is for; the agent checks that it is
	// linked to the database. Empty for every other op.
	App string `json:"app,omitempty"`
}

// DbBatchStmt is one statement of a batch: a single INSERT, UPDATE or DELETE with its own
// parameters (extended protocol, text format). A nil parameter is SQL NULL. The agent
// compares the affected rows from the command tag with ExpectedRows.
type DbBatchStmt struct {
	SQL          string    `json:"sql"`
	Params       []*string `json:"params,omitempty" tstype:"(string | null)[]"` // nil = SQL NULL; at most 200, each at most 8 KiB
	ExpectedRows int       `json:"expected_rows"`
}

// DbBatchCheck says which table a batch edits, which columns it writes and the table's
// primary key. Any difference from the real catalog, or a generated or identity-always
// column in WriteColumns, refuses the batch before anything runs.
type DbBatchCheck struct {
	Schema       string   `json:"schema"`
	Table        string   `json:"table"`
	PrimaryKey   []string `json:"primary_key"`
	WriteColumns []string `json:"write_columns"`
}

// DbCell is one value in a result row.
type DbCell struct {
	V *string `json:"v"`           // nil = SQL NULL
	T bool    `json:"t,omitempty"` // truncated at 8 KiB
	B bool    `json:"b,omitempty"` // value is base64 (binary)
}

// DbColumn describes one result column.
type DbColumn struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

// DbError is a database error. It is user data: only ever inside the encrypted body.
type DbError struct {
	SQLState string `json:"sqlstate"`
	Message  string `json:"message"`
	Position int    `json:"position,omitempty"`
	// Reason is a fixed word for a failed batch statement: row_changed, duplicate_key,
	// foreign_key, not_null, check, generated_column, no_permission or other.
	Reason string `json:"reason,omitempty"`
}

// DbRedisItem is one entry of a collection value (list element, hash field, set member, stream entry...).
type DbRedisItem struct {
	Field *string  `json:"field,omitempty"`
	Value DbCell   `json:"value"`
	Score *float64 `json:"score,omitempty"`
}

// DbResultBody is sealed by the agent to DbRequestInput.ResultKey and opened by
// the panel. Postgres: Columns, Rows, Truncated, RowCount, Command (for example
// "UPDATE 3") or Error. Redis: Keys and Cursor (scan) or Type, TTL, Size, Value
// or Items and Cursor (key view). At most DbResultMaxBytes in total.
type DbResultBody struct {
	MS        int             `json:"ms"`
	Columns   []DbColumn      `json:"columns,omitempty"`
	Rows      [][]DbCell      `json:"rows,omitempty"`
	Truncated bool            `json:"truncated,omitempty"`
	RowCount  *int64          `json:"row_count,omitempty"`
	Command   string          `json:"command,omitempty"`
	Schema    []DbSchemaTable `json:"schema,omitempty"` // pg.schema
	Error     *DbError        `json:"error,omitempty"`
	Keys      []string        `json:"keys,omitempty"` // redis.scan
	Cursor    string          `json:"cursor,omitempty"`
	Type      string          `json:"type,omitempty"` // redis.key
	TTL       *int64          `json:"ttl,omitempty"`
	Size      *int64          `json:"size,omitempty"`
	Value     *DbCell         `json:"value,omitempty"`
	Items     []DbRedisItem   `json:"items,omitempty"`
	// Console runs of more than one statement: one entry per statement that ran,
	// in order. Columns, Rows, RowCount and Command stay empty then.
	Statements []DbStatementResult `json:"statements,omitempty"`
	// The statement (0-based) the error belongs to, when a statement failed.
	FailedStatement *int `json:"failed_statement,omitempty"`
	// Applied says what a failed write run left behind: "none" (rolled back) or
	// "maybe" (the connection was lost or the transaction ended unexpectedly).
	Applied string `json:"applied,omitempty"`
	// Migrations answers a migrations.read request.
	Migrations *MigrationsApplied `json:"migrations,omitempty"`
}

// DbStatementResult is the result of one statement of a multi-statement run.
type DbStatementResult struct {
	Columns   []DbColumn `json:"columns,omitempty"`
	Rows      [][]DbCell `json:"rows,omitempty"`
	Truncated bool       `json:"truncated,omitempty"`
	RowCount  *int64     `json:"row_count,omitempty"`
	Command   string     `json:"command,omitempty"`
}

// DbSchemaTable is one table or view in a pg.schema answer.
type DbSchemaTable struct {
	Schema     string     `json:"schema"`
	Name       string     `json:"name"`
	Kind       string     `json:"kind"`           // table | view | matview | foreign | partitioned
	Rows       *int64     `json:"rows,omitempty"` // estimate
	Columns    []DbColumn `json:"columns"`
	PrimaryKey []string   `json:"primary_key,omitempty"`
}

// DbqRequest is the one JSON object the helper reads on stdin.
type DbqRequest struct {
	Engine     string         `json:"engine"` // postgres | redis
	Host       string         `json:"host"`   // the database alias on proj_<id>
	Port       int            `json:"port"`
	Database   string         `json:"database,omitempty"`
	User       string         `json:"user"` // modulo_ro or modulo_rw
	Password   string         `json:"password"`
	Mode       string         `json:"mode"` // read | write
	Input      DbRequestInput `json:"input"`
	DeadlineMS int            `json:"deadline_ms"`
}

// DbqLine is one JSON line of the helper's stdout.
type DbqLine struct {
	T         string        `json:"t"` // head | row | foot | err | stmt | end (stmt and end only in runs of several statements)
	Columns   []DbColumn    `json:"columns,omitempty"`
	Cells     []DbCell      `json:"cells,omitempty"`
	Truncated bool          `json:"truncated,omitempty"`
	RowCount  *int64        `json:"row_count,omitempty"`
	Command   string        `json:"command,omitempty"`
	MS        int           `json:"ms,omitempty"`
	Error     *DbError      `json:"error,omitempty"`
	Code      string        `json:"code,omitempty"`    // fixed error code
	Body      *DbResultBody `json:"body,omitempty"`    // non-row answers (schema, redis)
	Index     *int          `json:"index,omitempty"`   // stmt, end and err: the statement (0-based)
	Applied   string        `json:"applied,omitempty"` // err: "none" | "maybe"
}
