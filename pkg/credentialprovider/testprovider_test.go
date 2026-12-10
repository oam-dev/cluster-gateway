package credentialprovider

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
	authnv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/oam-dev/cluster-gateway/credential-providers/api/v1alpha1"
	"github.com/oam-dev/cluster-gateway/credential-providers/examples/fake"
	"github.com/oam-dev/cluster-gateway/credential-providers/sdk"
	"github.com/oam-dev/cluster-gateway/credential-providers/sdk/auth"
	sdkreg "github.com/oam-dev/cluster-gateway/credential-providers/sdk/registration"
)

const (
	testProviderName = "fake"
	gatewayUser      = "system:serviceaccount:vela-system:cluster-gateway"
	gatewayToken     = "gateway-provider-token"
	// testRegistrationSchema is looser than the fake provider's own: it also admits the keys the specs need.
	testRegistrationSchema = `{"type":"object","additionalProperties":false,"required":["clusterName"],"properties":{` +
		`"clusterName":{"type":"string","minLength":1},"region":{"type":"string"},"endpoint":{"type":"string"},"caData":{"type":"string"}}}`
)

// newServingPair returns a CA and a serving certificate it signed for 127.0.0.1.
func newServingPair() ([]byte, tls.Certificate) {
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

// testProvider serves the CredentialProvider service over TLS on 127.0.0.1. It authenticates the caller with the
// SDK's Authenticator against the fake clientset, answers from the SDK's fake provider, and records every call.
// Specs can replace an answer with a gRPC error or a fixed message, and hold GetCredential.
type testProvider struct {
	v1alpha1.UnimplementedCredentialProviderServer
	authn    *auth.Authenticator
	provider *fake.Provider
	addr     string
	ca       []byte
	server   *grpc.Server

	mu              sync.Mutex
	describes       []*v1alpha1.DescribeClusterRequest
	credentials     []*v1alpha1.CredentialRequest
	describeErr     error
	description     *v1alpha1.ClusterDescription
	credentialErr   error
	credential      *v1alpha1.Credential
	hold            chan struct{} // when set, GetCredential waits for it to close
	entered         chan struct{} // receives once per GetCredential that reached the hold
	describeHold    chan struct{} // when set, DescribeCluster waits for it to close
	describeEntered chan struct{} // receives once per DescribeCluster that reached describeHold
	// When refuseFirstConn is set, every call on the first connection seen answers UNAVAILABLE, as a provider
	// pod that lost its Lease does while it keeps its connections open.
	refuseFirstConn bool
	firstConn       string
}

func (p *testProvider) notLeader(ctx context.Context) error {
	pr, _ := peer.FromContext(ctx)
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.refuseFirstConn {
		return nil
	}
	if p.firstConn == "" {
		p.firstConn = pr.Addr.String()
	}
	if pr.Addr.String() == p.firstConn {
		return status.Error(codes.Unavailable, "not the leader")
	}
	return nil
}

// startTestProvider listens on addr ("127.0.0.1:0" for any port) with a fresh CA.
func startTestProvider(addr string, client *k8sfake.Clientset, provider *fake.Provider) *testProvider {
	ca, cert := newServingPair()
	lis, err := net.Listen("tcp", addr)
	Expect(err).NotTo(HaveOccurred())
	p := &testProvider{
		authn:    auth.New(client, auth.Audience(testProviderName), gatewayUser),
		provider: provider,
		addr:     lis.Addr().String(),
		ca:       ca,
		server:   grpc.NewServer(grpc.Creds(credentials.NewTLS(&tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}))),
	}
	v1alpha1.RegisterCredentialProviderServer(p.server, p)
	go func() { _ = p.server.Serve(lis) }()
	DeferCleanup(p.server.Stop)
	return p
}

func (p *testProvider) set(f func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	f()
}

func (p *testProvider) calls() (describes []*v1alpha1.DescribeClusterRequest, credentials []*v1alpha1.CredentialRequest) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.describes), slices.Clone(p.credentials)
}

func (p *testProvider) DescribeCluster(ctx context.Context, r *v1alpha1.DescribeClusterRequest) (*v1alpha1.ClusterDescription, error) {
	if err := p.notLeader(ctx); err != nil {
		return nil, err
	}
	if err := p.authn.Authenticate(ctx); err != nil {
		return nil, err
	}
	p.mu.Lock()
	p.describes = append(p.describes, r)
	errOverride, desc, hold, entered := p.describeErr, p.description, p.describeHold, p.describeEntered
	p.mu.Unlock()
	if hold != nil {
		entered <- struct{}{}
		<-hold
	}
	switch {
	case errOverride != nil:
		return nil, errOverride
	case desc != nil:
		return desc, nil
	}
	if err := p.provider.Authorize(ctx, sdk.AuthorizeRequest{Method: sdk.MethodDescribeCluster, Cluster: r.GetCluster(), ConfigJSON: r.GetConfigJson(), RequestID: r.GetRequestId()}); err != nil {
		return nil, sdkStatus(err)
	}
	d, err := p.provider.DescribeCluster(ctx, sdk.DescribeRequest{Cluster: r.GetCluster(), ConfigJSON: r.GetConfigJson()})
	if err != nil {
		return nil, sdkStatus(err)
	}
	return &v1alpha1.ClusterDescription{Endpoint: d.Endpoint, CaPem: d.CAPEM, Phase: fakePhases[d.Phase], Version: d.Version}, nil
}

// fakePhases maps the fake provider's phase the way the SDK does.
var fakePhases = map[sdk.Phase]v1alpha1.Phase{
	sdk.PhaseReady:       v1alpha1.Phase_PHASE_READY,
	sdk.PhaseUpdating:    v1alpha1.Phase_PHASE_UPDATING,
	sdk.PhaseDegraded:    v1alpha1.Phase_PHASE_DEGRADED,
	sdk.PhaseUnavailable: v1alpha1.Phase_PHASE_UNAVAILABLE,
}

