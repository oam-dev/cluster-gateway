package sdk

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/spf13/pflag"
	"k8s.io/utils/clock"
)

var _ = Describe("Options", func() {
	valid := func() Options {
		return Options{Name: "aws", Namespace: "vela-system", AllowedCaller: testCaller, DeploymentName: "provider-aws"}
	}

	It("applies the defaults", func() {
		GinkgoT().Setenv("DEPLOYMENT_NAME", "provider-aws")
		GinkgoT().Setenv("POD_NAME", "provider-aws-0")
		o := Options{Name: "aws", Namespace: "vela-system"}
		o.setDefaults()
		Expect(o.ListenAddress).To(Equal(":8443"))
		Expect(o.HealthListenAddress).To(Equal(":8081"))
		Expect(o.AdvertiseAddress).To(Equal("credential-provider-aws.vela-system.svc:8443"))
		Expect(o.DeploymentName).To(Equal("provider-aws"))
		Expect(o.Identity).To(Equal("provider-aws-0"))
		Expect(o.LeaseDuration).To(Equal(15 * time.Second))
		Expect(o.RenewDeadline).To(Equal(10 * time.Second))
		Expect(o.RetryPeriod).To(Equal(2 * time.Second))
		Expect(o.HealthCheckInterval).To(Equal(30 * time.Second))
		Expect(o.Clock).To(Equal(clock.RealClock{}))
		Expect(o.Logger).NotTo(BeNil())
	})

	It("keeps values that are already set", func() {
		GinkgoT().Setenv("DEPLOYMENT_NAME", "from-env")
		o := valid()
		o.AdvertiseAddress = "provider.example:443"
		o.LeaseDuration = time.Minute
		o.setDefaults()
		Expect(o.AdvertiseAddress).To(Equal("provider.example:443"))
		Expect(o.DeploymentName).To(Equal("provider-aws"))
		Expect(o.LeaseDuration).To(Equal(time.Minute))
	})

	It("falls back to the hostname for the identity", func() {
		GinkgoT().Setenv("POD_NAME", "")
		o := valid()
		o.setDefaults()
		Expect(o.Identity).NotTo(BeEmpty())
	})

	It("accepts valid options", func() {
		o := valid()
		o.setDefaults()
		Expect(o.validate()).To(Succeed())
	})

	DescribeTable("rejects invalid options, naming the field",
		func(change func(*Options), field string) {
			o := valid()
			change(&o)
			o.setDefaults()
			Expect(o.validate()).To(MatchError(ContainSubstring(field)))
		},
		Entry("empty Name", func(o *Options) { o.Name = "" }, "Name"),
		Entry("Name not a DNS label", func(o *Options) { o.Name = "AWS_1" }, "Name"),
		Entry("Name kubeconfig", func(o *Options) { o.Name = "kubeconfig" }, "Name"),
		Entry("empty AllowedCaller", func(o *Options) { o.AllowedCaller = "" }, "AllowedCaller"),
		Entry("empty DeploymentName", func(o *Options) {
			GinkgoT().Setenv("DEPLOYMENT_NAME", "")
			o.DeploymentName = ""
		}, "DeploymentName"),
		Entry("empty Namespace", func(o *Options) { o.Namespace = "" }, "Namespace"),
		Entry("only CertFile set", func(o *Options) { o.CertFile = "tls.crt" }, "CertFile"),
		Entry("CertFile and KeyFile without CAFile", func(o *Options) { o.CertFile, o.KeyFile = "tls.crt", "tls.key" }, "CAFile"),
		Entry("renew deadline equal to lease duration", func(o *Options) {
			o.LeaseDuration, o.RenewDeadline = 5*time.Second, 5*time.Second
		}, "RenewDeadline"),
		Entry("lease shorter than a second", func(o *Options) {
			o.LeaseDuration, o.RenewDeadline, o.RetryPeriod = 500*time.Millisecond, 200*time.Millisecond, 50*time.Millisecond
		}, "LeaseDuration"),
	)

	It("binds exactly the documented flags", func() {
		fs := pflag.NewFlagSet("test", pflag.ContinueOnError)
		var o Options
		BindFlags(fs, &o)
		var names []string
		fs.VisitAll(func(f *pflag.Flag) { names = append(names, f.Name) })
		Expect(names).To(ConsistOf(
			"name", "namespace", "allowed-caller", "listen-address", "health-listen-address",
			"advertise-address", "deployment-name", "tls-cert-file", "tls-key-file", "tls-ca-file",
			"leader-elect-lease-duration", "leader-elect-renew-deadline", "leader-elect-retry-period",
			"health-check-interval",
		))

		Expect(fs.Parse([]string{"--name=aws", "--allowed-caller=x", "--leader-elect-lease-duration=20s"})).To(Succeed())
		Expect(o.Name).To(Equal("aws"))
		Expect(o.AllowedCaller).To(Equal("x"))
		Expect(o.LeaseDuration).To(Equal(20 * time.Second))
	})
})
