// Package redact hides secrets in log lines. One Redactor serves history, live
// tail and crash lines; search matching, caps and cursors all work on its output.
//
// What it does for a line:
//
//  1. every known value (env values, database passwords, a database's
//     connection URL) AND its cheap encoded forms are searched in the ORIGINAL
//     line, and logsink.TokenSpans finds the token-shaped text (GitHub tokens,
//     bearer headers, URL passwords of any scheme, PEM blocks, JWTs) in the
//     same original line.
//     The two sets of spans are merged (overlapping or touching spans become one
//     marker) and replaced in one pass. Neither can break the other: an ordinary
//     value such as "postgres" or "https" cannot stop the URL-password pattern
//     from matching, and a token pattern cannot hide a value from the search;
//  2. a line over contracts.ObsLineMaxBytes is cut, with a marker. The cut is
//     LAST, so it can never leave half of a secret: redaction already happened.
//
// Minimums. A value of fewer than contracts.ObsMinSecretChars (4) characters is
// left alone, the same as deploy logs (secrets.minRedactLen): "1" or "on" would
// mangle every line. Outer newlines are stripped first, so "hunter2\n" is a
// single-line value; its whitespace-trimmed form is added too. A value with two
// or more non-empty lines (a PEM key, a JSON credential) cannot be matched whole
// because a log line never holds a newline, so each of its lines is a value on
// its own, with a higher minimum, MinLineChars (8, counted after trimming
// whitespace): a lone "{", "}" or "]," would otherwise hide every brace in the
// logs. "-----BEGIN ...-----" and "-----END ...-----" lines are public text and
// are kept.
//
// Encoded forms. For every needle the JSON-escaped form (with and without
// HTML escaping of < > &, and PHP's "\/"), the URL query-escaped and the URL
// path-escaped forms, JavaScript's encodeURIComponent form and the lowercase-hex
// spelling of each percent form (%2f) are searched too, when they differ from
// the plain text and meet the minimum. For a multi-line value the whole value in
// JSON-escaped form is searched as well (a PEM printed inside a JSON log line).
// A value shaped like a URL with a password (scheme://user:pw@host, also with an
// empty user) adds the password alone, as written and percent-decoded, with its
// own encoded forms: it may be logged on its own.
//
// Size. Everything is bounded (see the caps below): over a cap Build fails with
// ErrTooLarge and the caller ends the request with redaction_failed. Matching is
// one pass over the line with an Aho-Corasick automaton (matcher.go), so its
// cost does not grow with the number of values.
//
// Known gaps (a redactor on exact text cannot close these):
//   - a secret that the app transforms before logging (base64, hex, hashed,
//     split over two lines, reversed, partly masked);
//   - a value shorter than the minimum, and a short line of a multi-line value;
//   - double-encoded or otherwise unusual escaping (\u-escaped letters, double
//     JSON, HTML entities);
//   - a secret that never was in the app's env or its databases (a password the
//     user typed into the app, a token fetched at runtime) and that no token
//     pattern knows.
//
// Values are never logged, never put in an error and never kept beyond the
// Redactor's life (build one per request).
package redact

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/ashis05/modulo/agent/internal/logsink"
	"github.com/ashis05/modulo/agent/internal/obs"
	"github.com/ashis05/modulo/contracts"
)

const (
	// Marker replaces a hidden value. Always the same, so its length says nothing.
	Marker = logsink.Replacement
	// MinLineChars is the minimum length of one line of a multi-line value.
	MinLineChars = 8
	// CutMarker ends a line that was cut to the byte limit.
	CutMarker = " [line cut]"
)

// The caps. A Redactor is built per request, per tail and per crash, from values
// a project member controls, so every number is bounded BEFORE anything is
// allocated for it; over a cap the build is an error (ErrTooLarge), never a
// partial redactor.
//
// Worst case at the caps: MaxNeedleBytes of needle text and a trie of at most
// MaxNeedleBytes+1 nodes at 19 bytes, so up to about 20 MB. Measured at the
// worst LEGAL env (43 KB of the characters <>&/", whose encoded forms fill the
// needle cap: 1,007 KB of needles): 14 MB held and 25 MB allocated while it is
// built (the arrays are sized exactly, so building makes little garbage). Builds
// run one at a time agent-wide, and one immutable Redactor is shared by every
// request that hides the same set of values (cache.go). A line costs one pass
// over its bytes through the matcher (a few ns a byte) plus the token patterns,
// which dominate: 0.35 to 0.98 ms per KB in all, so a whole 256 KB raw line is
// 90 to 250 ms. There is no per-value work at match time.
const (
	// MaxValues is how many values one redactor is built from (env values plus
	// the database passwords and URLs of an app).
	MaxValues = 1024
	// MaxValueBytes is the longest single value (the panel's own limit).
	MaxValueBytes = 32 << 10
	// MaxInputBytes is the total size of all the values.
	MaxInputBytes = 512 << 10
	// MaxNeedles is how many distinct strings are searched for, encoded forms and
	// the lines of multi-line values included.
	MaxNeedles = 65536
	// MaxNeedleBytes is the total size of all those strings.
	MaxNeedleBytes = 1 << 20
)

