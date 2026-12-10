package sdk

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	appsv1 "k8s.io/api/apps/v1"
	authnv1 "k8s.io/api/authentication/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"

	"github.com/oam-dev/cluster-gateway/credential-providers/api/v1alpha1"
	"github.com/oam-dev/cluster-gateway/credential-providers/sdk/registration"
)

const (
	runName      = "test"
	runNamespace = "vela-system"
	runHost      = "credential-provider-test.vela-system.svc"
)

var (
	serving    = healthpb.HealthCheckResponse_SERVING
	notServing = healthpb.HealthCheckResponse_NOT_SERVING
)

type runProvider struct {
	check func(context.Context) error
}

func (p *runProvider) Schema() []byte { return []byte(testSchema) }

func (p *runProvider) GetCredential(context.Context, CredentialRequest) (Credential, error) {
	return Credential{Token: testToken, Expiration: time.Now().Add(time.Hour)}, nil
}

func (p *runProvider) Check(ctx context.Context) error {
	if p.check == nil {
		return nil
	}
	return p.check(ctx)
}

type describingRunProvider struct{ runProvider }

func (*describingRunProvider) DescribeCluster(context.Context, DescribeRequest) (ClusterDescription, error) {
	return ClusterDescription{Phase: PhaseReady}, nil
}

type countingSchemaProvider struct {
	runProvider
	calls atomic.Int32
}

func (p *countingSchemaProvider) Schema() []byte {
	p.calls.Add(1)
	return []byte(testSchema)
}

type badSchemaProvider struct{ runProvider }

func (*badSchemaProvider) Schema() []byte { return []byte(`{"type":`) }

type instance struct {
	lis, healthLis *bufconn.Listener
	cancel         context.CancelFunc
	done           chan error
	once           sync.Once
	err            error
}

// wait waits for Run to return. It is safe to call more than once.
func (in *instance) wait(timeout time.Duration) error {
	GinkgoHelper()
	in.once.Do(func() { Eventually(in.done).WithTimeout(timeout).Should(Receive(&in.err)) })
	return in.err
}

func (in *instance) stop() {
	GinkgoHelper()
	in.cancel()
	Expect(in.wait(10 * time.Second)).To(Succeed())
}

