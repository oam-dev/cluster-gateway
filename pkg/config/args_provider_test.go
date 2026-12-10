package config

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/spf13/pflag"
)

var _ = Describe("Provider cluster flags", func() {
	BeforeEach(func() {
		prev := []time.Duration{TokenRefreshInterval, DescribeInterval, CARetention}
		DeferCleanup(func() { TokenRefreshInterval, DescribeInterval, CARetention = prev[0], prev[1], prev[2] })
	})

	parse := func(args ...string) error {
		set := pflag.NewFlagSet("spec", pflag.ContinueOnError)
		AddProviderFlags(set)
		return set.Parse(args)
	}

	It("default to the built-in values", func() {
		Expect(parse()).To(Succeed())

		Expect(TokenRefreshInterval).To(BeZero())
		Expect(DescribeInterval).To(Equal(5 * time.Minute))
		Expect(CARetention).To(Equal(168 * time.Hour))
		Expect(ValidateProvider()).To(Succeed())
	})

	It("take Go durations, and a CA retention of 0", func() {
		Expect(parse("--token-refresh-interval=2m", "--describe-interval=90s", "--ca-retention=0")).To(Succeed())

		Expect(TokenRefreshInterval).To(Equal(2 * time.Minute))
		Expect(DescribeInterval).To(Equal(90 * time.Second))
		Expect(CARetention).To(BeZero())
		Expect(ValidateProvider()).To(Succeed())
	})

	DescribeTable("refuse a negative value",
		func(flag string) {
			Expect(parse(flag + "=-1s")).To(Succeed())

			Expect(ValidateProvider()).To(MatchError(ContainSubstring(flag)))
		},
		Entry(nil, "--token-refresh-interval"),
		Entry(nil, "--describe-interval"),
		Entry(nil, "--ca-retention"),
	)

	DescribeTable("refuse an interval under 1m, but take 0 and 1m",
		func(flag string) {
			Expect(parse(flag + "=59s")).To(Succeed())
			Expect(ValidateProvider()).To(MatchError(And(ContainSubstring(flag), ContainSubstring("at least 1m0s"))))

			Expect(parse(flag + "=1m")).To(Succeed())
			Expect(ValidateProvider()).To(Succeed())
			Expect(parse(flag + "=0")).To(Succeed())
			Expect(ValidateProvider()).To(Succeed())
		},
		Entry(nil, "--token-refresh-interval"),
		Entry(nil, "--describe-interval"),
	)

	It("refuse a value that is not a duration", func() {
		Expect(parse("--describe-interval=often")).To(MatchError(ContainSubstring("describe-interval")))
	})
})
