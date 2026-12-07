package chart_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
)

var _ = Describe("Secret namespace", func() {
	const releaseNamespace = "gateway-system"

	It("defaults to vela-system and renders no Namespace", func() {
		objs := render(releaseNamespace, "")
		for _, obj := range objs {
			Expect(obj.GetKind()).NotTo(Equal("Namespace"))
		}
		Expect(gatewayArgs(objs)).To(ContainElements(
			"--secret-namespace=vela-system",
			"--cluster-gateway-tls-secret=vela-system/cluster-gateway-tls",
		))
		Expect(one[corev1.Secret](objs, "Secret", "cluster-gateway-tls").Namespace).To(Equal("vela-system"))
		Expect(one[rbacv1.Role](objs, "Role", "cluster-gateway-secret-reader").Namespace).To(Equal("vela-system"))
		Expect(one[rbacv1.RoleBinding](objs, "RoleBinding", "cluster-gateway-secret-reader").Namespace).To(Equal("vela-system"))
		Expect(one[rbacv1.Role](objs, "Role", servingCertRole).Namespace).To(Equal("vela-system"))
		Expect(one[rbacv1.RoleBinding](objs, "RoleBinding", servingCertRole).Namespace).To(Equal("vela-system"))
	})

	It("renders the Namespace when createSecretNamespace is true", func() {
		objs := render(releaseNamespace, "createSecretNamespace: true\nsecretNamespace: foo\n")
		Expect(find(objs, "Namespace", "foo")).To(HaveLen(1))
		Expect(gatewayArgs(objs)).To(ContainElement("--secret-namespace=foo"))
	})
})
