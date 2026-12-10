package credentialprovider

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"

	"github.com/oam-dev/cluster-gateway/credential-providers/api/v1alpha1"
	"github.com/oam-dev/cluster-gateway/credential-providers/sdk/schema"
)

type Options struct {
	Enabled  func() bool          // the ClusterCredentialProviders gate
	Secrets  SecretLister         // registration Secrets
	Client   kubernetes.Interface // TokenRequest
	Identity Identity
	Now      func() time.Time // nil means time.Now
	Defaults Settings         // the hub defaults
}

type Request struct {
	Cluster     string   // cluster name
	Provider    string   // Secret key "provider"
	Config      []byte   // Secret key "provider-config"
	TriggeredBy string   // user of the proxied request, audit only
	Settings    Settings // the cluster's own settings; not part of the cache key
}

type Access struct {
	Endpoint          string // https URL
	CA                []byte // PEM, never empty
	Token             string // set for a bearer token
	ClientCertificate []byte // set with ClientKey for a certificate pair
	ClientKey         []byte
}

// Resolver resolves the access to a Provider cluster. It is safe for concurrent use.
type Resolver struct {
	enabled     func() bool
	registry    *registry
	tokens      *tokenSource
	clients     *clients
	cache       *cache
	now         func() time.Time
	defaults    Settings
	logged      sync.Map // the settings logged once
	loggedCount atomic.Int64
}

func New(o Options) *Resolver {
	now := o.Now
	if now == nil {
		now = time.Now
	}
	return &Resolver{
		enabled:  o.Enabled,
		registry: newRegistry(o.Secrets),
		tokens:   newTokenSource(o.Client, o.Identity, now),
		clients:  newClients(now),
		cache:    newCache(),
		now:      now,
		defaults: o.Defaults,
	}
}

// Resolve checks the gate, the registration and the config on every call, then serves the cache or calls
// the provider. The error is always *Error. With the gate off or no usable registration, everything held for
// the provider is released; while the registrations cannot be listed, a cached entry is served as long as a
// stale one would be.
func (r *Resolver) Resolve(ctx context.Context, req Request) (*Access, error) {
	reg, config, err := r.admit(ctx, req)
	if e := (*Error)(nil); errors.As(err, &e) && e.Reason == ReasonProviderUnavailable {
		return r.servable(req, err)
	}
	if err != nil {
		return nil, err
	}

	s, key, set := slot{req.Provider, req.Cluster}, cacheKey(req.Provider, req.Cluster, config), r.settings(req)
	now := r.now()
	if e, ok := r.cache.get(s, key, now); ok {
		if !now.Before(e.desc.dueAt(set.describe)) {
			r.describeLater(ctx, reg, req, config, s, key, set)
		}
		if now.Before(r.refreshAt(e, req, set)) {
			return e.access.clone(), nil
		}
	}
	v, err := shared(ctx, &r.cache.group, key, func(ctx context.Context) (any, error) {
		a, e := r.load(ctx, reg, req, config, s, key, set)
		if e != nil {
			return nil, e
		}
		return a, nil
	})
	var e *Error
	switch {
	case errors.As(err, &e):
		return nil, e
	case err != nil:
		return nil, &Error{Reason: ReasonProviderUnavailable, Provider: req.Provider, Message: "the request ended before the provider answered: " + err.Error()}
	}
	return v.(Access).clone(), nil
}

// admit checks the gate, the registration and the config, and returns the registration and the canonical config.
// With the gate off or no usable registration, everything held for the provider is released.
func (r *Resolver) admit(ctx context.Context, req Request) (*registration, []byte, error) {
	if !r.enabled() {
		r.release(req.Provider)
		return nil, nil, &Error{Reason: ReasonFeatureDisabled, Provider: req.Provider, Message: "the feature gate ClusterCredentialProviders is off"}
	}
	reg, err := r.registry.lookup(ctx, req.Provider)
	if err != nil {
		if e := (*Error)(nil); !errors.As(err, &e) || e.Reason != ReasonProviderUnavailable {
			r.release(req.Provider)
		}
		return nil, nil, err
	}
	config, err := schema.Canonicalize(req.Config)
	if err != nil {
		return nil, nil, &Error{Reason: ReasonConfigInvalid, Provider: req.Provider, Message: "provider-config of cluster " + req.Cluster + " is not JSON"}
	}
	if err := reg.validator.Validate(config); err != nil {
		return nil, nil, &Error{Reason: ReasonConfigInvalid, Provider: req.Provider,
			Message: "provider-config of cluster " + req.Cluster + " " + fieldErrors(err)}
	}
	return reg, config, nil
}

