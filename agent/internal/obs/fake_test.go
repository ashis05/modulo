package obs

import (
	"context"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/secrets"
)

func TestFakeLogStoreActsLikeLoki(t *testing.T) {
	t0 := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	f := &FakeLogStore{Lines: []RawLine{
		{TS: t0, Container: "modulo-a-11111111", Stream: "stdout", Text: "one"},
		{TS: t0.Add(time.Second), Container: "modulo-a-11111111", Stream: "stdout", Text: "two"},
		{TS: t0.Add(2 * time.Second), Container: "modulo-b-22222222", Stream: "stdout", Text: "other app"},
		{TS: t0.Add(3 * time.Second), Container: "modulo-a-11111111", Stream: "stderr", Text: "three"},
	}}
	sel := `{job="docker",host="testhost",container=~"modulo-a-11111111|modulo-c-33333333"}`
	got, err := f.Query(context.Background(), LogQuery{Selector: sel, Start: t0, End: t0.Add(3 * time.Second), Backward: true, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	// End is exclusive and other containers are not returned.
	if len(got) != 2 || got[0].Text != "two" || got[1].Text != "one" {
		t.Fatalf("got %+v", got)
	}
	got, _ = f.Query(context.Background(), LogQuery{Selector: sel, Start: t0, End: t0.Add(time.Minute), Limit: 1})
	if len(got) != 1 || got[0].Text != "one" {
		t.Fatalf("limit/forward: %+v", got)
	}
	// A misbehaving backend hands back everything; the agent's own filter must cope.
	f.ReturnUnselected = true
	got, _ = f.Query(context.Background(), LogQuery{Selector: sel, Start: t0, End: t0.Add(time.Minute), Limit: 10})
	if len(got) != 4 {
		t.Fatalf("ReturnUnselected: %d", len(got))
	}
	f.Err = ErrFake
	if _, err := f.Query(context.Background(), LogQuery{Selector: sel, Start: t0, End: t0.Add(time.Minute)}); err == nil {
		t.Fatal("injected error lost")
	}
}

func TestFakeSealerOnlyTheRightKeyOpens(t *testing.T) {
	agent, err := NewFakeSealer(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	other, err := NewFakeSealer(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sealed, keyID, err := agent.SealInput([]byte(`{"search":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	if plain, err := agent.OpenInput(sealed, keyID); err != nil || string(plain) != `{"search":"x"}` {
		t.Fatalf("own key: %q %v", plain, err)
	}
	if _, err := other.OpenInput(sealed, ""); err == nil {
		t.Fatal("another agent's key must not open it")
	}
	if _, err := other.OpenInput(sealed, keyID); err == nil {
		t.Fatal("a key id from another agent must be refused")
	}
	// The panel's result key: a throwaway keypair; only its owner opens the answer.
	kp, err := secrets.LoadOrCreate(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	body, err := agent.SealTo(kp.Public(), []byte("lines"))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := kp.Open(body); err != nil || string(got) != "lines" {
		t.Fatalf("result key: %q %v", got, err)
	}
	if _, err := agent.Keys.Open(body); err == nil {
		t.Fatal("the agent's own key must not open an answer sealed to the panel's key")
	}
}

func TestWindowContains(t *testing.T) {
	t0 := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	w := Window{Start: t0, End: t0.Add(time.Hour)}
	if !w.Contains(t0) || !w.Contains(t0.Add(time.Hour)) || w.Contains(t0.Add(-time.Nanosecond)) || w.Contains(t0.Add(time.Hour+time.Nanosecond)) {
		t.Fatal("window edges")
	}
	if !(Window{Start: t0}).Contains(t0.Add(1000 * time.Hour)) {
		t.Fatal("an open window has no end")
	}
	if !(Target{Kind: "database"}).IsDatabase() || (Target{Kind: "app"}).IsDatabase() {
		t.Fatal("IsDatabase")
	}
}

func TestFakeRedactor(t *testing.T) {
	r := FakeRedactor{Values: []string{"hunter22hunter", "hunter22", "abc"}}
	if got := r.Redact("pw=hunter22hunter and hunter22 and abc"); got != "pw=[redacted] and [redacted] and abc" {
		t.Fatalf("got %q", got)
	}
}
