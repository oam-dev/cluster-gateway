// Package leader runs Lease-based leader election in a loop.
package leader

import (
	"context"
	"fmt"
	"sync"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
)

// LeaseName returns the name of the provider's Lease.
func LeaseName(provider string) string { return "credential-provider-" + provider }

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
	// OnStopped runs when leadership ends, before the next attempt to acquire.
	OnStopped func()
}

// Run blocks until ctx ends. After losing the Lease it tries to acquire it again.
// It releases the Lease when ctx ends.
func Run(ctx context.Context, c Config) error {
	if c.LeaseDuration < time.Second {
		return fmt.Errorf("leaseDuration %s is shorter than 1s: client-go stores the lease in whole seconds, so a shorter lease lets two instances lead", c.LeaseDuration)
	}
	for ctx.Err() == nil {
		if err := runOnce(ctx, c); err != nil {
			return err
		}
	}
	return nil
}

// runOnce runs one election term. OnStopped runs only if this term led, and
// only after OnStarted has returned, so two terms never overlap.
func runOnce(ctx context.Context, c Config) error {
	var (
		mu      sync.Mutex
		ended   bool
		led     bool
		stopped = make(chan struct{})
	)
	le, err := leaderelection.NewLeaderElector(leaderelection.LeaderElectionConfig{
		Lock: &resourcelock.LeaseLock{
			LeaseMeta:  metav1.ObjectMeta{Name: c.LeaseName, Namespace: c.Namespace},
			Client:     c.Client.CoordinationV1(),
			LockConfig: resourcelock.ResourceLockConfig{Identity: c.Identity},
		},
		LeaseDuration:   c.LeaseDuration,
		RenewDeadline:   c.RenewDeadline,
		RetryPeriod:     c.RetryPeriod,
		ReleaseOnCancel: true,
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
		c.OnStopped()
	}
	return nil
}
