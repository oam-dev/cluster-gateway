package providerwiring

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
	authnv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	"k8s.io/apiserver/pkg/endpoints/request"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	cpapi "github.com/oam-dev/cluster-gateway/credential-providers/api/v1alpha1"
	sdkreg "github.com/oam-dev/cluster-gateway/credential-providers/sdk/registration"
	"github.com/oam-dev/cluster-gateway/pkg/apis/cluster/v1alpha1"
	"github.com/oam-dev/cluster-gateway/pkg/common"
	"github.com/oam-dev/cluster-gateway/pkg/config"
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

	mu        sync.Mutex
	err       error
	cred      *cpapi.Credential // replaces the token answer when set
	describes int
	requests  []*cpapi.CredentialRequest
	closed    int // connections the server closed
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

func (p *fakeProvider) DescribeCluster(context.Context, *cpapi.DescribeClusterRequest) (*cpapi.ClusterDescription, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.describes++
	if p.err != nil {
		return nil, p.err
	}
	return &cpapi.ClusterDescription{Endpoint: spokeEndpoint, CaPem: p.ca}, nil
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

	It("shows the endpoint on reads once a proxied request resolved it, without another provider call", func() {
		Expect(connect()).To(Succeed())
		calls := provider.calls()

		got, err := (&v1alpha1.ClusterGateway{}).Get(caller, clusterName, &metav1.GetOptions{})

		Expect(err).NotTo(HaveOccurred())
		Expect(got.(*v1alpha1.ClusterGateway).Spec.Access.Endpoint.Const.Address).To(Equal(spokeEndpoint))
		Expect(provider.calls()).To(Equal(calls))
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
})
