package conformance

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"log"
	"log/slog"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	appsv1 "k8s.io/api/apps/v1"
	authnv1 "k8s.io/api/authentication/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	testingclock "k8s.io/utils/clock/testing"
	"k8s.io/utils/ptr"

	"github.com/oam-dev/cluster-gateway/credential-providers/api/v1alpha1"
	"github.com/oam-dev/cluster-gateway/credential-providers/sdk"
	"github.com/oam-dev/cluster-gateway/credential-providers/sdk/auth"
	"github.com/oam-dev/cluster-gateway/credential-providers/sdk/cache"
	"github.com/oam-dev/cluster-gateway/credential-providers/sdk/leader"
	"github.com/oam-dev/cluster-gateway/credential-providers/sdk/registration"
	"github.com/oam-dev/cluster-gateway/credential-providers/sdk/servingcert"
)

const (
	providerName       = "conformance"
	namespace          = "conformance"
	deploymentName     = "provider"
	deploymentUID      = types.UID("conformance-deployment-uid")
	serverName         = "credential-provider-conformance.conformance.svc"
	certSecretName     = "credential-provider-conformance-serving-cert"
	allowedCaller      = "system:serviceaccount:vela-system:cluster-gateway"
	goodToken          = "allowed-caller-token"
	otherCallerToken   = "other-caller-token"
	wrongAudienceToken = "wrong-audience-token"
	leaderWait         = 5 * time.Second // bounds the real-time leader election waits
	// healthCheckInterval is far beyond any clock movement a spec makes.
	healthCheckInterval = 1000 * time.Hour
)

