package cache

import (
	"context"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
	"k8s.io/utils/clock"
)

type description[V any] struct {
	v          V
	observedAt time.Time
	fromCache  bool
}

type Descriptions[V any] struct {
	clk     clock.Clock
	group   singleflight.Group
	mu      sync.Mutex
	entries map[Key]description[V]
	// gen counts Clear calls; a describe that started before one does not store.
	gen uint64
}

func NewDescriptions[V any](clk clock.Clock) *Descriptions[V] {
	return &Descriptions[V]{clk: clk, entries: map[Key]description[V]{}}
}

// cached returns the stored answer if it is younger than maxAge.
func (d *Descriptions[V]) cached(key Key, maxAge time.Duration) (description[V], bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	e, ok := d.entries[key]
	ok = ok && d.clk.Since(e.observedAt) < maxAge
	e.fromCache = true
	return e, ok
}

// Get returns the stored answer if it is younger than maxAge, otherwise calls describe once
// per key for all concurrent callers. A failed describe keeps the previous answer stored.
func (d *Descriptions[V]) Get(ctx context.Context, key Key, maxAge time.Duration,
	describe func(context.Context) (V, error)) (v V, observedAt time.Time, fromCache bool, err error) {
	if e, ok := d.cached(key, maxAge); ok {
		return e.v, e.observedAt, true, nil
	}
	r, err := shared(ctx, &d.group, key, func(dctx context.Context) (description[V], error) {
		// A flight that finished just before this one started may have stored a fresh answer.
		if e, ok := d.cached(key, maxAge); ok {
			return e, nil
		}
		d.mu.Lock()
		gen := d.gen
		d.mu.Unlock()
		observedAt := d.clk.Now()
		v, err := describe(dctx)
		if err != nil {
			return description[V]{}, err
		}
		e := description[V]{v: v, observedAt: observedAt}
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.gen == gen {
			d.entries[key] = e
		}
		return e, nil
	})
	return r.v, r.observedAt, r.fromCache, err
}

func (d *Descriptions[V]) Clear() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.gen++
	clear(d.entries)
}
