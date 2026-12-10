package chart_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
)

var _ = Describe("Secret namespace", func() {
	const releaseNamespace = "gateway-system"

	It("defaults to open-cluster-management-credentials and renders its Namespace, as earlier charts did", func() {
		objs := render(releaseNamespace, "")
		Expect(find(objs, "Namespace", "open-cluster-management-credentials")).To(HaveLen(1))
		Expect(gatewayArgs(objs)).To(ContainElements(
			"--secret-namespace=open-cluster-management-credentials",
			"--cluster-gateway-tls-secret=open-cluster-management-credentials/cluster-gateway-tls",
		))
		Expect(one[corev1.Secret](objs, "Secret", "cluster-gateway-tls").Namespace).To(Equal(secretNamespace))
		Expect(one[rbacv1.Role](objs, "Role", "cluster-gateway-secret-reader").Namespace).To(Equal(secretNamespace))
		Expect(one[rbacv1.RoleBinding](objs, "RoleBinding", "cluster-gateway-secret-reader").Namespace).To(Equal(secretNamespace))
		Expect(one[rbacv1.Role](objs, "Role", servingCertRole).Namespace).To(Equal(secretNamespace))
		Expect(one[rbacv1.RoleBinding](objs, "RoleBinding", servingCertRole).Namespace).To(Equal(secretNamespace))
	})

	It("keeps the Namespace when createSecretNamespace is unset, as after helm upgrade --reuse-values from an older chart", func() {
		objs := render(releaseNamespace, "createSecretNamespace: null\n")
		Expect(find(objs, "Namespace", "open-cluster-management-credentials")).To(HaveLen(1))
	})

	It("renders no Namespace when createSecretNamespace is false, for a namespace that already exists", func() {
		objs := render(releaseNamespace, "createSecretNamespace: false\nsecretNamespace: vela-system\n")
		for _, obj := range objs {
			Expect(obj.GetKind()).NotTo(Equal("Namespace"))
		}
		Expect(gatewayArgs(objs)).To(ContainElement("--secret-namespace=vela-system"))
		Expect(one[rbacv1.Role](objs, "Role", "cluster-gateway-secret-reader").Namespace).To(Equal("vela-system"))
	})
})
