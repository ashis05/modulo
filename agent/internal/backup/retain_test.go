package backup

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"testing"
	"time"
)

func series() []Item {
	base := time.Date(2026, 12, 1, 22, 30, 0, 0, time.UTC)
	var items []Item
	for i := range 12 {
		items = append(items, Item{ID: fmt.Sprintf("d%02d", i), Key: fmt.Sprintf("k/daily/%02d", i), Kind: "daily", Time: base.Add(time.Duration(i) * 24 * time.Hour)})
	}
	for i := range 6 {
		items = append(items, Item{ID: fmt.Sprintf("w%02d", i), Key: fmt.Sprintf("k/weekly/%02d", i), Kind: "weekly", Time: base.Add(time.Duration(i) * 7 * 24 * time.Hour)})
	}
	for i := range 5 {
		items = append(items, Item{ID: fmt.Sprintf("m%02d", i), Key: fmt.Sprintf("k/manual/%02d", i), Kind: "manual", Time: base.Add(time.Duration(i) * time.Hour)})
	}
	items = append(items,
		Item{ID: "f0", Key: "k/final/0", Kind: "final", Time: base.AddDate(-1, 0, 0)},
		Item{ID: "f1", Key: "k/final/1", Kind: "final", Time: base.AddDate(-2, 0, 0)},
		Item{ID: "x0", Key: "k/other/0", Kind: "something-new", Time: base.AddDate(-3, 0, 0)})
	return items
}

func ids(items []Item) []string {
	var out []string
	for _, it := range items {
		out = append(out, it.ID)
	}
	sort.Strings(out)
	return out
}

func TestSelectPruneKeepsExactlyTheRightSet(t *testing.T) {
	gone := ids(SelectPrune(series(), DefaultPolicy))
	// 12 daily -> the 5 oldest (00..04) go; 6 weekly -> 2 oldest; 5 manual -> 2 oldest.
	want := []string{"d00", "d01", "d02", "d03", "d04", "m00", "m01", "w00", "w01"}
	if fmt.Sprint(gone) != fmt.Sprint(want) {
		t.Fatalf("pruned %v, want %v", gone, want)
	}
	// Nothing to prune below the limits, and an empty list is fine.
	if got := SelectPrune(series()[:3], DefaultPolicy); len(got) != 0 {
		t.Fatalf("pruned %v from 3 rows", got)
	}
	if got := SelectPrune(nil, DefaultPolicy); len(got) != 0 {
		t.Fatal("pruned from nothing")
	}
}

func TestSelectPruneTieIsStable(t *testing.T) {
	at := time.Now()
	items := []Item{{ID: "a", Key: "a", Kind: "daily", Time: at}, {ID: "b", Key: "b", Kind: "daily", Time: at}, {ID: "c", Key: "c", Kind: "daily", Time: at}}
	first := ids(SelectPrune(items, Policy{Daily: 1}))
	for range 10 {
		if got := ids(SelectPrune(items, Policy{Daily: 1})); fmt.Sprint(got) != fmt.Sprint(first) {
			t.Fatalf("not stable: %v vs %v", got, first)
		}
	}
	if len(first) != 2 {
		t.Fatalf("pruned %v", first)
	}
}

type fakeDeleter struct {
	deleted []string
	fail    map[string]bool
}

func (f *fakeDeleter) Delete(_ context.Context, key string) error {
	if f.fail[key] {
		return errors.New("boom: secret-body")
	}
	f.deleted = append(f.deleted, key)
	return nil
}

func TestPruneDeletesOnlyItemKeysAndMarks(t *testing.T) {
	d := &fakeDeleter{fail: map[string]bool{"k/daily/01": true}}
	marked := map[string]bool{}
	res, err := Prune(context.Background(), d, series(), DefaultPolicy, func(_ context.Context, id string, deleted bool) error {
		marked[id] = deleted
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(ids(itemsOf(res.Failed))) != "[d01]" || len(res.Pruned) != 8 {
		t.Fatalf("pruned %v failed %v", res.Pruned, res.Failed)
	}
	if marked["d01"] || !marked["d00"] || len(marked) != 9 {
		t.Fatalf("marks %v", marked)
	}
	for _, k := range d.deleted {
		found := false
		for _, it := range series() {
			found = found || it.Key == k
		}
		if !found {
			t.Fatalf("deleted a key outside the rows: %s", k)
		}
		if k == "k/final/0" || k == "k/final/1" || k == "k/other/0" {
			t.Fatalf("deleted a protected key: %s", k)
		}
	}
	// A failed delete leaves the row for the next pass, which now succeeds.
	d.fail = nil
	res, err = Prune(context.Background(), d, series(), DefaultPolicy, func(context.Context, string, bool) error { return nil })
	if err != nil || len(res.Failed) != 0 {
		t.Fatalf("retry: %v %v", err, res)
	}
}

func itemsOf(idsIn []string) []Item {
	var out []Item
	for _, id := range idsIn {
		out = append(out, Item{ID: id})
	}
	return out
}

func TestPruneStopsOnCancelAndMarkError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Prune(ctx, &fakeDeleter{}, series(), DefaultPolicy, func(context.Context, string, bool) error { return nil }); err == nil {
		t.Fatal("cancelled prune did not stop")
	}
	_, err := Prune(context.Background(), &fakeDeleter{}, series(), DefaultPolicy, func(context.Context, string, bool) error { return errors.New("db down") })
	if CodeOf(err) != "internal" {
		t.Fatalf("code %q", CodeOf(err))
	}
}
