package logsink

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

// MaxLineLen is the longest stored line, in characters.
const MaxLineLen = 4000

// CutMarker ends a line that was cut at MaxLineLen.
const CutMarker = "… [line cut]"

var (
	// CSI (colours, cursor moves), OSC (titles, hyperlinks) and other
	// two-character escapes.
	ansiRE = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)|\x1b[@-Z\\-_]`)
	// Control characters other than tab (newline and \r are handled earlier).
	ctrlRE = regexp.MustCompile(`[\x00-\x08\x0b-\x1f\x7f]`)
)

// StripANSI removes escape sequences and resolves \r progress rewrites: of
// "10%\r50%\r100%" only "100%" is kept. A trailing newline is dropped.
func StripANSI(s string) string {
	s = strings.TrimRight(s, "\n")
	s = strings.TrimSuffix(s, "\r") // CRLF line ending
	s = ansiRE.ReplaceAllString(s, "")
	if strings.Contains(s, "\r") {
		parts := strings.Split(s, "\r")
		last := ""
		for _, p := range parts {
			if p != "" {
				last = p // the last non-empty state of the line
			}
		}
		s = last
	}
	return ctrlRE.ReplaceAllString(s, "")
}

// CutLine shortens s to MaxLineLen characters and marks the cut.
func CutLine(s string) string {
	if utf8.RuneCountInString(s) <= MaxLineLen {
		return s
	}
	r := []rune(s)
	return string(r[:MaxLineLen]) + CutMarker
}
