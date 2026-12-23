package backup

import (
	"context"
	"sort"
	"time"

	"github.com/ashis05/modulo/contracts"
)

// Item is one stored backup, as retention sees it. Callers build the list for
// ONE series (one database, or one kind of system object) from rows with
// status done, so the policy never mixes series and never touches a key that is
// not in a row.
type Item struct {
	ID   string // the row id, handed back to Mark
	Key  string // the object key
	Time time.Time
	Kind string // contracts.BackupDaily, BackupWeekly, BackupManual, BackupFinal
}

// Policy is how many of each kind to keep. A kind not listed here (final, or
// anything unknown) is kept for ever.
type Policy struct{ Daily, Weekly, Manual int }

// DefaultPolicy is: 7 daily, 4 weekly, 3 manual, no final.
var DefaultPolicy = Policy{Daily: 7, Weekly: 4, Manual: 3}

// SelectPrune returns the items retention would delete: for each kind with a
// limit, everything but the newest N by Time (ties broken by ID, so the answer
// is stable). It is pure.
func SelectPrune(items []Item, p Policy) []Item {
	limit := map[string]int{
		string(contracts.BackupDaily):  p.Daily,
		string(contracts.BackupWeekly): p.Weekly,
		string(contracts.BackupManual): p.Manual,
	}
	byKind := map[string][]Item{}
	for _, it := range items {
		if _, ok := limit[it.Kind]; ok {
			byKind[it.Kind] = append(byKind[it.Kind], it)
		}
	}
	var out []Item
	for kind, list := range byKind {
		sort.Slice(list, func(i, j int) bool {
			if !list[i].Time.Equal(list[j].Time) {
				return list[i].Time.After(list[j].Time)
			}
			return list[i].ID > list[j].ID
		})
		if n := limit[kind]; len(list) > n {
			out = append(out, list[n:]...)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

// Deleter removes one object. A missing object is not an error (Store.Delete).
type Deleter interface {
	Delete(ctx context.Context, key string) error
}

// PruneResult lists row ids by outcome.
type PruneResult struct {
	Pruned []string // object deleted
	Failed []string // delete failed: the row stays done with prune_failed, retried next time
}

// Prune applies the policy to items: it deletes each selected object, then calls
// mark(id, true) for a deleted one (the caller marks the row pruned) or
// mark(id, false) for a failed delete (the caller records prune_failed). It
// deletes only keys in items, never a listing of the prefix. A cancelled ctx
// stops the pass; what is left is retried by the next one. A mark error stops
// the pass and is returned (as an internal-coded error).
func Prune(ctx context.Context, store Deleter, items []Item, p Policy, mark func(ctx context.Context, id string, deleted bool) error) (PruneResult, error) {
	var res PruneResult
	for _, it := range SelectPrune(items, p) {
		if err := ctx.Err(); err != nil {
			return res, mapErr(ctx, err, contracts.BackupErrInterrupted)
		}
		deleted := store.Delete(ctx, it.Key) == nil
		if err := mark(ctx, it.ID, deleted); err != nil {
			return res, fail(contracts.BackupErrInternal)
		}
		if deleted {
			res.Pruned = append(res.Pruned, it.ID)
		} else {
			res.Failed = append(res.Failed, it.ID)
		}
	}
	return res, nil
}