func (p *testProvider) GetCredential(ctx context.Context, r *v1alpha1.CredentialRequest) (*v1alpha1.Credential, error) {
	if err := p.notLeader(ctx); err != nil {
		return nil, err
	}
	if err := p.authn.Authenticate(ctx); err != nil {
		return nil, err
	}
	p.mu.Lock()
	p.credentials = append(p.credentials, r)
	errOverride, cred, hold, entered := p.credentialErr, p.credential, p.hold, p.entered
	p.mu.Unlock()
	if hold != nil {
		entered <- struct{}{}
		<-hold
	}
	switch {
	case errOverride != nil:
		return nil, errOverride
	case cred != nil:
		return cred, nil
	}
	if err := p.provider.Authorize(ctx, sdk.AuthorizeRequest{
		Method: sdk.MethodGetCredential, Cluster: r.GetCluster(), ConfigJSON: r.GetConfigJson(), Endpoint: r.GetEndpoint(),
		RequestID: r.GetRequestId(), TriggeredBy: r.GetTriggeredBy(),
	}); err != nil {
		return nil, sdkStatus(err)
	}
	c, err := p.provider.GetCredential(ctx, sdk.CredentialRequest{Cluster: r.GetCluster(), ConfigJSON: r.GetConfigJson()})
	if err != nil {
		return nil, sdkStatus(err)
	}
	return &v1alpha1.Credential{Value: &v1alpha1.Credential_Token{Token: c.Token}, Expiration: timestamppb.New(c.Expiration)}, nil
}

// sdkStatus maps the fake provider's marked errors the way the SDK does.
func sdkStatus(err error) error {
	switch {
	case sdk.IsPermissionDenied(err):
		return status.Error(codes.PermissionDenied, err.Error())
	case sdk.IsInvalidConfig(err):
		return status.Error(codes.InvalidArgument, err.Error())
	}
	return status.Error(codes.Unavailable, err.Error())
}

// gatewayClient is a fake clientset that issues gatewayToken on TokenRequest (a token the provider rejects while
// reject is true) and authenticates gatewayToken, for the provider's audience, as the allowed caller on TokenReview.
func gatewayClient(reject *atomic.Bool, now func() time.Time) *k8sfake.Clientset {
	client := k8sfake.NewClientset()
	client.PrependReactor("create", "serviceaccounts", func(a k8stesting.Action) (bool, runtime.Object, error) {
		token := gatewayToken
		if reject.Load() {
			token = "rejected-token"
		}
		tr := a.(k8stesting.CreateActionImpl).GetObject().(*authnv1.TokenRequest).DeepCopy()
		tr.Status = authnv1.TokenRequestStatus{Token: token, ExpirationTimestamp: metav1.NewTime(now().Add(10 * time.Minute))}
		return true, tr, nil
	})
	client.PrependReactor("create", "tokenreviews", func(a k8stesting.Action) (bool, runtime.Object, error) {
		tr := a.(k8stesting.CreateActionImpl).GetObject().(*authnv1.TokenReview).DeepCopy()
		audience := auth.Audience(testProviderName)
		if tr.Spec.Token == gatewayToken && slices.Contains(tr.Spec.Audiences, audience) {
			tr.Status = authnv1.TokenReviewStatus{Authenticated: true, User: authnv1.UserInfo{Username: gatewayUser}, Audiences: []string{audience}}
		}
		return true, tr, nil
	})
	return client
}

// writeRegistration creates or replaces the registration Secret of the test provider.
func writeRegistration(client *k8sfake.Clientset, resourceVersion, endpoint string, ca []byte, capabilities string) {
	s := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name: sdkreg.SecretName(testProviderName), Namespace: "vela-system", ResourceVersion: resourceVersion,
			Labels: map[string]string{sdkreg.LabelProvider: testProviderName},
		},
		Data: map[string][]byte{
			sdkreg.KeyEndpoint:         []byte(endpoint),
			sdkreg.KeyCA:               ca,
			sdkreg.KeyProtocolVersions: []byte("v1alpha1"),
			sdkreg.KeyCapabilities:     []byte(capabilities),
			sdkreg.KeySchema:           []byte(testRegistrationSchema),
		},
	}
	secrets := client.CoreV1().Secrets("vela-system")
	if _, err := secrets.Get(context.Background(), s.Name, metav1.GetOptions{}); err == nil {
		_, err = secrets.Update(context.Background(), s, metav1.UpdateOptions{})
		Expect(err).NotTo(HaveOccurred())
		return
	}
	_, err := secrets.Create(context.Background(), s, metav1.CreateOptions{})
	Expect(err).NotTo(HaveOccurred())
}

// listRegistrations is the SecretLister over the fake clientset.
func listRegistrations(client *k8sfake.Clientset) SecretLister {
	return func(ctx context.Context, provider string) ([]*corev1.Secret, error) {
		l, err := client.CoreV1().Secrets("vela-system").List(ctx, metav1.ListOptions{LabelSelector: sdkreg.LabelProvider + "=" + provider})
		if err != nil {
			return nil, err
		}
		out := make([]*corev1.Secret, 0, len(l.Items))
		for i := range l.Items {
			out = append(out, &l.Items[i])
		}
		return out, nil
	}
}

// countingListener counts the connections it accepted.
type countingListener struct {
	net.Listener
	accepted atomic.Int32
}

func (l *countingListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err == nil {
		l.accepted.Add(1)
	}
	return c, err
}