// ErrTooLarge means the values to hide are over a cap. The caller fails the
// request (redaction_failed): lines are never shown with a partial redactor.
var ErrTooLarge = errors.New("redact: the values to hide are over the size limit")

// urlPassword is user:password@ in a URL of any scheme (postgres://, redis://,
// amqp://...), with an empty user too (redis://:pw@host). logsink's own pattern
// only knows http and https and is left as is (deploy logs unchanged); this one
// adds the other schemes for runtime logs.
var urlPassword = regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.-]{1,15}://)[^/\s:@]*:[^/\s@]+@`)

// Redactor implements obs.Redactor.
type Redactor struct {
	needles []string
	auto    *automaton
	// failed is a redactor that could not be built (see New): it hides every line.
	failed bool
	// what it was built from, so Extend can add values under the same caps. A
	// value that is the same as one already counted is counted once.
	nValues, inBytes, needleBytes int
	values                        map[string]struct{}
}

var _ obs.Redactor = (*Redactor)(nil)

// New is Build for callers that cannot handle an error (tests): over a cap it
// returns a redactor that hides every line, never a partial one. Production
// code calls Build.
func New(values []string) *Redactor {
	r, err := Build(values)
	if err != nil {
		return &Redactor{failed: true}
	}
	return r
}

// Build builds a Redactor from the values to hide: the app's env values (project
// and app level) and its linked databases' passwords, or a database's passwords
// and connection URL. Values below the minimum are ignored. Over a cap it
// returns ErrTooLarge.
func Build(values []string) (*Redactor, error) {
	return BuildContext(context.Background(), values)
}

// Extend returns a Redactor that hides everything r hides and the extra values
// too, under the same caps counted over both (the old values of a running
// container, for instance). r is unchanged. A nil r is an empty redactor.
// When r already hides every extra value, r itself is returned.
func (r *Redactor) Extend(values []string) (*Redactor, error) {
	return r.ExtendContext(context.Background(), values)
}

// builder collects needles under the caps.
type builder struct {
	seen                          map[string]struct{}
	values                        map[string]struct{}
	needles                       []string
	nValues, inBytes, needleBytes int
}

func newBuilder() *builder {
	return &builder{seen: map[string]struct{}{}, values: map[string]struct{}{}}
}

// countValue counts v once, however many times it is added (the database's copy
// and the running container's copy of an unchanged value are one value).
// false means v was counted already.
func (b *builder) countValue(v string) (bool, error) {
	if _, ok := b.values[v]; ok {
		return false, nil
	}
	b.nValues++
	b.inBytes += len(v)
	if len(v) > MaxValueBytes || b.nValues > MaxValues || b.inBytes > MaxInputBytes {
		return false, ErrTooLarge
	}
	b.values[v] = struct{}{}
	return true, nil
}

func (b *builder) seed(r *Redactor) {
	for _, n := range r.needles {
		b.seen[n] = struct{}{}
	}
	b.needles = append(b.needles, r.needles...)
	b.nValues, b.inBytes, b.needleBytes = r.nValues, r.inBytes, r.needleBytes
	for v := range r.values {
		b.values[v] = struct{}{}
	}
}

// add adds one needle when it is long enough and new.
func (b *builder) add(s string, min int) error {
	if utf8.RuneCountInString(s) < min {
		return nil
	}
	if _, ok := b.seen[s]; ok {
		return nil
	}
	if len(b.needles) >= MaxNeedles || b.needleBytes+len(s) > MaxNeedleBytes {
		return ErrTooLarge
	}
	b.seen[s] = struct{}{}
	b.needles = append(b.needles, s)
	b.needleBytes += len(s)
	return nil
}

// addWithForms adds s, its encoded forms and (for a URL) its password.
func (b *builder) addWithForms(s string, min int) error {
	if err := b.add(s, min); err != nil {
		return err
	}
	for _, f := range encodedForms(s) {
		if err := b.add(f, min); err != nil {
			return err
		}
	}
	for _, p := range urlPasswords(s) {
		if err := b.add(p, contracts.ObsMinSecretChars); err != nil {
			return err
		}
		for _, f := range encodedForms(p) {
			if err := b.add(f, contracts.ObsMinSecretChars); err != nil {
				return err
			}
		}
	}
	return nil
}

