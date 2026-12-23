package handler

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"
)

// maxCursorHashes bounds how many "already sent at this nanosecond" hashes a
// cursor carries. More lines than that at one nanosecond is not a log, it is an
// attack; past the bound a line may repeat, never vanish.
//
// The number is what keeps the ENCODED cursor under maxCursorLen: the wire form
// is 37 bytes plus 11 per hash (a quoted 8-character hash and a comma), 128
// hashes make 1,445 bytes and 1,927 base64 characters.
const maxCursorHashes = 128

// maxCursorLen is the longest cursor string, in and out: the panel's own limit
// (its zod schema accepts 2,048 characters), so a cursor this agent makes is one
// the panel passes on.
const maxCursorLen = 2048

var errBadCursor = errors.New("obs handler: bad cursor")

// cursor says where the next (older) page starts: the time of the last line
// consumed, and hashes of the redacted lines already consumed at exactly that
// nanosecond (so equal timestamps neither repeat nor vanish). It is built from
// redacted text and timestamps only, never from raw text or raw sizes.
type cursor struct {
	TS     time.Time
	Hashes []string
}

type cursorWire struct {
	V int      `json:"v"`
	T int64    `json:"t"` // unix nanoseconds
	H []string `json:"h,omitempty"`
}

func (c cursor) encode() string {
	hs := c.Hashes
	if len(hs) > maxCursorHashes {
		hs = hs[:maxCursorHashes]
	}
	for {
		b, _ := json.Marshal(cursorWire{V: 1, T: c.TS.UnixNano(), H: hs})
		if s := base64.RawURLEncoding.EncodeToString(b); len(s) <= maxCursorLen || len(hs) == 0 {
			return s
		}
		hs = hs[:len(hs)-1] // never over the limit; a line may repeat, never vanish
	}
}

func decodeCursor(s string) (cursor, error) {
	if len(s) == 0 || len(s) > maxCursorLen {
		return cursor{}, errBadCursor
	}
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return cursor{}, errBadCursor
	}
	var w cursorWire
	if err := json.Unmarshal(b, &w); err != nil || w.V != 1 || len(w.H) > maxCursorHashes {
		return cursor{}, errBadCursor
	}
	for _, h := range w.H {
		if len(h) != 8 {
			return cursor{}, errBadCursor
		}
		if _, err := hex.DecodeString(h); err != nil {
			return cursor{}, errBadCursor
		}
	}
	return cursor{TS: time.Unix(0, w.T).UTC(), Hashes: w.H}, nil
}

// lineHash identifies a redacted line within one nanosecond. The container is
// part of it because two containers can write at the same nanosecond.
func lineHash(container, redacted string) string {
	h := sha256.New()
	h.Write([]byte(container))
	h.Write([]byte{0})
	h.Write([]byte(redacted))
	return hex.EncodeToString(h.Sum(nil)[:4])
}

// rawKey identifies a raw line inside one scan (paging at equal timestamps). It
// is never output and never leaves this request.
func rawKey(container, text string) [16]byte {
	h := sha256.New()
	h.Write([]byte(container))
	h.Write([]byte{0})
	h.Write([]byte(text))
	var k [16]byte
	copy(k[:], h.Sum(nil))
	return k
}

// tracker follows the position of the last line consumed.
type tracker struct {
	ts     time.Time
	hashes []string
}

func (t *tracker) start(c *cursor) {
	if c != nil {
		t.ts, t.hashes = c.TS, append([]string(nil), c.Hashes...)
	}
}

func (t *tracker) consume(ts time.Time, hash string) {
	if !ts.Equal(t.ts) {
		t.ts, t.hashes = ts, t.hashes[:0:0]
	}
	if len(t.hashes) < maxCursorHashes {
		t.hashes = append(t.hashes, hash)
	}
}

func (t *tracker) cursor() string {
	if t.ts.IsZero() {
		return ""
	}
	return cursor{TS: t.ts, Hashes: t.hashes}.encode()
}
