// Package dbq is the engine of the modulo-dbq helper. The
// helper reads one contracts.DbqRequest on stdin, runs it with a least-privilege
// database login and writes contracts.DbqLine JSON lines on stdout.
//
// Rules for every file here: the credential, SQL, parameters, row
// data and database error text are never written to stderr, never put in a Go
// error that is printed, and never logged. Database error text goes to stdout
// only, inside an "err" line the agent seals into the encrypted result.
package dbq

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/ashis05/modulo/contracts"
)

// MaxRequestBytes caps the stdin request (64 KiB SQL, 50 params of 1 KiB, a key list).
const MaxRequestBytes = 256 << 10

// Fixed codes the helper adds to the contract's list.
const (
	CodeCancelled  = "cancelled"
	CodeRedisError = "redis_error"
	CodeInternal   = "internal"
)

// exitFn is os.Exit; tests replace it.
var exitFn = os.Exit

// resultBudget is what rows may use of the 2 MiB result, leaving room for the head and foot.
const resultBudget = contracts.DbResultMaxBytes - 96<<10

// out writes JSON lines and counts bytes. It is shared with the watchdog, so it locks.
type out struct {
	mu     sync.Mutex
	w      *bufio.Writer
	n      int
	closed bool // a final line (foot or err) was written
}

func newOut(w io.Writer) *out { return &out{w: bufio.NewWriterSize(w, 64<<10)} }

func (o *out) line(l contracts.DbqLine) (size int) {
	b, err := json.Marshal(l)
	if err != nil {
		return 0
	}
	b = append(b, '\n')
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		return 0
	}
	o.n += len(b)
	_, _ = o.w.Write(b)
	return len(b)
}

// lineIfFits writes l only when everything written so far plus l stays within
// limit bytes. The stdout cap of the agent is the hard bound, so heads and rows
// share one budget and the stmt, end and final lines live in the margin.
func (o *out) lineIfFits(l contracts.DbqLine, limit int) bool {
	b, err := json.Marshal(l)
	if err != nil {
		return false
	}
	b = append(b, '\n')
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed || o.n+len(b) > limit {
		return false
	}
	o.n += len(b)
	_, _ = o.w.Write(b)
	return true
}

func (o *out) size() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.n
}

// final writes the last line once; later calls do nothing. It reports whether it won.
func (o *out) final(l contracts.DbqLine) bool {
	b, err := json.Marshal(l)
	if err != nil {
		return false
	}
	b = append(b, '\n')
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		return false
	}
	o.closed = true
	_, _ = o.w.Write(b)
	_ = o.w.Flush()
	return true
}

// rowSize is the encoded size of a row line, used against the budget.
func rowSize(cells []contracts.DbCell) int {
	b, _ := json.Marshal(contracts.DbqLine{T: "row", Cells: cells})
	return len(b) + 1
}

// cell turns one text value into a result cell: NULL stays NULL, text is cut at
// 8 KiB on a character boundary, bytes that are not UTF-8 travel as base64.
func cell(b []byte) contracts.DbCell {
	if b == nil {
		return contracts.DbCell{}
	}
	trunc := false
	if len(b) > contracts.DbCellMaxBytes {
		b = b[:contracts.DbCellMaxBytes]
		// back up at most 3 bytes so a cut multi-byte character is dropped, not kept half
		for i := 0; i < 4 && len(b) > 0 && !utf8.Valid(b); i++ {
			b = b[:len(b)-1]
		}
		trunc = true
	}
	if !utf8.Valid(b) {
		s := base64.StdEncoding.EncodeToString(b)
		return contracts.DbCell{V: &s, T: trunc, B: true}
	}
	s := string(b)
	return contracts.DbCell{V: &s, T: trunc}
}