// Describe registers the conformance specs as a Ginkgo container. Call it at the top level
// of a _test.go file in a package that has a Ginkgo suite (RunSpecs).
func Describe(f Factory) bool {
	return ginkgo.Describe("credential provider conformance", func() {
		var (
			h         Harness
			clk       *testingclock.FakeClock
			client    *k8sfake.Clientset
			logs      *logBuffer
			lis       *bufconn.Listener
			healthLis *bufconn.Listener
			health    func() healthpb.HealthCheckResponse_ServingStatus
			conn      *grpc.ClientConn
			describer sdk.Describer
		)

		getCredential := func(c *grpc.ClientConn, token string, config []byte) (*v1alpha1.Credential, error) {
			ctx, cancel := context.WithTimeout(withToken(token), 5*time.Second)
			defer cancel()
			return v1alpha1.NewCredentialProviderClient(c).GetCredential(ctx, &v1alpha1.CredentialRequest{
				Cluster: h.Cluster, ConfigJson: config, Endpoint: h.Endpoint, RequestId: "conformance",
			})
		}
		get := func() (*v1alpha1.Credential, error) { return getCredential(conn, goodToken, h.ValidConfig) }
		mustGet := func() *v1alpha1.Credential {
			ginkgo.GinkgoHelper()
			c, err := get()
			Expect(err).NotTo(HaveOccurred())
			return c
		}
		// lifeOf is the time from now until c expires; call it before advancing the clock.
		lifeOf := func(c *v1alpha1.Credential) time.Duration {
			ginkgo.GinkgoHelper()
			Expect(c.GetExpiration()).NotTo(BeNil(), "the provider returned a credential without an expiry; every credential must expire")
			return c.GetExpiration().AsTime().Sub(clk.Now())
		}

		ginkgo.BeforeEach(func() {
			clk = testingclock.NewFakeClock(time.Now())
			// Capture slog.Default (and so the log package) before the provider is built, so a
			// provider that keeps slog.Default() from construction logs into the buffer too.
			logs = &logBuffer{}
			oldDefault, oldWriter, oldFlags := slog.Default(), log.Writer(), log.Flags()
			slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
			ginkgo.DeferCleanup(func() {
				slog.SetDefault(oldDefault)
				// SetDefault with the stock handler does not give the log package its output back.
				log.SetOutput(oldWriter)
				log.SetFlags(oldFlags)
			})
			h = f(clk)
			describer, _ = h.Provider.(sdk.Describer)
			client = newClient()
			lis, healthLis = bufconn.Listen(1<<20), bufconn.Listen(1<<20)
			health = healthOf(dial(healthLis, insecure.NewCredentials()))
		})

		ginkgo.JustBeforeEach(func() {
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() {
				done <- sdk.Run(ctx, h.Provider, sdk.Options{
					Name:           providerName,
					Namespace:      namespace,
					AllowedCaller:  allowedCaller,
					DeploymentName: deploymentName,
					Identity:       "conformance-a",
					LeaseDuration:  time.Second,
					RenewDeadline:  400 * time.Millisecond,
					RetryPeriod:    100 * time.Millisecond,
					// Check runs once at the start of the term, never again during a spec: a provider
					// whose Check needs its cloud would otherwise report NOT_SERVING while it is down.
					HealthCheckInterval: healthCheckInterval,
					KubeClient:          client,
					Clock:               clk,
					Logger:              slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
					Listener:            lis,
					HealthListener:      healthLis,
					ShutdownDelay:       time.Millisecond,
				})
			}()
			ginkgo.DeferCleanup(func() {
				cancel()
				Eventually(done).WithTimeout(10 * time.Second).Should(Receive(BeNil()))
			})
		})

		ginkgo.Context("while serving", func() {
			ginkgo.JustBeforeEach(func() {
				Eventually(health).WithTimeout(leaderWait).Should(Equal(healthpb.HealthCheckResponse_SERVING))
				conn = dial(lis, trusting(registrationSecret(client).Data[registration.KeyCA]))
			})

			for _, c := range []struct{ name, token string }{
				{"RejectsMissingToken", ""},
				{"RejectsOtherCaller", otherCallerToken},
				{"RejectsWrongAudience", wrongAudienceToken},
			} {
				ginkgo.It(c.name, func() {
					_, err := getCredential(conn, c.token, h.ValidConfig)
					Expect(status.Code(err)).To(Equal(codes.Unauthenticated))
					Expect(h.Cloud.Calls()).To(BeZero())
				})
			}

			ginkgo.It("RejectsInvalidConfig", func() {
				_, err := getCredential(conn, goodToken, h.InvalidConfig)
				Expect(status.Code(err)).To(Equal(codes.InvalidArgument))
			})

			ginkgo.It("ReturnsExpiringCredential", func() {
				c := mustGet()
				cert := c.GetClientCertificate()
				Expect(c.GetToken() != "" || (len(cert.GetCertPem()) > 0 && len(cert.GetKeyPem()) > 0)).
					To(BeTrue(), "the credential holds neither a token nor a client certificate and key")
				Expect(lifeOf(c)).To(BeNumerically(">", 0), "the credential must expire after the clock's now")
			})

			ginkgo.It("ServesFromCacheWithinHalfLife", func() {
				first := mustGet()
				clk.Step(lifeOf(first) * 49 / 100)
				Expect(proto.Equal(mustGet(), first)).To(BeTrue(), "the cached credential is served")
				Expect(h.Cloud.Calls()).To(Equal(1))
			})

			ginkgo.It("MintsAfterHalfLife", func() {
				first := mustGet()
				clk.Step(lifeOf(first) * 51 / 100)
				mustGet()
				Expect(h.Cloud.Calls()).To(Equal(2))
			})

			ginkgo.It("SharesConcurrentMints", func() {
				errs := make(chan error, 20)
				var wg sync.WaitGroup
				for range 20 {
					wg.Go(func() {
						_, err := get()
						errs <- err
					})
				}
				wg.Wait()
				close(errs)
				for err := range errs {
					Expect(err).NotTo(HaveOccurred())
				}
				Expect(h.Cloud.Calls()).To(Equal(1))
			})

			ginkgo.It("DropsCacheOnRefusal", func() {
				first := mustGet()
				clk.Step(lifeOf(first) * 51 / 100)
				h.Cloud.Refuse()
				_, err := get()
				Expect(status.Code(err)).To(Equal(codes.PermissionDenied))

				// Had the refusal not dropped the entry, the first credential would be served stale here.
				h.Cloud.Reset()
				h.Cloud.MakeUnavailable()
				_, err = get()
				Expect(status.Code(err)).To(Equal(codes.Unavailable), "the refused credential must not be served stale")

				// A call that succeeds proves the pod still leads, so Unavailable came from the cloud.
				h.Cloud.Reset()
				Expect(proto.Equal(mustGet(), first)).To(BeFalse(), "a new credential is minted")
			})

			ginkgo.It("ServesStaleWhileUnavailable", func() {
				first := mustGet()
				Expect(lifeOf(first)).To(BeNumerically(">", 2*cache.StaleGrace),
					"this spec needs credentials that live longer than twice the SDK's %s stale margin", cache.StaleGrace)
				clk.Step(lifeOf(first) * 51 / 100)
				h.Cloud.MakeUnavailable()
				Expect(proto.Equal(mustGet(), first)).To(BeTrue(), "the first credential is served while the cloud is unavailable")

				clk.SetTime(first.GetExpiration().AsTime().Add(-29 * time.Second))
				_, err := get()
				Expect(status.Code(err)).To(Equal(codes.Unavailable))

				// A call that succeeds proves the pod still leads, so Unavailable came from the stale cutoff.
				h.Cloud.Reset()
				Expect(proto.Equal(mustGet(), first)).To(BeFalse(), "a new credential is minted")
			})

			ginkgo.It("DescribeHonoursMaxAge", func() {
				if describer == nil {
					ginkgo.Skip("the provider is not an sdk.Describer")
				}
				describe := func(maxAge time.Duration) time.Time {
					ginkgo.GinkgoHelper()
					ctx, cancel := context.WithTimeout(withToken(goodToken), 5*time.Second)
					defer cancel()
					d, err := v1alpha1.NewCredentialProviderClient(conn).DescribeCluster(ctx, &v1alpha1.DescribeClusterRequest{
						Cluster: h.Cluster, ConfigJson: h.ValidConfig, RequestId: "conformance", MaxAge: durationpb.New(maxAge),
					})
					Expect(err).NotTo(HaveOccurred())
					Expect(d.GetObservedAt()).NotTo(BeNil())
					return d.GetObservedAt().AsTime()
				}
				first := describe(5 * time.Minute)
				clk.Step(time.Minute)
				Expect(describe(5 * time.Minute)).To(BeTemporally("==", first))
				Expect(describe(0)).To(BeTemporally(">", first))
			})

			ginkgo.It("KeepsCredentialOutOfLogs", func() {
				c := mustGet()
				// Then a failing call: the cloud is down past the stale cutoff of the cached credential.
				clk.SetTime(c.GetExpiration().AsTime().Add(-29 * time.Second))
				h.Cloud.MakeUnavailable()
				_, err := get()
				Expect(status.Code(err)).To(Equal(codes.Unavailable))
				Expect(logs.String()).NotTo(BeEmpty(), "the SDK logs every call")
				for _, secret := range [][]byte{[]byte(c.GetToken()), c.GetClientCertificate().GetKeyPem()} {
					if len(secret) > 0 {
						// A boolean, so a failure does not print the secret.
						Expect(strings.Contains(logs.String(), string(secret))).To(BeFalse(), "the log contains the credential")
					}
				}
			})
		})

		ginkgo.Context("registering", func() {
			ginkgo.It("RegistersServiceWithSharedCA", func() {
				Eventually(health).WithTimeout(leaderWait).Should(Equal(healthpb.HealthCheckResponse_SERVING))
				s := registrationSecret(client)
				Expect(s.Labels).To(HaveKeyWithValue(registration.LabelProvider, providerName))
				Expect(s.Labels).NotTo(HaveKey(registration.LabelCredentialType))
				for _, k := range []string{
					registration.KeyEndpoint, registration.KeyCA, registration.KeyProtocolVersions, registration.KeyCapabilities, registration.KeySchema,
				} {
					Expect(s.Data).To(HaveKeyWithValue(k, Not(BeEmpty())))
				}
				Expect(s.Data).To(HaveKeyWithValue(registration.KeyEndpoint, []byte(serverName+":8443")))
				Expect(s.OwnerReferences).To(ContainElement(SatisfyAll(
					HaveField("Kind", "Deployment"), HaveField("Name", deploymentName), HaveField("UID", deploymentUID),
				)))
				// Every pod serves the certificate of the shared Secret, so the registered CA is its bundle.
				cert, err := client.CoreV1().Secrets(namespace).Get(context.Background(), certSecretName, metav1.GetOptions{})
				Expect(err).NotTo(HaveOccurred())
				Expect(s.Data[registration.KeyCA]).To(Equal(cert.Data[servingcert.KeyCA]))
			})
		})

		ginkgo.Context("on standby", func() {
			ginkgo.BeforeEach(func() {
				now := metav1.NewMicroTime(time.Now())
				_, err := client.CoordinationV1().Leases(namespace).Create(context.Background(), &coordinationv1.Lease{
					ObjectMeta: metav1.ObjectMeta{Name: leader.LeaseName(providerName), Namespace: namespace},
					Spec: coordinationv1.LeaseSpec{
						HolderIdentity: ptr.To("another-instance"), LeaseDurationSeconds: ptr.To[int32](60),
						AcquireTime: &now, RenewTime: &now,
					},
				}, metav1.CreateOptions{})
				Expect(err).NotTo(HaveOccurred())
			})

			// standbyFills checks that a standby, which writes no registration, makes the certificate it serves.
			standbyFills := func() {
				Eventually(health).WithTimeout(leaderWait).Should(Equal(healthpb.HealthCheckResponse_SERVING))
				cert, err := client.CoreV1().Secrets(namespace).Get(context.Background(), certSecretName, metav1.GetOptions{})
				Expect(err).NotTo(HaveOccurred())
				c, err := getCredential(dial(lis, trusting(cert.Data[servingcert.KeyCA])), goodToken, h.ValidConfig)
				Expect(err).NotTo(HaveOccurred())
				Expect(c.GetToken()).NotTo(BeEmpty())
				_, err = client.CoreV1().Secrets(namespace).Get(context.Background(), registration.SecretName(providerName), metav1.GetOptions{})
				Expect(err).To(HaveOccurred(), "a standby writes no registration Secret")
			}

			ginkgo.Context("with the empty certificate Secret the chart creates", func() {
				// Created before the SDK starts, so the startup Bootstrap finds it.
				ginkgo.BeforeEach(func() {
					_, err := client.CoreV1().Secrets(namespace).Create(context.Background(), &corev1.Secret{
						ObjectMeta: metav1.ObjectMeta{Name: certSecretName, Namespace: namespace},
					}, metav1.CreateOptions{})
					Expect(err).NotTo(HaveOccurred())
				})

				ginkgo.It("StandbyFillsAnEmptyCertificateSecret", standbyFills)
			})

			ginkgo.It("StandbyCreatesAMissingCertificateSecret", standbyFills)

			ginkgo.Context("with the certificate Secret the leader wrote", func() {
				var data map[string][]byte

				// Created before the SDK starts: the startup Bootstrap would otherwise create the Secret first.
				ginkgo.BeforeEach(func() {
					var annotations map[string]string
					var err error
					data, annotations, _, _, err = servingcert.Plan(nil, nil, []string{serverName}, servingcert.Lifetimes{}, time.Now())
					Expect(err).NotTo(HaveOccurred())
					_, err = client.CoreV1().Secrets(namespace).Create(context.Background(), &corev1.Secret{
						ObjectMeta: metav1.ObjectMeta{Name: certSecretName, Namespace: namespace, Annotations: annotations}, Data: data,
					}, metav1.CreateOptions{})
					Expect(err).NotTo(HaveOccurred())
				})

				ginkgo.It("StandbyServes", func() {
					Eventually(health).WithTimeout(leaderWait).Should(Equal(healthpb.HealthCheckResponse_SERVING))
					c, err := getCredential(dial(lis, trusting(data[servingcert.KeyCA])), goodToken, h.ValidConfig)
					Expect(err).NotTo(HaveOccurred())
					Expect(c.GetToken()).NotTo(BeEmpty())
					Expect(h.Cloud.Calls()).To(Equal(1))
				})
			})
		})
	})
}

