package providerwiring

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
	authnv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	"k8s.io/apiserver/pkg/endpoints/handlers/responsewriters"
	"k8s.io/apiserver/pkg/endpoints/request"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"

	cpapi "github.com/oam-dev/cluster-gateway/credential-providers/api/v1alpha1"
	sdkreg "github.com/oam-dev/cluster-gateway/credential-providers/sdk/registration"
	"github.com/oam-dev/cluster-gateway/pkg/apis/cluster/v1alpha1"
	"github.com/oam-dev/cluster-gateway/pkg/common"
	"github.com/oam-dev/cluster-gateway/pkg/config"
	"github.com/oam-dev/cluster-gateway/pkg/credentialprovider"
	"github.com/oam-dev/cluster-gateway/pkg/featuregates"
	"github.com/oam-dev/cluster-gateway/pkg/options"
	"github.com/oam-dev/cluster-gateway/pkg/util/cert"
	"github.com/oam-dev/cluster-gateway/pkg/util/loopback"
	"github.com/oam-dev/cluster-gateway/pkg/util/singleton"
)

const (
	namespace      = "cluster-gateway-specs"
	providerName   = "fake"
	clusterName    = "spoke-b"
	spokeEndpoint  = "https://spoke.example.test:6443"
	providerToken  = "provider-minted-token"
	providerSchema = `{"type":"object","properties":{"clusterName":{"type":"string"}}}`
)

// specDecision is what the loopback authorizer answers. loopback.SetAuthorizer takes effect once per
// process, so the suite installs one authorizer that reads this variable.
var specDecision = authorizer.DecisionAllow

type specAuthorizer struct{}

func (specAuthorizer) Authorize(context.Context, authorizer.Attributes) (authorizer.Decision, string, error) {
	return specDecision, "", nil
}

// fakeProvider serves the CredentialProvider service over TLS on 127.0.0.1. DescribeCluster answers with
// spokeEndpoint and its own CA; GetCredential with a token. err replaces both answers.
type fakeProvider struct {
	cpapi.UnimplementedCredentialProviderServer
	ca   []byte
	addr string

	mu          sync.Mutex
	err         error
	cred        *cpapi.Credential         // replaces the token answer when set
	description *cpapi.ClusterDescription // replaces the describe answer when set
	describes   int
	maxAges     []time.Duration // of the describe requests
	requests    []*cpapi.CredentialRequest
	closed      int // connections the server closed
}

// trackingListener counts, in its provider, the accepted connections that were closed.
type trackingListener struct {
	net.Listener
	p *fakeProvider
}

func (l trackingListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &trackedConn{Conn: c, p: l.p}, nil
}

type trackedConn struct {
	net.Conn
	p    *fakeProvider
	once sync.Once
}

func (c *trackedConn) Close() error {
	c.once.Do(func() {
		c.p.mu.Lock()
		c.p.closed++
		c.p.mu.Unlock()
	})
	return c.Conn.Close()
}

func (p *fakeProvider) closedConns() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.closed
}

func startFakeProvider() *fakeProvider {
	ca, serving := servingPair()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	Expect(err).NotTo(HaveOccurred())
	p := &fakeProvider{ca: ca, addr: lis.Addr().String()}
	s := grpc.NewServer(grpc.Creds(credentials.NewTLS(&tls.Config{Certificates: []tls.Certificate{serving}, MinVersion: tls.VersionTLS12})))
	cpapi.RegisterCredentialProviderServer(s, p)
	go func() { _ = s.Serve(trackingListener{Listener: lis, p: p}) }()
	DeferCleanup(s.Stop)
	return p
}

func (p *fakeProvider) fail(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.err = err
}

func (p *fakeProvider) calls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.describes + len(p.requests)
}

func (p *fakeProvider) received() []*cpapi.CredentialRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]*cpapi.CredentialRequest(nil), p.requests...)
}

func (p *fakeProvider) DescribeCluster(_ context.Context, r *cpapi.DescribeClusterRequest) (*cpapi.ClusterDescription, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.describes++
	p.maxAges = append(p.maxAges, r.GetMaxAge().AsDuration())
	if p.err != nil {
		return nil, p.err
	}
	if p.description != nil {
		return p.description, nil
	}
	return &cpapi.ClusterDescription{Endpoint: spokeEndpoint, CaPem: p.ca}, nil
}