// syncBuffer is a bytes.Buffer safe to write from Run's goroutines while a spec reads it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func newRunClient() *fake.Clientset {
	client := fake.NewClientset(&appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "provider", Namespace: runNamespace, UID: "deployment-uid"},
	})
	client.PrependReactor("create", "tokenreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
		out := action.(k8stesting.CreateAction).GetObject().(*authnv1.TokenReview).DeepCopy()
		if out.Spec.Token == "good" {
			out.Status = authnv1.TokenReviewStatus{
				Authenticated: true,
				User:          authnv1.UserInfo{Username: testCaller},
				Audiences:     []string{testAudience},
			}
		}
		return true, out, nil
	})
	// Last prepended, so it sees every action first.
	client.PrependReactor("*", "*", func(a k8stesting.Action) (bool, runtime.Object, error) {
		defer GinkgoRecover()
		if !slices.Contains(allowedActions[a.GetResource().Resource], a.GetVerb()) {
			Fail(fmt.Sprintf("the SDK may not %s %s", a.GetVerb(), a.GetResource().Resource))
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

func runOptions(client *fake.Clientset, identity string) Options {
	return Options{
		Name:                runName,
		Namespace:           runNamespace,
		AllowedCaller:       testCaller,
		DeploymentName:      "provider",
		Identity:            identity,
		LeaseDuration:       time.Second,
		RenewDeadline:       400 * time.Millisecond,
		RetryPeriod:         100 * time.Millisecond,
		HealthCheckInterval: 50 * time.Millisecond,
		KubeClient:          client,
		Logger:              slog.New(slog.DiscardHandler),
		ShutdownDelay:       time.Millisecond,
	}
}

// holdLease makes another identity hold the provider's Lease for a minute.
func holdLease(client *fake.Clientset) {
	GinkgoHelper()
	now := metav1.NewMicroTime(time.Now())
	_, err := client.CoordinationV1().Leases(runNamespace).Create(context.Background(), &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{Name: "credential-provider-" + runName, Namespace: runNamespace},
		Spec: coordinationv1.LeaseSpec{
			HolderIdentity: ptr.To("other"), LeaseDurationSeconds: ptr.To[int32](60),
			AcquireTime: &now, RenewTime: &now,
		},
	}, metav1.CreateOptions{})
	Expect(err).NotTo(HaveOccurred())
}

// certSecret returns the data of the serving certificate Secret, or nil while it does not exist.
func certSecret(client *fake.Clientset) func() map[string][]byte {
	return func() map[string][]byte {
		s, err := client.CoreV1().Secrets(runNamespace).Get(context.Background(), "credential-provider-"+runName+"-serving-cert", metav1.GetOptions{})
		if err != nil {
			return nil
		}
		return s.Data
	}
}

// startRun starts Run in the background and stops it when the spec ends.
func startRun(p Provider, o Options) *instance {
	ctx, cancel := context.WithCancel(context.Background())
	in := &instance{lis: bufconn.Listen(1 << 20), healthLis: bufconn.Listen(1 << 20), cancel: cancel, done: make(chan error, 1)}
	o.Listener, o.HealthListener = in.lis, in.healthLis
	go func() { in.done <- Run(ctx, p, o) }()
	DeferCleanup(in.stop)
	return in
}

func dial(lis *bufconn.Listener, creds credentials.TransportCredentials) *grpc.ClientConn {
	GinkgoHelper()
	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(creds))
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(conn.Close)
	return conn
}

// tlsCreds trusts caPEM, or skips verification when caPEM is nil.
func tlsCreds(caPEM []byte) credentials.TransportCredentials {
	cfg := &tls.Config{ServerName: runHost, MinVersion: tls.VersionTLS12}
	if caPEM == nil {
		cfg.InsecureSkipVerify = true
	} else {
		cfg.RootCAs = x509.NewCertPool()
		Expect(cfg.RootCAs.AppendCertsFromPEM(caPEM)).To(BeTrue())
	}
	return credentials.NewTLS(cfg)
}

// healthOf reports the status for the empty service name and for the CredentialProvider service.
func healthOf(conn *grpc.ClientConn) func() []healthpb.HealthCheckResponse_ServingStatus {
	return func() []healthpb.HealthCheckResponse_ServingStatus {
		var out []healthpb.HealthCheckResponse_ServingStatus
		for _, svc := range []string{"", v1alpha1.CredentialProvider_ServiceDesc.ServiceName} {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			resp, err := healthpb.NewHealthClient(conn).Check(ctx, &healthpb.HealthCheckRequest{Service: svc})
			cancel()
			if err != nil {
				return []healthpb.HealthCheckResponse_ServingStatus{healthpb.HealthCheckResponse_UNKNOWN}
			}
			out = append(out, resp.Status)
		}
		return out
	}
}

func getCredential(conn *grpc.ClientConn) (*v1alpha1.Credential, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ctx = metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer good")
	return v1alpha1.NewCredentialProviderClient(conn).GetCredential(ctx, &v1alpha1.CredentialRequest{
		Cluster: "spoke-1", ConfigJson: []byte(`{"roleArn":"` + testRoleArn + `"}`),
	})
}

// registrationData returns the registration Secret's data, or nil while it does not exist.
func registrationData(client *fake.Clientset) func() map[string][]byte {
	return func() map[string][]byte {
		s, err := client.CoreV1().Secrets(runNamespace).Get(context.Background(), registration.SecretName(runName), metav1.GetOptions{})
		if err != nil {
			return nil
		}
		return s.Data
	}
}

func registeredCA(client *fake.Clientset) func() []byte {
	return func() []byte { return registrationData(client)()[registration.KeyCA] }
}

// waitRegistration waits for the leader to write the registration Secret and returns its data. SERVING does not
// wait for the registration, so a read right after SERVING can find no Secret yet.
func waitRegistration(client *fake.Clientset) map[string][]byte {
	GinkgoHelper()
	var data map[string][]byte
	Eventually(func() map[string][]byte {
		data = registrationData(client)()
		return data
	}).ShouldNot(BeNil(), "the leader writes the registration Secret")
	return data
}

// waitRegisteredCA waits for the registration Secret and returns the CA it publishes.
func waitRegisteredCA(client *fake.Clientset) []byte {
	GinkgoHelper()
	return waitRegistration(client)[registration.KeyCA]
}

func newTestCA() (*x509.Certificate, *ecdsa.PrivateKey, []byte) {
	GinkgoHelper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	Expect(err).NotTo(HaveOccurred())
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: "test-ca"},
		NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	Expect(err).NotTo(HaveOccurred())
	cert, err := x509.ParseCertificate(der)
	Expect(err).NotTo(HaveOccurred())
	return cert, key, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func newTestLeaf(ca *x509.Certificate, caKey *ecdsa.PrivateKey) (certPEM, keyPEM []byte) {
	GinkgoHelper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	Expect(err).NotTo(HaveOccurred())
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), DNSNames: []string{runHost},
		NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caKey)
	Expect(err).NotTo(HaveOccurred())
	keyDER, err := x509.MarshalECPrivateKey(key)
	Expect(err).NotTo(HaveOccurred())
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
}