func (b *builder) addValue(v string) error {
	if fresh, err := b.countValue(v); err != nil || !fresh {
		return err
	}
	var lines []string // trimmed, non-empty
	for _, l := range strings.FieldsFunc(v, func(r rune) bool { return r == '\n' || r == '\r' }) {
		if t := strings.TrimSpace(l); t != "" {
			lines = append(lines, t)
		}
	}
	switch len(lines) {
	case 0:
		// Only whitespace: old behaviour kept a value of 4 spaces; hiding it
		// would mangle every line, so it is not a secret.
	case 1:
		if err := b.addWithForms(lines[0], contracts.ObsMinSecretChars); err != nil {
			return err
		}
		if raw := strings.Trim(v, "\r\n"); raw != lines[0] && !strings.ContainsAny(raw, "\r\n") {
			return b.addWithForms(raw, contracts.ObsMinSecretChars)
		}
	default:
		for _, t := range lines {
			if !isArmour(t) {
				if err := b.addWithForms(t, MinLineChars); err != nil {
					return err
				}
			}
		}
		// The whole value, as JSON writes it inside a log line. Without its outer
		// newlines: that form is a prefix of the one with them, and a trailing
		// "\n" is not a secret.
		for _, f := range jsonForms(strings.Trim(v, "\r\n")) {
			if err := b.add(f, MinLineChars); err != nil {
				return err
			}
		}
	}
	return nil
}

func (b *builder) finish() *Redactor {
	// Longest first (the order does not change the result, but it keeps the
	// work predictable).
	sort.SliceStable(b.needles, func(i, j int) bool {
		if len(b.needles[i]) != len(b.needles[j]) {
			return len(b.needles[i]) > len(b.needles[j])
		}
		return b.needles[i] < b.needles[j]
	})
	return &Redactor{
		needles: b.needles, auto: newAutomaton(b.needles),
		nValues: b.nValues, inBytes: b.inBytes, needleBytes: b.needleBytes, values: b.values,
	}
}

// TrimPartialSuffix drops from the end of s the longest run that is the start of
// one of the values to hide but not the whole value. Use it on a line that was
// cut by the READER (not by Cut): a value that straddles that cut cannot be
// matched, and its first part would show. A whole value at the end is kept (it
// is hidden by Redact). Linear in len(s).
func (r *Redactor) TrimPartialSuffix(s string) string {
	if r == nil || r.failed || r.auto == nil {
		return s
	}
	return s[:len(s)-r.auto.partialSuffix(s)]
}

// Union returns a Redactor that hides everything r hides and everything o
// hides, in one pass (so a line is cut only after both sets were applied). A live
// tail uses it when a deploy swaps the container: the new container's values are
// added and the old ones are kept for the rest of the tail. Either may be nil.
// The caps apply to the union: over them it returns ErrTooLarge.
func (r *Redactor) Union(o *Redactor) (*Redactor, error) {
	return r.UnionContext(context.Background(), o)
}

// jsonForms returns the JSON string content of s (no quotes), with HTML escaping
// and without.
func jsonForms(s string) []string {
	var out []string
	for _, html := range []bool{true, false} {
		var b bytes.Buffer
		enc := json.NewEncoder(&b)
		enc.SetEscapeHTML(html)
		if enc.Encode(s) != nil {
			continue
		}
		e := strings.TrimSuffix(b.String(), "\n")
		if len(e) >= 2 {
			out = append(out, e[1:len(e)-1])
		}
	}
	return out
}

// encodedForms are the cheap encodings of s that a logger may produce: JSON
// (with and without HTML escaping, and PHP's "\/"), URL query and path escaping,
// JavaScript's encodeURIComponent (which leaves ! ' ( ) * alone) and the
// lowercase-hex spelling of every percent-escape (%2f).
func encodedForms(s string) []string {
	js := jsonForms(s)
	out := append([]string(nil), js...)
	for _, j := range js {
		if strings.Contains(j, "/") {
			out = append(out, strings.ReplaceAll(j, "/", `\/`)) // PHP json_encode
		}
	}
	pcts := []string{url.QueryEscape(s), url.PathEscape(s), uriComponent(s)}
	out = append(out, pcts...)
	for _, p := range pcts {
		if l := lowerPercent(p); l != p {
			out = append(out, l)
		}
	}
	keep := out[:0]
	for _, f := range out {
		if f != s {
			keep = append(keep, f)
		}
	}
	return keep
}