var hostRe = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]{0,251}[A-Za-z0-9])?$`)

// Main reads the request, runs it and returns the process exit code. It writes
// nothing to stderr. A malformed request is answered with an err line and exit 0:
// the exit code is only non-zero when no answer could be written.
func Main(stdin io.Reader, stdout io.Writer, abort <-chan struct{}) int {
	o := newOut(stdout)
	raw, err := io.ReadAll(io.LimitReader(stdin, MaxRequestBytes+1))
	if err != nil || len(raw) > MaxRequestBytes {
		o.final(errLine(contracts.DbErrBadRequest, "request too large or unreadable"))
		return 0
	}
	var req contracts.DbqRequest
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		o.final(errLine(contracts.DbErrBadRequest, DecodeProblem))
		return 0
	}
	// The password is now only in req. Overwrite the raw copy.
	for i := range raw {
		raw[i] = 0
	}
	if msg := validate(&req); msg != "" {
		o.final(errLine(contracts.DbErrBadRequest, msg))
		return 0
	}
	runValidated(&req, o, abort, true)
	return 0
}

// DecodeProblem is the whole message of a request the helper could not decode. It names
// nothing: a decode error can quote a byte of the request, which holds the database
// password. The agent matches it to tell a helper image older than itself (one that does
// not know a field the agent sends) from a bad request.
const DecodeProblem = "request is not valid"

func runValidated(req *contracts.DbqRequest, o *out, abort <-chan struct{}, classify bool) {
	s := &sess{req: req, o: o, start: time.Now(), classify: classify}
	s.deadline = time.Duration(clamp(req.DeadlineMS, 1000, 30000)) * time.Millisecond
	go func() {
		if abort != nil {
			<-abort
			s.abort(CodeCancelled)
		}
	}()
	stop := s.armDeadline()
	defer stop()
	if req.Engine == "redis" {
		s.runRedis()
	} else {
		s.runPG()
	}
}

func clamp(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func errLine(code, msg string) contracts.DbqLine {
	return contracts.DbqLine{T: "err", Code: code, Error: &contracts.DbError{Message: msg}}
}

func validate(r *contracts.DbqRequest) string {
	if r.Engine != "postgres" && r.Engine != "redis" {
		return "unknown engine"
	}
	if !hostRe.MatchString(r.Host) || r.Port < 1 || r.Port > 65535 {
		return "bad host or port"
	}
	if r.Mode != "read" && r.Mode != "write" {
		return "bad mode"
	}
	// The login is the database's <prefix>_ro or <prefix>_rw; the family is modulo.
	// The agent picks it from databases.role_prefix; the helper only refuses any other name.
	purpose := "ro"
	if r.Mode == "write" {
		purpose = "rw"
	}
	if r.User != "modulo_"+purpose {
		return "the login does not match the mode"
	}
	if r.Input.Op.IsWrite() != (r.Mode == "write") {
		return "the operation does not match the mode"
	}
	isRedis := strings.HasPrefix(string(r.Input.Op), "redis.")
	if isRedis != (r.Engine == "redis") {
		return "the operation does not match the engine"
	}
	if r.Engine == "postgres" && r.Database == "" {
		return "no database"
	}
	if len(r.Input.SQL) > contracts.DbMaxSQLBytes || len(r.Input.Params) > contracts.DbMaxParams {
		return "statement too large"
	}
	for _, p := range r.Input.Params {
		if len(p) > contracts.DbMaxParamBytes {
			return "a parameter is too large"
		}
	}
	if len(r.Input.Batch) > 0 {
		if r.Mode != "write" {
			return "a batch is a write"
		}
		if msg := BatchProblem(&r.Input); msg != "" {
			return msg
		}
	}
	return ""
}

// sess is one helper run.
type sess struct {
	req      *contracts.DbqRequest
	o        *out
	start    time.Time
	deadline time.Duration
	classify bool

	// what the watchdog needs to answer honestly when a run is stuck
	multi      atomic.Bool  // several statements: errors carry an index and "applied"
	curStmt    atomic.Int32 // the statement being run (0-based)
	commitSent atomic.Bool  // COMMIT has been sent: a write may have been applied

	abortCode atomic.Value // string: why the run is being stopped
	aborting  sync.Once
	cancelFn  atomic.Value // func(): sends the engine's cancel
	killFn    atomic.Value // func(): ends the backend by other means
}

func (s *sess) ms() int { return int(time.Since(s.start).Milliseconds()) }

func (s *sess) fatal(code, msg string) {
	s.o.final(contracts.DbqLine{T: "err", Code: code, Error: &contracts.DbError{Message: msg}, MS: s.ms()})
}

// armDeadline starts the clock: at the deadline the engine is asked to cancel.
func (s *sess) armDeadline() (stop func()) {
	t := time.AfterFunc(s.deadline, func() { s.abort(contracts.DbErrTimeout) })
	return func() { t.Stop() }
}

// abort asks the engine to cancel, and if the query ignores that, ends the
// backend after 2 s and gives up after 3 s: the answer is then the abort code.
func (s *sess) abort(code string) {
	s.aborting.Do(func() {
		s.abortCode.Store(code)
		if f, ok := s.cancelFn.Load().(func()); ok && f != nil {
			f()
		}
		time.AfterFunc(2*time.Second, func() {
			if f, ok := s.killFn.Load().(func()); ok && f != nil {
				f()
			}
		})
		time.AfterFunc(3*time.Second, func() {
			// Only when nothing was answered yet: the run is stuck.
			l := contracts.DbqLine{T: "err", Code: code, Error: &contracts.DbError{Message: "stopped: " + code}, MS: s.ms()}
			if s.multi.Load() {
				i := int(s.curStmt.Load())
				l.Index = &i
				l.Applied = "none" // uncommitted work dies with the connection
				if s.commitSent.Load() {
					l.Applied, l.Index = "maybe", nil
				}
			}
			if s.o.final(l) {
				exitFn(0)
			}
		})
	})
}

func (s *sess) aborted() string {
	c, _ := s.abortCode.Load().(string)
	return c
}

// ctx2s is a short context for clean-up calls (ROLLBACK, cancel).
func ctx2s() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 2*time.Second)
}