var _ = Describe("Run", func() {
	var client *fake.Clientset

	BeforeEach(func() {
		client = newRunClient()
	})

	It("returns an error before listening when the schema is unusable", func() {
		o := runOptions(client, "a")
		lis := bufconn.Listen(1 << 10)
		o.Listener, o.HealthListener = lis, bufconn.Listen(1<<10)
		Expect(Run(context.Background(), &badSchemaProvider{}, o)).To(MatchError(ContainSubstring("schema")))
		Expect(client.Actions()).To(BeEmpty())
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		_, err := lis.DialContext(ctx)
		Expect(err).To(MatchError(context.DeadlineExceeded), "nobody accepts on the listener")
	})

	It("returns an error before listening on a reserved registration key", func() {
		o := runOptions(client, "a")
		o.ExtraRegistrationData = map[string]string{registration.KeyEndpoint: "elsewhere:443"}
		lis := bufconn.Listen(1 << 10)
		o.Listener, o.HealthListener = lis, bufconn.Listen(1<<10)
		runCtx, stopRun := context.WithTimeout(context.Background(), 2*time.Second) // bounds a regression
		defer stopRun()
		Expect(Run(runCtx, &runProvider{}, o)).To(MatchError(ContainSubstring("ExtraRegistrationData")))
		Expect(client.Actions()).To(BeEmpty())
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		_, err := lis.DialContext(ctx)
		Expect(err).To(MatchError(context.DeadlineExceeded), "nobody accepts on the listener")
	})

	It("keeps serving when it loses the Lease", func() {
		var failUpdates atomic.Bool
		client.PrependReactor("update", "leases", func(k8stesting.Action) (bool, runtime.Object, error) {
			if failUpdates.Load() {
				return true, nil, errors.New("lease update refused")
			}
			return false, nil, nil
		})
		o := runOptions(client, "a")
		in := startRun(&runProvider{}, o)
		DeferCleanup(func() { failUpdates.Store(false) }) // runs first (LIFO): the Lease release can succeed
		health := healthOf(dial(in.healthLis, insecure.NewCredentials()))
		Eventually(health).Should(HaveEach(serving))
		conn := dial(in.lis, tlsCreds(waitRegisteredCA(client)))

		failUpdates.Store(true)
		Consistently(health, o.RenewDeadline+3*o.RetryPeriod+300*time.Millisecond).Should(HaveEach(serving))
		cred, err := getCredential(conn)
		Expect(err).NotTo(HaveOccurred())
		Expect(cred.GetToken()).To(Equal(testToken))
	})

	Context("when Check does not return", func() {
		var release chan struct{}

		BeforeEach(func() {
			release = make(chan struct{})
			// Registered before startRun, so it runs after Run has returned: Run must not wait for Check.
			DeferCleanup(func() { close(release) })
		})

		It("counts a Check that blocks forever as failed after one interval and still shuts down", func() {
			var logs syncBuffer
			o := runOptions(client, "a")
			o.Logger = slog.New(slog.NewTextHandler(&logs, nil))
			// The hung Check outlives the spec, so it must not read the variable the next BeforeEach sets.
			release := release
			in := startRun(&runProvider{check: func(context.Context) error {
				<-release // ignores ctx on purpose
				return nil
			}}, o)

			Eventually(registrationData(client)).ShouldNot(BeNil())
			Eventually(logs.String).WithTimeout(o.HealthCheckInterval + time.Second).Should(ContainSubstring("health check timed out"))
			Expect(healthOf(dial(in.healthLis, insecure.NewCredentials()))()).To(HaveEach(notServing))
			// A pod answers whatever its health check says.
			cred, err := getCredential(dial(in.lis, tlsCreds(waitRegisteredCA(client))))
			Expect(err).NotTo(HaveOccurred())
			Expect(cred.GetToken()).To(Equal(testToken))
		})

		It("recovers to SERVING when a Check after the hung one passes", func() {
			var calls atomic.Int32
			release := release // see above: the Check outlives the spec
			in := startRun(&runProvider{check: func(context.Context) error {
				if calls.Add(1) == 1 {
					<-release
				}
				return nil
			}}, runOptions(client, "a"))
			Eventually(healthOf(dial(in.healthLis, insecure.NewCredentials()))).Should(HaveEach(serving))
		})
	})

	It("counts a panicking Check as failed instead of crashing", func() {
		var logs syncBuffer
		o := runOptions(client, "a")
		o.Logger = slog.New(slog.NewTextHandler(&logs, nil))
		in := startRun(&runProvider{check: func(context.Context) error { panic("boom") }}, o)

		Eventually(logs.String).Should(ContainSubstring("provider health check panicked"))
		Expect(logs.String()).NotTo(ContainSubstring("boom"))
		Expect(healthOf(dial(in.healthLis, insecure.NewCredentials()))()).To(HaveEach(notServing))
	})

	It("serves, registers and answers once leading", func() {
		in := startRun(&runProvider{}, runOptions(client, "a"))
		Eventually(healthOf(dial(in.healthLis, insecure.NewCredentials()))).Should(HaveEach(serving))

		data := waitRegistration(client)
		Expect(data).To(HaveKeyWithValue(registration.KeyCapabilities, []byte("credential")))
		Expect(data).To(HaveKeyWithValue(registration.KeyEndpoint, []byte(runHost+":8443")))
		Expect(data).To(HaveKeyWithValue(registration.KeyProtocolVersions, []byte(ProtocolVersion)))
		Expect(data).To(HaveKeyWithValue(registration.KeySchema, []byte(testSchema)))

		conn := dial(in.lis, tlsCreds(data[registration.KeyCA]))
		Expect(healthOf(conn)()).To(HaveEach(serving))
		cred, err := getCredential(conn)
		Expect(err).NotTo(HaveOccurred())
		Expect(cred.GetToken()).To(Equal(testToken))
	})

	It("asks the provider for its schema once and registers those bytes", func() {
		p := &countingSchemaProvider{}
		in := startRun(p, runOptions(client, "a"))
		Eventually(healthOf(dial(in.healthLis, insecure.NewCredentials()))).Should(HaveEach(serving))
		Expect(waitRegistration(client)).To(HaveKeyWithValue(registration.KeySchema, []byte(testSchema)))
		Expect(p.calls.Load()).To(BeEquivalentTo(1))
	})

	It("registers the describe capability for a Describer", func() {
		in := startRun(&describingRunProvider{}, runOptions(client, "a"))
		Eventually(healthOf(dial(in.healthLis, insecure.NewCredentials()))).Should(HaveEach(serving))
		Expect(waitRegistration(client)).To(HaveKeyWithValue(registration.KeyCapabilities, []byte("credential,describe")))
	})

	It("registers before the health check passes, and reports SERVING once it does", func() {
		release := make(chan struct{})
		p := &runProvider{check: func(ctx context.Context) error {
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}}
		in := startRun(p, runOptions(client, "a"))
		health := healthOf(dial(in.healthLis, insecure.NewCredentials()))

		Eventually(registrationData(client)).ShouldNot(BeNil())
		Consistently(health, 300*time.Millisecond).Should(HaveEach(notServing))
		close(release)
		Eventually(health).Should(HaveEach(serving))
	})

	It("serves only gRPC health on the plaintext listener", func() {
		in := startRun(&runProvider{}, runOptions(client, "a"))
		conn := dial(in.healthLis, insecure.NewCredentials())
		Eventually(healthOf(conn)).Should(HaveEach(serving))
		_, err := getCredential(conn)
		Expect(status.Code(err)).To(Equal(codes.Unimplemented))
	})

	It("follows the provider's health check", func() {
		var failing atomic.Bool
		p := &runProvider{check: func(context.Context) error {
			if failing.Load() {
				return errors.New("cloud API unreachable")
			}
			return nil
		}}
		in := startRun(p, runOptions(client, "a"))
		plain := healthOf(dial(in.healthLis, insecure.NewCredentials()))
		Eventually(plain).Should(HaveEach(serving))
		conn := dial(in.lis, tlsCreds(waitRegisteredCA(client)))
		secure := healthOf(conn)

		failing.Store(true)
		Eventually(plain).Should(HaveEach(notServing))
		Eventually(secure).Should(HaveEach(notServing))
		cred, err := getCredential(conn)
		Expect(err).NotTo(HaveOccurred())
		Expect(cred.GetToken()).To(Equal(testToken))

		failing.Store(false)
		Eventually(plain).Should(HaveEach(serving))
		Eventually(secure).Should(HaveEach(serving))
	})

	It("fills an empty certificate Secret on standby and serves it, but does not register", func() {
		holdLease(client)
		in := startRun(&runProvider{}, runOptions(client, "a"))
		Eventually(healthOf(dial(in.healthLis, insecure.NewCredentials()))).Should(HaveEach(serving))
		Expect(certSecret(client)()).To(HaveKey("tls.crt"))
		Consistently(registrationData(client), 500*time.Millisecond).Should(BeNil(), "a standby does not register")
		cred, err := getCredential(dial(in.lis, tlsCreds(certSecret(client)()["ca.crt"])))
		Expect(err).NotTo(HaveOccurred())
		Expect(cred.GetToken()).To(Equal(testToken))
	})

	It("reports NOT_SERVING while no serving certificate can be loaded", func() {
		holdLease(client)
		client.PrependReactor("create", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, errors.New("create refused")
		})
		in := startRun(&runProvider{}, runOptions(client, "a"))
		Consistently(healthOf(dial(in.healthLis, insecure.NewCredentials())), 500*time.Millisecond).Should(HaveEach(notServing))
	})

	It("serves on standby with the certificate the leader keeps", func() {
		a := startRun(&runProvider{}, runOptions(client, "a"))
		Eventually(healthOf(dial(a.healthLis, insecure.NewCredentials()))).Should(HaveEach(serving))
		ca := waitRegisteredCA(client)
		Expect(ca).To(Equal(certSecret(client)()["ca.crt"]))

		b := startRun(&runProvider{}, runOptions(client, "b"))
		Eventually(healthOf(dial(b.healthLis, insecure.NewCredentials()))).Should(HaveEach(serving))
		for _, in := range []*instance{a, b} {
			cred, err := getCredential(dial(in.lis, tlsCreds(ca)))
			Expect(err).NotTo(HaveOccurred())
			Expect(cred.GetToken()).To(Equal(testToken))
		}
	})

	It("hands the registration to the other instance with the same CA when the leader stops", func() {
		a := startRun(&runProvider{}, runOptions(client, "a"))
		Eventually(healthOf(dial(a.healthLis, insecure.NewCredentials()))).Should(HaveEach(serving))
		b := startRun(&runProvider{}, runOptions(client, "b"))
		Eventually(healthOf(dial(b.healthLis, insecure.NewCredentials()))).Should(HaveEach(serving))
		ca, reg := waitRegisteredCA(client), waitRegistration(client)

		a.stop()
		Eventually(func() string {
			l, err := client.CoordinationV1().Leases(runNamespace).Get(context.Background(), "credential-provider-"+runName, metav1.GetOptions{})
			if err != nil || l.Spec.HolderIdentity == nil {
				return ""
			}
			return *l.Spec.HolderIdentity
		}).WithTimeout(3 * time.Second).Should(Equal("b"))
		Consistently(registrationData(client), 300*time.Millisecond).Should(Equal(reg), "the new leader writes the same registration")
		cred, err := getCredential(dial(b.lis, tlsCreds(ca)))
		Expect(err).NotTo(HaveOccurred())
		Expect(cred.GetToken()).To(Equal(testToken))
	})

	It("ages a client connection out with GOAWAY after MaxConnectionAge, and the client connects again", func() {
		o := runOptions(client, "a")
		prevAge, prevGrace := minMaxConnectionAge, minMaxConnectionAgeGrace
		minMaxConnectionAge, minMaxConnectionAgeGrace = 0, 0
		DeferCleanup(func() { minMaxConnectionAge, minMaxConnectionAgeGrace = prevAge, prevGrace })
		o.MaxConnectionAge, o.MaxConnectionAgeGrace = 500*time.Millisecond, 200*time.Millisecond
		in := startRun(&runProvider{}, o)
		Eventually(healthOf(dial(in.healthLis, insecure.NewCredentials()))).Should(HaveEach(serving))
		var dials atomic.Int32
		conn, err := grpc.NewClient("passthrough:///bufnet",
			grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
				dials.Add(1)
				return in.lis.DialContext(ctx)
			}),
			grpc.WithTransportCredentials(tlsCreds(waitRegisteredCA(client))))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(conn.Close)

		_, err = getCredential(conn)
		Expect(err).NotTo(HaveOccurred())
		Expect(dials.Load()).To(BeEquivalentTo(1))
		// Calls keep working across the GOAWAYs; each one needs a new connection.
		Eventually(func() int32 {
			_, err := getCredential(conn)
			Expect(err).NotTo(HaveOccurred())
			return dials.Load()
		}).WithTimeout(5 * time.Second).WithPolling(100 * time.Millisecond).Should(BeNumerically(">=", 3))
	})

	It("keeps answering for ShutdownDelay after ctx ends while it reports NOT_SERVING", func() {
		o := runOptions(client, "a")
		o.ShutdownDelay = time.Second
		in := startRun(&runProvider{}, o)
		health := healthOf(dial(in.healthLis, insecure.NewCredentials()))
		Eventually(health).Should(HaveEach(serving))
		conn := dial(in.lis, tlsCreds(waitRegisteredCA(client)))
		_, err := getCredential(conn)
		Expect(err).NotTo(HaveOccurred())

		in.cancel()
		Eventually(health).Should(HaveEach(notServing))
		_, err = getCredential(conn)
		Expect(err).NotTo(HaveOccurred(), "calls still arrive while the endpoints drop the pod")
		Expect(in.wait(3 * time.Second)).To(Succeed())
	})

	It("keeps calls working while the certificate and the CA rotate", func() {
		o := runOptions(client, "a")
		o.CertLifetime, o.CALifetime = 3*time.Second, 4*time.Second // stage 200ms
		in := startRun(&runProvider{}, o)
		Eventually(healthOf(dial(in.healthLis, insecure.NewCredentials()))).Should(HaveEach(serving))
		first := waitRegisteredCA(client)

		// A new connection for every call, trusting the bundle registered at that moment, as
		// cluster-gateway does after the registration changes.
		deadline := time.Now().Add(6 * time.Second)
		calls := 0
		for time.Now().Before(deadline) {
			conn, err := grpc.NewClient("passthrough:///bufnet",
				grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return in.lis.DialContext(ctx) }),
				grpc.WithTransportCredentials(tlsCreds(waitRegisteredCA(client))))
			Expect(err).NotTo(HaveOccurred())
			_, err = getCredential(conn)
			Expect(err).NotTo(HaveOccurred())
			Expect(conn.Close()).To(Succeed())
			calls++
			time.Sleep(20 * time.Millisecond)
		}
		Expect(calls).To(BeNumerically(">", 50))
		Expect(registeredCA(client)()).NotTo(Equal(first), "the CA changed during the loop")
	})

	It("reports NOT_SERVING and returns nil when ctx is cancelled", func() {
		in := startRun(&runProvider{}, runOptions(client, "a"))
		conn := dial(in.healthLis, insecure.NewCredentials())
		Eventually(healthOf(conn)).Should(HaveEach(serving))

		watchCtx, stopWatch := context.WithCancel(context.Background())
		defer stopWatch()
		watch, err := healthpb.NewHealthClient(conn).Watch(watchCtx, &healthpb.HealthCheckRequest{})
		Expect(err).NotTo(HaveOccurred())
		resp, err := watch.Recv()
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.Status).To(Equal(serving))

		in.cancel()
		resp, err = watch.Recv()
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.Status).To(Equal(notServing))
		stopWatch()
		Expect(in.wait(2 * time.Second)).To(Succeed())
	})

	It("rewrites the registration when the certificate files change", func() {
		DeferCleanup(func(d time.Duration) { certPollInterval = d }, certPollInterval)
		certPollInterval = 50 * time.Millisecond

		dir := GinkgoT().TempDir()
		ca1, caKey1, ca1PEM := newTestCA()
		certPEM, keyPEM := newTestLeaf(ca1, caKey1)
		o := runOptions(client, "a")
		o.CertFile, o.KeyFile, o.CAFile = filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"), filepath.Join(dir, "ca.crt")
		Expect(os.WriteFile(o.CertFile, certPEM, 0o600)).To(Succeed())
		Expect(os.WriteFile(o.KeyFile, keyPEM, 0o600)).To(Succeed())
		Expect(os.WriteFile(o.CAFile, ca1PEM, 0o600)).To(Succeed())

		in := startRun(&runProvider{}, o)
		Eventually(registeredCA(client)).Should(Equal(ca1PEM))
		Expect(healthOf(dial(in.lis, tlsCreds(ca1PEM)))()).To(HaveEach(serving))

		_, _, ca2PEM := newTestCA()
		bundle := append(append([]byte{}, ca1PEM...), ca2PEM...)
		tmp := filepath.Join(dir, "ca.crt.tmp")
		Expect(os.WriteFile(tmp, bundle, 0o600)).To(Succeed())
		Expect(os.Rename(tmp, o.CAFile)).To(Succeed())
		Eventually(registeredCA(client)).Should(Equal(bundle))
	})
})
