// Package cache keeps minted credentials and cluster descriptions in memory.
package cache

import (
	"context"
	"crypto/sha256"
	"time"

	"golang.org/x/sync/singleflight"
)

const (
	StaleGrace  = 30 * time.Second
	MintTimeout = 30 * time.Second
)

type Key struct {
	Cluster    string
	ConfigHash [32]byte
}

func NewKey(cluster string, configJSON []byte) Key {
	return Key{Cluster: cluster, ConfigHash: sha256.Sum256(configJSON)}
}

func (k Key) flight() string { return k.Cluster + "\x00" + string(k.ConfigHash[:]) }

// shared runs fn once per key for all concurrent callers. fn gets a context that no caller
// can cancel, bounded by MintTimeout; each caller still returns early when its own ctx ends.
func shared[T any](ctx context.Context, g *singleflight.Group, key Key, fn func(context.Context) (T, error)) (T, error) {
	ch := g.DoChan(key.flight(), func() (any, error) {
		fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), MintTimeout)
		defer cancel()
		return fn(fctx)
	})
	select {
	case r := <-ch:
		return r.Val.(T), r.Err
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	}
}
