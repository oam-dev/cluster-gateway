package chart_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
)

var _ = Describe("commonLabels", func() {
	const values = "commonLabels:\n  team: platform\n  env: test\n" + gateOn

	It("adds the labels to every rendered object and the pod template", func() {
		objs := render(namespace, values)
		Expect(objs).NotTo(BeEmpty())
		for _, obj := range objs {
			Expect(obj.GetLabels()).To(HaveKeyWithValue("team", "platform"), "%s/%s", obj.GetKind(), obj.GetName())
			Expect(obj.GetLabels()).To(HaveKeyWithValue("env", "test"), "%s/%s", obj.GetKind(), obj.GetName())
		}
		deployment := one[appsv1.Deployment](objs, "Deployment", "gateway-deployment")
		Expect(deployment.Spec.Template.Labels).To(Equal(map[string]string{"app": "gateway", "team": "platform", "env": "test"}))
		Expect(find(objs, "APIService", apiServiceName)[0].GetLabels()).To(HaveKeyWithValue("api", "cluster-extension-apiserver"))
	})

	It("keeps the selectors unchanged", func() {
		objs := render(namespace, values)
		deployment := one[appsv1.Deployment](objs, "Deployment", "gateway-deployment")
		Expect(deployment.Spec.Selector.MatchLabels).To(Equal(map[string]string{"app": "gateway"}))
		service := one[corev1.Service](objs, "Service", "gateway-service")
		Expect(service.Spec.Selector).To(Equal(map[string]string{"app": "gateway"}))
	})

	It("keeps app: gateway on the Deployment and its pods when commonLabels sets app", func() {
		objs := render(namespace, "commonLabels:\n  app: other\n  team: platform\n")
		deployment := one[appsv1.Deployment](objs, "Deployment", "gateway-deployment")
		Expect(deployment.Labels).To(Equal(map[string]string{"app": "gateway", "team": "platform"}))
		Expect(deployment.Spec.Template.Labels).To(Equal(map[string]string{"app": "gateway", "team": "platform"}))
		Expect(deployment.Spec.Selector.MatchLabels).To(Equal(map[string]string{"app": "gateway"}))
	})

	It("changes nothing when unset or empty", func() {
		Expect(render(namespace, "commonLabels: {}\n")).To(Equal(render(namespace, "")))
		for _, obj := range render(namespace, "") {
			Expect(obj.GetLabels()).NotTo(HaveKey("team"))
			Expect(obj.GetLabels()).NotTo(HaveKey("env"))
		}
	})
})