func (p *fakeProvider) set(fn func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	fn()
}

func (p *fakeProvider) describeMaxAges() []time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]time.Duration(nil), p.maxAges...)
}

func (p *fakeProvider) GetCredential(_ context.Context, r *cpapi.CredentialRequest) (*cpapi.Credential, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.requests = append(p.requests, r)
	if p.err != nil {
		return nil, p.err
	}
	if p.cred != nil {
		return p.cred, nil
	}
	return &cpapi.Credential{Value: &cpapi.Credential_Token{Token: providerToken}}, nil
}

// servingPair returns a CA and a serving certificate it signed for 127.0.0.1.
func servingPair() ([]byte, tls.Certificate) {
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	Expect(err).NotTo(HaveOccurred())
	caTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "provider-ca"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	Expect(err).NotTo(HaveOccurred())
	caCert, err := x509.ParseCertificate(caDER)
	Expect(err).NotTo(HaveOccurred())
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	Expect(err).NotTo(HaveOccurred())
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "provider"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage:    x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, &key.PublicKey, caKey)
	Expect(err).NotTo(HaveOccurred())
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func registrationSecret(p *fakeProvider) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      sdkreg.SecretName(providerName),
			Labels:    map[string]string{sdkreg.LabelProvider: providerName},
		},
		Data: map[string][]byte{
			sdkreg.KeyEndpoint:         []byte(p.addr),
			sdkreg.KeyCA:               p.ca,
			sdkreg.KeyProtocolVersions: []byte("v1alpha1"),
			sdkreg.KeyCapabilities:     []byte("describe"),
			sdkreg.KeySchema:           []byte(providerSchema),
		},
	}
}

func clusterSecret() *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      clusterName,
			Labels: map[string]string{
				common.LabelKeyClusterCredentialType: string(v1alpha1.CredentialTypeProvider),
				common.LabelKeyClusterEndpointType:   string(v1alpha1.ClusterEndpointTypeConst),
			},
		},
		Data: map[string][]byte{"provider": []byte(providerName), "provider-config": []byte(`{"clusterName":"spoke-b"}`)},
	}
}

func setGate(enabled bool) {
	Expect(utilfeature.DefaultMutableFeatureGate.SetFromMap(map[string]bool{string(featuregates.ClusterCredentialProviders): enabled})).To(Succeed())
}