// newClient returns a clientset with the provider's Deployment and a TokenReview reactor that
// knows three tokens: the allowed caller's, another caller's, and one for another audience.
func newClient() *k8sfake.Clientset {
	client := k8sfake.NewClientset(&appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: deploymentName, Namespace: namespace, UID: deploymentUID},
	})
	audience := []string{auth.Audience(providerName)}
	reviews := map[string]authnv1.TokenReviewStatus{
		goodToken:          {Authenticated: true, User: authnv1.UserInfo{Username: allowedCaller}, Audiences: audience},
		otherCallerToken:   {Authenticated: true, User: authnv1.UserInfo{Username: "system:serviceaccount:default:intruder"}, Audiences: audience},
		wrongAudienceToken: {Authenticated: true, User: authnv1.UserInfo{Username: allowedCaller}, Audiences: []string{"https://kubernetes.default.svc"}},
	}
	client.PrependReactor("create", "tokenreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
		review := action.(k8stesting.CreateAction).GetObject().(*authnv1.TokenReview).DeepCopy()
		// Like the API server, authenticate only a review that asks for the provider's audience.
		if slices.Contains(review.Spec.Audiences, audience[0]) {
			review.Status = reviews[review.Spec.Token]
		}
		return true, review, nil
	})
	// Last prepended, so it sees every action first: fail the spec on a verb the SDK may not use.
	client.PrependReactor("*", "*", func(a k8stesting.Action) (bool, runtime.Object, error) {
		defer ginkgo.GinkgoRecover()
		if !slices.Contains(allowedActions[a.GetResource().Resource], a.GetVerb()) {
			ginkgo.Fail(fmt.Sprintf("the SDK may not %s %s", a.GetVerb(), a.GetResource().Resource))
		}
		return false, nil, nil
	})
	return client
}