// uriComponent is JavaScript's encodeURIComponent: everything but
// A-Z a-z 0-9 - _ . ! ~ * ' ( ) is escaped, with uppercase hex.
func uriComponent(s string) string {
	const hex = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9',
			strings.IndexByte("-_.!~*'()", c) >= 0:
			b.WriteByte(c)
		default:
			b.WriteByte('%')
			b.WriteByte(hex[c>>4])
			b.WriteByte(hex[c&15])
		}
	}
	return b.String()
}

// lowerPercent writes the hex digits of every %XX escape in lowercase.
func lowerPercent(s string) string {
	if !strings.Contains(s, "%") {
		return s
	}
	b := []byte(s)
	for i := 0; i+2 < len(b); i++ {
		if b[i] == '%' {
			for j := i + 1; j <= i+2; j++ {
				if b[j] >= 'A' && b[j] <= 'F' {
					b[j] += 'a' - 'A'
				}
			}
			i += 2
		}
	}
	return string(b)
}

// urlPasswords returns the password of a URL-shaped value (scheme://user:pw@host),
// as written and percent-decoded, so the password is hidden when it is logged
// alone. Empty when s is not such a URL or the password is shorter than the
// minimum.
func urlPasswords(s string) []string {
	i := strings.Index(s, "://")
	if i < 2 || i > 16 {
		return nil
	}
	rest := s[i+3:]
	end := strings.IndexAny(rest, "/?#")
	if end < 0 {
		end = len(rest)
	}
	auth := rest[:end]
	at := strings.LastIndexByte(auth, '@')
	if at < 0 {
		return nil
	}
	_, pw, ok := strings.Cut(auth[:at], ":")
	if !ok || pw == "" {
		return nil
	}
	var out []string
	add := func(p string) {
		if utf8.RuneCountInString(p) >= contracts.ObsMinSecretChars && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	add(pw)
	if d, err := url.PathUnescape(pw); err == nil {
		add(d)
	}
	if d, err := url.QueryUnescape(pw); err == nil {
		add(d)
	}
	return out
}

func isArmour(t string) bool {
	return strings.HasPrefix(t, "-----BEGIN ") && strings.HasSuffix(t, "-----") ||
		strings.HasPrefix(t, "-----END ") && strings.HasSuffix(t, "-----")
}

// Redact returns line with every known value and token hidden, cut to
// contracts.ObsLineMaxBytes. A nil Redactor still hides tokens and cuts. A
// redactor that failed to build (see New) hides the whole line.
func (r *Redactor) Redact(line string) string {
	if r != nil && r.failed {
		return Marker
	}
	var spans []logsink.Span
	if r != nil && r.auto != nil {
		spans = r.auto.spans(line, spans)
	}
	spans = append(spans, logsink.TokenSpans(line)...)
	for _, m := range urlPassword.FindAllStringSubmatchIndex(line, -1) {
		spans = append(spans, logsink.Span{Start: m[3], End: m[1] - 1})
	}
	return Cut(replaceSpans(line, spans))
}

// replaceSpans replaces the union of spans (overlapping or touching ones become
// one marker). Empty spans are ignored.
func replaceSpans(s string, spans []logsink.Span) string {
	kept := spans[:0:0]
	for _, sp := range spans {
		if sp.End > sp.Start {
			kept = append(kept, sp)
		}
	}
	if len(kept) == 0 {
		return s
	}
	sort.Slice(kept, func(i, j int) bool {
		if kept[i].Start != kept[j].Start {
			return kept[i].Start < kept[j].Start
		}
		return kept[i].End < kept[j].End
	})
	var b strings.Builder
	pos := 0
	cur := kept[0]
	flush := func(sp logsink.Span) {
		b.WriteString(s[pos:sp.Start])
		b.WriteString(Marker)
		pos = sp.End
	}
	for _, sp := range kept[1:] {
		if sp.Start <= cur.End {
			if sp.End > cur.End {
				cur.End = sp.End
			}
			continue
		}
		flush(cur)
		cur = sp
	}
	flush(cur)
	b.WriteString(s[pos:])
	return b.String()
}

// Cut shortens s to contracts.ObsLineMaxBytes, ending with CutMarker, on a
// character boundary. Call it only on redacted text.
func Cut(s string) string {
	s = strings.ToValidUTF8(s, "�")
	if len(s) <= contracts.ObsLineMaxBytes {
		return s
	}
	n := contracts.ObsLineMaxBytes - len(CutMarker)
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + CutMarker
}

// Size reports what the redactor holds: values, input bytes and needle bytes
// (against MaxValues, MaxInputBytes and MaxNeedleBytes).
func (r *Redactor) Size() (values, inputBytes, needleBytes int) {
	if r == nil {
		return 0, 0, 0
	}
	return r.nValues, r.inBytes, r.needleBytes
}
