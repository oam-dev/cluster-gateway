// Package leader runs Lease-based leader election in a loop.
package leader

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
)

// LeaseName returns the name of the provider's Lease.
func LeaseName(provider string) string { return "credential-provider-" + provider }

// ValidateLeaseDuration rejects a lease client-go cannot record exactly. client-go stores the
// lease in whole seconds and truncates the rest, so other instances would see a shorter lease
// than this one holds and two instances could lead.
func ValidateLeaseDuration(d time.Duration) error {
	if d < time.Second || d%time.Second != 0 {
		return fmt.Errorf("leaseDuration %s must be a whole number of seconds: client-go stores the lease in whole seconds, so any other value lets two instances lead", d)
	}
	return nil
}

// Config configures Run.
type Config struct {
	Client        kubernetes.Interface
	Namespace     string
	LeaseName     string
	Identity      string
	LeaseDuration time.Duration
	RenewDeadline time.Duration
	RetryPeriod   time.Duration
	// OnStarted runs when this process becomes leader. Its ctx ends when leadership ends.
	OnStarted func(ctx context.Context)
	// OnStopped, if set, runs when leadership ends, before the next attempt to acquire.
	OnStopped func()
}

// Run blocks until ctx ends. After losing the Lease it tries to acquire it again.
// It releases the Lease when ctx ends.
func Run(ctx context.Context, c Config) error {
	if err := ValidateLeaseDuration(c.LeaseDuration); err != nil {
		return err
	}
	for ctx.Err() == nil {
		if err := runOnce(ctx, c); err != nil {
			return err
		}
	}
	release(c)
	return nil
}

func lock(c Config) *resourcelock.LeaseLock {
	return &resourcelock.LeaseLock{
		LeaseMeta:  metav1.ObjectMeta{Name: c.LeaseName, Namespace: c.Namespace},
		Client:     c.Client.CoordinationV1(),
		LockConfig: resourcelock.ResourceLockConfig{Identity: c.Identity},
	}
}

// release clears the holder if this process still holds the Lease. On failure
// the Lease simply expires.
func release(c Config) {
	ctx, cancel := context.WithTimeout(context.Background(), c.RenewDeadline)
	defer cancel()
	l := lock(c)
	rec, _, err := l.Get(ctx)
	if err == nil && rec.HolderIdentity != c.Identity {
		return
	}
	if err == nil {
		now := metav1.Now()
		err = l.Update(ctx, resourcelock.LeaderElectionRecord{
			LeaseDurationSeconds: 1,
			LeaderTransitions:    rec.LeaderTransitions,
			AcquireTime:          now,
			RenewTime:            now,
		})
	}
	if err != nil {
		slog.Warn("could not release leader Lease; it will expire", "lease", c.LeaseName, "err", err)
	}
}

// runOnce runs one election term. OnStopped runs only if this term led, and
// only after OnStarted has returned, so two terms never overlap.
// ReleaseOnCancel is off so a failed renewal cancels the leadership ctx at once;
// Run releases the Lease itself on shutdown.
func runOnce(ctx context.Context, c Config) error {
	var (
		mu      sync.Mutex
		ended   bool
		led     bool
		stopped = make(chan struct{})
	)
	le, err := leaderelection.NewLeaderElector(leaderelection.LeaderElectionConfig{
		Lock:            lock(c),
		LeaseDuration:   c.LeaseDuration,
		RenewDeadline:   c.RenewDeadline,
		RetryPeriod:     c.RetryPeriod,
		ReleaseOnCancel: false,
		Name:            c.LeaseName,
		Callbacks: leaderelection.LeaderCallbacks{
			OnStartedLeading: func(ctx context.Context) {
				mu.Lock()
				if ended {
					mu.Unlock()
					return
				}
				led = true
				mu.Unlock()
				defer close(stopped)
				c.OnStarted(ctx)
			},
			OnStoppedLeading: func() {},
		},
	})
	if err != nil {
		return err
	}
	le.Run(ctx)

	mu.Lock()
	ended = true
	wasLeader := led
	mu.Unlock()
	if wasLeader {
		<-stopped
		if c.OnStopped != nil {
			c.OnStopped()
		}
	}
	return nil
}
