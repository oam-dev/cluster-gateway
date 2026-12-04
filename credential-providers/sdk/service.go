package sdk

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"k8s.io/utils/clock"

	"github.com/oam-dev/cluster-gateway/credential-providers/api/v1alpha1"
	"github.com/oam-dev/cluster-gateway/credential-providers/sdk/auth"
	"github.com/oam-dev/cluster-gateway/credential-providers/sdk/cache"
	"github.com/oam-dev/cluster-gateway/credential-providers/sdk/schema"
)

type serviceConfig struct {
	Provider      Provider
	Authenticator *auth.Authenticator
	Validator     *schema.Validator
	Clock         clock.Clock
	Logger        *slog.Logger
}

// service checks every call (leader, caller, config, Authorize) before it reaches the cache or the provider.
type service struct {
	v1alpha1.UnimplementedCredentialProviderServer
	provider  Provider
	authn     *auth.Authenticator
	validator *schema.Validator
	clock     clock.Clock
	log       *slog.Logger
	leading   atomic.Bool
	creds     *cache.Credentials[Credential]
	descs     *cache.Descriptions[ClusterDescription]
}

func newService(c serviceConfig) *service {
	return &service{
		provider:  c.Provider,
		authn:     c.Authenticator,
		validator: c.Validator,
		clock:     c.Clock,
		log:       c.Logger,
		creds: cache.NewCredentials[Credential](c.Clock, cache.Classifier{
			// Matches toStatus: every error not marked InvalidConfig or PermissionDenied is Unavailable.
			IsUnavailable: func(err error) bool { return !IsInvalidConfig(err) && !IsPermissionDenied(err) },
			IsDenied:      IsPermissionDenied,
		}),
		descs: cache.NewDescriptions[ClusterDescription](c.Clock),
	}
}

// setLeading switches serving on or off and clears both caches on every transition, so an entry
// stored by a fetch still running when leadership was lost is never served in a later term.
func (s *service) setLeading(leading bool) {
	s.leading.Store(leading)
	s.creds.Clear()
	s.descs.Clear()
}

func (s *service) GetCredential(ctx context.Context, r *v1alpha1.CredentialRequest) (_ *v1alpha1.Credential, err error) {
	req := credentialRequestFromProto(r)
	c := &call{method: MethodGetCredential}
	defer func() { s.logCall(c, err) }()

	ctx, err = s.check(ctx, c, req.ConfigJSON,
		"request_id", truncate(req.RequestID), "cluster", truncate(req.Cluster), "triggered_by", truncate(req.TriggeredBy))
	if err != nil {
		return nil, err
	}
	key := cache.NewKey(req.Cluster, req.ConfigJSON)
	if err := s.authorize(ctx, AuthorizeRequest{
		Method: MethodGetCredential, Cluster: req.Cluster, ConfigJSON: req.ConfigJSON,
		Endpoint: req.Endpoint, RequestID: req.RequestID, TriggeredBy: req.TriggeredBy,
	}, c); err != nil {
		if status.Code(err) == codes.PermissionDenied {
			s.creds.Drop(key) // only a refusal drops; stale-serve needs the entry through an outage
		}
		return nil, err
	}
	cred, fromCache, err := s.creds.Get(ctx, key, func(mctx context.Context) (cred Credential, _ time.Time, err error) {
		defer s.recoverPanic(c, &err)
		cred, err = s.provider.GetCredential(mctx, req)
		if err == nil {
			err = Unavailable(validateCredential(cred, s.clock.Now()))
		}
		if err != nil {
			return Credential{}, time.Time{}, err
		}
		return cred, cred.Expiration, nil
	})
	c.fromCache = fromCache
	if err != nil {
		return nil, toStatus(err)
	}
	return credentialToProto(cred), nil
}

