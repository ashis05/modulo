package logsink

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Default limits of a build log.
const (
	BatchInterval = 250 * time.Millisecond
	BatchLines    = 50
	MaxLines      = 20000
	TruncatedLine = "Log truncated after 20,000 lines"
)

// Line is one stored log line.
type Line struct {
	Seq  int32
	Ts   time.Time
	Text string
}

// Store writes a batch and tells followers. Both must happen atomically from
// a follower's view: the lines are committed before the NOTIFY is delivered.
type Store interface {
	WriteBatch(ctx context.Context, buildID uuid.UUID, lines []Line) error
	// Notify sends pg_notify('build_logs', build_id) with no lines (used once
	// more after the build row is marked finished).
	Notify(ctx context.Context, buildID uuid.UUID) error
}

// PgStore is the Postgres Store.
type PgStore struct{ Pool *pgxpool.Pool }

// WriteBatch copies the lines in and notifies, in one transaction.
func (s PgStore) WriteBatch(ctx context.Context, buildID uuid.UUID, lines []Line) error {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin log batch: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	params := make([]db.InsertBuildLogLinesParams, len(lines))
	for i, l := range lines {
		params[i] = db.InsertBuildLogLinesParams{BuildID: buildID, Seq: l.Seq, Ts: l.Ts, Line: l.Text}
	}
	if _, err := db.New(tx).InsertBuildLogLines(ctx, params); err != nil {
		return fmt.Errorf("insert log lines: %w", err)
	}
	if _, err := tx.Exec(ctx, `SELECT pg_notify('build_logs', $1)`, buildID.String()); err != nil {
		return fmt.Errorf("notify build_logs: %w", err)
	}
	return tx.Commit(ctx)
}

// Notify sends a bare notification.
func (s PgStore) Notify(ctx context.Context, buildID uuid.UUID) error {
	_, err := s.Pool.Exec(ctx, `SELECT pg_notify('build_logs', $1)`, buildID.String())
	return err
}

// Options tune a Sink; zero values take the defaults.
type Options struct {
	Interval time.Duration
	Batch    int
	MaxLines int
	Log      *slog.Logger
	Now      func() time.Time
}

// Sink is the single writer of one build's log. It cleans every line (ANSI,
// redaction, length), numbers it from 0 and writes it in batches. It is safe
// for concurrent use.
type Sink struct {
	store Store
	id    uuid.UUID
	opt   Options

	mu      sync.Mutex
	buf     []Line
	next    int32 // next seq
	secrets []string
	capped  bool
	// collapse folds runs of progress redraws into their last line.
	collapse Collapser
	err      error // first write error

	kick chan struct{}
	stop chan struct{}
	done chan struct{}
	once sync.Once
}

// New starts a sink and its flush goroutine. Call Close to flush and stop it.
func New(store Store, buildID uuid.UUID, opt Options) *Sink {
	if opt.Interval <= 0 {
		opt.Interval = BatchInterval
	}
	if opt.Batch <= 0 {
		opt.Batch = BatchLines
	}
	if opt.MaxLines <= 0 {
		opt.MaxLines = MaxLines
	}
	if opt.Now == nil {
		opt.Now = time.Now
	}
	s := &Sink{
		store: store, id: buildID, opt: opt,
		kick: make(chan struct{}, 1), stop: make(chan struct{}), done: make(chan struct{}),
	}
	go s.loop()
	return s
}

