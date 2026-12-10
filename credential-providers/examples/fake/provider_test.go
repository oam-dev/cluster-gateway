package fake_test

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	testingclock "k8s.io/utils/clock/testing"

	"github.com/oam-dev/cluster-gateway/credential-providers/examples/fake"
	"github.com/oam-dev/cluster-gateway/credential-providers/sdk"
)

var _ = Describe("fake provider", func() {
	var (
		ctx   context.Context
		clk   *testingclock.FakeClock
		cloud *fake.Cloud
		p     *fake.Provider
		req   sdk.CredentialRequest
	)

	BeforeEach(func() {
		ctx = context.Background()
		clk = testingclock.NewFakeClock(time.Now())
		cloud = fake.NewCloud(clk)
		p = fake.NewProvider(cloud)
		req = sdk.CredentialRequest{Cluster: "spoke-1", ConfigJSON: []byte(`{"clusterName":"spoke-a"}`)}
	})

	It("mints a unique token that names the cluster on every call", func() {
		first, err := p.GetCredential(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		second, err := p.GetCredential(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(first.Token).To(ContainSubstring("spoke-a"))
		Expect(second.Token).To(ContainSubstring("spoke-a"))
		Expect(second.Token).NotTo(Equal(first.Token))
		Expect(cloud.Calls()).To(Equal(2))
	})

	It("expires the token TokenLife after the cloud clock's now", func() {
		Expect(p.TokenLife).To(Equal(14 * time.Minute))
		clk.Step(time.Hour)
		cred, err := p.GetCredential(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(cred.Expiration).To(Equal(clk.Now().Add(14 * time.Minute)))

		p.TokenLife = time.Minute
		cred, err = p.GetCredential(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(cred.Expiration).To(Equal(clk.Now().Add(time.Minute)))
	})

	It("uses 14 minutes for a Provider built without TokenLife", func() {
		lit := &fake.Provider{Cloud: cloud}
		cred, err := lit.GetCredential(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(cred.Expiration).To(Equal(clk.Now().Add(14 * time.Minute)))
	})

	It("is refused after Refuse until Reset", func() {
		cloud.Refuse()
		_, err := p.GetCredential(ctx, req)
		Expect(sdk.IsPermissionDenied(err)).To(BeTrue(), "error: %v", err)

		cloud.Reset()
		_, err = p.GetCredential(ctx, req)
		Expect(err).NotTo(HaveOccurred())
	})

	It("is unavailable after MakeUnavailable", func() {
		cloud.MakeUnavailable()
		_, err := p.GetCredential(ctx, req)
		Expect(sdk.IsUnavailable(err)).To(BeTrue(), "error: %v", err)
	})

	It("denies Authorize for a cluster passed to Deny", func() {
		cloud.Deny("x")
		Expect(p.Authorize(ctx, sdk.AuthorizeRequest{Method: sdk.MethodGetCredential, Cluster: "x"})).NotTo(Succeed())
		Expect(p.Authorize(ctx, sdk.AuthorizeRequest{Method: sdk.MethodGetCredential, Cluster: "y"})).To(Succeed())
	})

	It("fails Check while the identity is broken", func() {
		Expect(p.Check(ctx)).To(Succeed())
		cloud.SetIdentityBroken(true)
		Expect(p.Check(ctx)).NotTo(Succeed())
		cloud.SetIdentityBroken(false)
		Expect(p.Check(ctx)).To(Succeed())
	})

	It("describes the cluster with its endpoint, the cloud's CA and PhaseReady", func() {
		cloud.SetCA([]byte("fake-ca"))
		d, err := p.DescribeCluster(ctx, sdk.DescribeRequest{Cluster: "spoke-1", ConfigJSON: req.ConfigJSON})
		Expect(err).NotTo(HaveOccurred())
		Expect(d.Endpoint).To(Equal("https://spoke-a.fake.invalid"))
		Expect(d.CAPEM).To(Equal([]byte("fake-ca")))
		Expect(d.Phase).To(Equal(sdk.PhaseReady))
		Expect(cloud.DescribeCalls()).To(Equal(1))
		Expect(cloud.Calls()).To(BeZero())
	})
})
