package config

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/spf13/pflag"
)

var _ = Describe("Serving certificate flags", func() {
	BeforeEach(func() {
		secret, service, apiService, certDir, period := ClusterGatewayTLSSecret, ClusterGatewayService, ClusterGatewayAPIService, ClusterGatewayCertDir, ClusterGatewayTLSResyncPeriod
		deployment := ClusterGatewayDeployment
		DeferCleanup(func() {
			ClusterGatewayTLSSecret, ClusterGatewayService, ClusterGatewayAPIService, ClusterGatewayCertDir, ClusterGatewayTLSResyncPeriod = secret, service, apiService, certDir, period
			ClusterGatewayDeployment = deployment
		})
	})

	parse := func(args ...string) error {
		set := pflag.NewFlagSet("spec", pflag.ContinueOnError)
		AddServingCertFlags(set)
		return set.Parse(args)
	}

	It("leave the mode off by default", func() {
		Expect(parse()).To(Succeed())

		Expect(ClusterGatewayTLSSecret).To(BeEmpty())
		Expect(ClusterGatewayAPIService).To(Equal("v1alpha1.cluster.core.oam.dev"))
		Expect(ClusterGatewayCertDir).To(BeEmpty())
		Expect(ClusterGatewayTLSResyncPeriod).To(Equal(time.Minute))
		Expect(ValidateServingCert()).To(Succeed())
	})

	DescribeTable("refuse a dependent flag without --cluster-gateway-tls-secret, naming it",
		func(flag, value string) {
			Expect(parse(flag + "=" + value)).To(Succeed())

			err := ValidateServingCert()
			Expect(err).To(MatchError(ContainSubstring(flag)))
			Expect(err).To(MatchError(ContainSubstring("--cluster-gateway-tls-secret")))
		},
		Entry(nil, "--cluster-gateway-service", "vela-system/gateway-service"),
		Entry(nil, "--cluster-gateway-apiservice", "v1beta1.cluster.core.oam.dev"),
		Entry(nil, "--cluster-gateway-cert-dir", "/var/run/serving-cert"),
		Entry(nil, "--cluster-gateway-tls-resync-period", "5m"),
		Entry(nil, "--cluster-gateway-deployment", "vela-system/gateway-deployment"),
	)

	It("refuse a malformed --cluster-gateway-deployment", func() {
		Expect(parse("--cluster-gateway-tls-secret=vela-system/cluster-gateway-tls", "--cluster-gateway-deployment=a/b/c")).To(Succeed())

		Expect(ValidateServingCert()).To(MatchError(ContainSubstring("--cluster-gateway-deployment")))
	})

	It("name the first dependent flag in a fixed order when several are set", func() {
		Expect(parse(
			"--cluster-gateway-tls-resync-period=5m",
			"--cluster-gateway-cert-dir=/var/run/serving-cert",
			"--cluster-gateway-service=vela-system/gateway-service",
		)).To(Succeed())

		for range 20 {
			Expect(ValidateServingCert()).To(MatchError(HavePrefix("--cluster-gateway-service ")))
		}
	})

	DescribeTable("refuse an empty --cluster-gateway-apiservice with --cluster-gateway-tls-secret",
		func(value string) {
			Expect(parse("--cluster-gateway-tls-secret=vela-system/cluster-gateway-tls", "--cluster-gateway-apiservice="+value)).To(Succeed())

			Expect(ValidateServingCert()).To(MatchError(ContainSubstring("--cluster-gateway-apiservice")))
		},
		Entry("empty", ""),
		Entry("blank", "  "),
	)

	It("accept every dependent flag together with --cluster-gateway-tls-secret", func() {
		Expect(parse(
			"--cluster-gateway-tls-secret=vela-system/cluster-gateway-tls",
			"--cluster-gateway-service=vela-system/gateway-service",
			"--cluster-gateway-apiservice=v1beta1.cluster.core.oam.dev",
			"--cluster-gateway-cert-dir=/var/run/serving-cert",
			"--cluster-gateway-tls-resync-period=5m",
			"--cluster-gateway-deployment=vela-system/gateway-deployment",
		)).To(Succeed())

		Expect(ValidateServingCert()).To(Succeed())
	})
})
