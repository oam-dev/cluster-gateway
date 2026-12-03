package registration

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

const (
	ns         = "vela-system"
	deployName = "credential-provider-aws"
	secretName = "cluster-credential-provider-aws"
)

var _ = Describe("SecretName", func() {
	It("prefixes the provider name", func() {
		Expect(SecretName("aws")).To(Equal(secretName))
	})
})

var _ = Describe("Write", func() {
	var (
		ctx    context.Context
		client *fake.Clientset
		reg    Registration
	)

	deployment := func() *appsv1.Deployment {
		return &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: deployName, Namespace: ns, UID: "uid-1"}}
	}

	wantData := func() map[string][]byte {
		return map[string][]byte{
			KeyEndpoint:         []byte("provider.vela-system.svc:9443"),
			KeyCA:               []byte("new-ca"),
			KeyProtocolVersions: []byte("v1alpha1"),
			KeyCapabilities:     []byte("credential,describe"),
			KeySchema:           []byte(`{"type":"object"}`),
			"identities":        []byte("a,b"),
		}
	}

	getSecret := func() *corev1.Secret {
		s, err := client.CoreV1().Secrets(ns).Get(ctx, secretName, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		return s
	}

	verbs := func() []string {
		var out []string
		for _, a := range client.Actions() {
			out = append(out, a.GetVerb()+" "+a.GetResource().Resource)
		}
		return out
	}

	allowed := []string{"get deployments", "get secrets", "create secrets", "update secrets"}

	BeforeEach(func() {
		ctx = context.Background()
		reg = Registration{
			ProviderName:     "aws",
			Namespace:        ns,
			Endpoint:         "provider.vela-system.svc:9443",
			CAPEM:            []byte("new-ca"),
			ProtocolVersions: []string{"v1alpha1"},
			Capabilities:     []string{"credential", "describe"},
			SchemaJSON:       []byte(`{"type":"object"}`),
			Extra:            map[string]string{"identities": "a,b"},
			DeploymentName:   deployName,
		}
	})

	AfterEach(func() {
		for _, v := range verbs() {
			Expect(allowed).To(ContainElement(v))
		}
	})

	Context("when no Secret exists", func() {
		BeforeEach(func() {
			client = fake.NewClientset(deployment())
		})

		It("creates the registration Secret", func() {
			Expect(Write(ctx, client, reg)).To(Succeed())
			Expect(verbs()).To(Equal([]string{"get deployments", "get secrets", "create secrets"}))

			s := getSecret()
			Expect(s.Type).To(Equal(corev1.SecretTypeOpaque))
			Expect(s.Labels).To(HaveKeyWithValue(LabelProvider, "aws"))
			Expect(s.Labels).NotTo(HaveKey(LabelCredentialType))
			Expect(s.Data).To(Equal(wantData()))
			Expect(s.OwnerReferences).To(ConsistOf(metav1.OwnerReference{
				APIVersion: "apps/v1",
				Kind:       "Deployment",
				Name:       deployName,
				UID:        "uid-1",
			}))
		})
	})

	Context("when the Secret already exists", func() {
		var existing *corev1.Secret

		BeforeEach(func() {
			existing = &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      secretName,
					Namespace: ns,
					Labels:    map[string]string{LabelProvider: "aws"},
				},
				Type: corev1.SecretTypeOpaque,
				Data: map[string][]byte{KeyCA: []byte("old-ca"), "stale": []byte("x")},
			}
		})

		JustBeforeEach(func() {
			client = fake.NewClientset(deployment(), existing)
		})

		It("replaces the data exactly", func() {
			Expect(Write(ctx, client, reg)).To(Succeed())
			s := getSecret()
			Expect(s.Data).To(Equal(wantData()))
			Expect(s.OwnerReferences).To(HaveLen(1))
			Expect(s.OwnerReferences[0].UID).To(BeEquivalentTo("uid-1"))
		})

		Context("with the credential-type label", func() {
			BeforeEach(func() {
				existing.Labels[LabelCredentialType] = "X509Certificate"
			})

			It("removes that label", func() {
				Expect(Write(ctx, client, reg)).To(Succeed())
				s := getSecret()
				Expect(s.Labels).NotTo(HaveKey(LabelCredentialType))
				Expect(s.Labels).To(HaveKeyWithValue(LabelProvider, "aws"))
			})
		})

		Context("already identical", func() {
			JustBeforeEach(func() {
				Expect(Write(ctx, client, reg)).To(Succeed())
				client.ClearActions()
			})

			It("makes no update call", func() {
				Expect(Write(ctx, client, reg)).To(Succeed())
				Expect(verbs()).To(Equal([]string{"get deployments", "get secrets"}))
			})
		})

		Context("when the update conflicts once", func() {
			JustBeforeEach(func() {
				conflicted := false
				client.PrependReactor("update", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
					if conflicted {
						return false, nil, nil
					}
					conflicted = true
					return true, nil, apierrors.NewConflict(schema.GroupResource{Resource: "secrets"}, secretName, nil)
				})
			})

			It("gets the Secret again and retries", func() {
				Expect(Write(ctx, client, reg)).To(Succeed())
				Expect(verbs()).To(Equal([]string{
					"get deployments",
					"get secrets", "update secrets",
					"get secrets", "update secrets",
				}))
				Expect(getSecret().Data).To(Equal(wantData()))
			})
		})
	})

	Context("when the Deployment does not exist", func() {
		BeforeEach(func() {
			client = fake.NewClientset()
		})

		It("returns an error naming the Deployment and creates nothing", func() {
			err := Write(ctx, client, reg)
			Expect(err).To(MatchError(ContainSubstring(deployName)))
			Expect(verbs()).NotTo(ContainElement("create secrets"))
		})
	})

	DescribeTable("rejects an Extra key that is reserved",
		func(key string) {
			client = fake.NewClientset(deployment())
			reg.Extra = map[string]string{key: "x"}
			Expect(Write(ctx, client, reg)).To(MatchError(ContainSubstring(key)))
			Expect(client.Actions()).To(BeEmpty())
		},
		Entry("endpoint", KeyEndpoint),
		Entry("ca.crt", KeyCA),
		Entry("protocolVersions", KeyProtocolVersions),
		Entry("capabilities", KeyCapabilities),
		Entry("schema.json", KeySchema),
	)
})
