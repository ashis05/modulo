package gateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
)

const maxFileBytes = 1 << 20

// window is one open access window from grants.json.
type window struct {
	ID      string
	Email   string
	Expires time.Time
	Access  string
}

// snapshot is an immutable view of grants.json.
type snapshot struct {
	byID    map[string]window
	byEmail map[string]window
}

func emptySnapshot() *snapshot {
	return &snapshot{byID: map[string]window{}, byEmail: map[string]window{}}
}

// normEmail trims and lower-cases an email, and returns "" for anything that is
// not plain ASCII, checked BEFORE lower-casing: Go lower-cases U+0130 (dotted
// capital I) to a plain "i", so "victim@gma\u0130l.com" would otherwise match the
// window of "victim@gmail.com", a different domain. The agent applies the same
// rule when it writes grants.json.
func normEmail(e string) string {
	e = strings.TrimSpace(e)
	for i := 0; i < len(e); i++ {
		if c := e[i]; c <= 0x20 || c >= 0x7f {
			return ""
		}
	}
	return strings.ToLower(e)
}

// find returns the open window for an email at now.
func (s *snapshot) find(email string, now time.Time) (window, bool) {
	w, ok := s.byEmail[email]
	if !ok || !now.Before(w.Expires) {
		return window{}, false
	}
	return w, true
}

func readLimited(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxFileBytes {
		return nil, errors.New("file too large")
	}
	return b, nil
}

// parseGrants turns the file body into a snapshot. Bad entries are skipped
// (never trusted); an unparsable document is an error and the caller treats it
// as "no windows".
func parseGrants(b []byte) (*snapshot, error) {
	var doc struct {
		Windows []struct {
			WindowID  string `json:"window_id"`
			Email     string `json:"email"`
			ExpiresAt string `json:"expires_at"`
			Access    string `json:"access"`
		} `json:"windows"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, fmt.Errorf("parse grants: %w", err)
	}
	s := emptySnapshot()
	for _, w := range doc.Windows {
		email := normEmail(w.Email)
		exp, err := time.Parse(time.RFC3339, w.ExpiresAt)
		if w.WindowID == "" || email == "" || err != nil || (w.Access != "read" && w.Access != "write") {
			continue
		}
		if _, dup := s.byID[w.WindowID]; dup {
			continue
		}
		win := window{ID: w.WindowID, Email: email, Expires: exp, Access: w.Access}
		// One email has at most one open window; if the file ever holds two,
		// the later-expiring one wins.
		if old, ok := s.byEmail[email]; ok {
			if !exp.After(old.Expires) {
				continue
			}
			delete(s.byID, old.ID)
		}
		s.byID[win.ID] = win
		s.byEmail[email] = win
	}
	return s, nil
}

// loadGrants never returns nil: a missing or invalid file is "no windows".
func loadGrants(path string) (*snapshot, error) {
	b, err := readLimited(path)
	if err != nil {
		return emptySnapshot(), err
	}
	s, err := parseGrants(b)
	if err != nil {
		return emptySnapshot(), err
	}
	return s, nil
}
