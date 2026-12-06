package chart_test

import (
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	namespace      = "vela-system"
	serviceAccount = "cluster-gateway"
	tokenRole      = "cluster-gateway-token-requester"
	gateOn         = "featureGate:\n  clusterCredentialProviders: true\n"
)

func featureGatesArg(objs []unstructured.Unstructured) string {
	GinkgoHelper()
	deployment := one[appsv1.Deployment](objs, "Deployment", "gateway-deployment")
	Expect(deployment.Spec.Template.Spec.Containers).To(HaveLen(1))
	var found []string
	for _, arg := range deployment.Spec.Template.Spec.Containers[0].Args {
		if strings.HasPrefix(arg, "--feature-gates=") {
			found = append(found, arg)
		}
	}
	Expect(found).To(HaveLen(1))
	return found[0]
}

var _ = Describe("Credential providers", func() {
	It("renders no token Role and no gate by default", func() {
		objs := render(namespace, "")
		Expect(find(objs, "Role", tokenRole)).To(BeEmpty())
		Expect(find(objs, "RoleBinding", tokenRole)).To(BeEmpty())
		Expect(featureGatesArg(objs)).NotTo(ContainSubstring("ClusterCredentialProviders"))
	})

	When("featureGate.clusterCredentialProviders is true", func() {
		var objs []unstructured.Unstructured
		BeforeEach(func() { objs = render(namespace, gateOn) })

		It("lets the gateway create tokens for its own ServiceAccount only", func() {
			role := one[rbacv1.Role](objs, "Role", tokenRole)
			Expect(role.Namespace).To(Equal(namespace))
			Expect(role.Rules).To(Equal([]rbacv1.PolicyRule{{
				APIGroups:     []string{""},
				Resources:     []string{"serviceaccounts/token"},
				Verbs:         []string{"create"},
				ResourceNames: []string{serviceAccount},
			}}))
		})

		It("binds the Role to the gateway ServiceAccount", func() {
			binding := one[rbacv1.RoleBinding](objs, "RoleBinding", tokenRole)
			Expect(binding.Namespace).To(Equal(namespace))
			Expect(binding.RoleRef).To(Equal(rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "Role", Name: tokenRole}))
			Expect(binding.Subjects).To(Equal([]rbacv1.Subject{{Kind: "ServiceAccount", Name: serviceAccount, Namespace: namespace}}))
			Expect(find(objs, "ServiceAccount", serviceAccount)).To(HaveLen(1))
		})

		It("turns the gate on in the apiserver args", func() {
			Expect(featureGatesArg(objs)).To(ContainSubstring("ClusterCredentialProviders=true"))
		})
	})

	It("keeps the other feature gates alongside", func() {
		objs := render(namespace, gateOn+"  healthiness: true\n  secretCache: true\n")
		arg := featureGatesArg(objs)
		Expect(arg).To(ContainSubstring("HealthinessCheck=true"))
		Expect(arg).To(ContainSubstring("SecretCache=true"))
		Expect(arg).To(ContainSubstring("ClusterCredentialProviders=true"))
	})
})