var _ = Describe("install", func() {
	var (
		provider *fakeProvider
		caller   context.Context
		stop     context.CancelFunc
		adapter  v1alpha1.ProviderResolver
	)

	connect := func() error {
		ctx := request.WithRequestInfo(caller, &request.RequestInfo{Verb: "get"})
		_, err := (&v1alpha1.ClusterGatewayProxy{Parent: &v1alpha1.ClusterGateway{}}).Connect(ctx, clusterName, &v1alpha1.ClusterGatewayProxyOptions{Path: "/api/v1/namespaces"}, nil)
		return err
	}
	BeforeEach(func() {
		prevOCM, prevNamespace, prevAuthz := options.OCMIntegration, config.SecretNamespace, config.AuthorizateProxySubpath
		prevSecretControl, prevKubeClient := singleton.GetSecretControl(), singleton.GetKubeClient()
		prevGate := utilfeature.DefaultMutableFeatureGate.Enabled(featuregates.ClusterCredentialProviders)
		DeferCleanup(func() {
			options.OCMIntegration, config.SecretNamespace, config.AuthorizateProxySubpath = prevOCM, prevNamespace, prevAuthz
			singleton.SetSecretControl(prevSecretControl)
			singleton.SetKubeClient(prevKubeClient)
			v1alpha1.SetProviderResolver(nil)
			setGate(prevGate)
			specDecision = authorizer.DecisionAllow
		})
		options.OCMIntegration, config.SecretNamespace, config.AuthorizateProxySubpath = false, namespace, true
		setGate(true)

		provider = startFakeProvider()
		client := k8sfake.NewClientset(registrationSecret(provider), clusterSecret())
		client.PrependReactor("create", "serviceaccounts", func(a k8stesting.Action) (bool, runtime.Object, error) {
			tr := a.(k8stesting.CreateActionImpl).GetObject().(*authnv1.TokenRequest).DeepCopy()
			tr.Status = authnv1.TokenRequestStatus{Token: "gateway-token", ExpirationTimestamp: metav1.NewTime(time.Now().Add(10 * time.Minute))}
			return true, tr, nil
		})
		singleton.SetSecretControl(cert.NewDirectApiSecretControl(namespace, client))
		singleton.SetKubeClient(client)
		loopback.SetAuthorizer(specAuthorizer{})
		caller = request.WithUser(context.Background(), &user.DefaultInfo{Name: "alice"})

		var ctx context.Context
		ctx, stop = context.WithCancel(context.Background())
		DeferCleanup(stop)
		adapter = install(ctx, func() (string, string, error) { return namespace, "cluster-gateway", nil })
	})

	It("resolves a Provider cluster through the registration it lists, with the caller as triggered_by", func() {
		Expect(connect()).To(Succeed())

		Expect(provider.calls()).To(Equal(2))
		Expect(provider.received()[0].GetCluster()).To(Equal(clusterName))
		Expect(provider.received()[0].GetTriggeredBy()).To(Equal("alice"))
	})

	It("shows the endpoint, the CA bundle and the cloud status on reads once a proxied request resolved them, without another provider call", func() {
		observed := time.Date(2026, 12, 1, 10, 15, 0, 0, time.UTC)
		provider.set(func() {
			provider.description = &cpapi.ClusterDescription{
				Endpoint: spokeEndpoint, CaPem: provider.ca, Phase: cpapi.Phase_PHASE_UPDATING, Version: "1.35",
				Issues:      []*cpapi.Issue{{Code: "NodeGroupDegraded", Message: "one node group is degraded", Severity: "Warning"}},
				DetailsJson: []byte(`{"nodeGroup":"ng-1"}`), ObservedAt: timestamppb.New(observed),
			}
		})
		Expect(connect()).To(Succeed())
		calls := provider.calls()

		got, err := (&v1alpha1.ClusterGateway{}).Get(caller, clusterName, &metav1.GetOptions{})

		Expect(err).NotTo(HaveOccurred())
		gw := got.(*v1alpha1.ClusterGateway)
		Expect(gw.Spec.Access.Endpoint.Const.Address).To(Equal(spokeEndpoint))
		Expect(gw.Spec.Access.Endpoint.Const.CABundle).To(Equal(provider.ca))
		Expect(gw.Status.Cloud).To(Equal(&v1alpha1.ClusterGatewayCloudStatus{
			Phase: "Updating", Version: "1.35",
			Issues:     []v1alpha1.ClusterGatewayCloudIssue{{Code: "NodeGroupDegraded", Message: "one node group is degraded", Severity: "Warning"}},
			ObservedAt: &metav1.Time{Time: observed},
		}))
		Expect(provider.calls()).To(Equal(calls))
	})

	It("shows no observedAt when the provider gave none", func() {
		provider.set(func() {
			provider.description = &cpapi.ClusterDescription{Endpoint: spokeEndpoint, CaPem: provider.ca, Phase: cpapi.Phase_PHASE_READY}
		})
		Expect(connect()).To(Succeed())

		got, err := (&v1alpha1.ClusterGateway{}).Get(caller, clusterName, &metav1.GetOptions{})

		Expect(err).NotTo(HaveOccurred())
		Expect(got.(*v1alpha1.ClusterGateway).Status.Cloud).To(Equal(&v1alpha1.ClusterGatewayCloudStatus{Phase: "Ready"}))
	})

	It("gives the resolver the flags as its hub defaults", func() {
		prev := []time.Duration{config.TokenRefreshInterval, config.DescribeInterval, config.CARetention}
		DeferCleanup(func() {
			config.TokenRefreshInterval, config.DescribeInterval, config.CARetention = prev[0], prev[1], prev[2]
		})
		config.TokenRefreshInterval, config.DescribeInterval, config.CARetention = time.Minute, 2*time.Minute, 0

		Expect(defaults()).To(Equal(credentialprovider.Settings{TokenRefreshInterval: time.Minute, DescribeInterval: 2 * time.Minute, CARetention: ptr.To(time.Duration(0))}))

		ctx, cancel := context.WithCancel(context.Background())
		DeferCleanup(cancel)
		install(ctx, func() (string, string, error) { return namespace, "cluster-gateway", nil })
		Expect(connect()).To(Succeed())
		Expect(provider.describeMaxAges()).To(Equal([]time.Duration{time.Minute}))
	})

	It("passes the cluster's annotations to the resolver as its settings", func() {
		secret := clusterSecret()
		secret.Annotations = map[string]string{v1alpha1.AnnotationDescribeInterval: "10m"}
		_, err := singleton.GetKubeClient().CoreV1().Secrets(namespace).Update(context.Background(), secret, metav1.UpdateOptions{})
		Expect(err).NotTo(HaveOccurred())

		Expect(connect()).To(Succeed())

		Expect(provider.describeMaxAges()).To(Equal([]time.Duration{5 * time.Minute}))
	})

	It("refuses an unauthorized caller before any provider call", func() {
		specDecision = authorizer.DecisionDeny

		Expect(connect()).To(MatchError(ContainSubstring("forbidden")))
		Expect(provider.calls()).To(BeZero())
	})

	It("closes the provider connection when its context ends", func() {
		Expect(connect()).To(Succeed())
		Expect(provider.closedConns()).To(BeZero())

		stop()

		Eventually(provider.closedConns).Should(Equal(1))
	})

	It("passes a client certificate and key through to the API types", func() {
		provider.mu.Lock()
		provider.cred = &cpapi.Credential{Value: &cpapi.Credential_ClientCertificate{ClientCertificate: &cpapi.ClientCertificate{
			CertPem: []byte("cert-pem"), KeyPem: []byte("key-pem")}}}
		provider.mu.Unlock()

		access, err := adapter.Resolve(caller, v1alpha1.ProviderRequest{Cluster: clusterName, Provider: providerName, Config: []byte(`{"clusterName":"spoke-b"}`)})

		Expect(err).NotTo(HaveOccurred())
		Expect(access.Token).To(BeEmpty())
		Expect(access.ClientCertificate).To(Equal([]byte("cert-pem")))
		Expect(access.ClientKey).To(Equal([]byte("key-pem")))
	})

	DescribeTable("returns the resolver's error as an API status with its code, reason and retry hint",
		func(setup func(), code int32, reason string, retryAfter int32) {
			setup()

			var se *apierrors.StatusError
			Expect(errors.As(connect(), &se)).To(BeTrue())
			Expect(se.ErrStatus.Code).To(Equal(code))
			Expect(se.ErrStatus.Details.Causes[0].Type).To(Equal(metav1.CauseType(reason)))
			Expect(se.ErrStatus.Details.RetryAfterSeconds).To(Equal(retryAfter))
			Expect(se.ErrStatus.Message).NotTo(ContainSubstring(providerToken))
		},
		Entry("gate off", func() { setGate(false) }, int32(503), "FeatureDisabled", int32(0)),
		Entry("provider refuses", func() { provider.fail(status.Error(codes.PermissionDenied, "role refuses")) }, int32(403), "AccessDenied", int32(0)),
		Entry("provider down", func() { provider.fail(status.Error(codes.Unavailable, "cloud down")) }, int32(503), "ProviderUnavailable", int32(5)),
	)

	Context("proxying to a spoke whose CA rotates", func() {
		var (
			oldCA, newCA spokeCA
			spoke        *httptest.Server
			serving      atomic.Pointer[tls.Certificate]
			gateway      *httptest.Server
		)
		serve := func(c tls.Certificate) {
			serving.Store(&c)
			spoke.CloseClientConnections()
		}
		describeWith := func(cas ...spokeCA) {
			var bundle []byte
			for _, ca := range cas {
				bundle = append(bundle, ca.pem...)
			}
			provider.set(func() { provider.description = &cpapi.ClusterDescription{Endpoint: spokeEndpoint, CaPem: bundle} })
		}
		type answer struct {
			code       int
			retryAfter string
			status     metav1.Status
		}
		get := func() answer {
			GinkgoHelper()
			resp, err := gateway.Client().Get(gateway.URL + "/apis/cluster.core.oam.dev/v1alpha1/clustergateways/" + clusterName + "/proxy/api/v1/namespaces")
			Expect(err).NotTo(HaveOccurred())
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			Expect(err).NotTo(HaveOccurred())
			a := answer{code: resp.StatusCode, retryAfter: resp.Header.Get("Retry-After")}
			if resp.StatusCode != http.StatusOK {
				Expect(json.Unmarshal(body, &a.status)).To(Succeed(), string(body))
			}
			return a
		}

		BeforeEach(func() {
			config.AuthorizateProxySubpath = false
			oldCA, newCA = newSpokeCA(), newSpokeCA()
			spoke = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "spoke") }))
			spoke.TLS = &tls.Config{GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return serving.Load(), nil }, MinVersion: tls.VersionTLS12}
			serving.Store(ptr.To(oldCA.serving()))
			spoke.StartTLS()
			DeferCleanup(spoke.Close)
			describeWith(oldCA)

			// The guarded dialer refuses loopback, where the stand-in spoke listens.
			prevDial := v1alpha1.ProviderDial
			DeferCleanup(func() { v1alpha1.ProviderDial = prevDial })
			v1alpha1.ProviderDial = func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, spoke.Listener.Addr().String())
			}

			gateway = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ctx := request.WithRequestInfo(caller, &request.RequestInfo{Verb: "get"})
				h, err := (&v1alpha1.ClusterGatewayProxy{Parent: &v1alpha1.ClusterGateway{}}).Connect(ctx, clusterName,
					&v1alpha1.ClusterGatewayProxyOptions{Path: "/api/v1/namespaces"}, specResponder{w, r})
				if err != nil {
					specResponder{w, r}.Error(err)
					return
				}
				h.ServeHTTP(w, r.WithContext(ctx))
			}))
			DeferCleanup(gateway.Close)
			Expect(get().code).To(Equal(http.StatusOK))
		})

		It("has the first request after the spoke switched to the new CA retried, and serves the next with both CAs", func() {
			describeWith(oldCA, newCA)
			a := get() // the gateway holds the old bundle until its next describe
			Expect(a.code).To(Equal(http.StatusOK))

			serve(newCA.serving())
			a = get()
			Expect(a.code).To(Equal(http.StatusServiceUnavailable))
			Expect(a.status.Details.Causes[0].Type).To(Equal(metav1.CauseType("ProviderUnavailable")))
			Expect(a.status.Details.RetryAfterSeconds).To(Equal(int32(1)))
			Expect(a.retryAfter).To(Equal("1"))

			Expect(get().code).To(Equal(http.StatusOK))
			Expect(provider.describeMaxAges()).To(Equal([]time.Duration{150 * time.Second, 0}))
		})

		It("answers CAMismatch when the spoke presents a CA the provider never returns", func() {
			serve(newSpokeCA().serving())

			a := get()

			Expect(a.code).To(Equal(http.StatusServiceUnavailable))
			Expect(a.status.Details.Causes[0].Type).To(Equal(metav1.CauseType("CAMismatch")))
			Expect(a.status.Message).To(ContainSubstring(spokeEndpoint))
			Expect(a.retryAfter).To(BeEmpty())
		})
	})
})

