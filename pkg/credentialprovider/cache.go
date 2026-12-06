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

// slot is where a cluster's one entry lives: the entry for a new config of the cluster replaces the old one.
type slot struct{ provider, cluster string }

type entry struct {
	key        string // the cacheKey of the config the access was resolved for
	access     Access
	staleUntil time.Time // a stale entry is served until then
	fetchedAt  time.Time
	life       time.Duration // the credential's life at fetchedAt, at most maxCredentialLife
	lastUsed   time.Time
	retryAt    time.Time     // after a failed refresh, no provider call before this
	backoff    time.Duration // the last wait; zero after a success
	lastError  *Error        // the last failed refresh
	desc       description
	forcedAt   time.Time // the last describe after a rejected certificate
	forcedErr  *Error    // the error of that describe, answered until the next one
}

// credential is what GetCredential returned. A zero expiry means the provider gave none.
type credential struct {
	token     string
	cert, key []byte
	expiry    time.Time
}

// setCredential holds a credential fetched now and ends the refresh backoff.
func (e *entry) setCredential(c credential, now time.Time) {
	e.life, e.staleUntil = defaultCredentialLife, now.Add(noExpiryStaleFor)
	if !c.expiry.IsZero() {
		e.life, e.staleUntil = min(c.expiry.Sub(now), maxCredentialLife), c.expiry.Add(-staleMargin)
	}
	e.access.Token, e.access.ClientCertificate, e.access.ClientKey = c.token, c.cert, c.key
	e.fetchedAt, e.retryAt, e.backoff, e.lastError = now, time.Time{}, 0, nil
}

// servable reports whether a stale entry may still be served: until staleMargin before its expiry, or for
// noExpiryStaleFor after its fetch without one.
func (e entry) servable(now time.Time) bool {
	return now.Before(e.staleUntil)
}

// cache holds resolved access per provider and cluster, for one canonical config at a time. Memory only.
type cache struct {
	mu        sync.Mutex
	entries   map[slot]entry
	lastSweep time.Time
	group     singleflight.Group
}

func newCache() *cache {
	return &cache{entries: map[slot]entry{}}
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

// get returns the slot's entry for key and marks it used. At most once a minute it first removes entries idle
// for idleAfter.
func (c *cache) get(s slot, key string, now time.Time) (entry, bool) {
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
	e, ok := c.entries[s]
	if !ok || e.key != key {
		return entry{}, false
	}
	e.lastUsed = now
	c.entries[s] = e
	return e, true
}

// peek returns the slot's entry for key without marking it used.
func (c *cache) peek(s slot, key string) (entry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[s]
	if !ok || e.key != key {
		return entry{}, false
	}
	return e, true
}

// update applies fn to the slot's entry, under the cache lock, if it still is the one for key.
func (c *cache) update(s slot, key string, fn func(*entry)) (entry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[s]
	if !ok || e.key != key {
		return entry{}, false
	}
	fn(&e)
	c.entries[s] = e
	return e, true
}

func (c *cache) put(s slot, e entry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries[s] = e
}

// drop removes the slot's entry if it still is the one for key.
func (c *cache) drop(s slot, key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.entries[s]; ok && e.key == key {
		delete(c.entries, s)
	}
}

// dropProvider removes every entry of the provider.
func (c *cache) dropProvider(provider string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for s := range c.entries {
		if s.provider == provider {
			delete(c.entries, s)
		}
	}
}