// servable returns the cached access for req while it may be served stale, and err otherwise.
func (r *Resolver) servable(req Request, err error) (*Access, error) {
	config, cerr := schema.Canonicalize(req.Config)
	if cerr != nil {
		return nil, err
	}
	now := r.now()
	if e, ok := r.cache.get(slot{req.Provider, req.Cluster}, cacheKey(req.Provider, req.Cluster, config), now); ok && e.servable(now) {
		return e.access.clone(), nil
	}
	return nil, err
}

// clone copies the byte slices, which the cache and other callers share.
func (a Access) clone() *Access {
	a.CA, a.ClientCertificate, a.ClientKey = bytes.Clone(a.CA), bytes.Clone(a.ClientCertificate), bytes.Clone(a.ClientKey)
	return &a
}

// release drops the provider's cached entries, connection, parsed registration and gateway token.
func (r *Resolver) release(provider string) {
	r.cache.dropProvider(provider)
	r.clients.drop(provider)
	r.registry.forget(provider)
	r.tokens.forget(provider)
}

// Close closes every provider connection.
func (r *Resolver) Close() error {
	return r.clients.close()
}

// fieldErrors says how a config fails the schema, with the field paths and error types it names. The values
// and details are left out: they quote the config.
func fieldErrors(err error) string {
	var agg utilerrors.Aggregate
	if !errors.As(err, &agg) {
		return "is not a JSON object"
	}
	parts := make([]string, 0, len(agg.Errors()))
	for _, err := range agg.Errors() {
		var fe *field.Error
		if errors.As(err, &fe) {
			parts = append(parts, fe.Field+": "+fe.Type.String())
		}
	}
	if len(parts) == 0 {
		return "does not match the provider's schema"
	}
	return "does not match the provider's schema: " + strings.Join(parts, ", ")
}

// load runs once per key at a time. A new entry starts from the cluster's description; a refresh asks for the
// credential only, for the endpoint held.
func (r *Resolver) load(ctx context.Context, reg *registration, req Request, config []byte, s slot, key string, set settings) (Access, *Error) {
	now := r.now()
	old, ok := r.cache.peek(s, key)
	switch {
	case ok && now.Before(r.refreshAt(old, req, set)):
		return old.access, nil // refreshed by the round that ended just before this one
	case ok && now.Before(old.retryAt):
		return serveStale(old, now)
	}

	en, e := old, (*Error)(nil)
	if !ok {
		en = entry{key: key, lastUsed: now}
		var a answer
		if a, e = r.describe(ctx, reg, req, config, set.describe/2); e == nil {
			en.described(a, now, set.retention)
		}
	}
	var c credential
	if e == nil {
		c, e = r.credential(ctx, reg, req, config, en.access.Endpoint)
	}
	if e != nil {
		// The message is left out: it carries text the provider chose.
		klog.ErrorS(nil, "Provider credential load failed", "provider", req.Provider, "cluster", req.Cluster, "refresh", ok,
			"reason", e.Reason, "code", e.code, "requestID", e.requestID)
		if !ok {
			return Access{}, e
		}
		if e.Reason != ReasonProviderUnavailable {
			r.cache.drop(s, key)
			return Access{}, e
		}
		cur, held := r.cache.update(s, key, func(cur *entry) {
			cur.backoff = min(max(2*cur.backoff, firstBackoff), maxBackoff)
			cur.retryAt, cur.lastError = now.Add(cur.backoff), e
		})
		if !held {
			return Access{}, e
		}
		return serveStale(cur, now)
	}
	if !ok {
		en.setCredential(c, now)
		r.cache.put(s, en)
		return en.access, nil
	}
	cur, held := r.cache.update(s, key, func(cur *entry) {
		// A describe that moved the cluster meanwhile fetched the credential for the new endpoint itself.
		if cur.access.Endpoint == old.access.Endpoint {
			cur.setCredential(c, now)
		}
	})
	if !held {
		en.setCredential(c, now)
		return en.access, nil
	}
	return cur.access, nil
}

