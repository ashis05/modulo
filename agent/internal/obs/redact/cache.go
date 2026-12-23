package redact

import (
	"context"
	"crypto/sha256"
	"runtime"
	"sort"
	"sync"
	"weak"
)

// Building a Redactor at the caps costs tens of MB and a second of CPU, and a
// tail rebuilds at every container restart. Three things keep that bounded:
//
//   - A Redactor is immutable, so one can serve every request that hides the
//     same set of values. Redactors are shared through a cache keyed by the
//     value set. The cache holds them WEAKLY: it never keeps one alive, so it
//     adds no memory, and an entry disappears when its last user is done.
//   - A request that brings no new value (a reload after a restart, a union
//     with a subset, a container whose values are known already) gets the
//     redactor it already has, and nothing is built.
//   - One agent-wide lock lets a single build run at a time. A waiter gives up
//     when its context ends. The lock is a leaf: whoever holds it does CPU work
//     only and takes no other lock, so it cannot deadlock with the history
//     limiter (which may be held by a caller waiting here).

var buildLock = make(chan struct{}, 1)

var cache = struct {
	mu sync.Mutex
	m  map[[32]byte]weak.Pointer[Redactor]
}{m: map[[32]byte]weak.Pointer[Redactor]{}}

// keyOf identifies a set of values.
func keyOf(set map[string]struct{}) [32]byte {
	vs := make([]string, 0, len(set))
	for v := range set {
		vs = append(vs, v)
	}
	sort.Strings(vs)
	h := sha256.New()
	var n [8]byte
	for _, v := range vs {
		l := len(v)
		for i := range n {
			n[i] = byte(l >> (8 * i))
		}
		h.Write(n[:])
		h.Write([]byte(v))
	}
	var k [32]byte
	h.Sum(k[:0])
	return k
}

func cacheGet(k [32]byte) *Redactor {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if wp, ok := cache.m[k]; ok {
		if r := wp.Value(); r != nil {
			return r
		}
		delete(cache.m, k)
	}
	return nil
}

func cachePut(k [32]byte, r *Redactor) {
	cache.mu.Lock()
	cache.m[k] = weak.Make(r)
	cache.mu.Unlock()
	runtime.AddCleanup(r, func(k [32]byte) {
		cache.mu.Lock()
		defer cache.mu.Unlock()
		if wp, ok := cache.m[k]; ok && wp.Value() == nil {
			delete(cache.m, k)
		}
	}, k)
}

// checkCaps applies the value caps to a set before anything is hashed or built.
func checkCaps(set map[string]struct{}) error {
	if len(set) > MaxValues {
		return ErrTooLarge
	}
	in := 0
	for v := range set {
		if len(v) > MaxValueBytes {
			return ErrTooLarge
		}
		in += len(v)
	}
	if in > MaxInputBytes {
		return ErrTooLarge
	}
	return nil
}

// shared returns the redactor for the value set with key k: from the cache, or
// built by build under the agent-wide lock (after a second look at the cache, so
// requests that queued for the same set build it once). ctx ends the wait.
func shared(ctx context.Context, k [32]byte, build func() (*Redactor, error)) (*Redactor, error) {
	if r := cacheGet(k); r != nil {
		return r, nil
	}
	select {
	case buildLock <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-buildLock }()
	if r := cacheGet(k); r != nil {
		return r, nil
	}
	r, err := build()
	if err != nil {
		return nil, err
	}
	cachePut(k, r)
	return r, nil
}

func setOf(values []string) map[string]struct{} {
	set := make(map[string]struct{}, len(values))
	for _, v := range values {
		set[v] = struct{}{}
	}
	return set
}

// covers reports whether every value of vs is already in r.
func (r *Redactor) covers(vs []string) bool {
	for _, v := range vs {
		if _, ok := r.values[v]; !ok {
			return false
		}
	}
	return true
}

// BuildContext is Build with a context that ends the wait for the build lock.
// The same value set always gives the same (shared, immutable) redactor while
// any user of it is alive.
func BuildContext(ctx context.Context, values []string) (*Redactor, error) {
	set := setOf(values)
	if err := checkCaps(set); err != nil {
		return nil, err
	}
	return shared(ctx, keyOf(set), func() (*Redactor, error) {
		b := newBuilder()
		for _, v := range values {
			if err := b.addValue(v); err != nil {
				return nil, err
			}
		}
		return b.finish(), nil
	})
}

// ExtendContext is Extend with a context. When r already hides every value,
// r itself is returned and nothing is built.
func (r *Redactor) ExtendContext(ctx context.Context, values []string) (*Redactor, error) {
	if r == nil {
		return BuildContext(ctx, values)
	}
	if r.failed {
		return nil, ErrTooLarge
	}
	if r.covers(values) {
		return r, nil
	}
	set := setOf(values)
	for v := range r.values {
		set[v] = struct{}{}
	}
	if err := checkCaps(set); err != nil {
		return nil, err
	}
	return shared(ctx, keyOf(set), func() (*Redactor, error) {
		b := newBuilder()
		b.seed(r)
		for _, v := range values {
			if err := b.addValue(v); err != nil {
				return nil, err
			}
		}
		return b.finish(), nil
	})
}

// UnionContext is Union with a context. When one side already hides everything
// the other does, that side is returned and nothing is built.
func (r *Redactor) UnionContext(ctx context.Context, o *Redactor) (*Redactor, error) {
	switch {
	case r == nil && o == nil:
		return Build(nil)
	case o == nil:
		if r.failed {
			return nil, ErrTooLarge
		}
		return r, nil
	case r == nil:
		if o.failed {
			return nil, ErrTooLarge
		}
		return o, nil
	case r.failed || o.failed:
		return nil, ErrTooLarge
	}
	if o.coveredBy(r) {
		return r, nil
	}
	if r.coveredBy(o) {
		return o, nil
	}
	set := make(map[string]struct{}, len(r.values)+len(o.values))
	for v := range r.values {
		set[v] = struct{}{}
	}
	for v := range o.values {
		set[v] = struct{}{}
	}
	if err := checkCaps(set); err != nil {
		return nil, err
	}
	return shared(ctx, keyOf(set), func() (*Redactor, error) {
		b := newBuilder()
		for _, x := range []*Redactor{r, o} {
			for _, n := range x.needles {
				if err := b.add(n, 0); err != nil {
					return nil, err
				}
			}
			for v := range x.values {
				if _, err := b.countValue(v); err != nil {
					return nil, err
				}
			}
		}
		return b.finish(), nil
	})
}

// coveredBy reports whether every value of r is in o.
func (r *Redactor) coveredBy(o *Redactor) bool {
	for v := range r.values {
		if _, ok := o.values[v]; !ok {
			return false
		}
	}
	return true
}