// allowedActions are the only Kubernetes verbs the SDK may use, by resource.
var allowedActions = map[string][]string{
	"tokenreviews": {"create"},
	"secrets":      {"get", "list", "watch", "create", "update"},
	"deployments":  {"get"},
	"leases":       {"get", "create", "update"},
}

// registrationSecret waits for the leader's registration Secret and returns it. SERVING does not wait for the
// registration: the leader writes it right after it wins the Lease, so it can appear a moment later.
func registrationSecret(client *k8sfake.Clientset) *corev1.Secret {
	ginkgo.GinkgoHelper()
	var s *corev1.Secret
	Eventually(func() (err error) {
		s, err = client.CoreV1().Secrets(namespace).Get(context.Background(), registration.SecretName(providerName), metav1.GetOptions{})
		return err
	}).WithTimeout(leaderWait).Should(Succeed(), "the registration Secret must exist")
	return s
}

func withToken(token string) context.Context {
	if token == "" {
		return context.Background()
	}
	return metadata.AppendToOutgoingContext(context.Background(), "authorization", "Bearer "+token)
}

func dial(lis *bufconn.Listener, creds credentials.TransportCredentials) *grpc.ClientConn {
	ginkgo.GinkgoHelper()
	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(creds))
	Expect(err).NotTo(HaveOccurred())
	ginkgo.DeferCleanup(conn.Close)
	return conn
}

func trusting(caPEM []byte) credentials.TransportCredentials {
	ginkgo.GinkgoHelper()
	pool := x509.NewCertPool()
	Expect(pool.AppendCertsFromPEM(caPEM)).To(BeTrue(), "the registration Secret holds a PEM CA")
	return credentials.NewTLS(&tls.Config{ServerName: serverName, RootCAs: pool, MinVersion: tls.VersionTLS12})
}

func healthOf(conn *grpc.ClientConn) func() healthpb.HealthCheckResponse_ServingStatus {
	return func() healthpb.HealthCheckResponse_ServingStatus {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		resp, err := healthpb.NewHealthClient(conn).Check(ctx, &healthpb.HealthCheckRequest{}, grpc.WaitForReady(true))
		if err != nil {
			return healthpb.HealthCheckResponse_UNKNOWN
		}
		return resp.Status
	}
}

// logBuffer collects the SDK's log lines; slog handlers write from many goroutines.
type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}
