// Package fake is a credential provider whose cloud lives in memory. It is the sample for
// provider authors and the provider the conformance suite runs against.
package fake

import (
	"crypto/rand"
	"errors"
	"sync"
	"time"

	"k8s.io/utils/clock"
)

var (
	errRefused     = errors.New("fake cloud refused the request")
	errUnavailable = errors.New("fake cloud is unavailable")
)

// Cloud is an in-memory cloud that tests can make refuse, fail or deny.
type Cloud struct {
	clk clock.Clock

	mu             sync.Mutex
	refused        bool
	unavailable    bool
	identityBroken bool
	denied         map[string]bool
	ca             []byte
	calls          int
	describeCalls  int
}

// NewCloud returns a Cloud that takes every expiry from clk.
func NewCloud(clk clock.Clock) *Cloud {
	return &Cloud{clk: clk, denied: map[string]bool{}}
}

// Refuse makes cloud calls fail as refused until Reset.
func (c *Cloud) Refuse() { c.set(func() { c.refused = true }) }

// MakeUnavailable makes cloud calls fail as unavailable until Reset.
func (c *Cloud) MakeUnavailable() { c.set(func() { c.unavailable = true }) }

// Reset ends Refuse and MakeUnavailable.
func (c *Cloud) Reset() { c.set(func() { c.refused, c.unavailable = false, false }) }

// SetCA sets the CA that DescribeCluster returns.
func (c *Cloud) SetCA(pem []byte) { c.set(func() { c.ca = pem }) }

// SetIdentityBroken makes Check fail while broken is true.
func (c *Cloud) SetIdentityBroken(broken bool) { c.set(func() { c.identityBroken = broken }) }

// Deny makes Authorize refuse every call for cluster. The cloud itself does not consult it.
func (c *Cloud) Deny(cluster string) { c.set(func() { c.denied[cluster] = true }) }

// Failing reports whether Refuse or MakeUnavailable is in effect.
func (c *Cloud) Failing() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.failure() != nil
}

// Calls returns the number of credential mints asked of the cloud, failed ones included.
func (c *Cloud) Calls() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

// DescribeCalls returns the number of cluster descriptions asked of the cloud.
func (c *Cloud) DescribeCalls() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.describeCalls
}

func (c *Cloud) set(f func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	f()
}

// mint issues a unique token for cluster that expires life from now on the cloud's clock.
func (c *Cloud) mint(cluster string, life time.Duration) (string, time.Time, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	if err := c.failure(); err != nil {
		return "", time.Time{}, err
	}
	return "fake-" + cluster + "-" + rand.Text(), c.clk.Now().Add(life), nil
}

// describe returns the CA of the cluster.
func (c *Cloud) describe() ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.describeCalls++
	return c.ca, c.failure()
}

func (c *Cloud) failure() error {
	switch {
	case c.refused:
		return errRefused
	case c.unavailable:
		return errUnavailable
	}
	return nil
}

func (c *Cloud) isDenied(cluster string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.denied[cluster]
}

func (c *Cloud) checkIdentity() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.identityBroken {
		return errors.New("fake cloud identity is broken")
	}
	return nil
}
