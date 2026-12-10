package chart_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	. "github.com/onsi/gomega/gstruct"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/intstr"
)

const (
	secretNamespace   = "open-cluster-management-credentials"
	servingCertRole   = "cluster-gateway-serving-cert"
	servingCertDir    = "/var/run/cluster-gateway/serving-cert"
	readerClusterRole = "open-cluster-management:cluster-gateway:managedcluster-reader"
	certOff           = "tls:\n  autoGenerateCert: false\n"
	apiServiceName    = "v1alpha1.cluster.core.oam.dev"
)

func gatewayPod(objs []unstructured.Unstructured) corev1.PodSpec {
	GinkgoHelper()
	pod := one[appsv1.Deployment](objs, "Deployment", "gateway-deployment").Spec.Template.Spec
	Expect(pod.Containers).To(HaveLen(1))
	return pod
}

// apiServiceSpec returns the spec of the chart's APIService as rendered, so that a missing
// field is told apart from an empty one.
func apiServiceSpec(objs []unstructured.Unstructured) map[string]any {
	GinkgoHelper()
	found := find(objs, "APIService", apiServiceName)
	Expect(found).To(HaveLen(1))
	spec, ok := found[0].Object["spec"].(map[string]any)
	Expect(ok).To(BeTrue())
	return spec
}

func apiServiceRules(objs []unstructured.Unstructured) []rbacv1.PolicyRule {
	GinkgoHelper()
	var found []rbacv1.PolicyRule
	for _, rule := range one[rbacv1.ClusterRole](objs, "ClusterRole", readerClusterRole).Rules {
		if len(rule.Resources) > 0 && rule.Resources[0] == "apiservices" {
			found = append(found, rule)
		}
	}
	return found
}

