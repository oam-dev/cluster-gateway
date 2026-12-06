package servingcert

import (
	"bytes"
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

const (
	secretNamespace = "open-cluster-management-credentials"
	secretName      = "cluster-gateway-tls"
)

var (
	gatewayService = Service{Namespace: "vela-system", Name: "gateway-service"}
	secretKey      = types.NamespacedName{Namespace: secretNamespace, Name: secretName}
	secretsGroup   = schema.GroupResource{Resource: "secrets"}
)

func secretWith(data map[string][]byte) *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: secretNamespace, Name: secretName}, Data: data}
}

// noCreate fails every Create: the gateway's RBAC has no create on Secrets.
func noCreate(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.CreateOption) error {
	return apierrors.NewForbidden(secretsGroup, obj.GetName(), nil)
}

func storedSecret(c client.Client) *corev1.Secret {
	GinkgoHelper()
	secret := &corev1.Secret{}
	Expect(c.Get(context.Background(), secretKey, secret)).To(Succeed())
	return secret
}

// expectNoPrivateKey fails if text holds a PEM private key or the body of any key in keys.
func expectNoPrivateKey(text string, keys ...[]byte) {
	GinkgoHelper()
	Expect(text).NotTo(ContainSubstring("PRIVATE KEY"))
	for _, key := range keys {
		for _, line := range bytes.Split(key, []byte("\n")) {
			if len(line) > 20 && !bytes.HasPrefix(line, []byte("-----")) {
				Expect(text).NotTo(ContainSubstring(string(line)), "a private key line leaked")
			}
		}
	}
}

