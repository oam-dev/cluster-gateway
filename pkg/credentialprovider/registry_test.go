package credentialprovider

import (
	"context"
	"errors"
	"sync/atomic"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	sdkreg "github.com/oam-dev/cluster-gateway/credential-providers/sdk/registration"
)

const testSchema = `{"type":"object","additionalProperties":false,"required":["clusterName"],"properties":{"clusterName":{"type":"string","minLength":1}}}`

func registrationSecret(name, resourceVersion string, mutate func(map[string][]byte)) *corev1.Secret {
	data := map[string][]byte{
		sdkreg.KeyEndpoint:         []byte("https://provider.vela-system.svc:9443"),
		sdkreg.KeyCA:               []byte("-----BEGIN CERTIFICATE-----\n"),
		sdkreg.KeyProtocolVersions: []byte("v0, v1alpha1"),
		sdkreg.KeyCapabilities:     []byte("credential , describe"),
		sdkreg.KeySchema:           []byte(testSchema),
	}
	if mutate != nil {
		mutate(data)
	}
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "vela-system", ResourceVersion: resourceVersion},
		Data:       data,
	}
}

var _ = Describe("registry", func() {
	var (
		secrets []*corev1.Secret
		listErr error
		asked   []string
		reg     *registry
	)

	BeforeEach(func() {
		secrets, listErr, asked = nil, nil, nil
		reg = newRegistry(func(_ context.Context, provider string) ([]*corev1.Secret, error) {
			asked = append(asked, provider)
			return secrets, listErr
		})
	})

	expectError := func(reason Reason, parts ...string) {
		_, err := reg.lookup(context.Background(), "aws")
		var e *Error
		Expect(errors.As(err, &e)).To(BeTrue())
		Expect(e.Reason).To(Equal(reason))
		Expect(e.Provider).To(Equal("aws"))
		for _, p := range parts {
			Expect(e.Message).To(ContainSubstring(p))
		}
	}

	It("parses the one registration for the provider", func() {
		secrets = []*corev1.Secret{registrationSecret("cluster-credential-provider-aws", "1", nil)}

		r, err := reg.lookup(context.Background(), "aws")

		Expect(err).NotTo(HaveOccurred())
		Expect(asked).To(Equal([]string{"aws"}))
		Expect(r.endpoint).To(Equal("https://provider.vela-system.svc:9443"))
		Expect(r.ca).To(Equal([]byte("-----BEGIN CERTIFICATE-----\n")))
		Expect(r.describe).To(BeTrue())
		Expect(r.secretName).To(Equal("cluster-credential-provider-aws"))
		Expect(r.resourceVersion).To(Equal("1"))
		Expect(r.validator).NotTo(BeNil())
		Expect(r.validator.Validate([]byte(`{"clusterName":"spoke"}`))).To(Succeed())
		Expect(r.validator.Validate([]byte(`{}`))).NotTo(Succeed())
	})

	It("sets describe to false when the capabilities do not list it", func() {
		secrets = []*corev1.Secret{registrationSecret("a", "1", func(d map[string][]byte) {
			d[sdkreg.KeyCapabilities] = []byte("credential")
		})}

		r, err := reg.lookup(context.Background(), "aws")

		Expect(err).NotTo(HaveOccurred())
		Expect(r.describe).To(BeFalse())
	})

	It("refuses when there is no registration", func() {
		expectError(ReasonProviderNotRegistered, "no registration")
	})

	It("refuses two registrations and names both", func() {
		secrets = []*corev1.Secret{registrationSecret("reg-b", "1", nil), registrationSecret("reg-a", "2", nil)}
		expectError(ReasonProviderNotRegistered, "reg-a", "reg-b")
	})

	It("refuses a registration without a shared protocol version", func() {
		secrets = []*corev1.Secret{registrationSecret("a", "1", func(d map[string][]byte) {
			d[sdkreg.KeyProtocolVersions] = []byte("v1beta1, v2")
		})}
		expectError(ReasonProviderIncompatible, "v1beta1", "v1alpha1")
	})

	DescribeTable("refuses a malformed registration",
		func(mutate func(map[string][]byte), want string) {
			secrets = []*corev1.Secret{registrationSecret("cluster-credential-provider-aws", "1", mutate)}
			expectError(ReasonProviderNotRegistered, "cluster-credential-provider-aws", want)
		},
		Entry("missing endpoint", func(d map[string][]byte) { delete(d, sdkreg.KeyEndpoint) }, sdkreg.KeyEndpoint),
		Entry("missing CA", func(d map[string][]byte) { d[sdkreg.KeyCA] = []byte(" ") }, sdkreg.KeyCA),
		Entry("missing schema", func(d map[string][]byte) { delete(d, sdkreg.KeySchema) }, sdkreg.KeySchema),
		Entry("schema that does not compile", func(d map[string][]byte) { d[sdkreg.KeySchema] = []byte(`{"type":"string"}`) }, "schema"),
	)

	It("maps a lister error to ProviderUnavailable", func() {
		listErr = errors.New("informer not synced")
		expectError(ReasonProviderUnavailable, "informer not synced")
	})

	It("reuses the parsed registration while the resourceVersion is unchanged", func() {
		secrets = []*corev1.Secret{registrationSecret("a", "1", nil)}
		first, err := reg.lookup(context.Background(), "aws")
		Expect(err).NotTo(HaveOccurred())

		second, err := reg.lookup(context.Background(), "aws")
		Expect(err).NotTo(HaveOccurred())
		Expect(second.validator).To(BeIdenticalTo(first.validator))

		secrets = []*corev1.Secret{registrationSecret("a", "2", nil)}
		third, err := reg.lookup(context.Background(), "aws")
		Expect(err).NotTo(HaveOccurred())
		Expect(third.validator).NotTo(BeIdenticalTo(first.validator))
		Expect(third.resourceVersion).To(Equal("2"))
	})

	It("parses a malformed registration once per resourceVersion", func() {
		bad := func(d map[string][]byte) { d[sdkreg.KeySchema] = []byte(`{"type":"string"}`) }
		secrets = []*corev1.Secret{registrationSecret("a", "1", bad)}
		_, first := reg.lookup(context.Background(), "aws")
		Expect(first).To(HaveOccurred())

		_, second := reg.lookup(context.Background(), "aws")
		Expect(second).To(BeIdenticalTo(first))

		secrets = []*corev1.Secret{registrationSecret("a", "2", nil)}
		r, err := reg.lookup(context.Background(), "aws")
		Expect(err).NotTo(HaveOccurred())
		Expect(r.resourceVersion).To(Equal("2"))
	})

	It("parses again when the Secret was replaced under the same name and resourceVersion", func() {
		first := registrationSecret("a", "1", nil)
		first.UID = "uid-1"
		secrets = []*corev1.Secret{first}
		r1, err := reg.lookup(context.Background(), "aws")
		Expect(err).NotTo(HaveOccurred())

		replaced := registrationSecret("a", "1", func(d map[string][]byte) { d[sdkreg.KeyEndpoint] = []byte("https://other.vela-system.svc:9443") })
		replaced.UID = "uid-2"
		secrets = []*corev1.Secret{replaced}
		r2, err := reg.lookup(context.Background(), "aws")
		Expect(err).NotTo(HaveOccurred())
		Expect(r2).NotTo(BeIdenticalTo(r1))
		Expect(r2.endpoint).To(Equal("https://other.vela-system.svc:9443"))
	})

	It("keeps its own copy of the CA", func() {
		s := registrationSecret("a", "1", nil)
		secrets = []*corev1.Secret{s}
		r, err := reg.lookup(context.Background(), "aws")
		Expect(err).NotTo(HaveOccurred())

		s.Data[sdkreg.KeyCA][0] = 'X'

		Expect(r.ca).To(Equal([]byte("-----BEGIN CERTIFICATE-----\n")))
	})

	It("keeps the newer registration when a lookup that listed an older one finishes last", func() {
		older, newer := registrationSecret("a", "1", nil), registrationSecret("a", "2", nil)
		hold, listing := make(chan struct{}), make(chan struct{}, 1)
		var calls atomic.Int32
		reg = newRegistry(func(context.Context, string) ([]*corev1.Secret, error) {
			if calls.Add(1) == 1 {
				listing <- struct{}{}
				<-hold
				return []*corev1.Secret{older}, nil
			}
			return []*corev1.Secret{newer}, nil
		})
		slow := make(chan *registration, 1)
		go func() {
			defer GinkgoRecover()
			r, err := reg.lookup(context.Background(), "aws")
			Expect(err).NotTo(HaveOccurred())
			slow <- r
		}()
		Eventually(listing).Should(Receive())
		fresh, err := reg.lookup(context.Background(), "aws")
		Expect(err).NotTo(HaveOccurred())

		close(hold)
		var stale *registration
		Eventually(slow).Should(Receive(&stale))
		Expect(stale.resourceVersion).To(Equal("1"))

		again, err := reg.lookup(context.Background(), "aws")
		Expect(err).NotTo(HaveOccurred())
		Expect(again).To(BeIdenticalTo(fresh))
	})

	Context("after a successful lookup", func() {
		BeforeEach(func() {
			secrets = []*corev1.Secret{registrationSecret("a", "1", nil)}
			_, err := reg.lookup(context.Background(), "aws")
			Expect(err).NotTo(HaveOccurred())
		})

		It("maps a lister error to ProviderUnavailable", func() {
			listErr = errors.New("informer not synced")
			expectError(ReasonProviderUnavailable, "informer not synced")
		})

		It("refuses a second registration", func() {
			secrets = append(secrets, registrationSecret("b", "1", nil))
			expectError(ReasonProviderNotRegistered, "a, b")
		})
	})

	It("refuses a registration without the protocolVersions key as incompatible", func() {
		secrets = []*corev1.Secret{registrationSecret("a", "1", func(d map[string][]byte) { delete(d, sdkreg.KeyProtocolVersions) })}
		expectError(ReasonProviderIncompatible, "v1alpha1")
	})

	It("parses again when the Secret name changes with the same resourceVersion", func() {
		secrets = []*corev1.Secret{registrationSecret("a", "1", nil)}
		first, err := reg.lookup(context.Background(), "aws")
		Expect(err).NotTo(HaveOccurred())

		secrets = []*corev1.Secret{registrationSecret("b", "1", nil)}
		second, err := reg.lookup(context.Background(), "aws")
		Expect(err).NotTo(HaveOccurred())
		Expect(second.validator).NotTo(BeIdenticalTo(first.validator))
		Expect(second.secretName).To(Equal("b"))
	})
})
