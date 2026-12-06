package credentialprovider

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"

	"github.com/oam-dev/cluster-gateway/credential-providers/api/v1alpha1"
)

// callTimeout bounds each provider call and each shared round of work.
const callTimeout = 10 * time.Second

// clients keeps one gRPC connection per provider, rebuilt when the registration's endpoint or CA changes.
type clients struct {
	mu    sync.Mutex
	conns map[string]*providerConn
}

type providerConn struct {
	endpoint string
	ca       []byte
	cc       *grpc.ClientConn
}

func newClients() *clients {
	return &clients{conns: map[string]*providerConn{}}
}

func (c *clients) get(provider string, reg *registration) (v1alpha1.CredentialProviderClient, *Error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if pc := c.conns[provider]; pc != nil {
		if pc.endpoint == reg.endpoint && bytes.Equal(pc.ca, reg.ca) {
			return v1alpha1.NewCredentialProviderClient(pc.cc), nil
		}
		_ = pc.cc.Close() // calls still running on the old connection fail as Canceled
		delete(c.conns, provider)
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
	cc, err := grpc.NewClient(reg.endpoint, grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{
		RootCAs:    pool,
		ServerName: host,
		MinVersion: tls.VersionTLS12,
	})))
	if err != nil {
		return nil, notRegistered("endpoint %q: %v", reg.endpoint, err)
	}
	c.conns[provider] = &providerConn{endpoint: reg.endpoint, ca: reg.ca, cc: cc}
	return v1alpha1.NewCredentialProviderClient(cc), nil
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
