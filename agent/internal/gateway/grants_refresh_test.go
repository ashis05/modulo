package gateway

import (
	"crypto/rsa"
	"sync"
	"testing"
	"time"
)

// Go lower-cases U+0130 (dotted capital I) to a plain "i", so an
// email with it would match the window of the plain-ASCII address.
func TestNonASCIIEmailNeverMatches(t *testing.T) {
	if got := normEmail("victim@gma\u0130l.com"); got != "" {
		t.Fatalf("normEmail(non-ASCII) = %q, want empty", got)
	}
	for _, e := range []string{"v\u00efctim@gmail.com", "victim@gmail.com\u200b", "vic tim@gmail.com", "\u212aelvin@gmail.com"} {
		if got := normEmail(e); got != "" {
			t.Errorf("normEmail(%q) = %q, want empty", e, got)
		}
	}
	if got := normEmail("  Victim@Gmail.COM "); got != "victim@gmail.com" {
		t.Fatalf("plain address: %q", got)
	}
	// A grants file with such an entry never admits anyone for it.
	s, err := parseGrants([]byte(`{"windows":[{"window_id":"w1","email":"victim@gma\u0130l.com","expires_at":"2099-01-01T00:00:00Z","access":"read"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := s.find("victim@gmail.com", time.Now()); ok {
		t.Fatal("a non-ASCII grant opened the ASCII address")
	}
	if len(s.byID) != 0 {
		t.Fatal("a non-ASCII grant was kept")
	}
}

// And through the front door: a token whose email has the dotted capital I is
// refused although an open window exists for the plain address.
func TestTokenWithNonASCIIEmailIsRefused(t *testing.T) {
	e := newEnv(t, nil)
	e.standard("victim@gmail.com", time.Hour)
	e.expectRefused(e.token(func(k *tok) { k.email = "victim@gma\u0130l.com" }), 401)
	if c, _, err := e.dial(e.token(func(k *tok) { k.email = "victim@gmail.com" })); err != nil {
		t.Fatalf("the plain address was refused: %v", err)
	} else {
		c.CloseNow()
	}
}

// grants.json is re-read during the handshake, so a window the
// agent has just written is seen at once, not up to Poll later.
func TestHandshakeSeesAFreshGrantsFile(t *testing.T) {
	e := newEnv(t, nil, func(c *Config) { c.Poll = time.Hour })
	e.setCerts(map[string]*rsa.PrivateKey{"kidA": keyA})
	e.sync()
	tkn := e.token()
	e.expectRefused(tkn, 403) // no window yet
	e.setGrants(testWin{ID: "w-fresh", Email: "alice@example.com", Expires: time.Now().Add(time.Hour)})
	c, resp, err := e.dial(tkn) // no Reload, no poll: the handshake reads the file
	if err != nil {
		t.Fatalf("a window written just now was not seen: %v (status %d)", err, status(resp))
	}
	c.CloseNow()
}

// ... and a replaced window cuts the live connection of the old one at once
// when the next handshake (or the 1 s poll) sees the new file.
func TestDefaultPollIsOneSecond(t *testing.T) {
	c := Config{}
	c.defaults()
	if c.Poll != time.Second {
		t.Fatalf("default Poll = %v, want 1s", c.Poll)
	}
}

// Two reloads that race (a handshake and the poll) must not leave the older
// read in place. The first one reads the old list and stalls; the second reads
// the new list and finishes; when the first goes on, the snapshot must still be
// the new one.
func TestRacingReloadsNeverBringBackAnOlderList(t *testing.T) {
	e := newEnv(t, nil, func(c *Config) { c.Poll = time.Hour })
	oldS := &snapshot{byID: map[string]window{"old": {ID: "old"}}, byEmail: map[string]window{}}
	newS := &snapshot{byID: map[string]window{"new": {ID: "new"}}, byEmail: map[string]window{}}
	stall := make(chan struct{})
	started := make(chan struct{})
	var mu sync.Mutex
	calls := 0
	fn := func(string) (*snapshot, error) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n == 1 {
			close(started)
			<-stall // the older read is slow to finish
			return oldS, nil
		}
		return newS, nil
	}
	e.gw.reloadMu.Lock()
	e.gw.load = fn
	e.gw.reloadMu.Unlock()
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); e.gw.reloadGrants() }()
	<-started
	go func() { defer wg.Done(); e.gw.reloadGrants() }()
	time.Sleep(100 * time.Millisecond) // the second reload gets as far as it can
	close(stall)
	wg.Wait()
	e.gw.mu.Lock()
	_, hasNew := e.gw.snap.byID["new"]
	_, hasOld := e.gw.snap.byID["old"]
	e.gw.mu.Unlock()
	if !hasNew || hasOld {
		t.Fatalf("the older list came back: new=%v old=%v", hasNew, hasOld)
	}
}