var _ = Describe("Serving certificate", func() {
	When("tls.autoGenerateCert is true, the default", func() {
		var objs []unstructured.Unstructured
		BeforeEach(func() { objs = render(namespace, "") })

		It("passes the Secret, the Service and the certificate directory to the gateway, and leaves the APIService flag at its default", func() {
			Expect(gatewayArgs(objs)).To(ContainElements(
				"--cluster-gateway-tls-secret="+secretNamespace+"/cluster-gateway-tls",
				"--cluster-gateway-service="+namespace+"/gateway-service",
				"--cluster-gateway-cert-dir="+servingCertDir,
			))
			Expect(gatewayArgs(objs)).NotTo(ContainElement(HavePrefix("--cluster-gateway-apiservice")))
		})

		It("reports the pod Ready only once the API server serves, so after its certificate is prepared", func() {
			Expect(gatewayPod(objs).Containers[0].ReadinessProbe).To(Equal(&corev1.Probe{
				ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{
					Path:   "/readyz",
					Port:   intstr.FromInt32(9443),
					Scheme: corev1.URISchemeHTTPS,
				}},
				PeriodSeconds: 2,
			}))
		})

		It("mounts a writable emptyDir at the certificate directory", func() {
			pod := gatewayPod(objs)
			Expect(pod.Volumes).To(ContainElement(MatchFields(IgnoreExtras, Fields{
				"Name":         Equal("serving-cert"),
				"VolumeSource": MatchFields(IgnoreExtras, Fields{"EmptyDir": Not(BeNil())}),
			})))
			Expect(pod.Containers[0].VolumeMounts).To(ContainElement(corev1.VolumeMount{Name: "serving-cert", MountPath: servingCertDir}))
		})

		It("renders the empty Secret, which helm template always does because lookup finds nothing, and keeps it", func() {
			secret := one[corev1.Secret](objs, "Secret", "cluster-gateway-tls")
			Expect(secret.Namespace).To(Equal(secretNamespace))
			Expect(secret.Annotations).To(HaveKeyWithValue("helm.sh/resource-policy", "keep"))
			Expect(secret.Data).To(BeEmpty())
			Expect(secret.StringData).To(BeEmpty())
		})

		It("names the gateway's Secret in a Role of its own, with get and update only", func() {
			role := one[rbacv1.Role](objs, "Role", servingCertRole)
			Expect(role.Namespace).To(Equal(secretNamespace))
			Expect(role.Rules).To(ConsistOf(rbacv1.PolicyRule{
				APIGroups:     []string{""},
				Resources:     []string{"secrets"},
				ResourceNames: []string{"cluster-gateway-tls"},
				Verbs:         []string{"get", "update"},
			}))
			binding := one[rbacv1.RoleBinding](objs, "RoleBinding", servingCertRole)
			Expect(binding.Namespace).To(Equal(secretNamespace))
			Expect(binding.RoleRef).To(Equal(rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "Role", Name: servingCertRole}))
			Expect(binding.Subjects).To(ConsistOf(rbacv1.Subject{Kind: "ServiceAccount", Name: serviceAccount, Namespace: namespace}))
		})

		It("lets the gateway get, list, watch and update Secrets in secretNamespace, but not create, patch or delete them", func() {
			reader := one[rbacv1.Role](objs, "Role", "cluster-gateway-secret-reader")
			Expect(reader.Namespace).To(Equal(secretNamespace))
			Expect(reader.Rules).To(ConsistOf(rbacv1.PolicyRule{
				APIGroups: []string{""},
				Resources: []string{"secrets"},
				Verbs:     []string{"get", "list", "watch", "update"},
			}))
			for _, obj := range objs {
				if obj.GetKind() != "Role" || obj.GetNamespace() != secretNamespace {
					continue
				}
				role := one[rbacv1.Role](objs, "Role", obj.GetName())
				for _, rule := range role.Rules {
					Expect(rule.Verbs).NotTo(ContainElement(BeElementOf("*", "create", "patch", "delete", "deletecollection")), role.Name)
				}
			}
		})

		It("renders the APIService verified and never renders its caBundle, which only the gateway sets", func() {
			spec := apiServiceSpec(objs)
			Expect(spec).To(HaveKeyWithValue("insecureSkipTLSVerify", false))
			Expect(spec).NotTo(HaveKey("caBundle"))
		})

		It("lets the gateway get and update the one APIService", func() {
			Expect(apiServiceRules(objs)).To(ConsistOf(rbacv1.PolicyRule{
				APIGroups:     []string{"apiregistration.k8s.io"},
				Resources:     []string{"apiservices"},
				ResourceNames: []string{"v1alpha1.cluster.core.oam.dev"},
				Verbs:         []string{"get", "update"},
			}))
		})
	})

	It("takes the Secret name from the values, for the flag and the RBAC alike", func() {
		objs := render(namespace, "tls:\n  autoGenerateCert: true\n  secretName: gateway-serving\n")

		Expect(gatewayArgs(objs)).To(ContainElement("--cluster-gateway-tls-secret=" + secretNamespace + "/gateway-serving"))
		Expect(one[corev1.Secret](objs, "Secret", "gateway-serving").Namespace).To(Equal(secretNamespace))
		Expect(find(objs, "Secret", "cluster-gateway-tls")).To(BeEmpty())
		Expect(one[rbacv1.Role](objs, "Role", servingCertRole).Rules[0].ResourceNames).To(Equal([]string{"gateway-serving"}))
	})

	It("keeps the APIService name fixed by its group and version, whatever the values say", func() {
		objs := render(namespace, "tls:\n  autoGenerateCert: true\n  apiServiceName: v1beta1.cluster.core.oam.dev\n")

		Expect(gatewayArgs(objs)).NotTo(ContainElement(HavePrefix("--cluster-gateway-apiservice")))
		Expect(apiServiceRules(objs)).To(HaveLen(1))
		Expect(apiServiceRules(objs)[0].ResourceNames).To(Equal([]string{apiServiceName}))
		Expect(find(objs, "APIService", apiServiceName)).To(HaveLen(1))
		Expect(find(objs, "APIService", "v1beta1.cluster.core.oam.dev")).To(BeEmpty())
	})

	It("renders none of it when tls.autoGenerateCert is false", func() {
		objs := render(namespace, certOff)

		for _, arg := range gatewayArgs(objs) {
			Expect(arg).NotTo(HavePrefix("--cluster-gateway-"))
		}
		pod := gatewayPod(objs)
		for _, volume := range pod.Volumes {
			Expect(volume.Name).NotTo(Equal("serving-cert"))
		}
		Expect(pod.Containers[0].VolumeMounts).To(BeEmpty())
		Expect(find(objs, "Secret", "cluster-gateway-tls")).To(BeEmpty())
		Expect(find(objs, "Role", servingCertRole)).To(BeEmpty())
		Expect(find(objs, "RoleBinding", servingCertRole)).To(BeEmpty())
		Expect(apiServiceRules(objs)).To(BeEmpty())
		spec := apiServiceSpec(objs)
		Expect(spec).To(HaveKeyWithValue("insecureSkipTLSVerify", true))
	})

	It("clears the caBundle the gateway wrote when tls.autoGenerateCert is turned off, which insecureSkipTLSVerify needs", func() {
		Expect(apiServiceSpec(render(namespace, certOff))).To(HaveKeyWithValue("caBundle", BeNil()))
	})

	It("keeps the cluster proxy mounts next to the certificate directory", func() {
		objs := render(namespace, "ocmIntegration:\n  enabled: true\n  clusterProxy:\n    enabled: true\n")

		Expect(gatewayPod(objs).Containers[0].VolumeMounts).To(ConsistOf(
			corev1.VolumeMount{Name: "proxy-client", MountPath: "/etc/tls/", ReadOnly: true},
			corev1.VolumeMount{Name: "proxy-server-ca", MountPath: "/etc/ca/", ReadOnly: true},
			corev1.VolumeMount{Name: "serving-cert", MountPath: servingCertDir},
		))
	})
})
