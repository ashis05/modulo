package deploy

import (
	"bytes"
	"io"
	"sync"
)

// maxReleasePartial is the longest line held back waiting for its newline.
const maxReleasePartial = 64 << 10

// lineSink is the part of logsink.Sink the release writer needs. Sink.Write
// redacts (env values, tokens), strips ANSI, cuts a line at 4000 characters and
// stops storing at 20,000 lines.
type lineSink interface{ Write(line string) }

// releaseWriter turns the release container's output (both streams) into whole
// lines for the sink. It never hands the sink half a line, so a secret value
// that arrives split across two writes is still one string when the sink
// redacts it. Nothing is kept beyond the current partial line.
type releaseWriter struct {
	mu      sync.Mutex
	sink    lineSink
	partial []byte
	// skipping is true after an over-long line was flushed: the rest of that
	// line (up to its newline) is dropped, so a value cannot be cut in the middle
	// and leak its first half.
	skipping bool
}

func newReleaseWriter(s lineSink) *releaseWriter { return &releaseWriter{sink: s} }

// NewLineWriter is the whole-line writer the release step uses, for the other
// places that stream a user command's output into a redacting sink (the rollback
// command). Close it once the container is gone.
func NewLineWriter(s interface{ Write(line string) }) io.WriteCloser { return newReleaseWriter(s) }

// Write implements io.Writer. It always accepts all of p.
func (w *releaseWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	rest := p
	for len(rest) > 0 {
		i := bytes.IndexByte(rest, '\n')
		if i < 0 {
			w.hold(rest)
			break
		}
		w.hold(rest[:i])
		w.emit()
		rest = rest[i+1:]
	}
	return len(p), nil
}

// hold adds bytes to the partial line, flushing it as one line when it is over
// the cap.
func (w *releaseWriter) hold(b []byte) {
	if w.skipping {
		return
	}
	w.partial = append(w.partial, b...)
	if len(w.partial) > maxReleasePartial {
		w.sink.Write(string(bytes.TrimSuffix(w.partial, []byte("\r"))))
		w.partial = w.partial[:0]
		w.skipping = true
	}
}

// emit ends the current line at a newline.
func (w *releaseWriter) emit() {
	if w.skipping {
		w.skipping = false
		return
	}
	w.sink.Write(string(bytes.TrimSuffix(w.partial, []byte("\r"))))
	w.partial = w.partial[:0]
}

// Close flushes a final line that had no newline. Call it once the container is
// gone; the writer is not used afterwards.
func (w *releaseWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.skipping && len(w.partial) > 0 {
		w.sink.Write(string(bytes.TrimSuffix(w.partial, []byte("\r"))))
	}
	w.partial = nil
	w.skipping = false
	return nil
}
