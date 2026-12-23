package dockerx

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strconv"
	"time"

	"github.com/moby/moby/client"
)

// FollowLogs asks the daemon for the container's output with
// timestamps on and splits the multiplexed stream into lines.
//
// Two facts about Docker's json-file driver shape the code below (both were
// checked against a real container):
//
//   - a line over 16 KB is stored as several "partial" messages, and the logs API
//     writes each message as its own stream frame. With timestamps on, EVERY frame
//     starts with a timestamp, partial ones included. A frame that does not end
//     with a newline is a partial: the next frame of the same stream continues the
//     same line. FollowLogs joins them, so a secret that crosses a 16 KB boundary
//     is whole again before anyone redacts it;
//   - nothing here cuts a line at 4 KB. A line is kept up to LogLineRawMax (256 KB),
//     past that only the start is kept and Truncated is set. The caller redacts the
//     whole line and cuts afterwards.
//
// Memory: the channel holds 4 lines, each at most LogLineRawMax, and the reader
// holds one line per stream being built. Frames are read with a bound.
func (d *Client) FollowLogs(ctx context.Context, name string, since time.Time, tail int) (<-chan LogLine, <-chan error) {
	lines := make(chan LogLine, 4)
	errs := make(chan error, 1)
	go func() {
		defer close(lines)
		fail := func(err error) {
			if ctx.Err() == nil {
				errs <- fmt.Errorf("follow logs %s: %w", name, err)
			}
		}
		send := func(l LogLine) bool {
			select {
			case lines <- l:
				return true
			case <-ctx.Done():
				return false
			}
		}
		st := &streamState{}
		opts := client.ContainerLogsOptions{ShowStdout: true, ShowStderr: true, Timestamps: true, Follow: true, Tail: tailArg(tail)}
		if !since.IsZero() {
			opts.Since = since.UTC().Format(time.RFC3339Nano)
			st.newest = since.UTC().Add(-time.Nanosecond) // a frame AT since is a line start (the daemon is inclusive); older may be a continuation
		}
		if tail >= 0 && since.IsZero() {
			// The daemon counts Docker's 16 KB PARTS, not lines, so the first
			// piece it returns can be the end of a long line (half a secret at its
			// start). Ask for one more than needed in a first, finite read, decide
			// from how many pieces came back, and follow from where it ended.
			frames, err := d.snapshotFrames(ctx, name, tail+1)
			if err != nil {
				fail(err)
				return
			}
			st.window(frames, tail)
			for _, f := range frames {
				if tail > 0 && !st.feedFrame(f.stream, f.payload, f.over, send) {
					return
				}
			}
			st.endSnapshot()
			opts.Tail = "all"
			if !st.after.IsZero() {
				opts.Since = st.after.UTC().Format(time.RFC3339Nano)
			}
		}
		rc, err := d.c.ContainerLogs(ctx, name, opts)
		if err != nil {
			fail(err)
			return
		}
		defer rc.Close()
		if err := st.read(ctx, rc, send); err != nil {
			fail(err)
		}
	}()
	return lines, errs
}

// frameData is one stream frame kept from a finite read.
type frameData struct {
	stream  byte
	payload []byte
	over    bool
}

// snapshotFrames reads the last n messages of a container (no following) as
// frames. Bounded: n frames of at most frameCap bytes, and n is a handful.
func (d *Client) snapshotFrames(ctx context.Context, name string, n int) ([]frameData, error) {
	rc, err := d.c.ContainerLogs(ctx, name, client.ContainerLogsOptions{
		ShowStdout: true, ShowStderr: true, Timestamps: true, Tail: strconv.Itoa(n),
	})
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	var frames []frameData
	_, err = readFrames(ctx, rc, func(stream byte, payload []byte, over bool) bool {
		frames = append(frames, frameData{stream, append([]byte(nil), payload...), over})
		return true
	})
	return frames, err
}

func tailArg(tail int) string {
	switch {
	case tail < 0:
		return "all"
	case tail == 0:
		return "0"
	}
	return strconv.Itoa(tail)
}

// frameCap bounds how much of one stream frame is kept; Docker's own frames are
// about 16 KB, so this is never reached with the json-file driver.
const frameCap = LogLineRawMax + 64

var errNotMultiplexed = errors.New("the log stream is not multiplexed (a TTY container?)")

// frameIndex maps a frame's stream type to the builder it feeds (0 is stdout).
func frameIndex(stream byte) int {
	if stream == 2 {
		return 2
	}
	return 1
}

func streamName(i int) string {
	if i == 2 {
		return "stderr"
	}
	return "stdout"
}

