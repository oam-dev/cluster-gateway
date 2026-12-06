package servingcert

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	genericoptions "k8s.io/apiserver/pkg/server/options"
	"k8s.io/klog/v2"
	apiregistrationv1 "k8s.io/kube-aggregator/pkg/apis/apiregistration/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

var _ = Describe("Startup", func() {
	// noWait retries without sleeping.
	noWait := wait.Backoff{Steps: 5}

	var (
		ctx     context.Context
		o       *genericoptions.RecommendedOptions
		certDir string
		logs    *bytes.Buffer
	)

	BeforeEach(func() {
		ctx = context.Background()
		o = genericoptions.NewRecommendedOptions("", nil)
		certDir = GinkgoT().TempDir()
		DeferCleanup(func() { reconcilerHook = nil })

		logs = &bytes.Buffer{}
		klog.LogToStderr(false)
		klog.SetOutput(logs)
		DeferCleanup(func() {
			klog.Flush()
			klog.SetOutput(os.Stderr)
			klog.LogToStderr(true)
		})
	})

	apiService := func() *apiregistrationv1.APIService {
		return &apiregistrationv1.APIService{
			ObjectMeta: metav1.ObjectMeta{Name: DefaultAPIServiceName},
			Spec: apiregistrationv1.APIServiceSpec{
				Service:               &apiregistrationv1.ServiceReference{Namespace: gatewayService.Namespace, Name: gatewayService.Name},
				InsecureSkipTLSVerify: true,
			},
		}
	}

	newClient := func(funcs interceptor.Funcs, objs ...client.Object) client.Client {
		return interceptor.NewClient(fake.NewClientBuilder().WithScheme(buildSchemeOrDie()).WithObjects(objs...).Build(), funcs)
	}

	run := func(c client.Client) error {
		svc := gatewayService
		return startup(ctx, o, c, noWait, secretNamespace, secretName, &svc, certDir)
	}

	expectServing := func(c client.Client) {
		GinkgoHelper()
		secret := storedSecret(c)
		Expect(o.SecureServing.ServerCert.CertKey.CertFile).To(Equal(filepath.Join(certDir, CertKey)))
		Expect(o.SecureServing.ServerCert.CertKey.KeyFile).To(Equal(filepath.Join(certDir, KeyKey)))
		Expect(os.ReadFile(o.SecureServing.ServerCert.CertKey.CertFile)).To(Equal(secret.Data[CertKey]))
		Expect(os.ReadFile(o.SecureServing.ServerCert.CertKey.KeyFile)).To(Equal(secret.Data[KeyKey]))
		Expect(reconcilerHook).NotTo(BeNil())
		klog.Flush()
		expectNoPrivateKey(logs.String(), secret.Data[KeyKey], secret.Data[CAKeyKey])
	}

	It("writes the certificate files and sets the APIService caBundle", func() {
		c := newClient(interceptor.Funcs{Create: noCreate}, secretWith(nil), apiService())

		Expect(run(c)).To(Succeed())

		expectServing(c)
		updated := &apiregistrationv1.APIService{}
		Expect(c.Get(ctx, types.NamespacedName{Name: DefaultAPIServiceName}, updated)).To(Succeed())
		Expect(updated.Spec.CABundle).To(Equal(storedSecret(c).Data[CAKey]))
		Expect(updated.Spec.InsecureSkipTLSVerify).To(BeFalse())
	})

	DescribeTable("sets the caBundle of an APIService rendered verified, with no caBundle yet",
		func(caBundle []byte) {
			rendered := apiService()
			rendered.Spec.InsecureSkipTLSVerify = false
			rendered.Spec.CABundle = caBundle
			c := newClient(interceptor.Funcs{Create: noCreate}, secretWith(nil), rendered)

			Expect(run(c)).To(Succeed())

			updated := &apiregistrationv1.APIService{}
			Expect(c.Get(ctx, types.NamespacedName{Name: DefaultAPIServiceName}, updated)).To(Succeed())
			Expect(updated.Spec.CABundle).To(Equal(storedSecret(c).Data[CAKey]))
			Expect(updated.Spec.InsecureSkipTLSVerify).To(BeFalse())
		},
		Entry("field absent", nil),
		Entry("field empty", []byte{}),
	)

	It("keeps trusting the CA in the APIService for the overlap when the Secret lost its CA", func() {
		now := time.Now()
		old, err := Generate(gatewayService.Hosts(), now.Add(-time.Hour), now.Add(ServingValidity))
		Expect(err).NotTo(HaveOccurred())
		live := apiService()
		live.Spec.InsecureSkipTLSVerify = false
		live.Spec.CABundle = old[CAKey]
		c := newClient(interceptor.Funcs{Create: noCreate}, secretWith(nil), live)

		Expect(run(c)).To(Succeed())

		stored := storedSecret(c)
		Expect(stored.Data[CAKey]).NotTo(Equal(old[CAKey]))
		Expect(stored.Data[PreviousCAKey]).To(Equal(old[CAKey]))
		Expect(stored.Annotations).To(HaveKey(PreviousCAUntilAnnotation))
		updated := &apiregistrationv1.APIService{}
		Expect(c.Get(ctx, types.NamespacedName{Name: DefaultAPIServiceName}, updated)).To(Succeed())
		Expect(Covers(updated.Spec.CABundle, old[CAKey])).To(BeTrue())
		Expect(Covers(updated.Spec.CABundle, stored.Data[CAKey])).To(BeTrue())
	})

	It("says once, at the default level, that it leaves an APIService managed by cert-manager alone", func() {
		certManagerSkipLogged.Store(false)
		managed := apiService()
		managed.Annotations = map[string]string{CertManagerInjectCAAnnotation: "vela-system/gateway-cert"}
		c := newClient(interceptor.Funcs{Create: noCreate}, secretWith(nil), managed)

		Expect(reconcileAPIService(ctx, c, DefaultAPIServiceName, []byte("ca"), gatewayService)).To(Succeed())
		Expect(reconcileAPIService(ctx, c, DefaultAPIServiceName, []byte("ca"), gatewayService)).To(Succeed())

		klog.Flush()
		Expect(strings.Count(logs.String(), "managed by cert-manager")).To(Equal(1))
	})

	It("retries a Secret failure and serves once it clears", func() {
		failures := 3
		c := newClient(interceptor.Funcs{
			Create: noCreate,
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, isSecret := obj.(*corev1.Secret); isSecret && failures > 0 {
					failures--
					return apierrors.NewServiceUnavailable("etcd is restarting")
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}, secretWith(nil), apiService())

		Expect(run(c)).To(Succeed())

		Expect(failures).To(BeZero())
		expectServing(c)
	})

	It("fails after the bounded retries when the Secret cannot be read, and serves nothing", func() {
		attempts := 0
		c := newClient(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, isSecret := obj.(*corev1.Secret); isSecret {
					attempts++
					return apierrors.NewServiceUnavailable("etcd is down")
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}, secretWith(nil), apiService())

		Expect(run(c)).To(MatchError(ContainSubstring("etcd is down")))

		Expect(attempts).To(Equal(noWait.Steps))
		Expect(o.SecureServing.ServerCert.CertKey.CertFile).To(BeEmpty())
		Expect(reconcilerHook).To(BeNil())
		Expect(os.ReadDir(certDir)).To(BeEmpty())
	})

	It("fails with the operator's instructions when the Secret does not exist", func() {
		c := newClient(interceptor.Funcs{Create: noCreate}, apiService())

		Expect(run(c)).To(MatchError(ContainSubstring("does not exist and cluster-gateway may not create it")))
	})

	DescribeTable("serves anyway when the APIService cannot be read or patched, and leaves it to the background loop",
		func(funcs interceptor.Funcs) {
			funcs.Create = noCreate
			c := newClient(funcs, secretWith(nil), apiService())

			Expect(run(c)).To(Succeed())

			expectServing(c)
			Expect(logs.String()).To(ContainSubstring("APIService"))
		},
		Entry("forbidden read", interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, isAPIService := obj.(*apiregistrationv1.APIService); isAPIService {
					return apierrors.NewForbidden(schema.GroupResource{Group: "apiregistration.k8s.io", Resource: "apiservices"}, key.Name, nil)
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}),
		Entry("failed update", interceptor.Funcs{
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if _, isAPIService := obj.(*apiregistrationv1.APIService); isAPIService {
					return apierrors.NewServiceUnavailable("apiserver is restarting")
				}
				return c.Update(ctx, obj, opts...)
			},
		}),
	)
})

