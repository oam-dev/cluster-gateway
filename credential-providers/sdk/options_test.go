package sdk

import (
	"log/slog"
	"os"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/spf13/pflag"
	"k8s.io/utils/clock"

	"github.com/oam-dev/cluster-gateway/credential-providers/sdk/registration"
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
		Expect(o.CertSecretName).To(Equal("credential-provider-aws-serving-cert"))
		Expect(o.ShutdownDelay).To(Equal(5 * time.Second))
		Expect(o.MaxConnectionAge).To(Equal(5 * time.Minute))
		Expect(o.MaxConnectionAgeGrace).To(Equal(15 * time.Second))
		Expect(o.CertLifetime).To(BeZero(), "zero means servingcert.DefaultLifetimes")
		Expect(o.Clock).To(Equal(clock.RealClock{}))
		Expect(o.Logger).To(BeIdenticalTo(slog.Default()))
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

	It("issues the managed certificate for the Service names and the advertised host", func() {
		o := valid()
		o.AdvertiseAddress = "provider.example:443"
		o.setDefaults()
		Expect(o.certHosts()).To(Equal([]string{
			"provider.example",
			"credential-provider-aws.vela-system.svc", "credential-provider-aws",
			"credential-provider-aws.vela-system", "credential-provider-aws.vela-system.svc.cluster.local",
		}))
		o.AdvertiseAddress = ""
		o.setDefaults()
		Expect(o.certHosts()).To(HaveLen(4))
	})

	It("accepts certificate files without checking the managed certificate lifetimes", func() {
		o := valid()
		o.CertFile, o.KeyFile, o.CAFile = "tls.crt", "tls.key", "ca.crt"
		o.CertLifetime, o.CALifetime = 2*time.Hour, time.Hour
		o.setDefaults()
		Expect(o.validate()).To(Succeed())
	})

	It("accepts valid options", func() {
		o := valid()
		o.setDefaults()
		Expect(o.validate()).To(Succeed())
	})

	DescribeTable("rejects invalid options, naming the field",
		func(change func(*Options), fields ...string) {
			o := valid()
			change(&o)
			o.setDefaults()
			err := o.validate()
			for _, f := range fields {
				Expect(err).To(MatchError(ContainSubstring(f)))
			}
		},
		Entry("empty Name", func(o *Options) { o.Name = "" }, "Name"),
		Entry("Name not a DNS label", func(o *Options) { o.Name = "AWS_1" }, "Name"),
		Entry("Name kubeconfig", func(o *Options) { o.Name = "kubeconfig" }, "Name"),
		Entry("empty AllowedCaller", func(o *Options) { o.AllowedCaller = "" }, "AllowedCaller"),
		Entry("empty DeploymentName", func(o *Options) {
			GinkgoT().Setenv("DEPLOYMENT_NAME", "")
			o.DeploymentName = ""
		}, "DeploymentName"),
		Entry("empty Namespace", func(o *Options) {
			// Inside a pod the default fills Namespace from the service account file.
			if _, err := os.Stat(serviceAccountNamespaceFile); err == nil {
				Skip("service account namespace file present")
			}
			o.Namespace = ""
		}, "Namespace"),
		Entry("only CertFile set", func(o *Options) { o.CertFile = "tls.crt" }, "CertFile"),
		Entry("CertFile and KeyFile without CAFile", func(o *Options) { o.CertFile, o.KeyFile = "tls.crt", "tls.key" }, "CAFile"),
		Entry("CertSecretName not a Secret name", func(o *Options) { o.CertSecretName = "Not_A_Name" }, "CertSecretName"),
		Entry("certificate lifetime longer than the CA", func(o *Options) { o.CertLifetime, o.CALifetime = 2*time.Hour, time.Hour }, "longer than the CA"),
		Entry("negative MaxConnectionAge", func(o *Options) { o.MaxConnectionAge = -time.Second }, "MaxConnectionAge"),
		Entry("negative MaxConnectionAgeGrace", func(o *Options) { o.MaxConnectionAgeGrace = -time.Second }, "MaxConnectionAgeGrace"),
		Entry("MaxConnectionAge under 30s", func(o *Options) { o.MaxConnectionAge = 29 * time.Second }, "MaxConnectionAge 29s must be at least 30s"),
		Entry("MaxConnectionAgeGrace under the gateway's call timeout", func(o *Options) { o.MaxConnectionAgeGrace = 9 * time.Second }, "MaxConnectionAgeGrace 9s must be at least 10s"),
		Entry("negative ShutdownDelay", func(o *Options) { o.ShutdownDelay = -time.Second }, "ShutdownDelay"),
		Entry("negative CertLifetime", func(o *Options) { o.CertLifetime = -time.Hour }, "must not be negative"),
		Entry("negative CALifetime", func(o *Options) { o.CALifetime = -time.Hour }, "must not be negative"),
		Entry("renew deadline equal to lease duration", func(o *Options) {
			o.LeaseDuration, o.RenewDeadline = 5*time.Second, 5*time.Second
		}, "RenewDeadline"),
		Entry("lease shorter than a second", func(o *Options) {
			o.LeaseDuration, o.RenewDeadline, o.RetryPeriod = 500*time.Millisecond, 200*time.Millisecond, 50*time.Millisecond
		}, "LeaseDuration"),
		Entry("lease not a whole number of seconds", func(o *Options) {
			o.LeaseDuration = 1500 * time.Millisecond
			o.RenewDeadline, o.RetryPeriod = time.Second, 100*time.Millisecond
		}, "LeaseDuration", "whole number of seconds"),
		Entry("retry period too long for the renew deadline", func(o *Options) { o.RetryPeriod = 9 * time.Second }, "RetryPeriod"),
		Entry("AdvertiseAddress port not a number", func(o *Options) { o.AdvertiseAddress = "provider.example:https" }, "AdvertiseAddress"),
		Entry("AdvertiseAddress port zero", func(o *Options) { o.AdvertiseAddress = "provider.example:0" }, "AdvertiseAddress"),
		Entry("default AdvertiseAddress host label too long", func(o *Options) {
			o.Name = strings.Repeat("a", 44)
			o.AdvertiseAddress = ""
		}, "AdvertiseAddress", "shorten Name"),
		Entry("AdvertiseAddress port out of range", func(o *Options) { o.AdvertiseAddress = "provider.example:65536" }, "AdvertiseAddress"),
		Entry("negative HealthCheckInterval", func(o *Options) { o.HealthCheckInterval = -time.Second }, "HealthCheckInterval"),
		Entry("negative LeaseDuration", func(o *Options) { o.LeaseDuration = -time.Second }, "LeaseDuration"),
		Entry("negative RenewDeadline", func(o *Options) { o.RenewDeadline = -time.Second }, "RenewDeadline"),
		Entry("negative RetryPeriod", func(o *Options) { o.RetryPeriod = -time.Second }, "RetryPeriod"),
		Entry("reserved ExtraRegistrationData key", func(o *Options) {
			o.ExtraRegistrationData = map[string]string{"region": "eu-west-1", registration.KeyCA: "x"}
		}, "ExtraRegistrationData", registration.KeyCA),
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
			"health-check-interval", "serving-cert-secret", "serving-cert-validity", "ca-validity", "shutdown-delay",
			"max-connection-age", "max-connection-age-grace",
		))

		Expect(fs.Parse([]string{"--name=aws", "--allowed-caller=x", "--leader-elect-lease-duration=20s"})).To(Succeed())
		Expect(o.Name).To(Equal("aws"))
		Expect(o.AllowedCaller).To(Equal("x"))
		Expect(o.LeaseDuration).To(Equal(20 * time.Second))
	})
})
