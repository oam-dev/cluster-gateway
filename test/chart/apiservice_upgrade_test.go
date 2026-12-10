package chart_test

import (
	"context"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	apiregistrationv1 "k8s.io/kube-aggregator/pkg/apis/apiregistration/v1"
	aggregator "k8s.io/kube-aggregator/pkg/client/clientset_generated/clientset"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// These specs render against a real API server (envtest) with --dry-run=server, so that the chart's lookup of
// the live APIService sees what an upgrade sees.
var _ = Describe("APIService TLS mode on upgrade", Ordered, func() {
	const apiServiceName = "v1alpha1.cluster.core.oam.dev"
	var (
		env        *envtest.Environment
		kubeconfig string
		client     aggregator.Interface
	)

	BeforeAll(func() {
		Expect(os.Getenv("KUBEBUILDER_ASSETS")).NotTo(BeEmpty(),
			"these specs need the envtest binaries: set KUBEBUILDER_ASSETS (setup-envtest use --print path)")
		env = &envtest.Environment{}
		cfg, err := env.Start()
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(env.Stop)
		client, err = aggregator.NewForConfig(cfg)
		Expect(err).NotTo(HaveOccurred())

		kc := clientcmdapi.NewConfig()
		kc.Clusters["envtest"] = &clientcmdapi.Cluster{Server: cfg.Host, CertificateAuthorityData: cfg.CAData}
		kc.AuthInfos["envtest"] = &clientcmdapi.AuthInfo{ClientCertificateData: cfg.CertData, ClientKeyData: cfg.KeyData}
		kc.Contexts["envtest"] = &clientcmdapi.Context{Cluster: "envtest", AuthInfo: "envtest"}
		kc.CurrentContext = "envtest"
		kubeconfig = filepath.Join(GinkgoT().TempDir(), "kubeconfig")
		Expect(clientcmd.WriteToFile(*kc, kubeconfig)).To(Succeed())
	})

	// setLive makes the live APIService look like the previous release left it, or removes it (nil).
	setLive := func(spec *apiregistrationv1.APIServiceSpec) {
		GinkgoHelper()
		ctx := context.Background()
		_ = client.ApiregistrationV1().APIServices().Delete(ctx, apiServiceName, metav1.DeleteOptions{})
		Eventually(func() bool {
			_, err := client.ApiregistrationV1().APIServices().Get(ctx, apiServiceName, metav1.GetOptions{})
			return err != nil
		}).Should(BeTrue())
		if spec == nil {
			return
		}
		_, err := client.ApiregistrationV1().APIServices().Create(ctx, &apiregistrationv1.APIService{
			// Owned by the release, as the previous chart version left it, so the upgrade may adopt it.
			ObjectMeta: metav1.ObjectMeta{Name: apiServiceName,
				Labels:      map[string]string{"app.kubernetes.io/managed-by": "Helm"},
				Annotations: map[string]string{"meta.helm.sh/release-name": "gateway", "meta.helm.sh/release-namespace": "gateway-system"},
			}, Spec: *spec,
		}, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
	}
	base := func() apiregistrationv1.APIServiceSpec {
		return apiregistrationv1.APIServiceSpec{
			Group: "cluster.core.oam.dev", Version: "v1alpha1", GroupPriorityMinimum: 2000, VersionPriority: 10,
			Service: &apiregistrationv1.ServiceReference{Namespace: "gateway-system", Name: "gateway-service"},
		}
	}
	apiService := func(extra ...string) map[string]any {
		GinkgoHelper()
		objs := renderWith("gateway-system", "", append([]string{"--dry-run=server", "--kubeconfig", kubeconfig}, extra...)...)
		found := find(objs, "APIService", apiServiceName)
		Expect(found).To(HaveLen(1))
		spec, _, _ := unstructured.NestedMap(found[0].Object, "spec")
		return spec
	}

	It("keeps insecure TLS on an upgrade from a release that served a self-signed certificate", func() {
		spec := base()
		spec.InsecureSkipTLSVerify = true
		setLive(&spec)
		Expect(apiService()).To(HaveKeyWithValue("insecureSkipTLSVerify", true))
		Expect(apiService()).NotTo(HaveKey("caBundle"))
	})

	It("renders verified TLS on a fresh install, where no APIService exists", func() {
		setLive(nil)
		Expect(apiService()).To(HaveKeyWithValue("insecureSkipTLSVerify", false))
	})

	It("renders verified TLS when the gateway has already switched the APIService", func() {
		spec := base()
		spec.CABundle = []byte("-----BEGIN CERTIFICATE-----\nMA==\n-----END CERTIFICATE-----\n")
		setLive(&spec)
		Expect(apiService()).To(HaveKeyWithValue("insecureSkipTLSVerify", false))
		Expect(apiService()).NotTo(HaveKey("caBundle"), "the caBundle the gateway set is never rendered")
	})

	It("renders verified TLS without lookup (helm template, Argo CD), whatever is live", func() {
		spec := base()
		spec.InsecureSkipTLSVerify = true
		setLive(&spec)
		objs := render("gateway-system", "")
		s, _, _ := unstructured.NestedMap(find(objs, "APIService", apiServiceName)[0].Object, "spec")
		Expect(s).To(HaveKeyWithValue("insecureSkipTLSVerify", false))
	})

	It("passes the gateway its own Deployment and lets it read only that one", func() {
		objs := render("gateway-system", "")
		Expect(gatewayArgs(objs)).To(ContainElement("--cluster-gateway-deployment=gateway-system/gateway-deployment"))
		role := find(objs, "Role", "cluster-gateway-deployment-reader")
		Expect(role).To(HaveLen(1))
		rules, _, _ := unstructured.NestedSlice(role[0].Object, "rules")
		Expect(rules).To(ConsistOf(map[string]any{
			"apiGroups": []any{"apps"}, "resources": []any{"deployments"},
			"resourceNames": []any{"gateway-deployment"}, "verbs": []any{"get"},
		}))
		Expect(find(objs, "RoleBinding", "cluster-gateway-deployment-reader")).To(HaveLen(1))
	})

	It("renders neither the flag nor the Role with the serving cert mode off", func() {
		objs := render("gateway-system", "tls:\n  autoGenerateCert: false\n")
		for _, a := range gatewayArgs(objs) {
			Expect(a).NotTo(HavePrefix("--cluster-gateway-deployment"))
		}
		Expect(find(objs, "Role", "cluster-gateway-deployment-reader")).To(BeEmpty())
	})
})