// credential gets a credential for endpoint. A credential that is already expired is ProviderUnavailable.
func (r *Resolver) credential(ctx context.Context, reg *registration, req Request, config []byte, endpoint string) (credential, *Error) {
	id := newRequestID()
	cred, e := r.getCredential(ctx, reg, req, config, endpoint, id)
	if e != nil {
		return credential{}, e
	}
	c := credential{
		token: cred.GetToken(), cert: cred.GetClientCertificate().GetCertPem(), key: cred.GetClientCertificate().GetKeyPem(),
	}
	if cred.GetExpiration() != nil {
		if c.expiry = cred.GetExpiration().AsTime(); !c.expiry.After(r.now()) {
			return credential{}, &Error{Reason: ReasonProviderUnavailable, Provider: req.Provider, requestID: id,
				Message: "GetCredential: the credential for cluster " + req.Cluster + " expired at " + c.expiry.UTC().Format(time.RFC3339)}
		}
	}
	isToken := c.token != "" && len(c.cert) == 0 && len(c.key) == 0
	isPair := c.token == "" && len(c.cert) > 0 && len(c.key) > 0
	if !isToken && !isPair {
		return credential{}, &Error{Reason: ReasonProviderIncompatible, Provider: req.Provider, requestID: id,
			Message: "GetCredential: the credential for cluster " + req.Cluster + " is neither a token nor a complete certificate and key"}
	}
	return c, nil
}

// refreshAt is when the credential is refreshed: at the token refresh interval in effect or at 80% of its life,
// whichever is sooner, and not sooner than minRefresh after its fetch unless the credential expires first.
func (r *Resolver) refreshAt(e entry, req Request, s settings) time.Time {
	refresh := e.life * 8 / 10
	if s.refresh > refresh {
		r.logOnce(req.Cluster, "token refresh interval", s.refresh, "Using 80% of the credential's life instead of a longer token refresh interval")
	} else if s.refresh > 0 {
		refresh = s.refresh
	}
	return e.fetchedAt.Add(min(max(refresh, minRefresh), e.life))
}

func serveStale(e entry, now time.Time) (Access, *Error) {
	if e.servable(now) {
		return e.access, nil
	}
	return Access{}, e.lastError
}

// describe returns the cluster's checked description from DescribeCluster, or from the config keys endpoint and
// caData when the provider does not describe clusters.
func (r *Resolver) describe(ctx context.Context, reg *registration, req Request, config []byte, maxAge time.Duration) (answer, *Error) {
	a, ca, e := r.ask(ctx, reg, req, config, maxAge)
	if e != nil {
		return answer{}, e
	}
	if err := CheckEndpoint(a.endpoint, ca); err != nil {
		return answer{}, &Error{Reason: ReasonConfigInvalid, Provider: req.Provider, Message: "cluster " + req.Cluster + ": " + err.Error()}
	}
	if a.cas = splitPEM(ca); len(a.cas) > maxCAs {
		klog.ErrorS(nil, "Provider CA bundle refused", "provider", req.Provider, "cluster", req.Cluster,
			"certificates", len(a.cas), "limit", maxCAs)
		return answer{}, &Error{Reason: ReasonConfigInvalid, Provider: req.Provider,
			Message: fmt.Sprintf("cluster %s: the CA bundle holds %d certificates, more than %d", req.Cluster, len(a.cas), maxCAs)}
	}
	return a, nil
}

