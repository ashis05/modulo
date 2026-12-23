package tail

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/obs"
	"github.com/ashis05/modulo/agent/internal/obs/rawredact"
	"github.com/ashis05/modulo/agent/internal/obs/redact"
	"github.com/ashis05/modulo/agent/internal/obs/redactload"
	"github.com/ashis05/modulo/contracts"
	"github.com/jackc/pgx/v5"
)

// session is one running tail. Only its own goroutine (run) touches everything
// except the ring, which the Docker reader writes.
type session struct {
	m      *Manager
	req    db.ObsRequest
	t      obs.Target
	isDB   bool
	key    []byte
	red    *redact.Redactor // the values hidden in every line; only ever grows
	ctx    context.Context
	cancel context.CancelFunc

	ring        *ring
	seq         int
	marks       []contracts.ObsMark
	lineCount   map[int]int // lines per result row still in the table (to count lost ones)
	start       time.Time
	lastRecheck time.Time
	lines       int // lines sent in total (a count, for the request row)
	pending     *pendingBatch
	carry       []contracts.ObsLogLine // lines that did not fit the last batch's size budget; sent first
	failures    int
	lastBatch   time.Time // when the last batch was written (the minimum gap)
	gate        *gate     // line and byte rates, applied to raw lines before redaction
}

// pendingBatch is a sealed batch the database refused; it is tried again before
// anything newer is written.
type pendingBatch struct {
	seq    int
	sealed []byte
	lines  int
}

// end says how a tail ends.
type end struct {
	status string // request status; "" = the request is already over, write nothing
	code   string // fixed code ("" for a cancel)
	ended  string // the last batch's Ended: a code or "cancelled"
}

var (
	endSilent    = end{}
	endCancelled = end{obs.StatusCancelled, "", "cancelled"}
)

func endedWith(code string) end { return end{obs.StatusEnded, code, code} }

// follower is the reader of one container.
type follower struct {
	cancel   context.CancelFunc
	done     chan struct{}
	err      error // set before done is closed
	panicked bool  // set before done is closed
	lastTS   time.Time
}

var endInternal = end{obs.StatusFailed, contracts.ObsErrInternal, contracts.ObsErrInternal}

// run is the whole life of a tail. A panic anywhere in it (a bug, never meant to
// happen) ends THIS tail with "internal" and nothing else: the panic value could
// hold log text, so only its type is logged.
func (s *session) run() {
	defer func() {
		if r := recover(); r != nil {
			s.m.d.Log.Error("obs tail panicked", "request_id", s.req.ID, "type", fmt.Sprintf("%T", r))
			s.cancel()
			func() {
				defer func() { _ = recover() }() // the last write must not take the agent down either
				s.finish(endInternal)
			}()
		}
	}()
	e := s.loop()
	s.cancel()
	s.finish(e)
}

