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
	"encoding/json"
	"errors"
	"net"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/gbytes"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/internalversion"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	"k8s.io/apiserver/pkg/endpoints/request"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/klog/v2"
	"k8s.io/klog/v2/textlogger"
	"k8s.io/utils/pointer"

	"github.com/oam-dev/cluster-gateway/pkg/common"
	"github.com/oam-dev/cluster-gateway/pkg/config"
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
	providerConfig  = `{"clusterName":"spoke-b"}`
)

// specDecision is what the loopback authorizer answers. loopback.SetAuthorizer takes effect once per
// process, so the suite installs one authorizer that reads this variable.
var specDecision = authorizer.DecisionAllow

type specAuthorizer struct{}

func (specAuthorizer) Authorize(context.Context, authorizer.Attributes) (authorizer.Decision, string, error) {
	return specDecision, "", nil
}

// fakeResolver stands in for the server's ProviderResolver: Resolve answers with access or err, Describe with
// description, CertificateRejected with reject, and each records what it was asked.
type fakeResolver struct {
	mu          sync.Mutex
	access      ProviderAccess
	err         error
	description ProviderDescription
	reject      func(usedCA []byte) error // runs under mu
	requests    []ProviderRequest
	endpoints   []ProviderRequest
	rejections  []rejection
}

type rejection struct {
	req    ProviderRequest
	usedCA []byte
}

func (f *fakeResolver) Resolve(_ context.Context, req ProviderRequest) (*ProviderAccess, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, req)
	if f.err != nil {
		return nil, f.err
	}
	a := f.access
	return &a, nil
}

func (f *fakeResolver) Describe(req ProviderRequest) ProviderDescription {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.endpoints = append(f.endpoints, req)
	return f.description
}

func (f *fakeResolver) CertificateRejected(_ context.Context, req ProviderRequest, usedCA []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rejections = append(f.rejections, rejection{req, usedCA})
	return f.reject(usedCA)
}

func (f *fakeResolver) rejected() []rejection {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]rejection(nil), f.rejections...)
}

func (f *fakeResolver) set(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn()
}

func (f *fakeResolver) resolved() []ProviderRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]ProviderRequest(nil), f.requests...)
}

func (f *fakeResolver) peeked() []ProviderRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]ProviderRequest(nil), f.endpoints...)
}

