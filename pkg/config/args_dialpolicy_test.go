package config

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/spf13/pflag"

	"github.com/oam-dev/cluster-gateway/pkg/util/dialpolicy"
)

var _ = Describe("--spoke-dial-policy", func() {
	BeforeEach(func() {
		prev := SpokeDialPolicy
		DeferCleanup(func() { SpokeDialPolicy = prev })
	})

	parse := func(args ...string) (dialpolicy.Policy, error) {
		set := pflag.NewFlagSet("spec", pflag.ContinueOnError)
		AddSpokeDialPolicyFlags(set)
		Expect(set.Parse(args)).To(Succeed())
		return ValidateSpokeDialPolicy()
	}

	It("defaults to none, so existing installs see no change", func() {
		Expect(parse()).To(Equal(dialpolicy.None))
	})

	It("accepts metadata and private", func() {
		Expect(parse("--spoke-dial-policy=metadata")).To(Equal(dialpolicy.Metadata))
		Expect(parse("--spoke-dial-policy=private")).To(Equal(dialpolicy.Private))
	})

	It("refuses an unknown value at startup", func() {
		_, err := parse("--spoke-dial-policy=strict")
		Expect(err).To(MatchError(ContainSubstring(`unknown spoke dial policy "strict"`)))
	})
})