// loop is the tail. It returns why the tail ends.
func (s *session) loop() end {
	opt := s.m.Opt
	flush := time.NewTicker(opt.Flush)
	defer flush.Stop()
	poll := time.NewTicker(opt.Poll)
	defer poll.Stop()

	var (
		cur          string    // the container being followed
		cur8         string    // the deployment's short id (apps)
		fw           *follower // nil when nothing is being followed
		lastTS       time.Time // newest line time of cur, to skip repeats after a re-follow
		first        = true
		stoppedAt    time.Time // when the app/database had no container (zero: it has one)
		missingSince time.Time // when the row's container was first not found in Docker
		downSince    time.Time // when the followed container stopped
		announced    bool
	)
	stopFollow := func() {
		if fw == nil {
			return
		}
		fw.cancel()
		<-fw.done
		if !fw.lastTS.IsZero() {
			lastTS = fw.lastTS
		}
		fw = nil
	}
	defer stopFollow()

	for {
		var done <-chan struct{}
		if fw != nil {
			done = fw.done
		}
		select {
		case <-s.ctx.Done():
			return endedWith(contracts.ObsErrAgentRestart)
		case <-flush.C:
			if err := s.flush(); err != nil {
				return s.flushFailed(err)
			}
		case <-s.ring.kick:
			if err := s.flush(); err != nil {
				return s.flushFailed(err)
			}
		case <-done:
			if fw.panicked {
				return endInternal
			}
			// The container ended its log (stopped, removed, or the stream broke).
			if !fw.lastTS.IsZero() {
				lastTS = fw.lastTS
			}
			fw = nil
			downSince = s.m.Now()
		case <-poll.C:
			if e, over := s.checks(); over {
				return e
			}
			s.sweepResults()
			res, err := s.resolve()
			switch {
			case errors.Is(err, errGone):
				return endedWith(contracts.ObsErrNoContainer)
			case err != nil:
				continue // a database hiccup: try again next second
			}
			if res.name == "" {
				// Nothing is running for this target. One mark, then wait for a
				// container (a deploy's cutover, an app start).
				if stoppedAt.IsZero() {
					stoppedAt = s.m.Now()
				}
				if !announced && cur != "" {
					announced = true
					s.mark("stopped", "app stopped", "")
				}
				if s.m.Now().Sub(stoppedAt) >= opt.SwapWait {
					return endedWith(contracts.ObsErrNoContainer)
				}
				continue
			}
			stoppedAt, announced = time.Time{}, false
			switch {
			case res.name != cur:
				// A new container: first start, or a deploy swapped it. The
				// redactor is rebuilt BEFORE a single line of the new container
				// is read: the target's values again (keeping every old one) and
				// the container's own values. A container that is not there yet
				// is waited for; the old one keeps being followed meanwhile.
				if s.nameTaken(res.name) {
					return endedWith(contracts.ObsErrNoContainer)
				}
				exists, err := s.prepareRedaction(res.name, !first)
				if err != nil {
					return endRedaction
				}
				if !exists {
					if missingSince.IsZero() {
						missingSince = s.m.Now()
					}
					if s.m.Now().Sub(missingSince) >= opt.SwapWait {
						return endedWith(contracts.ObsErrNoContainer)
					}
					continue
				}
				missingSince = time.Time{}
				stopFollow()
				if cur != "" {
					s.mark("deploy", "deployment "+res.dep8+" went live", res.dep8)
				}
				tailN := opt.FirstLines
				if !first {
					tailN = -1 // from the new container's start
				}
				first = false
				cur, cur8, lastTS, downSince = res.name, res.dep8, time.Time{}, time.Time{}
				fw = s.follow(cur, cur8, time.Time{}, tailN)
			case fw == nil:
				// The same container, but its log ended: a restart (a database, or
				// an app's restart policy), or a stop. Follow again after the last
				// line we saw; give up if it stays down.
				st, err := s.m.Docker.InspectState(s.ctx, cur)
				if err == nil && st.Exists && (st.Running || st.Restarting) {
					if _, err := s.prepareRedaction(cur, true); err != nil {
						return endRedaction
					}
					downSince = time.Time{}
					fw = s.follow(cur, cur8, lastTS, -1)
				} else if err == nil {
					if downSince.IsZero() {
						downSince = s.m.Now()
					}
					if s.m.Now().Sub(downSince) >= opt.SwapWait {
						return endedWith(contracts.ObsErrNoContainer)
					}
				}
			}
		}
	}
}

var endRedaction = end{obs.StatusFailed, contracts.ObsErrRedactionFailed, contracts.ObsErrRedactionFailed}

var errRedaction = errors.New("redaction values are not available")

// prepareRedaction makes the redactor ready for a container before a single line
// of it is read: with reload, the target's values are loaded again and the old
// ones are kept; then the container's OWN values (what it was started with, which
// an env edit may have changed since) are added. All of it under the redactor's
// size caps. exists is false when Docker does not know the container (nothing is
// changed then). Any failure ends the tail: nothing more is sent unredacted.
func (s *session) prepareRedaction(name string, reload bool) (exists bool, err error) {
	ctx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
	defer cancel()
	// The values to add are gathered first and added in ONE step: a restart that
	// brings nothing new (the common case) returns s.red itself and builds
	// nothing; anything new is one build, under the agent-wide build lock.
	var vals []string
	if reload {
		v, err := s.m.LoadValues(ctx, s.t)
		if err != nil {
			return false, errRedaction
		}
		vals = v
	}
	cvals, exists, err := redactload.ContainerValues(ctx, s.m.Docker, name)
	if err != nil {
		return false, errRedaction
	}
	if exists {
		vals = append(vals, cvals...)
	}
	out, err := s.red.ExtendContext(ctx, vals)
	if err != nil || out == nil {
		return false, errRedaction
	}
	s.red = out
	return exists, nil
}

