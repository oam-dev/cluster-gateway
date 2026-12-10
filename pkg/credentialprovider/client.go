package credentialprovider

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
)

// callTimeout bounds each provider call and each shared round of work.
const callTimeout = 10 * time.Second

// retireAfter is how long a replaced connection stays open for the calls still running on it.
// A variable so specs can shorten it.
var retireAfter = callTimeout

// connectParams caps the reconnect backoff at 5 seconds (gRPC's default goes up to 2 minutes), so a provider
// that is back is used soon.
var connectParams = grpc.ConnectParams{
	Backoff:           backoff.Config{BaseDelay: time.Second, Multiplier: 1.6, Jitter: 0.2, MaxDelay: 5 * time.Second},
	MinConnectTimeout: 20 * time.Second,
}

// clients keeps one gRPC connection per provider, rebuilt when a newer registration has another endpoint or CA.
// The replaced connection is closed after retireAfter, not at once.
type clients struct {
	mu      sync.Mutex
	conns   map[string]*providerConn
	resetAt map[string]time.Time // the last reset per provider
	now     func() time.Time
}

type providerConn struct {
	endpoint string
	ca       []byte
	seq      uint64 // the newest registration seen for the connection
	cc       *grpc.ClientConn
}

func newClients(now func() time.Time) *clients {
	return &clients{conns: map[string]*providerConn{}, resetAt: map[string]time.Time{}, now: now}
}

func (c *clients) get(provider string, reg *registration) (*grpc.ClientConn, *Error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if pc := c.conns[provider]; pc != nil {
		// A caller holding an older registration uses the connection of the newer one, so two callers do not
		// close each other's connection in turn.
		if pc.seq > reg.seq || pc.endpoint == reg.endpoint && bytes.Equal(pc.ca, reg.ca) {
			pc.seq = max(pc.seq, reg.seq)
			return pc.cc, nil
		}
	}

	notRegistered := func(format string, args ...any) *Error {
		return &Error{Reason: ReasonProviderNotRegistered, Provider: provider, Message: "registration Secret " + reg.secretName + ": " + fmt.Sprintf(format, args...)}
	}
	host, _, err := net.SplitHostPort(reg.endpoint)
	if err != nil || host == "" {
		return nil, notRegistered("endpoint %q is not host:port", reg.endpoint)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(reg.ca) {
		return nil, notRegistered("CA holds no PEM certificate")
	}
	// Checked before the old connection is replaced, so a malformed newer registration leaves it in place.
	// The old connection (a new endpoint or CA bundle, for example a step of a provider CA change) is
	// closed only after retireAfter, as reset does, so the calls still running on it finish.
	if pc := c.conns[provider]; pc != nil {
		old := pc.cc
		time.AfterFunc(retireAfter, func() { _ = old.Close() })
		delete(c.conns, provider)
	}
	cc, err := grpc.NewClient(reg.endpoint, grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{
		RootCAs:    pool,
		ServerName: host,
		MinVersion: tls.VersionTLS12,
	})), grpc.WithNoProxy(), grpc.WithConnectParams(connectParams))
	if err != nil {
		return nil, notRegistered("endpoint %q: %v", reg.endpoint, err)
	}
	c.conns[provider] = &providerConn{endpoint: reg.endpoint, ca: reg.ca, seq: reg.seq, cc: cc}
	return cc, nil
}

// reset forgets the provider's connection if it still is cc and is Ready, so the next call dials again through
// the Service: one connection reaches one provider pod, and a pod whose cloud is unavailable answers UNAVAILABLE
// but keeps its connections open, while another pod behind the Service may answer. A
// connection that is not Ready already redials under backoff. At most one reset per provider per firstBackoff,
// and the old connection is closed only after callTimeout, so the calls still running on it can finish.
func (c *clients) reset(provider string, cc *grpc.ClientConn) {
	if cc.GetState() != connectivity.Ready {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	pc, now := c.conns[provider], c.now()
	if pc == nil || pc.cc != cc || now.Sub(c.resetAt[provider]) < firstBackoff {
		return
	}
	c.resetAt[provider] = now
	delete(c.conns, provider)
	time.AfterFunc(retireAfter, func() { _ = cc.Close() })
}

// callContext carries the bearer token and the call deadline.
func callContext(ctx context.Context, token string) (context.Context, context.CancelFunc) {
	return context.WithTimeout(metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token), callTimeout)
}

func newRequestID() string { return rand.Text() }

// shared runs fn once for the concurrent callers of key, on a context detached from the caller with its
// own callTimeout, so one caller giving up does not fail the others. Each caller returns when its own ctx ends.
func shared(ctx context.Context, g *singleflight.Group, key string, fn func(context.Context) (any, error)) (any, error) {
	ch := g.DoChan(key, func() (any, error) {
		fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), callTimeout)
		defer cancel()
		return fn(fctx)
	})
	select {
	case r := <-ch:
		return r.Val, r.Err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// drop closes and forgets the provider's connection.
func (c *clients) drop(provider string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if pc := c.conns[provider]; pc != nil {
		_ = pc.cc.Close()
		delete(c.conns, provider)
	}
	delete(c.resetAt, provider)
}

// close closes every connection.
func (c *clients) close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	var errs []error
	for provider, pc := range c.conns {
		errs = append(errs, pc.cc.Close())
		delete(c.conns, provider)
	}
	return errors.Join(errs...)
}
