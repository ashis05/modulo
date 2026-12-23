// Package search is the history search: a plain substring test over lines that
// are ALREADY REDACTED. The search text never reaches Loki (the search
// oracle): matching raw text would let a searcher probe a redacted secret one
// piece at a time.
//
// There is no regular expression, no wildcard and no field syntax: every
// character of the search is literal.
package search

import (
	"errors"
	"strings"

	"github.com/ashis05/modulo/contracts"
)

// ErrInvalid is returned for a search that contracts.ValidObsSearch refuses. It
// never carries the text.
var ErrInvalid = errors.New("obs search: invalid search text")

// Matcher tests redacted lines. The zero value (and All) matches every line.
type Matcher struct {
	text          string
	caseSensitive bool
	active        bool
}

// All matches every line: a request with no search runs the same code path.
func All() Matcher { return Matcher{} }

// New builds a Matcher for a search the user typed. It refuses exactly what
// contracts.ValidObsSearch refuses (empty, over 200 characters, control
// characters, invalid UTF-8). Case-insensitive search lowercases both sides with
// strings.ToLower.
func New(text string, caseSensitive bool) (Matcher, error) {
	if !contracts.ValidObsSearch(text) {
		return Matcher{}, ErrInvalid
	}
	if !caseSensitive {
		text = strings.ToLower(text)
	}
	return Matcher{text: text, caseSensitive: caseSensitive, active: true}, nil
}

// Active reports whether this matcher filters at all.
func (m Matcher) Active() bool { return m.active }

// Match reports whether a REDACTED line contains the search. Pass only redacted
// text: matching raw text would reopen the search oracle.
func (m Matcher) Match(redacted string) bool {
	if !m.active {
		return true
	}
	if m.caseSensitive {
		return strings.Contains(redacted, m.text)
	}
	return strings.Contains(strings.ToLower(redacted), m.text)
}
