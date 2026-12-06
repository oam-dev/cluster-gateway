package chart_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func gatewayArgs(objs []unstructured.Unstructured) []string {
	GinkgoHelper()
	deployment := one[appsv1.Deployment](objs, "Deployment", "gateway-deployment")
	Expect(deployment.Spec.Template.Spec.Containers).To(HaveLen(1))
	return deployment.Spec.Template.Spec.Containers[0].Args
}

var _ = Describe("Provider schedule settings", func() {
	It("renders none of the three flags by default, so the gateway's built-in defaults apply", func() {
		for _, arg := range gatewayArgs(render(namespace, "")) {
			Expect(arg).NotTo(HavePrefix("--token-refresh-interval"))
			Expect(arg).NotTo(HavePrefix("--describe-interval"))
			Expect(arg).NotTo(HavePrefix("--ca-retention"))
		}
	})

	DescribeTable("renders a flag only for the value that is set",
		func(value, flag string) {
			args := gatewayArgs(render(namespace, "clusterCredentialProviders:\n  "+value+"\n"))
			Expect(args).To(ContainElement(flag))
			Expect(args).To(HaveLen(len(gatewayArgs(render(namespace, ""))) + 1))
		},
		Entry("token refresh interval", "tokenRefreshInterval: 2m", "--token-refresh-interval=2m"),
		Entry("describe interval", "describeInterval: 10m", "--describe-interval=10m"),
		Entry("CA retention", "caRetention: 24h", "--ca-retention=24h"),
		Entry("a CA retention of 0, which drops a CA at once", "caRetention: 0", "--ca-retention=0"),
	)

	It("adds the flags after the existing args and leaves those unchanged", func() {
		values := gateOn + "clusterCredentialProviders:\n  tokenRefreshInterval: 2m\n  describeInterval: 10m\n  caRetention: 24h\n"
		existing := gatewayArgs(render(namespace, gateOn))
		Expect(gatewayArgs(render(namespace, values))).To(Equal(append(existing,
			"--token-refresh-interval=2m",
			"--describe-interval=10m",
			"--ca-retention=24h",
		)))
	})
})
