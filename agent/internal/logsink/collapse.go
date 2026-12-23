package logsink

import (
	"regexp"
	"strings"
	"time"
)

// This file collapses progress redraws (railpack and mise download bars).
// StripANSI already resolves "\r" rewrites inside one chunk, but a tool that
// redraws by printing a fresh "\n"-terminated line each time (what a pipe
// without a TTY gets) arrives as many separate lines. Those are folded here,
// after cleaning, so only the last redraw of a step is stored.
//
// No real railpack log was available when this was written (it needs the
// the server build logs), so the patterns are written from how mise, curl and
// docker-style progress read. testdata/progress.txt is a synthetic sample.
// To tune: copy a noisy log's lines into testdata/progress.txt and add its
// expected output to TestCollapseFixture.

// HoldFor is the longest a progress line waits for its replacement, so a slow
// download still shows a line every couple of seconds.
const HoldFor = 2 * time.Second

var (
	// percentRE matches "45%" and "12.5 %".
	percentRE = regexp.MustCompile(`\b\d{1,3}(?:\.\d+)?\s?%`)
	// sizesRE matches "12.3MiB/45.0MiB" and "3 kB / 10 kB".
	sizesRE = regexp.MustCompile(`(?i)\d+(?:\.\d+)?\s?[kmgt]?i?b\s*/\s*\d+(?:\.\d+)?\s?[kmgt]?i?b`)
	// barRE matches "[=====>   ]", "[#####     ]" or a run of block characters.
	barRE = regexp.MustCompile(`\[[#=> .-]{8,}\]|[█▓▒░▏▎▍▌▋▊▉]{3,}|#{8,}`)
	// notProgressRE: a line that reports a problem is never collapsed.
	notProgressRE = regexp.MustCompile(`(?i)\b(error|err!|fail(?:ed|ure)?|fatal|panic|warn(?:ing)?|denied|cannot|not found)\b`)
	// numberRE and barCharsRE normalise a progress line into its step key.
	numberRE   = regexp.MustCompile(`\d+(?:\.\d+)?`)
	barCharsRE = regexp.MustCompile(`[#=>.█▓▒░▏▎▍▌▋▊▉ -]{3,}`)
)

// progressKey reports whether line is a progress redraw (a percentage, a byte
// counter or a bar) and returns its step key: the line with numbers and bars
// removed, so redraws of one download share a key and another download does not.
func progressKey(line string) (key string, ok bool) {
	if notProgressRE.MatchString(line) {
		return "", false
	}
	if !percentRE.MatchString(line) && !sizesRE.MatchString(line) && !barRE.MatchString(line) {
		return "", false
	}
	k := numberRE.ReplaceAllString(line, "#")
	k = barCharsRE.ReplaceAllString(k, " ")
	return strings.TrimSpace(k), true
}

// Collapser keeps only the last of a run of progress lines from one step. It
// is not safe for concurrent use (the Sink calls it under its own lock).
type Collapser struct {
	held string
	key  string
	has  bool
	at   time.Time
}

// Push takes the next cleaned line and returns the lines to store now, in
// order. A progress line is held back until a different line arrives, a line
// with the same key replaces it, or Release is called.
func (c *Collapser) Push(line string, now time.Time) []string {
	key, prog := progressKey(line)
	if c.has && prog && key == c.key {
		c.held = line // same step redrawn: keep only the latest
		return nil
	}
	var out []string
	if c.has {
		out = append(out, c.held)
		c.has = false
	}
	if prog {
		c.held, c.key, c.has, c.at = line, key, true, now
		return out
	}
	return append(out, line)
}

// Release returns the held line if force is set or it has waited HoldFor.
func (c *Collapser) Release(now time.Time, force bool) (string, bool) {
	if !c.has || (!force && now.Sub(c.at) < HoldFor) {
		return "", false
	}
	c.has = false
	return c.held, true
}