// follow starts a reader for one container. since (when not zero) skips lines
// already sent. The redactor is fixed for this reader: it was built before.
func (s *session) follow(name, dep8 string, since time.Time, tail int) *follower {
	fctx, cancel := context.WithCancel(s.ctx)
	lines, errs := s.m.Docker.FollowLogs(fctx, name, since, tail)
	f := &follower{cancel: cancel, done: make(chan struct{}), lastTS: since}
	red := s.red
	go func() {
		defer close(f.done)
		defer func() {
			if r := recover(); r != nil {
				f.panicked = true
				s.m.d.Log.Error("obs tail reader panicked", "request_id", s.req.ID, "type", fmt.Sprintf("%T", r))
			}
		}()
		// Lines at or before `since` were sent before this reader started, but only
		// at the start: after a few seconds, or after the first newer line, a line
		// is new whatever its time says (a container clock that stepped back must
		// not silence the tail).
		skipping, opened := !since.IsZero(), s.m.Now()
		screenLines, screenBytes := 0, FirstScreenBytes
		if since.IsZero() && tail > 0 {
			screenLines = tail
		}
		for l := range lines {
			if skipping {
				if !l.TS.After(since) && s.m.Now().Sub(opened) < 3*time.Second {
					continue // sent before this reader started
				}
				skipping = false
			}
			f.lastTS = l.TS
			// Rates are applied to the RAW line, before any work is spent on it: a
			// noisy app cannot make this tail cost more than its share of CPU or
			// of the database. Dropped lines are counted ("skipped N").
			// The first screen (the lines read back when the tail starts) is not
			// charged to the rate gate, but it is bounded in lines (by the daemon's
			// tail count) and in bytes: FirstScreenBytes of raw text in all, then
			// the gate applies and the rest is counted as skipped.
			if screenLines > 0 {
				screenLines--
				if len(l.Text) <= screenBytes {
					screenBytes -= len(l.Text)
				} else {
					s.ring.addSkipped(1)
					continue
				}
			} else if !s.gate.allow(len(l.Text)) {
				s.ring.addSkipped(1)
				continue
			}
			s.ring.push(contracts.ObsLogLine{
				TS:         l.TS.UTC().Format(time.RFC3339Nano),
				Stream:     l.Stream,
				Text:       rawredact.Line(red, l.Text, l.Truncated),
				Deployment: dep8,
			})
		}
		select {
		case err := <-errs:
			f.err = err
		default:
		}
	}()
	return f
}

var errGone = errors.New("target gone")

type resolved struct{ name, dep8 string }

// resolve finds the container to follow from the database rows only. A name
// that is empty means nothing runs now; errGone means the target is deleted or
// being deleted.
func (s *session) resolve() (resolved, error) {
	ctx, cancel := context.WithTimeout(s.ctx, 5*time.Second)
	defer cancel()
	if s.isDB {
		row, err := s.m.d.Q.GetObsDatabaseTarget(ctx, db.GetObsDatabaseTargetParams{ID: s.t.ID, ProjectID: s.t.ProjectID})
		if errors.Is(err, pgx.ErrNoRows) {
			return resolved{}, errGone
		}
		if err != nil {
			return resolved{}, err
		}
		if row.Status == "deleting" {
			return resolved{}, errGone
		}
		return resolved{name: row.ContainerName.String}, nil
	}
	row, err := s.m.d.Q.GetObsTailTarget(ctx, db.GetObsTailTargetParams{ID: s.t.ID, ProjectID: s.t.ProjectID})
	if errors.Is(err, pgx.ErrNoRows) {
		return resolved{}, errGone
	}
	if err != nil {
		return resolved{}, err
	}
	if row.AppStatus == "deleting" {
		return resolved{}, errGone
	}
	if !row.ContainerName.Valid || row.ContainerName.String == "" || !row.DeploymentID.Valid {
		return resolved{}, nil
	}
	id := row.DeploymentID.UUID.String()
	return resolved{name: row.ContainerName.String, dep8: id[len(id)-8:]}, nil
}

// nameTaken is the "belongs to someone else" check of the history selectors: a
// name that is also another app's or a database's container is never followed.
func (s *session) nameTaken(name string) bool {
	ctx, cancel := context.WithTimeout(s.ctx, 5*time.Second)
	defer cancel()
	if s.isDB {
		r, err := s.m.d.Q.DatabaseContainerNameTaken(ctx, db.DatabaseContainerNameTakenParams{Name: name, ExceptDatabaseID: s.t.ID})
		return err != nil || r.Bool
	}
	r, err := s.m.d.Q.ContainerNameInUse(ctx, db.ContainerNameInUseParams{Name: name, ExceptAppID: s.t.ID})
	return err != nil || r.Bool
}

