/*
Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package v1alpha1

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pkg/errors"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilnet "k8s.io/apimachinery/pkg/util/net"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/transport"

	"github.com/oam-dev/cluster-gateway/pkg/util/singleton"
)

// ProviderRequest asks the credential provider of a Provider cluster for access to it.
type ProviderRequest struct {
	Cluster     string // cluster name
	Provider    string // Secret key "provider"
	Config      []byte // Secret key "provider-config"
	TriggeredBy string // user of the proxied request, audit only
	Settings    ProviderSettings
}

// ProviderSettings are the cluster's own settings, from the annotations of its Secret. A zero value means the
// hub default.
type ProviderSettings struct {
	TokenRefreshInterval time.Duration
	DescribeInterval     time.Duration
	CARetention          *time.Duration
}

// ProviderDescription is what the resolver holds for a Provider cluster from its provider's last description.
type ProviderDescription struct {
	Endpoint string
	CA       []byte                     // the CA bundle, PEM
	Cloud    *ClusterGatewayCloudStatus // nil when the provider gave none
}

// ProviderAccess is what the credential provider returned for a Provider cluster.
type ProviderAccess struct {
	Endpoint          string // https URL
	CA                []byte // PEM, never empty
	Token             string // set for a bearer token
	ClientCertificate []byte // set with ClientKey for a certificate pair
	ClientKey         []byte
}

// ProviderResolver resolves Provider clusters. The server binary installs one with SetProviderResolver; this
// package only declares what it needs, so that importing the API types does not pull in the provider SDK.
type ProviderResolver interface {
	// Resolve returns the access to a cluster. Every error it returns is an *apierrors.StatusError, which the
	// proxy subresource hands to the caller as it is.
	Resolve(ctx context.Context, req ProviderRequest) (*ProviderAccess, error)
	// Describe returns what is already held for a cluster without calling a provider, zero if nothing.
	Describe(req ProviderRequest) ProviderDescription
	// CertificateRejected is called after the cluster's certificate failed verification against usedCA, the CA
	// bundle of the failed request. It returns the *apierrors.StatusError to answer the request with.
	CertificateRejected(ctx context.Context, req ProviderRequest, usedCA []byte) error
}

var providerResolver atomic.Pointer[ProviderResolver]

// SetProviderResolver installs the resolver for Provider clusters; nil removes it.
func SetProviderResolver(r ProviderResolver) {
	if r == nil {
		providerResolver.Store(nil)
		return
	}
	providerResolver.Store(&r)
}

func getProviderResolver() ProviderResolver {
	if r := providerResolver.Load(); r != nil {
		return *r
	}
	return nil
}

// ProviderDial dials the spoke of a Provider cluster. The server binary sets it to the guarded dialer before
// it serves; until then every dial is refused.
var ProviderDial = func(context.Context, string, string) (net.Conn, error) {
	return nil, errors.New("the dialer for Provider clusters is not set up")
}

func dialProvider(ctx context.Context, network, address string) (net.Conn, error) {
	return ProviderDial(ctx, network, address)
}

// providerTransports holds one connection pool per Provider cluster. client-go does not cache these: the Proxy
// function makes its cache key uncacheable, and each config gets a new DialHolder. A new CA, client certificate
// or server name replaces the pool; the bearer token is set per request by the wrappers around it. A pool unused
// for transportIdleAfter, such as one of a deleted cluster, is removed with its idle connections.
var providerTransports = struct {
	sync.Mutex
	m         map[string]cachedTransport
	lastSweep time.Time
}{m: map[string]cachedTransport{}}

const (
	transportIdleAfter  = 30 * time.Minute
	transportSweepEvery = time.Minute
)

type cachedTransport struct {
	key      [sha256.Size]byte
	rt       *http.Transport
	lastUsed time.Time
}

func providerTransport(now time.Time, cluster string, tc *transport.Config, tlsConfig *tls.Config) *http.Transport {
	var b []byte
	for _, part := range [][]byte{tc.TLS.CAData, tc.TLS.CertData, tc.TLS.KeyData, []byte(tc.TLS.ServerName)} {
		b = append(binary.BigEndian.AppendUint64(b, uint64(len(part))), part...)
	}
	key := sha256.Sum256(b)

	providerTransports.Lock()
	defer providerTransports.Unlock()
	if now.Sub(providerTransports.lastSweep) >= transportSweepEvery {
		providerTransports.lastSweep = now
		for name, c := range providerTransports.m {
			if now.Sub(c.lastUsed) >= transportIdleAfter {
				c.rt.CloseIdleConnections()
				delete(providerTransports.m, name)
			}
		}
	}
	cached, ok := providerTransports.m[cluster]
	if ok && cached.key == key {
		cached.lastUsed = now
		providerTransports.m[cluster] = cached
		return cached.rt
	}
	if ok {
		cached.rt.CloseIdleConnections()
	}
	// the settings client-go's own transport cache uses
	rt := utilnet.SetTransportDefaults(&http.Transport{
		Proxy:               tc.Proxy,
		TLSHandshakeTimeout: 10 * time.Second,
		TLSClientConfig:     tlsConfig,
		MaxIdleConnsPerHost: 25,
		DialContext:         tc.DialHolder.Dial,
	})
	providerTransports.m[cluster] = cachedTransport{key: key, rt: rt, lastUsed: now}
	return rt
}

// certificateFailure tells whether a round trip failed because the spoke's certificate did not verify.
func certificateFailure(err error) bool {
	var unknownAuthority x509.UnknownAuthorityError
	var invalid x509.CertificateInvalidError
	var hostname x509.HostnameError
	var verification *tls.CertificateVerificationError
	return errors.As(err, &unknownAuthority) || errors.As(err, &invalid) || errors.As(err, &hostname) || errors.As(err, &verification)
}

// recordingTLS returns tlsConfig with the spoke's certificate verified by VerifyConnection, as crypto/tls verifies
// it, so that a failure is also stored in failed: the upgrade path wraps its dial error as text, which loses the type.
// A config without a name to check, or one that does not verify, is returned unchanged to crypto/tls.
func recordingTLS(tlsConfig *tls.Config, host string, failed *error) *tls.Config {
	if tlsConfig == nil || tlsConfig.InsecureSkipVerify || (tlsConfig.ServerName == "" && host == "") {
		return tlsConfig
	}
	c := tlsConfig.Clone()
	if c.ServerName == "" {
		c.ServerName = host
	}
	roots, name := c.RootCAs, c.ServerName
	// The built-in verification is replaced, not dropped: VerifyConnection below runs the same checks.
	c.InsecureSkipVerify = true
	c.VerifyConnection = func(cs tls.ConnectionState) error {
		if len(cs.PeerCertificates) == 0 {
			return errors.New("tls: the spoke sent no certificate")
		}
		opts := x509.VerifyOptions{Roots: roots, DNSName: name, Intermediates: x509.NewCertPool()}
		for _, ic := range cs.PeerCertificates[1:] {
			opts.Intermediates.AddCert(ic)
		}
		if _, err := cs.PeerCertificates[0].Verify(opts); err != nil {
			*failed = &tls.CertificateVerificationError{UnverifiedCertificates: cs.PeerCertificates, Err: err}
			return *failed
		}
		return nil
	}
	return c
}

// certificateRejected answers a request to a Provider cluster whose certificate failed verification with the status
// the resolver gives for the CA bundle the request used. The cluster Secret is read again for the request's
// settings; when that or the resolver is not available, err is answered as before.
func certificateRejected(ctx context.Context, cluster *ClusterGateway, err error) error {
	resolver, secrets := getProviderResolver(), singleton.GetSecretControl()
	if resolver == nil || secrets == nil {
		return err
	}
	secret, getErr := secrets.Get(ctx, cluster.Name)
	if getErr != nil {
		return err
	}
	return resolver.CertificateRejected(ctx, providerRequest(secret), cluster.Spec.Access.Endpoint.Const.CABundle)
}

// truncateName keeps at most the 63 characters a valid provider name can have.
func truncateName(s string) string {
	if r := []rune(s); len(r) > validation.DNS1123LabelMaxLength {
		return string(r[:validation.DNS1123LabelMaxLength]) + "..."
	}
	return s
}

// providerError marks an error of a Provider cluster, which Connect returns to the caller as it is.
type providerError struct{ err error }

func (e providerError) Error() string { return e.err.Error() }

// providerStatus builds the error the proxy subresource returns for a Provider cluster the gateway refuses
// before asking its provider, in the shape a ProviderResolver uses: the message names the provider when it is
// known, the cause holds the bare text.
func providerStatus(reason, provider, message string, retryAfterSeconds int32) error {
	full := reason + ": " + message
	if provider != "" {
		full = reason + ": provider " + provider + ": " + message
	}
	return providerError{&apierrors.StatusError{ErrStatus: metav1.Status{
		Status:  metav1.StatusFailure,
		Code:    http.StatusServiceUnavailable,
		Reason:  metav1.StatusReasonServiceUnavailable,
		Message: full,
		Details: &metav1.StatusDetails{
			Causes:            []metav1.StatusCause{{Type: metav1.CauseType(reason), Message: message}},
			RetryAfterSeconds: retryAfterSeconds,
		},
	}}}
}
