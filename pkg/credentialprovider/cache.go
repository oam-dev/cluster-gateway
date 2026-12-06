package credentialprovider

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

const (
	defaultCredentialLife = 10 * time.Minute
	noExpiryStaleFor      = time.Hour      // a credential without an expiry is served at most this long after its fetch
	maxCredentialLife     = 24 * time.Hour // bounds the life used for the refresh point, so a far expiry cannot overflow
	minRefresh            = 5 * time.Second
	staleMargin           = 30 * time.Second
	firstBackoff          = 5 * time.Second
	maxBackoff            = time.Minute
	idleAfter             = 30 * time.Minute
	sweepEvery            = time.Minute
)

type entry struct {
	provider   string
	access     Access
	staleUntil time.Time // a stale entry is served until then
	refreshAt  time.Time
	lastUsed   time.Time
	retryAt    time.Time     // after a failed refresh, no provider call before this
	backoff    time.Duration // the last wait; zero after a success
	lastError  *Error        // the last failed refresh
}

// newEntry refreshes at 80% of the credential's life, but not sooner than minRefresh. A zero expiry means the
// provider gave none.
func newEntry(provider string, a Access, expiry, now time.Time) entry {
	life, staleUntil := defaultCredentialLife, now.Add(noExpiryStaleFor)
	if !expiry.IsZero() {
		life, staleUntil = min(expiry.Sub(now), maxCredentialLife), expiry.Add(-staleMargin)
	}
	return entry{provider: provider, access: a, staleUntil: staleUntil, refreshAt: now.Add(max(life*8/10, minRefresh)), lastUsed: now}
}

// servable reports whether a stale entry may still be served: until staleMargin before its expiry, or for
// noExpiryStaleFor after its fetch without one.
func (e entry) servable(now time.Time) bool {
	return now.Before(e.staleUntil)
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

// cacheKey hashes the provider name, the cluster name and the canonical config, each with its length in front.
func cacheKey(provider, cluster string, config []byte) string {
	h := sha256.New()
	for _, part := range [][]byte{[]byte(provider), []byte(cluster), config} {
		h.Write(binary.BigEndian.AppendUint64(nil, uint64(len(part))))
		h.Write(part)
	}
	return hex.EncodeToString(h.Sum(nil))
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