// checks reads the request row every poll (cancel, stale browser, age) and, once
// a minute, the requester's sign-in and role. over reports that the tail ends.
func (s *session) checks() (e end, over bool) {
	ctx, cancel := context.WithTimeout(s.ctx, 5*time.Second)
	defer cancel()
	row, err := s.m.d.Q.GetObsRequest(ctx, s.req.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return endSilent, true // the target was deleted (cascade)
	}
	if err != nil {
		return end{}, false
	}
	if row.Status != string(contracts.ObsRequestRunning) {
		return endSilent, true // the sweeper or the panel ended it already
	}
	now := s.m.Now()
	if row.CancelRequested {
		return endCancelled, true
	}
	seen := row.CreatedAt
	if row.LastSeenAt != nil {
		seen = *row.LastSeenAt
	}
	if now.Sub(seen) > s.m.Opt.Stale {
		return endedWith(contracts.ObsErrExpired), true
	}
	if now.Sub(s.start) >= s.m.Opt.MaxAge {
		return endedWith(contracts.ObsErrTimeout), true
	}
	if now.Sub(s.lastRecheck) >= s.m.Opt.Recheck {
		s.lastRecheck = now
		if !s.m.allowed(ctx, s.req, s.isDB) {
			return endedWith(contracts.ObsErrForbidden), true
		}
		if !s.m.targetExists(ctx, s.t) {
			return endedWith(contracts.ObsErrForbidden), true
		}
	}
	return end{}, false
}

func (s *session) mark(kind, text, dep string) {
	s.marks = append(s.marks, contracts.ObsMark{
		TS: s.m.Now().UTC().Format(time.RFC3339Nano), Kind: kind, Text: text, Deployment: dep,
	})
}

// flush writes whatever waits: one batch of at most BatchLines per call, and
// never sooner than MinGap after the last one (about 4 batches a second), so a
// noisy app cannot make a tail write faster. A failed write is kept and tried
// again; five failures in a row end the tail.
func (s *session) flush() error {
	if s.pending != nil {
		if err := s.write(s.pending.seq, s.pending.sealed, s.pending.lines); err != nil {
			return s.failed(err)
		}
		s.pending = nil
	}
	if !s.lastBatch.IsZero() && s.m.Now().Sub(s.lastBatch) < s.m.Opt.MinGap {
		return nil
	}
	if s.ring.len() == 0 && len(s.carry) == 0 && s.ring.pendingSkipped() == 0 && len(s.marks) == 0 {
		return nil
	}
	if err := s.writeBatch(""); err != nil {
		return s.failed(err)
	}
	return nil
}

func (s *session) failed(err error) error {
	s.failures++
	if s.failures >= 5 {
		return err
	}
	return nil
}

func (s *session) flushFailed(error) end {
	return end{obs.StatusFailed, contracts.ObsErrInternal, contracts.ObsErrInternal}
}

// maxBatchBody is the size a batch's JSON may reach. The panel takes a sealed
// body of 1 MiB plus the box's 48 bytes, and a batch over it would end the
// tail. A line is cut to 4 KB AFTER redaction but JSON writes a control
// character or < > & as six bytes, so 50 such lines are 1.2 MB: a batch is
// split by its encoded size. The margin is for the marks and the framing.
const maxBatchBody = 1<<20 - 64<<10

// fitBatch returns the longest prefix of lines whose JSON stays within budget
// (at least one line, so progress is always made) and the others, in order.
func fitBatch(lines []contracts.ObsLogLine, budget int) (fit, others []contracts.ObsLogLine) {
	// Worst case a byte of text is six bytes of JSON: no need to measure small batches.
	worst := 0
	for _, l := range lines {
		worst += 6*len(l.Text) + 256
	}
	if worst <= budget {
		return lines, nil
	}
	size := 0
	for i, l := range lines {
		b, err := json.Marshal(l)
		if err != nil {
			continue
		}
		size += len(b) + 1
		if size > budget && i > 0 {
			return lines[:i], append([]contracts.ObsLogLine(nil), lines[i:]...)
		}
	}
	return lines, nil
}

