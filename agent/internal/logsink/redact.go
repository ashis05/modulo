// Package logsink holds the text scrubbing shared by the agent's own logs and
// the build log pipeline.
package logsink

import "regexp"

// Replacement is what a matched secret becomes.
const Replacement = "[redacted]"

var patterns = []*regexp.Regexp{
	// GitHub tokens: ghp_ gho_ ghu_ ghs_ ghr_ and fine-grained github_pat_.
	regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{20,}`),
	regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{20,}`),
	// Authorization headers and bearer tokens.
	regexp.MustCompile(`(?i)\b(bearer|token|basic)\s+[A-Za-z0-9._~+/=-]{16,}`),
	// user:password@ inside a URL.
	regexp.MustCompile(`(?i)(https?://)[^/\s:@]+:[^/\s@]+@`),
	// PEM private key blocks (possibly cut off).
	regexp.MustCompile(`(?s)-----BEGIN [A-Z ]*PRIVATE KEY-----.*?(-----END [A-Z ]*PRIVATE KEY-----|$)`),
	// JWTs.
	regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]*`),
}

// RedactTokens replaces anything in s that looks like a credential.
func RedactTokens(s string) string {
	for i, re := range patterns {
		if i == 3 {
			s = re.ReplaceAllString(s, "${1}"+Replacement+"@")
			continue
		}
		s = re.ReplaceAllString(s, Replacement)
	}
	return s
}

// Span is a byte range [Start, End) of a string.
type Span struct{ Start, End int }

// TokenSpans returns the ranges of s that RedactTokens would replace, all found
// on the ORIGINAL text (RedactTokens applies the patterns one after another, so
// an earlier replacement can change what a later pattern sees; spans cannot).
// The ranges may overlap and are not sorted. For a URL password the range is the
// user:password part only, which RedactTokens also replaces.
func TokenSpans(s string) []Span {
	var out []Span
	for i, re := range patterns {
		for _, m := range re.FindAllStringSubmatchIndex(s, -1) {
			if i == 3 {
				out = append(out, Span{m[3], m[1] - 1}) // after the scheme, before the "@"
				continue
			}
			out = append(out, Span{m[0], m[1]})
		}
	}
	return out
}