func (r *Resolver) ask(ctx context.Context, reg *registration, req Request, config []byte, maxAge time.Duration) (answer, []byte, *Error) {
	if reg.describe {
		cc, cctx, cancel, e := r.connect(ctx, reg, req.Provider)
		if e != nil {
			return answer{}, nil, e
		}
		defer cancel()
		id := newRequestID()
		d, err := v1alpha1.NewCredentialProviderClient(cc).DescribeCluster(cctx, &v1alpha1.DescribeClusterRequest{
			Cluster: req.Cluster, ConfigJson: config, RequestId: id, MaxAge: durationpb.New(maxAge),
		})
		if err == nil {
			return answer{endpoint: d.GetEndpoint(), cloud: cloudStatus(d)}, d.GetCaPem(), nil
		}
		if status.Code(err) != codes.Unimplemented {
			return answer{}, nil, r.callError(req.Provider, "DescribeCluster", id, cc, err)
		}
	}
	var c struct {
		Endpoint string `json:"endpoint"`
		CAData   string `json:"caData"` // base64, as in a kubeconfig
	}
	if json.Unmarshal(config, &c) != nil || c.Endpoint == "" || c.CAData == "" {
		return answer{}, nil, &Error{Reason: ReasonConfigInvalid, Provider: req.Provider,
			Message: "the provider does not describe clusters and provider-config of cluster " + req.Cluster + " has no valid endpoint and caData"}
	}
	ca, err := base64.StdEncoding.DecodeString(c.CAData)
	if err != nil {
		return answer{}, nil, &Error{Reason: ReasonConfigInvalid, Provider: req.Provider, Message: "provider-config of cluster " + req.Cluster + ": caData is not base64"}
	}
	return answer{endpoint: c.Endpoint}, ca, nil
}

func (r *Resolver) getCredential(ctx context.Context, reg *registration, req Request, config []byte, endpoint, requestID string) (*v1alpha1.Credential, *Error) {
	cc, cctx, cancel, e := r.connect(ctx, reg, req.Provider)
	if e != nil {
		return nil, e
	}
	defer cancel()
	cred, err := v1alpha1.NewCredentialProviderClient(cc).GetCredential(cctx, &v1alpha1.CredentialRequest{
		Cluster: req.Cluster, ConfigJson: config, Endpoint: endpoint, RequestId: requestID, TriggeredBy: req.TriggeredBy,
	})
	if err != nil {
		return nil, r.callError(req.Provider, "GetCredential", requestID, cc, err)
	}
	return cred, nil
}

// connect returns the provider's connection and a call context that carries the gateway's token.
func (r *Resolver) connect(ctx context.Context, reg *registration, provider string) (*grpc.ClientConn, context.Context, context.CancelFunc, *Error) {
	cc, e := r.clients.get(provider, reg)
	if e != nil {
		return nil, nil, nil, e
	}
	token, err := r.tokens.token(ctx, provider)
	if err != nil {
		return nil, nil, nil, &Error{Reason: ReasonProviderUnavailable, Provider: provider, Message: "request a token: " + err.Error()}
	}
	cctx, cancel := callContext(ctx, token)
	return cc, cctx, cancel, nil
}

// callError maps a gRPC error to the reason the design's error table names. A provider that refused the
// gateway's token gets a new one on the next call; after UNAVAILABLE on a Ready connection the next call may dial again.
func (r *Resolver) callError(provider, method, requestID string, cc *grpc.ClientConn, err error) *Error {
	st := status.Convert(err)
	switch st.Code() {
	case codes.Unauthenticated:
		r.tokens.forget(provider)
	case codes.Unavailable:
		r.clients.reset(provider, cc)
	}
	reason := ReasonProviderUnavailable
	switch st.Code() {
	case codes.PermissionDenied:
		reason = ReasonAccessDenied
	case codes.InvalidArgument:
		reason = ReasonConfigInvalid
	case codes.Unimplemented:
		reason = ReasonProviderIncompatible
	}
	return &Error{Reason: reason, Provider: provider, Message: fmt.Sprintf("%s: %s: %s", method, st.Code(), truncate(st.Message())),
		code: st.Code().String(), requestID: requestID}
}

// maxProviderText bounds the text a provider chooses that goes into an error.
const maxProviderText = 256

func truncate(s string) string {
	if r := []rune(s); len(r) > maxProviderText {
		return string(r[:maxProviderText]) + "..."
	}
	return s
}
