package cache

import (
	"context"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
	"k8s.io/utils/clock"
)

type Classifier struct {
	IsUnavailable func(error) bool
	IsDenied      func(error) bool
}

type credential[V any] struct {
	v        V
	mintedAt time.Time
	expiry   time.Time
}

type minted[V any] struct {
	v         V
	fromCache bool
}

type Credentials[V any] struct {
	clk     clock.Clock
	classes Classifier
	group   singleflight.Group
	mu      sync.Mutex
	entries map[Key]credential[V]
	// gen counts Drop and Clear calls; a mint that started before one of them does not store.
	gen uint64
}

func NewCredentials[V any](clk clock.Clock, c Classifier) *Credentials[V] {
	return &Credentials[V]{clk: clk, classes: c, entries: map[Key]credential[V]{}}
}

func (c *Credentials[V]) lookup(key Key) (credential[V], bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	return e, ok
}

// fresh reports whether at least half of the entry's life is left.
func (c *Credentials[V]) fresh(e credential[V]) bool {
	life := e.expiry.Sub(e.mintedAt)
	return !c.clk.Now().After(e.mintedAt.Add(life / 2))
}

// Get returns the cached value while half of its life is left, otherwise mints once per key
// for all concurrent callers. mint returns the value and its expiry (zero = no expiry).
func (c *Credentials[V]) Get(ctx context.Context, key Key,
	mint func(context.Context) (V, time.Time, error)) (v V, fromCache bool, err error) {
	if e, ok := c.lookup(key); ok && c.fresh(e) {
		return e.v, true, nil
	}
	r, err := shared(ctx, &c.group, key, func(mctx context.Context) (minted[V], error) {
		// A flight that finished just before this one started may have stored a fresh entry.
		if e, ok := c.lookup(key); ok && c.fresh(e) {
			return minted[V]{v: e.v, fromCache: true}, nil
		}
		gen := c.generation()
		mintedAt := c.clk.Now()
		v, expiry, err := mint(mctx)
		if err != nil {
			return c.failed(key, err)
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.gen != gen {
			return minted[V]{v: v}, nil
		}
		c.evictExpired()
		if expiry.IsZero() {
			delete(c.entries, key)
		} else {
			c.entries[key] = credential[V]{v: v, mintedAt: mintedAt, expiry: expiry}
		}
		return minted[V]{v: v}, nil
	})
	return r.v, r.fromCache, err
}

// failed serves the cached value while StaleGrace of its life is left if the cloud is
// unavailable, and forgets the entry if the cloud refused.
func (c *Credentials[V]) failed(key Key, err error) (minted[V], error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.classes.IsDenied(err) {
		delete(c.entries, key)
		return minted[V]{}, err
	}
	e, ok := c.entries[key]
	if ok && c.classes.IsUnavailable(err) && e.expiry.Sub(c.clk.Now()) >= StaleGrace {
		return minted[V]{v: e.v, fromCache: true}, nil
	}
	return minted[V]{}, err
}

// evictExpired forgets entries whose credential has expired, so a cluster or config that is no
// longer requested does not keep its token or key in memory. The caller holds mu.
func (c *Credentials[V]) evictExpired() {
	now := c.clk.Now()
	for k, e := range c.entries {
		if !now.Before(e.expiry) {
			delete(c.entries, k)
		}
	}
}

func (c *Credentials[V]) generation() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.gen
}

func (c *Credentials[V]) Drop(key Key) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gen++
	delete(c.entries, key)
}

func (c *Credentials[V]) Clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gen++
	clear(c.entries)
}
