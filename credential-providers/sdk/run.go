package sdk

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/keepalive"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/oam-dev/cluster-gateway/credential-providers/api/v1alpha1"
	"github.com/oam-dev/cluster-gateway/credential-providers/sdk/auth"
	"github.com/oam-dev/cluster-gateway/credential-providers/sdk/leader"
	"github.com/oam-dev/cluster-gateway/credential-providers/sdk/registration"
	"github.com/oam-dev/cluster-gateway/credential-providers/sdk/schema"
	"github.com/oam-dev/cluster-gateway/credential-providers/sdk/servingcert"
)

// certPollInterval is how often certificate files are re-read. Specs shorten it.
var certPollInterval = servingcert.DefaultPollInterval

const shutdownTimeout = 5 * time.Second

// Run serves p until ctx ends. Every pod serves calls. The leader of the provider's Lease also
// keeps the serving certificate Secret (unless the certificate comes from files) and writes the
// registration Secret. A pod reports SERVING while its gRPC server accepts calls, its serving
// certificate is loaded and the provider's last health check passed.
// It returns nil when ctx ends.
func Run(ctx context.Context, p Provider, o Options) error {
	o.setDefaults()
	if err := o.validate(); err != nil {
		return fmt.Errorf("invalid options: %w", err)
	}
	schemaJSON := p.Schema() // once: every registration write publishes the bytes that were compiled
	validator, err := schema.Compile(schemaJSON)
	if err != nil {
		return fmt.Errorf("compile provider schema: %w", err)
	}
	if o.KubeClient == nil {
		cfg, err := rest.InClusterConfig()
		if err != nil {
			return fmt.Errorf("in-cluster Kubernetes config: %w", err)
		}
		if o.KubeClient, err = kubernetes.NewForConfig(cfg); err != nil {
			return fmt.Errorf("Kubernetes client: %w", err)
		}
	}
	certs, err := certSource(o)
	if err != nil {
		return err
	}

	svc := newService(serviceConfig{
		Provider:      p,
		Authenticator: auth.New(o.KubeClient, auth.Audience(o.Name), o.AllowedCaller).WithLogger(o.Logger),
		Validator:     validator,
		Clock:         o.Clock,
		Logger:        o.Logger,
	})
	hs := health.NewServer()
	st := &servingState{health: hs, certs: certs, logger: o.Logger}
	st.update(func() {})

	server := grpc.NewServer(
		grpc.Creds(credentials.NewTLS(&tls.Config{
			GetCertificate: certs.GetCertificate,
			MinVersion:     tls.VersionTLS12,
		})),
		// A client connection reaches one pod through the Service. Ageing it out makes the client
		// connect again, so connections spread across the pods and leave a pod that is not ready.
		grpc.KeepaliveParams(keepalive.ServerParameters{
			MaxConnectionAge:      o.MaxConnectionAge,
			MaxConnectionAgeGrace: o.MaxConnectionAgeGrace,
		}),
	)
	v1alpha1.RegisterCredentialProviderServer(server, svc)
	healthpb.RegisterHealthServer(server, hs)
	healthServer := grpc.NewServer()
	healthpb.RegisterHealthServer(healthServer, hs)

	lis, err := listen(o.Listener, o.ListenAddress)
	if err != nil {
		return err
	}
	healthLis, err := listen(o.HealthListener, o.HealthListenAddress)
	if err != nil {
		lis.Close()
		return err
	}

	capabilities := []string{"credential"}
	if _, ok := p.(Describer); ok {
		capabilities = append(capabilities, "describe")
	}
	// register writes the registration Secret, retrying every RetryPeriod until it succeeds or ctx
	// ends. It writes nothing while no CA is loaded: the first certificate is still on its way.
	register := func(ctx context.Context) {
		for {
			ca := certs.CAPEM()
			if len(ca) == 0 {
				return
			}
			err := registration.Write(ctx, o.KubeClient, registration.Registration{
				ProviderName:     o.Name,
				Namespace:        o.Namespace,
				Endpoint:         o.AdvertiseAddress,
				CAPEM:            ca,
				ProtocolVersions: []string{ProtocolVersion},
				Capabilities:     capabilities,
				SchemaJSON:       schemaJSON,
				Extra:            o.ExtraRegistrationData,
				DeploymentName:   o.DeploymentName,
			})
			if err == nil || ctx.Err() != nil {
				return
			}
			o.Logger.Error("could not write the registration Secret, retrying", "error", err)
			select {
			case <-ctx.Done():
				return
			case <-o.Clock.After(o.RetryPeriod):
			}
		}
	}
	caChanged := make(chan struct{}, 1)

	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error { return serve(server, &watchedListener{Listener: lis, state: st}) })
	g.Go(func() error { return serve(healthServer, healthLis) })
	g.Go(func() error {
		return certs.Run(gctx, func() {
			st.update(func() {})
			select {
			case caChanged <- struct{}{}:
			default:
			}
		})
	})
	g.Go(func() error {
		runHealthChecks(gctx, p, o, st)
		return nil
	})
	if o.CertFile == "" {
		g.Go(func() error {
			servingcert.Bootstrap(gctx, o.manageConfig())
			return nil
		})
	}
	g.Go(func() error {
		return leader.Run(gctx, leader.Config{
			Client:        o.KubeClient,
			Namespace:     o.Namespace,
			LeaseName:     leader.LeaseName(o.Name),
			Identity:      o.Identity,
			LeaseDuration: o.LeaseDuration,
			RenewDeadline: o.RenewDeadline,
			RetryPeriod:   o.RetryPeriod,
			OnStarted: func(lctx context.Context) {
				// The leader keeps the certificate Secret and the registration. Neither changes
				// what this pod serves: every pod serves, leader or not.
				var wg sync.WaitGroup
				defer wg.Wait()
				if o.CertFile == "" {
					wg.Go(func() {
						_ = servingcert.Manage(lctx, o.manageConfig())
					})
				}
				register(lctx)
				for {
					select {
					case <-lctx.Done():
						return
					case <-caChanged:
						register(lctx)
					}
				}
			},
		})
	})
	g.Go(func() error {
		<-gctx.Done()
		st.shutdown() // NOT_SERVING for every service; later updates are ignored
		if ctx.Err() != nil {
			// A normal stop: keep serving while the endpoints drop this pod, so calls that
			// still arrive through the Service are answered, then send GOAWAY to every client.
			time.Sleep(o.ShutdownDelay)
		}
		stopGracefully(server, healthServer)
		return nil
	})
	return g.Wait()
}

