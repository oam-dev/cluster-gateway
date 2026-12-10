package servingcert

import (
	"context"
	"errors"
	"sync"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/util/cert"
	apiregistrationv1 "k8s.io/kube-aggregator/pkg/apis/apiregistration/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

var _ = Describe("Switching an insecure APIService to verified TLS", func() {
	const ns = "gateway-system"
	var (
		ctx    = context.Background()
		svc    = &Service{Namespace: ns, Name: "gateway-service"}
		deploy = types.NamespacedName{Namespace: ns, Name: "gateway-deployment"}
		scheme *runtime.Scheme
	)

	BeforeEach(func() {
		scheme = runtime.NewScheme()
		Expect(clientgoscheme.AddToScheme(scheme)).To(Succeed())
		Expect(apiregistrationv1.AddToScheme(scheme)).To(Succeed())
		prev := rolloutDeployment.Load()
		DeferCleanup(func() { SetRolloutDeployment(prev) })
		SetRolloutDeployment(&deploy)
	})

	apiService := func(insecure bool, caBundle []byte) *apiregistrationv1.APIService {
		return &apiregistrationv1.APIService{
			ObjectMeta: metav1.ObjectMeta{Name: DefaultAPIServiceName},
			Spec: apiregistrationv1.APIServiceSpec{
				Service:               &apiregistrationv1.ServiceReference{Namespace: ns, Name: "gateway-service"},
				InsecureSkipTLSVerify: insecure,
				CABundle:              caBundle,
			},
		}
	}
	// deployment builds the gateway Deployment with a rollout state.
	deployment := func(want, replicas, updated, available int32, generation, observed int64) *appsv1.Deployment {
		return &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: deploy.Name, Generation: generation},
			Spec:       appsv1.DeploymentSpec{Replicas: ptr.To(want)},
			Status: appsv1.DeploymentStatus{
				ObservedGeneration: observed, Replicas: replicas, UpdatedReplicas: updated, AvailableReplicas: available,
			},
		}
	}
	newClient := func(objs ...client.Object) client.Client {
		return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
	}
	live := func(c client.Client) *apiregistrationv1.APIService {
		GinkgoHelper()
		a := &apiregistrationv1.APIService{}
		Expect(c.Get(ctx, types.NamespacedName{Name: DefaultAPIServiceName}, a)).To(Succeed())
		return a
	}

	DescribeTable("stays in insecure TLS mode while the rollout is not complete",
		func(d *appsv1.Deployment) {
			objs := []client.Object{apiService(true, nil)}
			if d != nil {
				objs = append(objs, d)
			}
			c := newClient(objs...)

			_, err := EnsureClusterGatewayTLS(ctx, c, ns, "cluster-gateway-tls", svc, "")

			Expect(err).NotTo(HaveOccurred(), "waiting is not an error")
			Expect(live(c).Spec.InsecureSkipTLSVerify).To(BeTrue())
			Expect(live(c).Spec.CABundle).To(BeEmpty())
		},
		Entry("new pods not all updated", deployment(2, 2, 1, 2, 3, 3)),
		Entry("pods of the previous release still running", deployment(2, 3, 2, 2, 3, 3)),
		Entry("new pods not all available", deployment(2, 2, 2, 1, 3, 3)),
		Entry("the controller has not seen the new generation", deployment(2, 2, 2, 2, 4, 3)),
		Entry("the Deployment cannot be read", nil),
	)

	DescribeTable("tells a misconfiguration, which is logged as an error, from a wait that fixes itself",
		func(c func() client.Client, misconfigured bool, reason string) {
			done, got, err := rolloutComplete(ctx, c(), deploy)
			Expect(done).To(BeFalse())
			Expect(err != nil).To(Equal(misconfigured))
			Expect(got).To(ContainSubstring(reason))
		},
		Entry("a Deployment that does not exist", func() client.Client { return newClient() }, true,
			"Deployment gateway-system/gateway-deployment does not exist: check --cluster-gateway-deployment"),
		Entry("no get on the Deployment", func() client.Client {
			return interceptor.NewClient(fake.NewClientBuilder().WithScheme(scheme).Build(), interceptor.Funcs{Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
				return apierrors.NewForbidden(schema.GroupResource{Group: "apps", Resource: "deployments"}, "gateway-deployment", errors.New("no RBAC"))
			}})
		}, true, "the gateway may not get Deployment gateway-system/gateway-deployment: grant get on it"),
		Entry("a timeout, which is retried", func() client.Client {
			return interceptor.NewClient(fake.NewClientBuilder().WithScheme(scheme).Build(), interceptor.Funcs{Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
				return apierrors.NewTimeoutError("slow", 1)
			}})
		}, false, "cannot read Deployment gateway-system/gateway-deployment"),
		Entry("a rollout in progress", func() client.Client { return newClient(deployment(2, 2, 1, 2, 3, 3)) }, false,
			"1 of 2 replicas updated"),
	)

	It("writes the caBundle and switches to verified TLS in one update once the rollout is complete", func() {
		c := newClient(apiService(true, nil), deployment(2, 2, 2, 2, 3, 3))

		res, err := EnsureClusterGatewayTLS(ctx, c, ns, "cluster-gateway-tls", svc, "")

		Expect(err).NotTo(HaveOccurred())
		a := live(c)
		Expect(a.Spec.InsecureSkipTLSVerify).To(BeFalse())
		Expect(a.Spec.CABundle).To(Equal(res.CABundle))
		// Every serving pod chains to a CA in the bundle: the pods serve res.Cert.
		served, err := cert.ParseCertsPEM(res.Cert)
		Expect(err).NotTo(HaveOccurred())
		Expect(Covers(a.Spec.CABundle, res.CA)).To(BeTrue())
		cas, err := cert.ParseCertsPEM(res.CA)
		Expect(err).NotTo(HaveOccurred())
		Expect(served[0].CheckSignatureFrom(cas[0])).To(Succeed())
	})

	It("switches a Deployment scaled to zero, which has no pod serving anything", func() {
		c := newClient(apiService(true, nil), deployment(0, 0, 0, 0, 2, 2))

		_, err := EnsureClusterGatewayTLS(ctx, c, ns, "cluster-gateway-tls", svc, "")

		Expect(err).NotTo(HaveOccurred())
		Expect(live(c).Spec.InsecureSkipTLSVerify).To(BeFalse())
	})

	It("lets two replicas race to switch, with one result and no error", func() {
		c := newClient(apiService(true, nil), deployment(2, 2, 2, 2, 3, 3))

		var wg sync.WaitGroup
		errs := make([]error, 2)
		bundles := make([][]byte, 2)
		for i := range 2 {
			wg.Add(1)
			go func() {
				defer GinkgoRecover()
				defer wg.Done()
				res, err := EnsureClusterGatewayTLS(ctx, c, ns, "cluster-gateway-tls", svc, "")
				errs[i] = err
				if res != nil {
					bundles[i] = res.CABundle
				}
			}()
		}
		wg.Wait()

		Expect(errs).To(HaveEach(BeNil()))
		a := live(c)
		Expect(a.Spec.InsecureSkipTLSVerify).To(BeFalse())
		Expect(bundles[0]).To(Equal(bundles[1]), "both replicas read the same Secret")
		Expect(a.Spec.CABundle).To(Equal(bundles[0]))
	})

	It("does not look at the Deployment once the APIService verifies TLS, so a CA change still goes through", func() {
		c := newClient(apiService(false, nil)) // no Deployment: reading it would fail

		res, err := EnsureClusterGatewayTLS(ctx, c, ns, "cluster-gateway-tls", svc, "")

		Expect(err).NotTo(HaveOccurred())
		Expect(live(c).Spec.CABundle).To(Equal(res.CABundle))
	})

	It("switches at once without --cluster-gateway-deployment, as before", func() {
		SetRolloutDeployment(nil)
		c := newClient(apiService(true, nil))

		_, err := EnsureClusterGatewayTLS(ctx, c, ns, "cluster-gateway-tls", svc, "")

		Expect(err).NotTo(HaveOccurred())
		Expect(live(c).Spec.InsecureSkipTLSVerify).To(BeFalse())
	})

	It("waits across restarts: the decision reads only the cluster, so a new process sees the same state", func() {
		c := newClient(apiService(true, nil), deployment(2, 3, 1, 2, 3, 3))
		_, err := EnsureClusterGatewayTLS(ctx, c, ns, "cluster-gateway-tls", svc, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(live(c).Spec.InsecureSkipTLSVerify).To(BeTrue())

		// A restarted gateway: nothing kept in memory but the flag, and the rollout has finished meanwhile.
		SetRolloutDeployment(&deploy)
		d := &appsv1.Deployment{}
		Expect(c.Get(ctx, deploy, d)).To(Succeed())
		d.Status = appsv1.DeploymentStatus{ObservedGeneration: 3, Replicas: 2, UpdatedReplicas: 2, AvailableReplicas: 2}
		Expect(c.Status().Update(ctx, d)).To(Succeed())

		_, err = EnsureClusterGatewayTLS(ctx, c, ns, "cluster-gateway-tls", svc, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(live(c).Spec.InsecureSkipTLSVerify).To(BeFalse())
	})
})