// streamState is everything the reader remembers between frames: the line being
// built per stream, which streams are skipping the rest of a line whose start was
// cut off by the tail window, and the time up to which frames were seen already.
type streamState struct {
	asm   [3]assembler
	drop  [3]bool
	after time.Time
	// newest is the newest time of what was already read (the finite read, or the
	// `since` of a re-follow). The first frame of each stream in the follow that is
	// not newer than it (or has no time) may be the continuation of a line whose
	// start we did not see, so it is dropped up to its newline: if unsure, drop.
	newest time.Time
	// now is the clock for the replay window (default time.Now; tests set it).
	now func() time.Time
}

// replayWindow is how long, after a follow opens, frames at or before `after`
// are taken for a repeat of what the finite read already showed. Past it (or
// after the first newer frame) every frame is new: a clock that stepped back
// must not silence a tail for longer than this.
const replayWindow = 3 * time.Second

// endSnapshot is called after the finite read's frames were fed. A line that is
// still being written (its first parts came, its end did not) is dropped with
// the rest of it: the later parts carry the first part's timestamp, so they
// cannot be told from a repeat, and keeping the start would glue the next line
// onto it. Showing text that starts mid-line is worse than losing one line.
func (st *streamState) endSnapshot() {
	for i := 1; i <= 2; i++ {
		if st.asm[i].pending {
			st.asm[i] = assembler{buf: st.asm[i].buf[:0]}
			st.drop[i] = true
		}
	}
}

// window decides, from the finite read of tail+1 messages, what to skip.
//
// The daemon counts parts, so when tail+1 pieces came back the window may begin
// in the middle of a line, on EITHER stream (each stream's first piece may be the
// end of a line that started before the window). Then the first piece of each
// stream, and everything up to the end of its line, is dropped; a piece that ends
// with a newline is the end of a line. With fewer than tail+1 pieces the window is
// the whole log and nothing is dropped. For tail 0 nothing is sent from the read:
// only a line in progress on the stream of the last piece is skipped to its end.
func (st *streamState) window(frames []frameData, tail int) {
	for _, f := range frames {
		if ts, _ := splitTimestamp(f.payload); ts.After(st.after) {
			st.after = ts // the newest piece seen (the follow starts after it)
		}
	}
	switch {
	case len(frames) == 0:
	case tail == 0:
		last := frames[len(frames)-1]
		if _, text := splitTimestamp(last.payload); !bytes.HasSuffix(text, []byte{'\n'}) {
			st.drop[frameIndex(last.stream)] = true
		}
	case len(frames) >= tail+1:
		for _, f := range frames {
			st.drop[frameIndex(f.stream)] = true
		}
	}
}

// feedFrame adds one frame. false means the context ended.
func (st *streamState) feedFrame(stream byte, payload []byte, over bool, send func(LogLine) bool) bool {
	i := frameIndex(stream)
	_, text := splitTimestamp(payload)
	if st.drop[i] {
		if bytes.HasSuffix(text, []byte{'\n'}) {
			st.drop[i] = false // the end of the line whose start was cut off
		}
		return true
	}
	return st.asm[i].feed(payload, over, streamName(i), send)
}

// read follows r until it ends, then sends a last line that never got its newline.
func (st *streamState) read(ctx context.Context, r io.Reader, send func(LogLine) bool) error {
	now := st.now
	if now == nil {
		now = time.Now
	}
	replayEnds := now().Add(replayWindow)
	if st.after.After(st.newest) {
		st.newest = st.after
	}
	var started [3]bool
	done, err := readFrames(ctx, r, func(stream byte, payload []byte, over bool) bool {
		fts, _ := splitTimestamp(payload)
		if !st.after.IsZero() {
			if ts := fts; !ts.IsZero() {
				switch {
				case st.drop[frameIndex(stream)]:
					// The rest of a line being dropped: it goes to feedFrame, which
					// drops it up to the frame that ends the line, whatever its time.
				case ts.After(st.after):
					st.after = time.Time{} // the replay is over: everything is new
				case now().Before(replayEnds):
					return true // already seen in the finite read
				default:
					st.after = time.Time{} // a clock that stepped back: new lines
				}
			}
		}
		if i := frameIndex(stream); !started[i] {
			started[i] = true
			if !st.newest.IsZero() && (fts.IsZero() || !fts.After(st.newest)) {
				st.drop[i] = true
			}
		}
		return st.feedFrame(stream, payload, over, send)
	})
	if err != nil || !done {
		return err
	}
	// The end of the stream: a line that never got its newline is still a line.
	for i := 1; i <= 2; i++ {
		if !st.asm[i].flush(streamName(i), send) {
			return nil
		}
	}
	return nil
}

