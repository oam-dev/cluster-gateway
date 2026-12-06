/*
Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package v1alpha1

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
	"math/big"
	"net"
	"reflect"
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
	"k8s.io/apimachinery/pkg/apis/meta/internalversion"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	"k8s.io/apiserver/pkg/endpoints/request"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/utils/pointer"

	cpapi "github.com/oam-dev/cluster-gateway/credential-providers/api/v1alpha1"
	sdkreg "github.com/oam-dev/cluster-gateway/credential-providers/sdk/registration"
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
	providerName    = "fake"
	providerCluster = "spoke-b"
	providerSpoke   = "https://spoke.example.test:6443"
	providerToken   = "provider-minted-token"
	providerSchema  = `{"type":"object","properties":{"clusterName":{"type":"string"}}}`
)

// specDecision is what the loopback authorizer answers. loopback.SetAuthorizer takes effect once per
// process, so the suite installs one authorizer that reads this variable.
var specDecision = authorizer.DecisionAllow

type specAuthorizer struct{}

func (specAuthorizer) Authorize(context.Context, authorizer.Attributes) (authorizer.Decision, string, error) {
	return specDecision, "", nil
}

// fakeProvider serves the CredentialProvider service over TLS on 127.0.0.1. DescribeCluster answers with
// providerSpoke and its own CA; GetCredential with the credential set on it. err replaces both answers.
type fakeProvider struct {
	cpapi.UnimplementedCredentialProviderServer
	ca   []byte
	addr string

	mu         sync.Mutex
	credential *cpapi.Credential
	err        error
	describes  int
	requests   []*cpapi.CredentialRequest
}

func startFakeProvider() *fakeProvider {
	ca, serving := servingPair()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	Expect(err).NotTo(HaveOccurred())
	p := &fakeProvider{ca: ca, addr: lis.Addr().String(), credential: &cpapi.Credential{Value: &cpapi.Credential_Token{Token: providerToken}}}
	s := grpc.NewServer(grpc.Creds(credentials.NewTLS(&tls.Config{Certificates: []tls.Certificate{serving}, MinVersion: tls.VersionTLS12})))
	cpapi.RegisterCredentialProviderServer(s, p)
	go func() { _ = s.Serve(lis) }()
	DeferCleanup(s.Stop)
	return p
}

func (p *fakeProvider) set(f func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	f()
}

func (p *fakeProvider) calls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.describes + len(p.requests)
}

func (p *fakeProvider) DescribeCluster(context.Context, *cpapi.DescribeClusterRequest) (*cpapi.ClusterDescription, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.describes++
	if p.err != nil {
		return nil, p.err
	}
	return &cpapi.ClusterDescription{Endpoint: providerSpoke, CaPem: p.ca}, nil
}

func (p *fakeProvider) GetCredential(_ context.Context, r *cpapi.CredentialRequest) (*cpapi.Credential, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.requests = append(p.requests, r)
	if p.err != nil {
		return nil, p.err
	}
	return p.credential, nil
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

func providerClusterSecret(endpointType ClusterEndpointType, data map[string][]byte) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: testNamespace,
			Name:      providerCluster,
			Labels: map[string]string{
				common.LabelKeyClusterCredentialType: string(CredentialTypeProvider),
				common.LabelKeyClusterEndpointType:   string(endpointType),
			},
		},
		Data: data,
	}
}

func providerRegistration(p *fakeProvider) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: testNamespace,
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

func setGate(enabled bool) {
	Expect(utilfeature.DefaultMutableFeatureGate.SetFromMap(map[string]bool{string(featuregates.ClusterCredentialProviders): enabled})).To(Succeed())
}

func statusOf(err error) metav1.Status {
	var se *apierrors.StatusError
	Expect(errors.As(err, &se)).To(BeTrue(), "error %v is not a StatusError", err)
	Expect(se.ErrStatus.Details).NotTo(BeNil())
	Expect(se.ErrStatus.Details.Causes).NotTo(BeEmpty())
	return se.ErrStatus
}

var _ = Describe("Provider credential type", func() {
	var (
		provider *fakeProvider
		client   *k8sfake.Clientset
		storage  *ClusterGateway
		caller   context.Context
	)

	// useClusterSecret replaces the cluster Secret in the fake clientset.
	useClusterSecret := func(s *corev1.Secret) {
		secrets := client.CoreV1().Secrets(testNamespace)
		_ = secrets.Delete(context.Background(), s.Name, metav1.DeleteOptions{})
		_, err := secrets.Create(context.Background(), s, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
	}

	connect := func(name string) error {
		ctx := request.WithRequestInfo(caller, &request.RequestInfo{Verb: "get"})
		_, err := (&ClusterGatewayProxy{Parent: storage}).Connect(ctx, name, &ClusterGatewayProxyOptions{Path: "/api/v1/namespaces"}, nil)
		return err
	}

	BeforeEach(func() {
		prevOCM, prevNamespace, prevAuthz := options.OCMIntegration, config.SecretNamespace, config.AuthorizateProxySubpath
		prevSecretControl, prevKubeClient, prevResolver := singleton.GetSecretControl(), singleton.GetKubeClient(), singleton.GetCredentialResolver()
		prevGate := utilfeature.DefaultMutableFeatureGate.Enabled(featuregates.ClusterCredentialProviders)
		DeferCleanup(func() {
			options.OCMIntegration, config.SecretNamespace, config.AuthorizateProxySubpath = prevOCM, prevNamespace, prevAuthz
			singleton.SetSecretControl(prevSecretControl)
			singleton.SetKubeClient(prevKubeClient)
			singleton.SetCredentialResolver(prevResolver)
			setGate(prevGate)
			specDecision = authorizer.DecisionAllow
		})
		options.OCMIntegration, config.SecretNamespace, config.AuthorizateProxySubpath = false, testNamespace, false
		setGate(true)

		provider = startFakeProvider()
		client = k8sfake.NewClientset(providerRegistration(provider), providerClusterSecret(ClusterEndpointTypeConst, map[string][]byte{
			"provider":        []byte(providerName),
			"provider-config": []byte(`{"clusterName":"spoke-b"}`),
		}))
		client.PrependReactor("create", "serviceaccounts", func(a k8stesting.Action) (bool, runtime.Object, error) {
			tr := a.(k8stesting.CreateActionImpl).GetObject().(*authnv1.TokenRequest).DeepCopy()
			tr.Status = authnv1.TokenRequestStatus{Token: "gateway-token", ExpirationTimestamp: metav1.NewTime(time.Now().Add(10 * time.Minute))}
			return true, tr, nil
		})
		singleton.SetSecretControl(cert.NewDirectApiSecretControl(testNamespace, client))
		singleton.SetKubeClient(client)
		singleton.SetCredentialResolver(credentialprovider.New(credentialprovider.Options{
			Enabled: func() bool {
				return utilfeature.DefaultMutableFeatureGate.Enabled(featuregates.ClusterCredentialProviders)
			},
			Secrets: func(ctx context.Context, name string) ([]*corev1.Secret, error) {
				l, err := client.CoreV1().Secrets(testNamespace).List(ctx, metav1.ListOptions{LabelSelector: sdkreg.LabelProvider + "=" + name})
				if err != nil {
					return nil, err
				}
				out := make([]*corev1.Secret, 0, len(l.Items))
				for i := range l.Items {
					out = append(out, &l.Items[i])
				}
				return out, nil
			},
			Client:   client,
			Identity: func() (string, string, error) { return testNamespace, "cluster-gateway", nil },
		}))
		loopback.SetAuthorizer(specAuthorizer{})
		storage = &ClusterGateway{}
		caller = request.WithUser(context.Background(), &user.DefaultInfo{Name: "alice"})
	})

	Context("reads", func() {
		expectTypeOnly := func(gw *ClusterGateway, address string) {
			Expect(gw.Spec.Access.Credential).To(Equal(&ClusterAccessCredential{Type: CredentialTypeProvider}))
			Expect(gw.Spec.Access.Endpoint).To(Equal(&ClusterEndpoint{Type: ClusterEndpointTypeConst, Const: &ClusterEndpointConst{Address: address}}))
			raw, err := json.Marshal(gw)
			Expect(err).NotTo(HaveOccurred())
			for _, field := range append(credentialFieldNames, "caBundle", "insecure") {
				Expect(string(raw)).NotTo(ContainSubstring(`"` + field + `"`))
			}
		}
		readAll := func() []*ClusterGateway {
			got, err := storage.Get(caller, providerCluster, &metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			list, err := storage.List(caller, &internalversion.ListOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(list.(*ClusterGatewayList).Items).To(HaveLen(1))
			health, err := (&ClusterGatewayHealth{Parent: storage}).Get(caller, providerCluster, &metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			return []*ClusterGateway{got.(*ClusterGateway), &list.(*ClusterGatewayList).Items[0], health.(*ClusterGateway)}
		}

		It("Get, List and health show the type only, no endpoint, and call no provider", func() {
			for _, gw := range readAll() {
				expectTypeOnly(gw, "")
			}
			Expect(provider.calls()).To(BeZero())
		})

		It("show the endpoint once a proxied request resolved it, still with the type only", func() {
			_, err := storage.getWithCredential(caller, providerCluster)
			Expect(err).NotTo(HaveOccurred())
			calls := provider.calls()

			for _, gw := range readAll() {
				expectTypeOnly(gw, providerSpoke)
			}
			Expect(provider.calls()).To(Equal(calls))
		})
	})

	Context("getWithCredential", func() {
		It("returns the provider's endpoint, CA and token and sends the caller as triggered_by", func() {
			gw, err := storage.getWithCredential(caller, providerCluster)

			Expect(err).NotTo(HaveOccurred())
			Expect(gw.Spec.Access.Endpoint).To(Equal(&ClusterEndpoint{
				Type:  ClusterEndpointTypeConst,
				Const: &ClusterEndpointConst{Address: providerSpoke, CABundle: provider.ca},
			}))
			Expect(gw.Spec.Access.Credential).To(Equal(&ClusterAccessCredential{Type: CredentialTypeProvider, ServiceAccountToken: providerToken}))
			Expect(provider.requests).To(HaveLen(1))
			Expect(provider.requests[0].GetCluster()).To(Equal(providerCluster))
			Expect(provider.requests[0].GetTriggeredBy()).To(Equal("alice"))
		})

		It("returns a client certificate pair", func() {
			provider.set(func() {
				provider.credential = &cpapi.Credential{Value: &cpapi.Credential_ClientCertificate{
					ClientCertificate: &cpapi.ClientCertificate{CertPem: []byte("cert-pem"), KeyPem: []byte("key-pem")},
				}}
			})

			gw, err := storage.getWithCredential(caller, providerCluster)

			Expect(err).NotTo(HaveOccurred())
			Expect(gw.Spec.Access.Credential).To(Equal(&ClusterAccessCredential{
				Type: CredentialTypeProvider,
				X509: &X509{Certificate: []byte("cert-pem"), PrivateKey: []byte("key-pem")},
			}))
		})

		It("ignores an endpoint in the Secret and never sets Insecure", func() {
			useClusterSecret(providerClusterSecret(ClusterEndpointTypeConst, map[string][]byte{
				"provider":        []byte(providerName),
				"provider-config": []byte(`{"clusterName":"spoke-b"}`),
				"endpoint":        []byte("https://elsewhere.example.test"),
			}))

			gw, err := storage.getWithCredential(caller, providerCluster)

			Expect(err).NotTo(HaveOccurred())
			Expect(gw.Spec.Access.Endpoint.Const.Address).To(Equal(providerSpoke))
			Expect(gw.Spec.Access.Endpoint.Const.Insecure).To(BeNil())
		})

		It("feeds NewConfigFromCluster a host, CA, token and the guarded dialer", func() {
			gw, err := storage.getWithCredential(caller, providerCluster)
			Expect(err).NotTo(HaveOccurred())

			cfg, err := NewConfigFromCluster(context.Background(), gw)

			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.Host).To(Equal(providerSpoke))
			Expect(cfg.CAData).To(Equal(provider.ca))
			Expect(cfg.ServerName).To(Equal("spoke.example.test"))
			Expect(cfg.BearerToken).To(Equal(providerToken))
			Expect(cfg.Insecure).To(BeFalse())
			Expect(reflect.ValueOf(cfg.Dial).Pointer()).To(Equal(reflect.ValueOf(credentialprovider.DialContext).Pointer()))
		})
	})

	Context("Connect", func() {
		DescribeTable("returns the provider error as an API status",
			func(setup func(), code int32, reason credentialprovider.Reason, retryAfter int32) {
				setup()

				s := statusOf(connect(providerCluster))

				Expect(s.Code).To(Equal(code))
				Expect(s.Details.Causes[0].Type).To(Equal(metav1.CauseType(reason)))
				Expect(s.Details.RetryAfterSeconds).To(Equal(retryAfter))
				Expect(s.Message).NotTo(ContainSubstring(providerToken))
			},
			Entry("gate off", func() { setGate(false) }, int32(503), credentialprovider.ReasonFeatureDisabled, int32(0)),
			Entry("provider refuses", func() {
				provider.set(func() { provider.err = status.Error(codes.PermissionDenied, "role refuses") })
			}, int32(403), credentialprovider.ReasonAccessDenied, int32(0)),
			Entry("provider down", func() {
				provider.set(func() { provider.err = status.Error(codes.Unavailable, "cloud down") })
			}, int32(503), credentialprovider.ReasonProviderUnavailable, int32(5)),
			Entry("ClusterProxy endpoint type", func() {
				useClusterSecret(providerClusterSecret(ClusterEndpointTypeClusterProxy, map[string][]byte{
					"provider":        []byte(providerName),
					"provider-config": []byte(`{"clusterName":"spoke-b"}`),
				}))
			}, int32(503), credentialprovider.ReasonConfigInvalid, int32(0)),
			Entry("no provider key", func() {
				useClusterSecret(providerClusterSecret(ClusterEndpointTypeConst, map[string][]byte{
					"provider-config": []byte(`{"clusterName":"spoke-b"}`),
				}))
			}, int32(503), credentialprovider.ReasonConfigInvalid, int32(0)),
			Entry("resolver not set up", func() { singleton.SetCredentialResolver(nil) }, int32(503), credentialprovider.ReasonProviderUnavailable, int32(5)),
		)

		It("refuses an unauthorized caller before any provider call", func() {
			config.AuthorizateProxySubpath = true
			specDecision = authorizer.DecisionDeny

			Expect(connect(providerCluster)).To(MatchError(ContainSubstring("forbidden")))
			Expect(provider.calls()).To(BeZero())
		})

		It("resolves the credential for an authorized caller", func() {
			config.AuthorizateProxySubpath = true

			Expect(connect(providerCluster)).To(Succeed())
			Expect(provider.calls()).To(Equal(2))
		})

		It("keeps the no-such-cluster error for an authorized caller", func() {
			Expect(connect("absent")).To(MatchError("no such cluster absent"))
		})
	})

	Context("NewConfigFromCluster", func() {
		gateway := func(ca []byte, insecure *bool, credential *ClusterAccessCredential) *ClusterGateway {
			return &ClusterGateway{Spec: ClusterGatewaySpec{Access: ClusterAccess{
				Endpoint:   &ClusterEndpoint{Type: ClusterEndpointTypeConst, Const: &ClusterEndpointConst{Address: providerSpoke, CABundle: ca, Insecure: insecure}},
				Credential: credential,
			}}}
		}

		It("sets the certificate pair, verifies the CA and dials through the guard", func() {
			cfg, err := NewConfigFromCluster(context.Background(), gateway([]byte("ca"), nil, &ClusterAccessCredential{
				Type: CredentialTypeProvider, X509: &X509{Certificate: []byte("cert-pem"), PrivateKey: []byte("key-pem")},
			}))

			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.CertData).To(Equal([]byte("cert-pem")))
			Expect(cfg.KeyData).To(Equal([]byte("key-pem")))
			Expect(cfg.BearerToken).To(BeEmpty())
			Expect(cfg.Insecure).To(BeFalse())
			Expect(reflect.ValueOf(cfg.Dial).Pointer()).To(Equal(reflect.ValueOf(credentialprovider.DialContext).Pointer()))
		})

		DescribeTable("refuses a Provider cluster that would skip the CA check",
			func(ca []byte, insecure *bool) {
				_, err := NewConfigFromCluster(context.Background(), gateway(ca, insecure, &ClusterAccessCredential{Type: CredentialTypeProvider, ServiceAccountToken: providerToken}))

				Expect(err).To(MatchError(ContainSubstring("requires a CA")))
			},
			Entry("no CA", nil, nil),
			Entry("marked insecure", []byte("ca"), pointer.Bool(true)),
		)
	})
})