func (s *service) DescribeCluster(ctx context.Context, r *v1alpha1.DescribeClusterRequest) (_ *v1alpha1.ClusterDescription, err error) {
	req := describeRequestFromProto(r)
	c := &call{method: MethodDescribeCluster}
	defer func() { s.logCall(c, err) }()

	ctx, err = s.check(ctx, c, req.ConfigJSON, "request_id", truncate(req.RequestID), "cluster", truncate(req.Cluster))
	if err != nil {
		return nil, err
	}
	describer, ok := s.provider.(Describer)
	if !ok {
		return nil, status.Error(codes.Unimplemented, "provider does not describe clusters")
	}
	if err := s.authorize(ctx, AuthorizeRequest{
		Method: MethodDescribeCluster, Cluster: req.Cluster, ConfigJSON: req.ConfigJSON, RequestID: req.RequestID,
	}, c); err != nil {
		return nil, err
	}
	key := cache.NewKey(req.Cluster, req.ConfigJSON)
	desc, _, fromCache, err := s.descs.Get(ctx, key, req.MaxAge, func(dctx context.Context) (d ClusterDescription, err error) {
		defer s.recoverPanic(c, &err)
		d, err = describer.DescribeCluster(dctx, req)
		if err == nil && d.ObservedAt.IsZero() {
			d.ObservedAt = s.clock.Now()
		}
		return d, err
	})
	c.fromCache = fromCache
	if err != nil {
		return nil, toStatus(err)
	}
	return descriptionToProto(desc), nil
}

// call is what one RPC logs.
type call struct {
	method    string
	fields    []any // the request fields, set only once the caller is authenticated
	fromCache bool
	hideError bool // a schema validation message repeats config values
}

// maxLoggedField bounds each logged request field: callers choose them.
const maxLoggedField = 256

func truncate(v string) string {
	if len(v) > maxLoggedField {
		return v[:maxLoggedField]
	}
	return v
}

// check runs the leader, caller and config checks. It returns the context to pass on, with the
// caller's metadata (and so its bearer token) removed, or a gRPC status error.
func (s *service) check(ctx context.Context, c *call, configJSON []byte, fields ...any) (context.Context, error) {
	if !s.leading.Load() {
		return nil, status.Error(codes.Unavailable, "not the leader")
	}
	if err := s.authn.Authenticate(ctx); err != nil {
		return nil, err
	}
	c.fields = fields
	if err := s.validator.Validate(configJSON); err != nil {
		c.hideError = true
		return nil, status.Error(codes.InvalidArgument, "invalid provider config: "+err.Error())
	}
	return metadata.NewIncomingContext(ctx, metadata.MD{}), nil
}

// authorize calls the provider's Authorize, if any. It returns a gRPC status error.
func (s *service) authorize(ctx context.Context, req AuthorizeRequest, c *call) (err error) {
	a, ok := s.provider.(Authorizer)
	if !ok {
		return nil
	}
	defer func() { err = authorizeToStatus(err) }()
	defer s.recoverPanic(c, &err)
	return a.Authorize(ctx, req)
}

// recoverPanic turns a provider panic into Unavailable. Cache flights run in their own goroutine,
// so an unrecovered panic there would crash the process. The panic value is not logged: it may
// hold the config or a credential.
func (s *service) recoverPanic(c *call, err *error) {
	if r := recover(); r != nil {
		s.log.Error("provider panicked", append([]any{"method", c.method}, c.fields...)...)
		*err = Unavailable(errors.New("provider panicked"))
	}
}

// logCall logs one line per call: the request fields only once the caller is authenticated, and
// the status message unless it is a schema validation message.
func (s *service) logCall(c *call, err error) {
	level := slog.LevelInfo
	if err != nil {
		level = slog.LevelWarn
	}
	args := append([]any{"method", c.method}, c.fields...)
	args = append(args, "code", status.Code(err).String())
	if err != nil && !c.hideError {
		args = append(args, "error", status.Convert(err).Message())
	}
	if c.fields != nil {
		args = append(args, "from_cache", c.fromCache)
	}
	s.log.Log(context.Background(), level, "credential provider call", args...)
}
