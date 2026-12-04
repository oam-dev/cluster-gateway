package sdk

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/utils/clock"

	"github.com/kubevela/cluster-credential-providers/api/v1alpha1"
	"github.com/kubevela/cluster-credential-providers/sdk/auth"
	"github.com/kubevela/cluster-credential-providers/sdk/cache"
	"github.com/kubevela/cluster-credential-providers/sdk/schema"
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
	fromCache := false
	defer func() { s.logCall(MethodGetCredential, req.RequestID, req.Cluster, req.TriggeredBy, err, fromCache) }()

	if err := s.check(ctx, req.ConfigJSON); err != nil {
		return nil, err
	}
	key := cache.NewKey(req.Cluster, req.ConfigJSON)
	if err := s.authorize(ctx, AuthorizeRequest{
		Method: MethodGetCredential, Cluster: req.Cluster, ConfigJSON: req.ConfigJSON,
		Endpoint: req.Endpoint, RequestID: req.RequestID, TriggeredBy: req.TriggeredBy,
	}); err != nil {
		if status.Code(err) == codes.PermissionDenied {
			s.creds.Drop(key) // only a refusal drops; stale-serve needs the entry through an outage
		}
		return nil, err
	}
	cred, fromCache, err := s.creds.Get(ctx, key, func(mctx context.Context) (c Credential, _ time.Time, err error) {
		defer s.recoverPanic(MethodGetCredential, req.RequestID, req.Cluster, &err)
		c, err = s.provider.GetCredential(mctx, req)
		if err == nil {
			err = Unavailable(validateCredential(c, s.clock.Now()))
		}
		if err != nil {
			return Credential{}, time.Time{}, err
		}
		return c, c.Expiration, nil
	})
	if err != nil {
		return nil, toStatus(err)
	}
	return credentialToProto(cred), nil
}

func (s *service) DescribeCluster(ctx context.Context, r *v1alpha1.DescribeClusterRequest) (_ *v1alpha1.ClusterDescription, err error) {
	req := describeRequestFromProto(r)
	fromCache := false
	defer func() { s.logCall(MethodDescribeCluster, req.RequestID, req.Cluster, "", err, fromCache) }()

	if err := s.check(ctx, req.ConfigJSON); err != nil {
		return nil, err
	}
	describer, ok := s.provider.(Describer)
	if !ok {
		return nil, status.Error(codes.Unimplemented, "provider does not describe clusters")
	}
	if err := s.authorize(ctx, AuthorizeRequest{
		Method: MethodDescribeCluster, Cluster: req.Cluster, ConfigJSON: req.ConfigJSON, RequestID: req.RequestID,
	}); err != nil {
		return nil, err
	}
	key := cache.NewKey(req.Cluster, req.ConfigJSON)
	desc, _, fromCache, err := s.descs.Get(ctx, key, req.MaxAge, func(dctx context.Context) (d ClusterDescription, err error) {
		defer s.recoverPanic(MethodDescribeCluster, req.RequestID, req.Cluster, &err)
		d, err = describer.DescribeCluster(dctx, req)
		if err == nil && d.ObservedAt.IsZero() {
			d.ObservedAt = s.clock.Now()
		}
		return d, err
	})
	if err != nil {
		return nil, toStatus(err)
	}
	return descriptionToProto(desc), nil
}

// check runs the leader, caller and config checks. It returns a gRPC status error.
func (s *service) check(ctx context.Context, configJSON []byte) error {
	if !s.leading.Load() {
		return status.Error(codes.Unavailable, "not the leader")
	}
	if err := s.authn.Authenticate(ctx); err != nil {
		return err
	}
	if err := s.validator.Validate(configJSON); err != nil {
		return status.Error(codes.InvalidArgument, "invalid provider config: "+err.Error())
	}
	return nil
}

// authorize calls the provider's Authorize, if any. It returns a gRPC status error.
func (s *service) authorize(ctx context.Context, req AuthorizeRequest) (err error) {
	a, ok := s.provider.(Authorizer)
	if !ok {
		return nil
	}
	defer func() { err = authorizeToStatus(err) }()
	defer s.recoverPanic(req.Method, req.RequestID, req.Cluster, &err)
	return a.Authorize(ctx, req)
}

// recoverPanic turns a provider panic into Unavailable. Cache flights run in their own goroutine,
// so an unrecovered panic there would crash the process. The panic value is not logged: it may
// hold the config or a credential.
func (s *service) recoverPanic(method, requestID, cluster string, err *error) {
	if r := recover(); r != nil {
		s.log.Error("provider panicked", "method", method, "request_id", requestID, "cluster", cluster)
		*err = Unavailable(errors.New("provider panicked"))
	}
}

// logCall logs one line per call. Error messages are not logged: they may repeat config values.
func (s *service) logCall(method, requestID, cluster, triggeredBy string, err error, fromCache bool) {
	level := slog.LevelInfo
	if err != nil {
		level = slog.LevelWarn
	}
	s.log.Log(context.Background(), level, "credential provider call",
		"method", method, "request_id", requestID, "cluster", cluster, "triggered_by", triggeredBy,
		"code", status.Code(err).String(), "from_cache", fromCache)
}