var _ = Describe("Background reconciler", func() {
	It("writes the certificate files even when the APIService cannot be read", func() {
		forbidden := func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, isAPIService := obj.(*apiregistrationv1.APIService); isAPIService {
				return apierrors.NewForbidden(schema.GroupResource{Group: "apiregistration.k8s.io", Resource: "apiservices"}, key.Name, nil)
			}
			return c.Get(ctx, key, obj, opts...)
		}
		c := interceptor.NewClient(fake.NewClientBuilder().WithScheme(buildSchemeOrDie()).WithObjects(secretWith(nil)).Build(),
			interceptor.Funcs{Create: noCreate, Get: forbidden})
		ctx, cancel := context.WithCancel(context.Background())
		certDir := GinkgoT().TempDir()
		svc := gatewayService
		done := make(chan struct{})
		DeferCleanup(func() {
			cancel()
			Eventually(done).Should(BeClosed())
		})

		go func() {
			defer close(done)
			StartBackgroundReconciler(ctx, c, secretNamespace, secretName, &svc, DefaultAPIServiceName, certDir, 10*time.Millisecond)
		}()

		Eventually(func(g Gomega) {
			written, err := os.ReadFile(filepath.Join(certDir, CertKey))
			g.Expect(err).NotTo(HaveOccurred())
			secret := &corev1.Secret{}
			g.Expect(c.Get(ctx, secretKey, secret)).To(Succeed())
			g.Expect(written).To(Equal(secret.Data[CertKey]))
		}).Should(Succeed())
	})

	It("keeps serving the old certificate after a CA change until the APIService trusts the new CA", func() {
		now := time.Now()
		old, err := Generate(gatewayService.Hosts(), now.Add(-time.Hour), now.Add(2*time.Hour))
		Expect(err).NotTo(HaveOccurred())
		apiService := &apiregistrationv1.APIService{
			ObjectMeta: metav1.ObjectMeta{Name: DefaultAPIServiceName},
			Spec: apiregistrationv1.APIServiceSpec{
				Service:  &apiregistrationv1.ServiceReference{Namespace: gatewayService.Namespace, Name: gatewayService.Name},
				CABundle: old[CAKey],
			},
		}
		var attempts atomic.Int32
		var apiServerDown atomic.Bool
		apiServerDown.Store(true)
		c := interceptor.NewClient(fake.NewClientBuilder().WithScheme(buildSchemeOrDie()).WithObjects(secretWith(old), apiService).Build(),
			interceptor.Funcs{
				Create: noCreate,
				Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					if _, isAPIService := obj.(*apiregistrationv1.APIService); isAPIService {
						attempts.Add(1)
						if apiServerDown.Load() {
							return apierrors.NewServiceUnavailable("apiserver is restarting")
						}
					}
					return c.Update(ctx, obj, opts...)
				},
			})
		certDir := GinkgoT().TempDir()
		certFile := filepath.Join(certDir, CertKey)
		Expect(os.WriteFile(certFile, old[CertKey], 0o600)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(certDir, KeyKey), old[KeyKey], 0o600)).To(Succeed())
		ctx, cancel := context.WithCancel(context.Background())
		svc := gatewayService
		done := make(chan struct{})
		DeferCleanup(func() {
			cancel()
			Eventually(done).Should(BeClosed())
		})

		go func() {
			defer close(done)
			StartBackgroundReconciler(ctx, c, secretNamespace, secretName, &svc, DefaultAPIServiceName, certDir, 10*time.Millisecond)
		}()

		Eventually(attempts.Load).Should(BeNumerically(">=", 3))
		Expect(storedSecret(c).Data[CAKey]).NotTo(Equal(old[CAKey]))
		Expect(os.ReadFile(certFile)).To(Equal(old[CertKey]))

		apiServerDown.Store(false)
		Eventually(func(g Gomega) {
			written, err := os.ReadFile(certFile)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(written).To(Equal(storedSecret(c).Data[CertKey]))
		}).Should(Succeed())
	})
})