func providerStatusError(code int32, reason string, retryAfter int32) error {
	return &apierrors.StatusError{ErrStatus: metav1.Status{
		Status: metav1.StatusFailure, Code: code, Message: reason + ": provider " + providerName + ": refused",
		Details: &metav1.StatusDetails{Causes: []metav1.StatusCause{{Type: metav1.CauseType(reason)}}, RetryAfterSeconds: retryAfter},
	}}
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

func statusOf(err error) metav1.Status {
	var se *apierrors.StatusError
	Expect(errors.As(err, &se)).To(BeTrue(), "error %v is not a StatusError", err)
	Expect(se.ErrStatus.Details).NotTo(BeNil())
	Expect(se.ErrStatus.Details.Causes).NotTo(BeEmpty())
	return se.ErrStatus
}

// useProviderSpecs installs a fake clientset holding the Provider cluster Secret, the fake resolver and the
// spec authorizer for one spec, and restores the previous globals after it.
func useProviderSpecs() (*fakeResolver, *k8sfake.Clientset) {
	prevOCM, prevNamespace, prevAuthz := options.OCMIntegration, config.SecretNamespace, config.AuthorizateProxySubpath
	prevSecretControl, prevKubeClient, prevResolver := singleton.GetSecretControl(), singleton.GetKubeClient(), getProviderResolver()
	DeferCleanup(func() {
		options.OCMIntegration, config.SecretNamespace, config.AuthorizateProxySubpath = prevOCM, prevNamespace, prevAuthz
		singleton.SetSecretControl(prevSecretControl)
		singleton.SetKubeClient(prevKubeClient)
		SetProviderResolver(prevResolver)
		specDecision = authorizer.DecisionAllow
	})
	options.OCMIntegration, config.SecretNamespace, config.AuthorizateProxySubpath = false, testNamespace, false

	resolver := &fakeResolver{
		access: ProviderAccess{Endpoint: providerSpoke, CA: []byte("provider-ca"), Token: providerToken},
		reject: func([]byte) error { return providerStatusError(503, "CAMismatch", 0) },
	}
	client := k8sfake.NewClientset(providerClusterSecret(ClusterEndpointTypeConst, map[string][]byte{
		"provider":        []byte(providerName),
		"provider-config": []byte(providerConfig),
	}))
	singleton.SetSecretControl(cert.NewDirectApiSecretControl(testNamespace, client))
	singleton.SetKubeClient(client)
	SetProviderResolver(resolver)
	loopback.SetAuthorizer(specAuthorizer{})
	return resolver, client
}

var _ = Describe("Provider credential type", func() {
	var (
		resolver *fakeResolver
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
		resolver, client = useProviderSpecs()
		storage = &ClusterGateway{}
		caller = request.WithUser(context.Background(), &user.DefaultInfo{Name: "alice"})
	})

	Context("reads", func() {
		expectTypeOnly := func(gw *ClusterGateway, held ProviderDescription) {
			Expect(gw.Spec.Access.Credential).To(Equal(&ClusterAccessCredential{Type: CredentialTypeProvider}))
			Expect(gw.Spec.Access.Endpoint).To(Equal(&ClusterEndpoint{Type: ClusterEndpointTypeConst, Const: &ClusterEndpointConst{Address: held.Endpoint, CABundle: held.CA}}))
			Expect(gw.Status.Cloud).To(Equal(held.Cloud))
			raw, err := json.Marshal(gw)
			Expect(err).NotTo(HaveOccurred())
			for _, field := range append(credentialFieldNames, "insecure") {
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

		It("Get, List and health show the type only, no endpoint, and resolve nothing", func() {
			for _, gw := range readAll() {
				expectTypeOnly(gw, ProviderDescription{})
			}
			Expect(resolver.resolved()).To(BeEmpty())
		})

		It("show the endpoint, the CA bundle and the cloud status the resolver already holds, still with the type only", func() {
			held := ProviderDescription{Endpoint: providerSpoke, CA: []byte("ca-old\nca-new\n"), Cloud: &ClusterGatewayCloudStatus{
				Phase: "Updating", Version: "1.35",
				Issues:     []ClusterGatewayCloudIssue{{Code: "NodeGroupDegraded", Message: "one node group is degraded", Severity: "Warning"}},
				ObservedAt: &metav1.Time{Time: time.Date(2026, 12, 1, 10, 15, 0, 0, time.UTC)},
			}}
			resolver.set(func() { resolver.description = held })

			for _, gw := range readAll() {
				expectTypeOnly(gw, held)
				raw, err := json.Marshal(gw.Status)
				Expect(err).NotTo(HaveOccurred())
				Expect(string(raw)).To(ContainSubstring(`"cloud":{"phase":"Updating","version":"1.35","issues":[{"code":"NodeGroupDegraded","message":"one node group is degraded","severity":"Warning"}],"observedAt":"2026-12-01T10:15:00Z"}`))
			}
			Expect(resolver.resolved()).To(BeEmpty())
			Expect(resolver.rejected()).To(BeEmpty())
			Expect(resolver.peeked()).To(ContainElement(ProviderRequest{Cluster: providerCluster, Provider: providerName, Config: []byte(providerConfig)}))
		})

		It("show a Provider cluster labelled with the ClusterProxy endpoint type with the type only", func() {
			useClusterSecret(providerClusterSecret(ClusterEndpointTypeClusterProxy, map[string][]byte{
				"provider":        []byte(providerName),
				"provider-config": []byte(providerConfig),
			}))

			for _, gw := range readAll() {
				expectTypeOnly(gw, ProviderDescription{})
			}
			Expect(resolver.resolved()).To(BeEmpty())
		})

		It("show the provider name in spec.provider and resolve nothing", func() {
			for _, gw := range readAll() {
				Expect(gw.Spec.Provider).To(Equal(providerName))
			}
			Expect(resolver.resolved()).To(BeEmpty())
		})

		It("leave spec.provider empty for a cluster that is not a Provider cluster", func() {
			secret := providerClusterSecret(ClusterEndpointTypeConst, map[string][]byte{
				"endpoint": []byte("https://spoke.example.test:6443"),
				"token":    []byte("static-token"),
			})
			secret.Labels[common.LabelKeyClusterCredentialType] = string(CredentialTypeServiceAccountToken)
			useClusterSecret(secret)

			got, err := storage.Get(caller, providerCluster, &metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(got.(*ClusterGateway).Spec.Provider).To(BeEmpty())
		})

		It("show no endpoint before a resolver is installed", func() {
			SetProviderResolver(nil)

			for _, gw := range readAll() {
				expectTypeOnly(gw, ProviderDescription{})
			}
		})
	})

	Context("settings", func() {
		withAnnotations := func(annotations map[string]string) {
			secret := providerClusterSecret(ClusterEndpointTypeConst, map[string][]byte{
				"provider":        []byte(providerName),
				"provider-config": []byte(providerConfig),
			})
			secret.Annotations = annotations
			useClusterSecret(secret)
		}
		settings := func() ProviderSettings {
			GinkgoHelper()
			_, err := storage.getWithCredential(caller, providerCluster)
			Expect(err).NotTo(HaveOccurred())
			got := resolver.resolved()
			return got[len(got)-1].Settings
		}

		It("passes the cluster Secret's annotations as the cluster's settings", func() {
			withAnnotations(map[string]string{
				AnnotationTokenRefreshInterval: "2m",
				AnnotationDescribeInterval:     "90s",
				AnnotationCARetention:          "12h",
			})

			Expect(settings()).To(Equal(ProviderSettings{TokenRefreshInterval: 2 * time.Minute, DescribeInterval: 90 * time.Second, CARetention: pointer.Duration(12 * time.Hour)}))
		})

		It("passes no settings without annotations, and a CA retention of 0 as 0", func() {
			Expect(settings()).To(Equal(ProviderSettings{}))

			withAnnotations(map[string]string{AnnotationCARetention: "0"})

			Expect(settings()).To(Equal(ProviderSettings{CARetention: pointer.Duration(0)}))
		})

		It("passes a negative value on, for the resolver to refuse", func() {
			withAnnotations(map[string]string{AnnotationDescribeInterval: "-1m"})

			Expect(settings()).To(Equal(ProviderSettings{DescribeInterval: -time.Minute}))
		})

		It("ignores a value that is not a Go duration, with one log line per cluster and value", func() {
			log := gbytes.NewBuffer()
			klog.SetLogger(textlogger.NewLogger(textlogger.NewConfig(textlogger.Output(log))))
			DeferCleanup(klog.ClearLogger)
			withAnnotations(map[string]string{
				AnnotationTokenRefreshInterval: "every-now-and-then",
				AnnotationDescribeInterval:     "90s",
				AnnotationCARetention:          "a-week",
			})

			for range 3 {
				Expect(settings()).To(Equal(ProviderSettings{DescribeInterval: 90 * time.Second}))
			}

			lines := strings.Split(strings.TrimSpace(string(log.Contents())), "\n")
			Expect(lines).To(HaveLen(2))
			Expect(lines).To(ContainElement(And(ContainSubstring(providerCluster), ContainSubstring(AnnotationTokenRefreshInterval), ContainSubstring("every-now-and-then"))))
			Expect(lines).To(ContainElement(And(ContainSubstring(providerCluster), ContainSubstring(AnnotationCARetention), ContainSubstring("a-week"))))
		})
	})

	Context("getWithCredential", func() {
		It("returns the provider's endpoint, CA and token and sends the caller as triggered_by", func() {
			gw, err := storage.getWithCredential(caller, providerCluster)

			Expect(err).NotTo(HaveOccurred())
			Expect(gw.Spec.Access.Endpoint).To(Equal(&ClusterEndpoint{
				Type:  ClusterEndpointTypeConst,
				Const: &ClusterEndpointConst{Address: providerSpoke, CABundle: []byte("provider-ca")},
			}))
			Expect(gw.Spec.Access.Credential).To(Equal(&ClusterAccessCredential{Type: CredentialTypeProvider, ServiceAccountToken: providerToken}))
			Expect(resolver.resolved()).To(Equal([]ProviderRequest{{
				Cluster: providerCluster, Provider: providerName, Config: []byte(providerConfig), TriggeredBy: "alice",
			}}))
		})

		It("returns a client certificate pair", func() {
			resolver.set(func() {
				resolver.access = ProviderAccess{Endpoint: providerSpoke, CA: []byte("provider-ca"), ClientCertificate: []byte("cert-pem"), ClientKey: []byte("key-pem")}
			})

			gw, err := storage.getWithCredential(caller, providerCluster)

			Expect(err).NotTo(HaveOccurred())
			Expect(gw.Spec.Access.Credential).To(Equal(&ClusterAccessCredential{
				Type: CredentialTypeProvider,
				X509: &X509{Certificate: []byte("cert-pem"), PrivateKey: []byte("key-pem")},
			}))
		})

		It("trims a trailing newline from the provider and its config, as a Secret made from files has", func() {
			useClusterSecret(providerClusterSecret(ClusterEndpointTypeConst, map[string][]byte{
				"provider":        []byte(providerName + "\n"),
				"provider-config": []byte(providerConfig + "\n"),
			}))

			_, err := storage.getWithCredential(caller, providerCluster)

			Expect(err).NotTo(HaveOccurred())
			Expect(resolver.resolved()).To(Equal([]ProviderRequest{{
				Cluster: providerCluster, Provider: providerName, Config: []byte(providerConfig), TriggeredBy: "alice",
			}}))
		})

		It("ignores an endpoint in the Secret and never sets Insecure", func() {
			useClusterSecret(providerClusterSecret(ClusterEndpointTypeConst, map[string][]byte{
				"provider":        []byte(providerName),
				"provider-config": []byte(providerConfig),
				"endpoint":        []byte("https://elsewhere.example.test"),
			}))

			gw, err := storage.getWithCredential(caller, providerCluster)

			Expect(err).NotTo(HaveOccurred())
			Expect(gw.Spec.Access.Endpoint.Const.Address).To(Equal(providerSpoke))
			Expect(gw.Spec.Access.Endpoint.Const.Insecure).To(BeNil())
		})
	})

	Context("Connect", func() {
		DescribeTable("returns the error of a Provider cluster as an API status",
			func(setup func(), code int32, reason string, retryAfter int32) {
				setup()

				s := statusOf(connect(providerCluster))

				Expect(s.Code).To(Equal(code))
				Expect(s.Details.Causes[0].Type).To(Equal(metav1.CauseType(reason)))
				Expect(s.Details.RetryAfterSeconds).To(Equal(retryAfter))
				Expect(s.Message).NotTo(ContainSubstring(providerToken))
			},
			Entry("the resolver's own status, unchanged", func() {
				resolver.set(func() { resolver.err = providerStatusError(403, "AccessDenied", 0) })
			}, int32(403), "AccessDenied", int32(0)),
			Entry("the resolver's retry hint, unchanged", func() {
				resolver.set(func() { resolver.err = providerStatusError(503, "ProviderUnavailable", 5) })
			}, int32(503), "ProviderUnavailable", int32(5)),
			Entry("ClusterProxy endpoint type", func() {
				useClusterSecret(providerClusterSecret(ClusterEndpointTypeClusterProxy, map[string][]byte{
					"provider":        []byte(providerName),
					"provider-config": []byte(providerConfig),
				}))
			}, int32(503), "ConfigInvalid", int32(0)),
			Entry("no provider key", func() {
				useClusterSecret(providerClusterSecret(ClusterEndpointTypeConst, map[string][]byte{
					"provider-config": []byte(providerConfig),
				}))
			}, int32(503), "ConfigInvalid", int32(0)),
			Entry("resolver not set up", func() { SetProviderResolver(nil) }, int32(503), "ProviderUnavailable", int32(5)),
		)

		It("names the cluster, not an empty provider, when the provider key is missing", func() {
			useClusterSecret(providerClusterSecret(ClusterEndpointTypeConst, map[string][]byte{"provider-config": []byte(providerConfig)}))

			Expect(statusOf(connect(providerCluster)).Message).To(Equal("ConfigInvalid: cluster spoke-b: missing secret data key: provider"))
		})

		DescribeTable("names the provider in the message of the gateway's own errors and keeps the bare text in the cause",
			func(setup func(), message, cause string) {
				setup()

				s := statusOf(connect(providerCluster))

				Expect(s.Message).To(Equal(message))
				Expect(s.Details.Causes[0].Message).To(Equal(cause))
			},
			Entry("ClusterProxy endpoint type", func() {
				useClusterSecret(providerClusterSecret(ClusterEndpointTypeClusterProxy, map[string][]byte{
					"provider":        []byte(providerName),
					"provider-config": []byte(providerConfig),
				}))
			}, "ConfigInvalid: provider fake: cluster spoke-b: the endpoint type ClusterProxy is not supported with the credential type Provider",
				"cluster spoke-b: the endpoint type ClusterProxy is not supported with the credential type Provider"),
			Entry("resolver not set up", func() { SetProviderResolver(nil) },
				"ProviderUnavailable: provider fake: the credential resolver is not initialized", "the credential resolver is not initialized"),
		)

		DescribeTable("refuses a provider name that is not a DNS-1123 label, quoting at most 63 characters of it",
			func(name string) {
				useClusterSecret(providerClusterSecret(ClusterEndpointTypeConst, map[string][]byte{
					"provider":        []byte(name),
					"provider-config": []byte(providerConfig),
				}))

				s := statusOf(connect(providerCluster))

				Expect(s.Code).To(Equal(int32(503)))
				Expect(s.Details.Causes[0].Type).To(Equal(metav1.CauseType("ConfigInvalid")))
				Expect(s.Message).To(ContainSubstring("cluster spoke-b: the provider name"))
				Expect(s.Message).NotTo(ContainSubstring(strings.Repeat("a", 64)))
				Expect(resolver.resolved()).To(BeEmpty())

				_, err := storage.Get(caller, providerCluster, &metav1.GetOptions{})
				Expect(err).NotTo(HaveOccurred())
				Expect(resolver.peeked()).To(BeEmpty())
			},
			Entry("a comma that would add a label selector term", "fake,cluster.core.oam.dev/cluster-credential-provider=other"),
			Entry("upper case", "Fake"),
			Entry("64 characters", strings.Repeat("a", 64)),
			Entry("a very long name", strings.Repeat("a", 5000)),
		)

		It("refuses an unauthorized caller before resolving", func() {
			config.AuthorizateProxySubpath = true
			specDecision = authorizer.DecisionDeny

			Expect(connect(providerCluster)).To(MatchError(ContainSubstring("forbidden")))
			Expect(resolver.resolved()).To(BeEmpty())
		})

		It("resolves the credential for an authorized caller", func() {
			config.AuthorizateProxySubpath = true

			Expect(connect(providerCluster)).To(Succeed())
			Expect(resolver.resolved()).To(HaveLen(1))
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

		It("sets the host, CA, server name and token, and dials through ProviderDial", func() {
			var dialed string
			prev := ProviderDial
			DeferCleanup(func() { ProviderDial = prev })
			ProviderDial = func(_ context.Context, _, address string) (net.Conn, error) {
				dialed = address
				return nil, errors.New("not dialing in this spec")
			}

			cfg, err := NewConfigFromCluster(context.Background(), gateway([]byte("ca"), nil, &ClusterAccessCredential{Type: CredentialTypeProvider, ServiceAccountToken: providerToken}))

			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.Host).To(Equal(providerSpoke))
			Expect(cfg.CAData).To(Equal([]byte("ca")))
			Expect(cfg.ServerName).To(Equal("spoke.example.test"))
			Expect(cfg.BearerToken).To(Equal(providerToken))
			Expect(cfg.Insecure).To(BeFalse())
			_, err = cfg.Dial(context.Background(), "tcp", "spoke.example.test:6443")
			Expect(err).To(MatchError("not dialing in this spec"))
			Expect(dialed).To(Equal("spoke.example.test:6443"))
		})

		It("refuses every dial until the server sets ProviderDial", func() {
			cfg, err := NewConfigFromCluster(context.Background(), gateway([]byte("ca"), nil, &ClusterAccessCredential{Type: CredentialTypeProvider, ServiceAccountToken: providerToken}))
			Expect(err).NotTo(HaveOccurred())

			_, err = cfg.Dial(context.Background(), "tcp", "spoke.example.test:6443")

			Expect(err).To(MatchError(ContainSubstring("not set up")))
		})

		It("sets the certificate pair and no token", func() {
			cfg, err := NewConfigFromCluster(context.Background(), gateway([]byte("ca"), nil, &ClusterAccessCredential{
				Type: CredentialTypeProvider, X509: &X509{Certificate: []byte("cert-pem"), PrivateKey: []byte("key-pem")},
			}))

			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.CertData).To(Equal([]byte("cert-pem")))
			Expect(cfg.KeyData).To(Equal([]byte("key-pem")))
			Expect(cfg.BearerToken).To(BeEmpty())
			Expect(cfg.Insecure).To(BeFalse())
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
