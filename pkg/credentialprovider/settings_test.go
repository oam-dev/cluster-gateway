package credentialprovider

import (
	"context"
	"strings"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/gbytes"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/klog/v2"
	"k8s.io/klog/v2/textlogger"
	testingclock "k8s.io/utils/clock/testing"

	"github.com/oam-dev/cluster-gateway/credential-providers/examples/fake"
)

// scheduleFixture is a resolver against the test provider and the fake cloud on a fake clock, built from
// JustBeforeEach, with the klog output captured in log.
type scheduleFixture struct {
	clk      *testingclock.FakeClock
	cloud    *fake.Cloud
	client   *k8sfake.Clientset
	prov     *testProvider
	spokeCA  []byte
	resolver *Resolver
	log      *gbytes.Buffer
}

func newScheduleFixture() *scheduleFixture {
	f := &scheduleFixture{}
	BeforeEach(func() {
		f.clk = testingclock.NewFakeClock(time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC))
		f.cloud = fake.NewCloud(f.clk)
		f.spokeCA = selfSignedCA()
		f.cloud.SetCA(f.spokeCA)
		f.client = gatewayClient(&atomic.Bool{}, f.clk.Now)
		f.prov = startTestProvider("127.0.0.1:0", f.client, fake.NewProvider(f.cloud))
		writeRegistration(f.client, "1", f.prov.addr, f.prov.ca, "credential,describe")
		f.log = gbytes.NewBuffer()
		klog.SetLogger(textlogger.NewLogger(textlogger.NewConfig(textlogger.Output(f.log))))
		DeferCleanup(klog.ClearLogger)
	})
	JustBeforeEach(func() {
		f.resolver = New(Options{
			Enabled:  func() bool { return true },
			Secrets:  listRegistrations(f.client),
			Client:   f.client,
			Identity: func() (string, string, error) { return "vela-system", "cluster-gateway", nil },
			Now:      f.clk.Now,
		})
	})
	return f
}

func (f *scheduleFixture) request(s Settings) Request {
	return Request{Cluster: "spoke", Provider: testProviderName, Config: []byte(`{"clusterName":"spoke"}`), TriggeredBy: "alice", Settings: s}
}

func (f *scheduleFixture) mustResolve(req Request) *Access {
	GinkgoHelper()
	a, err := f.resolver.Resolve(context.Background(), req)
	Expect(err).NotTo(HaveOccurred())
	return a
}

func (f *scheduleFixture) credentialCalls() int {
	_, c := f.prov.calls()
	return len(c)
}

func (f *scheduleFixture) describeCalls() int {
	d, _ := f.prov.calls()
	return len(d)
}

// logLines counts the captured log lines that hold every one of parts.
func (f *scheduleFixture) logLines(parts ...string) int {
	n := 0
	for _, line := range strings.Split(string(f.log.Contents()), "\n") {
		all := line != ""
		for _, p := range parts {
			all = all && strings.Contains(line, p)
		}
		if all {
			n++
		}
	}
	return n
}

func duration(d time.Duration) *time.Duration { return &d }