// servingState is the health status: SERVING while the gRPC server accepts calls, the serving
// certificate is loaded and the last health check passed.
type servingState struct {
	health *health.Server
	certs  servingcert.Source
	logger *slog.Logger

	mu        sync.Mutex
	listening bool
	checked   bool
	serving   bool
	reported  bool
}

func (s *servingState) update(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f()
	serving := s.listening && s.checked && s.certs.Ready()
	if s.reported && serving == s.serving {
		return
	}
	s.reported, s.serving = true, serving
	st := healthpb.HealthCheckResponse_NOT_SERVING
	if serving {
		st = healthpb.HealthCheckResponse_SERVING
	}
	s.health.SetServingStatus("", st)
	s.health.SetServingStatus(v1alpha1.CredentialProvider_ServiceDesc.ServiceName, st)
	s.logger.Info("serving status changed", "serving", serving, "listening", s.listening, "health_check_passed", s.checked, "certificate_loaded", s.certs.Ready())
}

// shutdown reports NOT_SERVING for good.
func (s *servingState) shutdown() { s.health.Shutdown() }

// watchedListener marks the state listening at the first Accept, and not listening at Close.
type watchedListener struct {
	net.Listener
	state *servingState
	once  sync.Once
}

func (l *watchedListener) Accept() (net.Conn, error) {
	l.once.Do(func() { l.state.update(func() { l.state.listening = true }) })
	return l.Listener.Accept()
}

func (l *watchedListener) Close() error {
	l.state.update(func() { l.state.listening = false })
	return l.Listener.Close()
}

// runHealthChecks runs the provider's health check at once and then every HealthCheckInterval,
// on every pod, until ctx ends. A check gets at most one interval; one that takes longer counts
// as failed, and its late result is dropped.
func runHealthChecks(ctx context.Context, p Provider, o Options, st *servingState) {
	hc, isChecker := p.(HealthChecker)
	check := func() bool {
		if !isChecker {
			return true
		}
		cctx, cancel := context.WithTimeout(ctx, o.HealthCheckInterval)
		defer cancel()
		result := make(chan error, 1)
		go func() {
			// A panicking Check counts as a failed check instead of crashing the process.
			// The panic value is not logged: it may hold a credential.
			defer func() {
				if r := recover(); r != nil {
					result <- errors.New("provider health check panicked")
				}
			}()
			result <- hc.Check(cctx)
		}()
		select {
		case err := <-result:
			if err != nil {
				o.Logger.Warn("provider health check failed", "error", err)
			}
			return err == nil
		case <-cctx.Done():
			if ctx.Err() == nil {
				o.Logger.Warn("health check timed out", "timeout", o.HealthCheckInterval)
			}
			return false
		}
	}
	t := o.Clock.NewTicker(o.HealthCheckInterval)
	defer t.Stop()
	for {
		passed := check()
		if ctx.Err() != nil {
			return
		}
		st.update(func() { st.checked = passed })
		select {
		case <-ctx.Done():
			return
		case <-t.C():
		}
	}
}

func certSource(o Options) (servingcert.Source, error) {
	if o.CertFile != "" {
		return servingcert.NewFromFiles(o.CertFile, o.KeyFile, o.CAFile, certPollInterval, o.Logger)
	}
	return servingcert.NewFromSecret(o.KubeClient, o.Namespace, o.CertSecretName, o.Logger), nil
}

func listen(l net.Listener, addr string) (net.Listener, error) {
	if l != nil {
		return l, nil
	}
	return net.Listen("tcp", addr)
}

// serve treats a server stopped before it started serving as a normal stop.
func serve(s *grpc.Server, l net.Listener) error {
	if err := s.Serve(l); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
		return err
	}
	return nil
}

// stopGracefully waits up to shutdownTimeout for in-flight calls, then closes what is left.
func stopGracefully(servers ...*grpc.Server) {
	var wg sync.WaitGroup
	for _, s := range servers {
		wg.Go(s.GracefulStop)
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(shutdownTimeout):
		for _, s := range servers {
			s.Stop()
		}
		<-done
	}
}