var _ = Describe("EnsureSecret without create permission on Secrets", func() {
	var ctx context.Context
	BeforeEach(func() { ctx = context.Background() })

	It("fills a Secret that exists and is empty, with an update", func() {
		c := interceptor.NewClient(fake.NewClientBuilder().WithObjects(secretWith(nil)).Build(), interceptor.Funcs{Create: noCreate})

		res, err := EnsureSecret(ctx, c, secretNamespace, secretName, gatewayService)

		Expect(err).NotTo(HaveOccurred())
		data := storedSecret(c).Data
		Expect(Check(data, gatewayService.RequiredHosts(), time.Now().Add(RenewBefore))).To(Succeed())
		Expect(res.CABundle).To(Equal(data[CAKey]))
		Expect(res.Cert).To(Equal(data[CertKey]))
	})

	It("tells the operator what to do when the Secret does not exist", func() {
		c := interceptor.NewClient(fake.NewClientBuilder().Build(), interceptor.Funcs{Create: noCreate})

		_, err := EnsureSecret(ctx, c, secretNamespace, secretName, gatewayService)

		Expect(err).To(MatchError(ContainSubstring("secret %s/%s does not exist and cluster-gateway may not create it", secretNamespace, secretName)))
		Expect(err).To(MatchError(ContainSubstring("tls.autoGenerateCert")))
		Expect(err).To(MatchError(ContainSubstring("--cluster-gateway-tls-secret")))
	})

	It("reuses a valid certificate from an older install and keeps its CA, without writing", func() {
		now := time.Now()
		old, err := Generate(gatewayService.Hosts(), now.Add(-time.Hour), now.Add(ServingValidity))
		Expect(err).NotTo(HaveOccurred())
		writes := 0
		c := interceptor.NewClient(fake.NewClientBuilder().WithObjects(secretWith(old)).Build(), interceptor.Funcs{
			Create: noCreate,
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				writes++
				return c.Update(ctx, obj, opts...)
			},
		})

		res, err := EnsureSecret(ctx, c, secretNamespace, secretName, gatewayService)

		Expect(err).NotTo(HaveOccurred())
		Expect(writes).To(BeZero())
		Expect(res.CABundle).To(Equal(old[CAKey]))
		Expect(res.Cert).To(Equal(old[CertKey]))
		Expect(storedSecret(c).Data).To(Equal(old))
	})

	It("replaces garbage with a new CA and certificate, with an update", func() {
		garbage := map[string][]byte{CAKey: []byte("not a CA"), CertKey: []byte("not a cert"), KeyKey: []byte("not a key"), PreviousCAKey: []byte("junk")}
		c := interceptor.NewClient(fake.NewClientBuilder().WithObjects(secretWith(garbage)).Build(), interceptor.Funcs{Create: noCreate})

		_, err := EnsureSecret(ctx, c, secretNamespace, secretName, gatewayService)

		Expect(err).NotTo(HaveOccurred())
		data := storedSecret(c).Data
		Expect(Check(data, gatewayService.RequiredHosts(), time.Now().Add(RenewBefore))).To(Succeed())
		Expect(data[CAKey]).NotTo(Equal(garbage[CAKey]))
		Expect(data).NotTo(HaveKey(PreviousCAKey))
	})

	It("lets one of two replicas win when both fill the Secret at once; the other adopts its CA", func() {
		base := fake.NewClientBuilder().WithObjects(secretWith(nil)).Build()
		var winner *Result
		loser := interceptor.NewClient(base, interceptor.Funcs{
			Create: noCreate,
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if winner == nil {
					var err error
					winner, err = EnsureSecret(ctx, c, secretNamespace, secretName, gatewayService)
					Expect(err).NotTo(HaveOccurred())
				}
				return c.Update(ctx, obj, opts...)
			},
		})

		res, err := EnsureSecret(ctx, loser, secretNamespace, secretName, gatewayService)

		Expect(err).NotTo(HaveOccurred())
		Expect(winner).NotTo(BeNil())
		Expect(res.CABundle).To(Equal(winner.CABundle))
		Expect(res.Cert).To(Equal(winner.Cert))
		Expect(storedSecret(base).Data[CAKey]).To(Equal(winner.CABundle))
	})

	It("keeps the private key out of the error when the Secret cannot be written", func() {
		now := time.Now()
		old, err := Generate(gatewayService.Hosts(), now.Add(-time.Hour), now.Add(time.Hour))
		Expect(err).NotTo(HaveOccurred())
		c := interceptor.NewClient(fake.NewClientBuilder().WithObjects(secretWith(old)).Build(), interceptor.Funcs{
			Update: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.UpdateOption) error {
				return apierrors.NewForbidden(secretsGroup, obj.GetName(), nil)
			},
		})

		_, err = EnsureSecret(ctx, c, secretNamespace, secretName, gatewayService)

		Expect(err).To(HaveOccurred())
		expectNoPrivateKey(err.Error(), old[KeyKey], old[CAKeyKey])
	})

	It("keeps the CA and issues a new certificate when the Secret holds one for another Service", func() {
		now := time.Now()
		elsewhere := Service{Namespace: "other-namespace", Name: gatewayService.Name}
		old, err := Generate(elsewhere.Hosts(), now.Add(-time.Hour), now.Add(ServingValidity))
		Expect(err).NotTo(HaveOccurred())
		writes := 0
		c := interceptor.NewClient(fake.NewClientBuilder().WithObjects(secretWith(old)).Build(), interceptor.Funcs{
			Create: noCreate,
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				writes++
				return c.Update(ctx, obj, opts...)
			},
		})

		res, err := EnsureSecret(ctx, c, secretNamespace, secretName, gatewayService)

		Expect(err).NotTo(HaveOccurred())
		Expect(writes).To(Equal(1))
		data := storedSecret(c).Data
		Expect(data[CAKey]).To(Equal(old[CAKey]))
		Expect(data[CertKey]).NotTo(Equal(old[CertKey]))
		Expect(res.Cert).To(Equal(data[CertKey]))
		Expect(Check(data, []string{"gateway-service", "gateway-service.vela-system.svc"}, now.Add(RenewBefore))).To(Succeed())
	})

	It("replaces a CA that has already expired, without keeping it as the previous CA", func() {
		now := time.Now()
		expired, err := Generate(gatewayService.Hosts(), now.Add(-2*ServingValidity), now.Add(-time.Hour))
		Expect(err).NotTo(HaveOccurred())
		older, err := Generate(gatewayService.Hosts(), now.Add(-time.Hour), now.Add(time.Hour))
		Expect(err).NotTo(HaveOccurred())
		expired[PreviousCAKey] = older[CAKey]
		stale := secretWith(expired)
		stale.Annotations = map[string]string{PreviousCAUntilAnnotation: now.Add(time.Hour).Format(time.RFC3339)}
		c := interceptor.NewClient(fake.NewClientBuilder().WithObjects(stale).Build(), interceptor.Funcs{Create: noCreate})

		res, err := EnsureSecret(ctx, c, secretNamespace, secretName, gatewayService)

		Expect(err).NotTo(HaveOccurred())
		stored := storedSecret(c)
		Expect(stored.Data[CAKey]).NotTo(Equal(expired[CAKey]))
		Expect(stored.Data).NotTo(HaveKey(PreviousCAKey))
		Expect(stored.Annotations).NotTo(HaveKey(PreviousCAUntilAnnotation))
		Expect(res.CABundle).To(Equal(stored.Data[CAKey]))
		Expect(Check(stored.Data, gatewayService.RequiredHosts(), now.Add(RenewBefore))).To(Succeed())
	})

	It("trusts only the current CA once the overlap with the previous CA has ended", func() {
		now := time.Now()
		current, err := Generate(gatewayService.Hosts(), now.Add(-time.Hour), now.Add(ServingValidity))
		Expect(err).NotTo(HaveOccurred())
		previous, err := Generate(gatewayService.Hosts(), now.Add(-time.Hour), now.Add(ServingValidity))
		Expect(err).NotTo(HaveOccurred())
		current[PreviousCAKey] = previous[CAKey]
		ended := secretWith(current)
		ended.Annotations = map[string]string{PreviousCAUntilAnnotation: now.Add(-time.Minute).Format(time.RFC3339)}
		c := interceptor.NewClient(fake.NewClientBuilder().WithObjects(ended).Build(), interceptor.Funcs{Create: noCreate})

		res, err := EnsureSecret(ctx, c, secretNamespace, secretName, gatewayService)

		Expect(err).NotTo(HaveOccurred())
		Expect(res.CABundle).To(Equal(current[CAKey]))
	})
})
