package chart_test

import (
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("spokeDialPolicy", func() {
	const releaseNamespace = "gateway-system"

	policyArgs := func(values string) []string {
		var out []string
		for _, a := range gatewayArgs(render(releaseNamespace, values)) {
			if strings.HasPrefix(a, "--spoke-dial-policy") {
				out = append(out, a)
			}
		}
		return out
	}

	It("renders no flag by default, so an image without the flag still starts", func() {
		Expect(policyArgs("")).To(BeEmpty())
	})

	DescribeTable("renders the flag when set", func(policy string) {
		Expect(policyArgs("spokeDialPolicy: " + policy + "\n")).To(Equal([]string{"--spoke-dial-policy=" + policy}))
	},
		Entry(nil, "none"),
		Entry(nil, "metadata"),
		Entry(nil, "private"),
	)
})
