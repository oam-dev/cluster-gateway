package credentialprovider

import (
	"crypto/sha256"
	"encoding/hex"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

const (
	defaultCredentialLife = 10 * time.Minute
	staleMargin           = 30 * time.Second
	firstBackoff          = 5 * time.Second
	maxBackoff            = time.Minute
	idleAfter             = 30 * time.Minute
	sweepEvery            = time.Minute
)

type entry struct {
	provider  string
	access    Access
	expiry    time.Time // zero: the provider gave none
	refreshAt time.Time
	lastUsed  time.Time
	retryAt   time.Time     // after a failed refresh, no provider call before this
	backoff   time.Duration // the last wait; zero after a success
	lastError *Error        // the last failed refresh
}

func newEntry(provider string, a Access, expiry, now time.Time) entry {
	life := defaultCredentialLife
	if !expiry.IsZero() {
		life = expiry.Sub(now)
	}
	return entry{provider: provider, access: a, expiry: expiry, refreshAt: now.Add(life * 8 / 10), lastUsed: now}
}

// servable reports whether a stale entry may still be served: until staleMargin before its expiry, or always without one.
func (e entry) servable(now time.Time) bool {
	return e.expiry.IsZero() || now.Before(e.expiry.Add(-staleMargin))
}

// cache holds resolved access per provider, cluster and canonical config. Memory only.
type cache struct {
	mu        sync.Mutex
	entries   map[string]entry
	lastSweep time.Time
	group     singleflight.Group
}

func newCache() *cache {
	return &cache{entries: map[string]entry{}}
}

func cacheKey(provider, cluster string, config []byte) string {
	sum := sha256.Sum256(config)
	return provider + "/" + cluster + "/" + hex.EncodeToString(sum[:])
}

// get returns the entry and marks it used. At most once a minute it first removes entries idle for idleAfter.
func (c *cache) get(key string, now time.Time) (entry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if now.Sub(c.lastSweep) >= sweepEvery {
		c.lastSweep = now
		for k, e := range c.entries {
			if now.Sub(e.lastUsed) >= idleAfter {
				delete(c.entries, k)
			}
		}
	}
	e, ok := c.entries[key]
	if ok {
		e.lastUsed = now
		c.entries[key] = e
	}
	return e, ok
}

// peek returns the entry without marking it used.
func (c *cache) peek(key string) (entry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	return e, ok
}

func (c *cache) put(key string, e entry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries[key] = e
}

func (c *cache) drop(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.entries, key)
}

// dropProvider removes every entry of the provider.
func (c *cache) dropProvider(provider string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, e := range c.entries {
		if e.provider == provider {
			delete(c.entries, k)
		}
	}
}