// writeBatch takes up to BatchLines from the ring, adds the pending marks and
// writes one sealed batch. ended (when set) makes it the last one.
func (s *session) writeBatch(ended string) error {
	lines, skipped := s.ring.take(s.m.Opt.BatchLines - len(s.carry))
	lines, s.carry = fitBatch(append(s.carry, lines...), maxBatchBody)
	// The last batch (ended) must be the last: lines that did not fit its size
	// budget go out first, in further batches, and the end marker after them.
	later := ""
	if ended != "" && len(s.carry) > 0 {
		later, ended = ended, ""
	}
	marks := s.marks
	s.marks = nil
	if skipped > 0 {
		marks = append(marks, contracts.ObsMark{
			TS: s.m.Now().UTC().Format(time.RFC3339Nano), Kind: "skipped", Count: skipped,
			Text: "skipped " + strconv.Itoa(skipped) + " lines",
		})
	}
	b := contracts.ObsTailBatch{Seq: s.seq, Lines: lines, Marks: marks, Skipped: skipped, Ended: ended}
	body, err := json.Marshal(b)
	if err != nil {
		return err
	}
	sealed, err := s.m.Sealer.SealTo(s.key, body)
	if err != nil {
		return err
	}
	seq := s.seq
	s.seq++
	s.lastBatch = s.m.Now()
	if err := s.write(seq, sealed, len(lines)); err != nil {
		s.pending = &pendingBatch{seq: seq, sealed: sealed, lines: len(lines)}
		return err
	}
	if later != "" {
		return s.writeBatch(later)
	}
	return nil
}

// write inserts one batch and tells the panel (the id only), in one transaction.
// It also keeps the table small: at most MaxResultRows rows per tail; rows deleted
// before the browser could have read them are counted as skipped lines.
func (s *session) write(seq int, sealed []byte, lines int) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(s.ctx), 10*time.Second)
	defer cancel()
	tx, err := s.m.d.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	q := s.m.d.Q.WithTx(tx)
	if err := q.InsertObsResult(ctx, db.InsertObsResultParams{
		RequestID: s.req.ID, Seq: int32(seq), SealedBody: sealed, TtlSeconds: contracts.ObsTailBatchTTL,
	}); err != nil {
		return err
	}
	var lost int
	if over := seq - s.m.Opt.MaxResultRows; over >= 0 {
		gone, err := q.TrimObsTailResults(ctx, db.TrimObsTailResultsParams{RequestID: s.req.ID, MaxSeq: int32(over)})
		if err != nil {
			return err
		}
		for _, g := range gone {
			if g.Recent {
				lost += s.lineCount[int(g.Seq)]
			}
			delete(s.lineCount, int(g.Seq))
		}
	}
	if _, err := tx.Exec(ctx, "SELECT pg_notify('obs_results', $1)", s.req.ID.String()); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	s.failures = 0
	s.lines += lines
	s.lineCount[seq] = lines
	if lost > 0 {
		s.ring.addSkipped(lost)
	}
	return nil
}

// sweepResults deletes this tail's expired rows (the sweeper only runs every 30 s).
func (s *session) sweepResults() {
	ctx, cancel := context.WithTimeout(s.ctx, 5*time.Second)
	defer cancel()
	_ = s.m.d.Q.DeleteExpiredObsResultsFor(ctx, s.req.ID)
}

// finish writes the last batch (everything still waiting, then Ended) and ends
// the request row. A silent end writes nothing: the request is over or gone.
func (s *session) finish(e end) {
	if e.status == "" {
		return
	}
	// The agent may be shutting down: finish with a context that survives that.
	fctx, cancel := context.WithTimeout(context.WithoutCancel(s.ctx), 10*time.Second)
	defer cancel()
	for range 8 {
		if s.pending != nil {
			if s.write(s.pending.seq, s.pending.sealed, s.pending.lines) != nil {
				break
			}
			s.pending = nil
		}
		if s.ring.len() <= s.m.Opt.BatchLines && len(s.carry) == 0 {
			break
		}
		if s.writeBatch("") != nil {
			break
		}
	}
	if s.pending == nil {
		_ = s.writeBatch(e.ended) // best effort: the panel also sees the row's status
	}
	ms := int(s.m.Now().Sub(s.start) / time.Millisecond)
	if err := s.m.finishRow(fctx, s.req.ID, e.status, e.code, s.lines, ms); err != nil {
		s.m.d.Log.Error("obs tail could not be ended", "request_id", s.req.ID)
		return
	}
	s.m.d.Log.Info("obs tail ended", "request_id", s.req.ID, "status", e.status, "code", e.code, "lines", s.lines, "ms", ms)
}