// AddSecret makes the sink redact the exact string wherever it appears.
// Strings under 4 characters are ignored (they would shred ordinary text).
// A multi-line value (a PEM key, JSON) is also registered line by line, since
// output is redacted one line at a time. Secrets are replaced longest first, so
// a short registered value that is a substring of a longer secret cannot leave
// the rest of the longer one visible.
func (s *Sink) AddSecret(v string) {
	cands := []string{v}
	if strings.ContainsAny(v, "\r\n") {
		for _, l := range strings.FieldsFunc(v, func(r rune) bool { return r == '\n' || r == '\r' }) {
			cands = append(cands, l, strings.TrimSpace(l))
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// Copy on write: Clean reads a snapshot of the slice without the lock.
	next := append([]string(nil), s.secrets...)
	for _, c := range cands {
		if len(c) < 4 || containsString(next, c) {
			continue
		}
		next = append(next, c)
	}
	sort.SliceStable(next, func(i, j int) bool { return len(next[i]) > len(next[j]) })
	s.secrets = next
}

func containsString(xs []string, v string) bool {
	for _, x := range xs {
		if x == v {
			return true
		}
	}
	return false
}

// Clean runs the pipeline for one line: ANSI strip, redaction, length cap.
func (s *Sink) Clean(raw string) string {
	line := StripANSI(raw)
	s.mu.Lock()
	secrets := s.secrets
	s.mu.Unlock()
	for _, sec := range secrets {
		line = strings.ReplaceAll(line, sec, Replacement)
	}
	return CutLine(RedactTokens(line))
}

// Write stores one line (it may still contain \r rewrites and colour codes).
// Past the cap it drops silently; it never blocks on the database.
func (s *Sink) Write(raw string) {
	line := s.Clean(raw)
	s.mu.Lock()
	for _, l := range s.collapse.Push(line, s.opt.Now()) {
		s.accept(l)
	}
	full := len(s.buf) >= s.opt.Batch
	s.mu.Unlock()
	if full {
		select {
		case s.kick <- struct{}{}:
		default:
		}
	}
}

// accept numbers and buffers one cleaned line, applying the cap. s.mu is held.
func (s *Sink) accept(line string) {
	if s.capped {
		return
	}
	if int(s.next) >= s.opt.MaxLines {
		s.capped = true
		line = TruncatedLine
	}
	s.buf = append(s.buf, Line{Seq: s.next, Ts: s.opt.Now(), Text: line})
	s.next++
}

// Writef is Write with formatting.
func (s *Sink) Writef(format string, a ...any) { s.Write(fmt.Sprintf(format, a...)) }

// Lines returns how many lines have been accepted so far.
func (s *Sink) Lines() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return int(s.next)
}

// Err returns the first database error, if any. A sink with an error keeps
// accepting lines but the build job should treat the build as an
// infrastructure fault.
func (s *Sink) Err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

func (s *Sink) loop() {
	defer close(s.done)
	t := time.NewTicker(s.opt.Interval)
	defer t.Stop()
	for {
		select {
		case <-s.stop:
			return
		case <-t.C:
			s.flush(false)
		case <-s.kick:
			s.flush(false)
		}
	}
}

// flush writes what is buffered. It uses its own context so a cancelled or
// timed-out build still gets its last lines out.
func (s *Sink) flush(force bool) {
	s.mu.Lock()
	if l, ok := s.collapse.Release(s.opt.Now(), force); ok {
		s.accept(l)
	}
	batch := s.buf
	s.buf = nil
	failed := s.err != nil
	s.mu.Unlock()
	if len(batch) == 0 || failed {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := s.store.WriteBatch(ctx, s.id, batch); err != nil {
		s.mu.Lock()
		s.err = errors.Join(s.err, err)
		s.mu.Unlock()
		if s.opt.Log != nil {
			s.opt.Log.Error("build log write failed", "build_id", s.id, "err", err)
		}
	}
}

// Close stops the goroutine and flushes everything. Call it before marking
// the build finished.
func (s *Sink) Close() error {
	s.once.Do(func() {
		close(s.stop)
		<-s.done
		s.flush(true)
	})
	return s.Err()
}

// Writer returns an io.Writer that splits its input into lines (a partial
// last line waits for its newline; Flush emits it).
func (s *Sink) Writer() *LineWriter { return &LineWriter{s: s} }

// LineWriter turns a byte stream into lines.
type LineWriter struct {
	s       *Sink
	partial string
}

// Write implements io.Writer.
func (w *LineWriter) Write(p []byte) (int, error) {
	data := w.partial + string(p)
	for {
		i := strings.IndexByte(data, '\n')
		if i < 0 {
			break
		}
		w.s.Write(data[:i])
		data = data[i+1:]
	}
	// Bound memory when a stream never sends a newline.
	if len(data) > 64*1024 {
		w.s.Write(data)
		data = ""
	}
	w.partial = data
	return len(p), nil
}

// Flush emits a pending partial line.
func (w *LineWriter) Flush() {
	if w.partial != "" {
		w.s.Write(w.partial)
		w.partial = ""
	}
}