// splitLogStream reads Docker's multiplexed log stream (8-byte frame headers:
// stream type, three zero bytes, big-endian payload size) and sends complete
// lines on out. It returns nil at a clean end of stream.
func splitLogStream(ctx context.Context, r io.Reader, out chan<- LogLine) error {
	send := func(l LogLine) bool {
		select {
		case out <- l:
			return true
		case <-ctx.Done():
			return false
		}
	}
	return (&streamState{}).read(ctx, r, send)
}

// readFrames reads frames and hands each to fn (its payload is only valid during
// the call). done is true when the stream ended cleanly (or the daemon closed it),
// false when fn stopped it; an error is a stream that is not usable.
func readFrames(ctx context.Context, r io.Reader, fn func(stream byte, payload []byte, over bool) bool) (done bool, err error) {
	var hdr [8]byte
	payload := make([]byte, 0, 32<<10)
	for {
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			if err == io.EOF || errors.Is(err, io.ErrUnexpectedEOF) {
				return true, nil // the daemon closed (mid-header: the container is gone)
			}
			return false, err
		}
		if hdr[0] > 3 || hdr[1] != 0 || hdr[2] != 0 || hdr[3] != 0 {
			return false, errNotMultiplexed
		}
		size := int64(binary.BigEndian.Uint32(hdr[4:]))
		keep := min(size, int64(frameCap))
		if int64(cap(payload)) < keep {
			payload = make([]byte, 0, keep)
		}
		payload = payload[:keep]
		if _, err := io.ReadFull(r, payload); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return true, nil
			}
			return false, err
		}
		over := size > keep
		if over {
			if _, err := io.CopyN(io.Discard, r, size-keep); err != nil {
				return true, nil
			}
		}
		if hdr[0] == 3 {
			return false, errors.New("the daemon reported a log stream error")
		}
		if !fn(hdr[0], payload, over) {
			return false, nil
		}
		if ctx.Err() != nil {
			return false, nil
		}
	}
}

// assembler builds the current line of one stream from frames.
type assembler struct {
	buf       []byte
	ts        time.Time
	pending   bool // some of the current line has been received
	truncated bool
}

// feed adds one frame's payload (a timestamp, a space, then text). It sends each
// completed line through send; false means the context ended.
func (a *assembler) feed(payload []byte, overflow bool, stream string, send func(LogLine) bool) bool {
	ts, text := splitTimestamp(payload)
	if !a.pending {
		a.ts = ts
	}
	for {
		i := bytes.IndexByte(text, '\n')
		if i < 0 {
			a.add(text)
			a.pending = a.pending || len(text) > 0
			break
		}
		a.add(text[:i])
		text = text[i+1:]
		if !a.emit(stream, send) {
			return false
		}
		a.ts = ts // the rest of the frame (if any) is a new line
	}
	if overflow {
		// A frame past the cap lost its end, and with it the newline: end the line here.
		a.truncated = true
		return a.emit(stream, send)
	}
	return true
}

func (a *assembler) add(p []byte) {
	if room := LogLineRawMax - len(a.buf); len(p) > room {
		p = p[:max(room, 0)]
		a.truncated = true
	}
	a.buf = append(a.buf, p...)
}

func (a *assembler) emit(stream string, send func(LogLine) bool) bool {
	text := bytes.TrimSuffix(a.buf, []byte{'\r'})
	l := LogLine{TS: a.ts, Stream: stream, Text: string(text), Truncated: a.truncated}
	a.buf = a.buf[:0]
	a.pending, a.truncated = false, false
	if l.TS.IsZero() {
		l.TS = time.Now().UTC()
	}
	return send(l)
}

func (a *assembler) flush(stream string, send func(LogLine) bool) bool {
	if !a.pending && len(a.buf) == 0 {
		return true
	}
	return a.emit(stream, send)
}

// splitTimestamp removes the leading "2006-01-02T15:04:05.999999999Z " from a
// frame. A frame without one (or with something that is not a time) is returned
// whole with a zero time.
func splitTimestamp(p []byte) (time.Time, []byte) {
	end := bytes.IndexByte(p, ' ')
	if end < 20 || end > 40 {
		return time.Time{}, p
	}
	ts, err := time.Parse(time.RFC3339Nano, string(p[:end]))
	if err != nil {
		return time.Time{}, p
	}
	return ts.UTC(), p[end+1:]
}
