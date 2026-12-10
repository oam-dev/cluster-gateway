package sdk

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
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

// Run serves p until ctx ends. Only the leader of the provider's Lease serves: it writes the
// registration Secret, then reports SERVING once the provider's health check passes.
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
		Authenticator: auth.New(o.KubeClient, auth.Audience(o.Name), o.AllowedCaller),
		Validator:     validator,
		Clock:         o.Clock,
		Logger:        o.Logger,
	})
	hs := health.NewServer()
	setServing := func(serving bool) {
		st := healthpb.HealthCheckResponse_NOT_SERVING
		if serving {
			st = healthpb.HealthCheckResponse_SERVING
		}
		hs.SetServingStatus("", st)
		hs.SetServingStatus(v1alpha1.CredentialProvider_ServiceDesc.ServiceName, st)
	}
	setServing(false)

	server := grpc.NewServer(grpc.Creds(credentials.NewTLS(&tls.Config{
		GetCertificate: certs.GetCertificate,
		MinVersion:     tls.VersionTLS12,
	})))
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
	// register writes the registration Secret, retrying every RetryPeriod until it succeeds or ctx ends.
	register := func(ctx context.Context) bool {
		for {
			err := registration.Write(ctx, o.KubeClient, registration.Registration{
				ProviderName:     o.Name,
				Namespace:        o.Namespace,
				Endpoint:         o.AdvertiseAddress,
				CAPEM:            certs.CAPEM(),
				ProtocolVersions: []string{ProtocolVersion},
				Capabilities:     capabilities,
				SchemaJSON:       schemaJSON,
				Extra:            o.ExtraRegistrationData,
				DeploymentName:   o.DeploymentName,
			})
			if err == nil {
				return true
			}
			if ctx.Err() != nil {
				return false
			}
			o.Logger.Error("could not write the registration Secret, retrying", "error", err)
			select {
			case <-ctx.Done():
				return false
			case <-o.Clock.After(o.RetryPeriod):
			}
		}
	}
	caChanged := make(chan struct{}, 1)

	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error { return serve(server, lis) })
	g.Go(func() error { return serve(healthServer, healthLis) })
	g.Go(func() error {
		return certs.Run(gctx, func() {
			select {
			case caChanged <- struct{}{}:
			default:
			}
		})
	})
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
				// The term ends when lctx does: stop serving at once, even while a Check runs.
				// ended, under mu, keeps a late Check result from turning this term back on.
				var (
					mu    sync.Mutex
					ended bool
				)
				endTerm := func() {
					mu.Lock()
					defer mu.Unlock()
					if ended {
						return
					}
					ended = true
					setServing(false)
					svc.setLeading(false)
				}
				defer context.AfterFunc(lctx, endTerm)()
				// AfterFunc does not wait for endTerm; end the term here too before returning.
				defer endTerm()
				// update runs f unless the term has ended.
				update := func(f func()) {
					mu.Lock()
					defer mu.Unlock()
					if !ended {
						f()
					}
				}
				// check runs Check for at most HealthCheckInterval and never past the end of the term;
				// ok is false once the term ended. A late result is dropped with its channel.
				check := func() (passed, ok bool) {
					hc, isChecker := p.(HealthChecker)
					if !isChecker {
						return true, true
					}
					cctx, cancel := context.WithTimeout(lctx, o.HealthCheckInterval)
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
						return err == nil, true
					case <-cctx.Done():
						if lctx.Err() != nil {
							return false, false
						}
						o.Logger.Warn("health check timed out", "timeout", o.HealthCheckInterval)
						return false, true
					}
				}

				if !register(lctx) {
					return
				}
				passed, ok := check()
				if !ok {
					return
				}
				update(func() {
					svc.setLeading(true)
					setServing(passed)
				})
				t := o.Clock.NewTicker(o.HealthCheckInterval)
				defer t.Stop()
				for {
					select {
					case <-lctx.Done():
						return
					case <-caChanged:
						register(lctx)
					case <-t.C():
						passed, ok := check()
						if !ok {
							return
						}
						update(func() { setServing(passed) })
					}
				}
			},
			OnStopped: func() {
				setServing(false)
				svc.setLeading(false)
			},
		})
	})
	g.Go(func() error {
		<-gctx.Done()
		hs.Shutdown() // NOT_SERVING for every service; later updates are ignored
		stopGracefully(server, healthServer)
		return nil
	})
	return g.Wait()
}

func certSource(o Options) (servingcert.Source, error) {
	if o.CertFile != "" {
		return servingcert.NewFromFiles(o.CertFile, o.KeyFile, o.CAFile, certPollInterval, o.Logger)
	}
	host, _, _ := net.SplitHostPort(o.AdvertiseAddress) // checked by validate
	return servingcert.NewSelfSigned([]string{host})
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