var _ = Describe("Resolver settings", func() {
	f := newScheduleFixture()

	It("forgets what it logged once it has logged more than 1024 settings", func() {
		for v := range time.Duration(1025) {
			f.resolver.logOnce("spoke", "CA retention", v+1, "Ignoring a negative setting")
		}
		f.resolver.logOnce("spoke", "CA retention", 1, "Ignoring a negative setting")

		Expect(f.logLines("Ignoring a negative setting", `value="1ns"`)).To(Equal(2))
	})
	// eighty is 80% of the fake provider's 14 minute credential life.
	const eighty = 14 * time.Minute * 8 / 10

	DescribeTable("refreshes the credential at the token refresh interval in effect",
		func(hub, cluster, want time.Duration, logged string) {
			f.resolver.defaults.TokenRefreshInterval = hub
			req := f.request(Settings{TokenRefreshInterval: cluster})
			f.mustResolve(req)

			f.clk.Step(want - time.Millisecond)
			f.mustResolve(req)
			Expect(f.credentialCalls()).To(Equal(1))
			f.clk.Step(time.Millisecond)
			f.mustResolve(req)
			Expect(f.credentialCalls()).To(Equal(2))

			f.clk.Step(want)
			f.mustResolve(req)
			if logged == "" {
				Expect(f.logLines("token refresh interval")).To(Equal(0))
			} else {
				Expect(f.logLines(logged, `cluster="spoke"`, `setting="token refresh interval"`)).To(Equal(1))
			}
		},
		Entry("80% of the life by default", time.Duration(0), time.Duration(0), eighty, ""),
		Entry("the hub default", 2*time.Minute, time.Duration(0), 2*time.Minute, ""),
		Entry("the cluster's value over the hub default", 2*time.Minute, time.Minute, time.Minute, ""),
		Entry("80% of the life for a longer value, logged once", time.Duration(0), 20*time.Minute, eighty, "80%"),
		Entry("1 minute at least, logged", time.Duration(0), time.Second, time.Minute, "minimum"),
		Entry("1 minute at least for the hub default, logged", 30*time.Second, time.Duration(0), time.Minute, "minimum"),
		Entry("the hub default for a negative value, logged once", 2*time.Minute, -time.Minute, 2*time.Minute, "negative"),
	)

	DescribeTable("asks DescribeCluster for an answer younger than half the describe interval in effect",
		func(hub, cluster, wantMaxAge time.Duration, logged string) {
			f.resolver.defaults.DescribeInterval = hub

			f.mustResolve(f.request(Settings{DescribeInterval: cluster}))

			d, _ := f.prov.calls()
			Expect(d).To(HaveLen(1))
			Expect(d[0].GetMaxAge().AsDuration()).To(Equal(wantMaxAge))
			if logged != "" {
				Expect(f.logLines(logged, `cluster="spoke"`, `setting="describe interval"`)).To(Equal(1))
			}
		},
		Entry("5 minutes by default", time.Duration(0), time.Duration(0), 150*time.Second, ""),
		Entry("the hub default", 10*time.Minute, time.Duration(0), 5*time.Minute, ""),
		Entry("the cluster's value over the hub default", 10*time.Minute, 2*time.Minute, time.Minute, ""),
		Entry("1 minute at least, logged", time.Duration(0), 10*time.Second, 30*time.Second, "minimum"),
		Entry("1 minute at least for the hub default, logged", 30*time.Second, time.Duration(0), 30*time.Second, "minimum"),
		Entry("the hub default for a negative value, logged", 10*time.Minute, -time.Minute, 5*time.Minute, "negative"),
	)

	It("resolves the CA retention from the cluster, the hub and the built-in default", func() {
		f.resolver.defaults.CARetention = duration(time.Hour)
		Expect(f.resolver.settings(f.request(Settings{})).retention).To(Equal(time.Hour))
		Expect(f.resolver.settings(f.request(Settings{CARetention: duration(0)})).retention).To(Equal(time.Duration(0)))
		Expect(f.resolver.settings(f.request(Settings{CARetention: duration(-time.Minute)})).retention).To(Equal(time.Hour))
		Expect(f.logLines("negative", `setting="CA retention"`)).To(Equal(1))
		f.resolver.defaults.CARetention = nil
		Expect(f.resolver.settings(f.request(Settings{})).retention).To(Equal(168 * time.Hour))
	})

	It("takes a changed value on the next request without a new cache entry", func() {
		f.mustResolve(f.request(Settings{}))
		f.clk.Step(time.Minute)

		f.mustResolve(f.request(Settings{TokenRefreshInterval: time.Minute}))

		Expect(f.describeCalls()).To(Equal(1))
		Expect(f.credentialCalls()).To(Equal(2))
	})
})
