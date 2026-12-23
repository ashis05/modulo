package handler

import (
	"context"
	"encoding/json"
	"time"

	"github.com/ashis05/modulo/agent/internal/obs"
	"github.com/ashis05/modulo/agent/internal/obs/query"
	"github.com/ashis05/modulo/agent/internal/obs/search"
	"github.com/ashis05/modulo/contracts"
)

// Limits are the history scan's caps. Production values come from contracts;
// tests shrink them.
type Limits struct {
	PageLines int           // matching lines per answer (500)
	ResultMax int           // body bytes after redaction (1 MiB)
	ScanLines int           // lines scanned per request (40,000), counted in lines, never bytes
	ScanTime  time.Duration // wall-clock budget of the scan (12 s)
	LokiPage  int           // lines asked of Loki per call (2000)
}

// DefaultLimits are the contract's numbers.
func DefaultLimits() Limits {
	return Limits{
		PageLines: contracts.ObsPageLines, ResultMax: contracts.ObsResultMaxBytes,
		ScanLines: contracts.ObsScanMaxLines, ScanTime: contracts.ObsScanMaxSeconds * time.Second,
		LokiPage: contracts.ObsLokiPageLines,
	}
}

// resultReserve is what the lines leave free in the 1 MiB: the cursor (2,048
// characters), the other fields of the body and the 48 bytes of the sealed box.
const resultReserve = 4 << 10

// scanRequest is everything one history scan needs.
type scanRequest struct {
	Store   obs.LogStore
	Sel     query.Selection
	Red     obs.Redactor
	Matcher search.Matcher
	Range   query.Range
	Cursor  *cursor
	Now     func() time.Time
	Limits  Limits
	// Behind: report behind_seconds (a first page of a "last N" range).
	Behind bool
}

// scan is the loop that keeps the search from being an oracle: Loki
// calls newest first with the selector only, every line filtered to its
// container's window, REDACTED and cut, and only then compared with the search.
//
// Every observable of the result (lines, truncated, cursor, scan_limited,
// scanned_to, behind_seconds) and every Loki call depends on the redacted text
// and the timestamps only: never on how many raw lines matched, raw lengths or
// anything the search says. The search changes only which already-scanned lines
// are returned.
func scan(ctx context.Context, r scanRequest) (contracts.ObsLogsResult, error) {
	res := contracts.ObsLogsResult{Lines: []contracts.ObsLogLine{}}
	lim := r.Limits
	started := r.Now()

	end := r.Range.End
	var skip map[string]int // redacted-line hashes consumed before, at the cursor's nanosecond
	var sent, seen tracker
	if r.Cursor != nil {
		if r.Cursor.TS.Before(end) {
			end = r.Cursor.TS.Add(time.Nanosecond) // inclusive of the cursor's own nanosecond
		}
		skip = map[string]int{}
		for _, h := range r.Cursor.Hashes {
			skip[h]++
		}
		sent.start(r.Cursor)
		seen.start(r.Cursor)
	}

	// The sealed answer must fit the panel's 1 MiB (resultkeys.ts): the lines may
	// use ResultMax minus the room for the rest of the body (the cursor, the other
	// fields) and the 48 bytes the sealed box adds. Sizes are the JSON-encoded
	// ones (a "<" is six bytes), of REDACTED text only.
	budget := lim.ResultMax - resultReserve
	size := 2 // "[]"
	scanned := 0
	first := true
	var boundaryTS time.Time // paging: the oldest raw timestamp of the last page
	var boundarySeen map[[16]byte]int

	for {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		if !first && r.Now().Sub(started) >= lim.ScanTime {
			return limited(res, &seen, end), nil
		}
		raw, err := r.Store.Query(ctx, obs.LogQuery{Selector: r.Sel.Selector, Start: r.Range.Start, End: end, Limit: lim.LokiPage, Backward: true})
		if err != nil {
			return res, err
		}
		if len(raw) == 0 {
			return res, nil // range exhausted
		}
		full := len(raw) >= lim.LokiPage
		// Paging at equal timestamps: the page may have cut a nanosecond in two, so
		// the next call includes the last nanosecond again; skip what this scan
		// already consumed there.
		newInPage := 0
		// What the next page needs to know about the end of this one is taken now,
		// so each raw line can be let go as soon as it has been handled.
		last := raw[len(raw)-1].TS
		pageSeen := map[[16]byte]int{}
		if full {
			for _, l := range raw {
				if l.TS.Equal(last) {
					pageSeen[rawKey(l.Container, l.Text)]++
				}
			}
		}
		for i := range raw {
			l := raw[i]
			raw[i].Text = "" // released: nothing below reads raw[i] again
			// The budgets are checked for EVERY line, not only between pages: a
			// page can be 2,000 lines of 4 KB and each one costs redaction time.
			if err := ctx.Err(); err != nil {
				return res, err
			}
			if scanned > 0 && r.Now().Sub(started) >= lim.ScanTime {
				return limited(res, &seen, end), nil
			}
			if l.TS.Equal(boundaryTS) {
				k := rawKey(l.Container, l.Text)
				if boundarySeen[k] > 0 {
					boundarySeen[k]--
					continue
				}
			}
			newInPage++
			w, ok := query.Match(r.Sel.Windows, l.Container, l.TS)
			if !ok {
				continue
			}
			if first && r.Behind && res.BehindSeconds == nil {
				if b := int(r.Now().Sub(l.TS) / time.Second); b >= 5 && b <= 300 {
					res.BehindSeconds = &b
				}
			}
			text := r.Red.Redact(l.Text)
			h := lineHash(l.Container, text)
			if skip != nil && l.TS.Equal(r.Cursor.TS) && skip[h] > 0 {
				skip[h]--
				continue
			}
			scanned++
			seen.consume(l.TS, h)
			if r.Matcher.Match(text) {
				ll := contracts.ObsLogLine{TS: l.TS.UTC().Format(time.RFC3339Nano), Text: text, Deployment: w.Deployment}
				b, _ := json.Marshal(ll)
				if len(res.Lines) >= lim.PageLines || size+len(b)+1 > budget {
					res.Truncated = true
					res.Cursor = sent.cursor()
					return res, nil
				}
				size += len(b) + 1
				res.Lines = append(res.Lines, ll)
				sent.consume(l.TS, h)
			}
			if scanned >= lim.ScanLines {
				res.ScanLimited = true
				res.ScannedTo = l.TS.UTC().Format(time.RFC3339Nano)
				res.Cursor = seen.cursor()
				return res, nil
			}
		}
		first = false
		if !full {
			return res, nil
		}
		if last.Equal(boundaryTS) && newInPage == 0 {
			// A whole page at one nanosecond that was already consumed: step past it
			// (a line may be lost; never a loop).
			end = last
			boundaryTS, boundarySeen = time.Time{}, nil
			continue
		}
		// The next page re-fetches this whole nanosecond, so the counts are rebuilt
		// from this page alone.
		boundaryTS, boundarySeen = last, pageSeen
		end = last.Add(time.Nanosecond)
	}
}

// limited ends a scan that ran out of time between calls.
func limited(res contracts.ObsLogsResult, seen *tracker, end time.Time) contracts.ObsLogsResult {
	res.ScanLimited = true
	to := end
	if !seen.ts.IsZero() {
		to = seen.ts
	}
	res.ScannedTo = to.UTC().Format(time.RFC3339Nano)
	res.Cursor = seen.cursor()
	return res
}