// spokeCA is a CA for the spoke stand-in.
type spokeCA struct {
	pem  []byte
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

func newSpokeCA() spokeCA {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	Expect(err).NotTo(HaveOccurred())
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "spoke-ca"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	Expect(err).NotTo(HaveOccurred())
	cert, err := x509.ParseCertificate(der)
	Expect(err).NotTo(HaveOccurred())
	return spokeCA{pem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), cert: cert, key: key}
}

// serving returns a serving certificate the CA signed for the spoke's host name.
func (ca spokeCA) serving() tls.Certificate {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	Expect(err).NotTo(HaveOccurred())
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "spoke"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		DNSNames: []string{"spoke.example.test"},
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	Expect(err).NotTo(HaveOccurred())
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// specCodecs encode the API status the responder writes, as the API server's codecs would.
var specCodecs = func() serializer.CodecFactory {
	scheme := runtime.NewScheme()
	metav1.AddToGroupVersion(scheme, schema.GroupVersion{Version: "v1"})
	return serializer.NewCodecFactory(scheme)
}()

// specResponder writes an error as the API server's responder for a connect request does.
type specResponder struct {
	w http.ResponseWriter
	r *http.Request
}

func (r specResponder) Object(code int, _ runtime.Object) { r.w.WriteHeader(code) }
func (r specResponder) Error(err error) {
	responsewriters.ErrorNegotiated(err, specCodecs, schema.GroupVersion{Version: "v1"}, r.w, r.r)
}
