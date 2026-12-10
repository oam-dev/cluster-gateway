package credentialprovider

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/oam-dev/cluster-gateway/credential-providers/api/v1alpha1"
)

var _ = Describe("Resolver.CertificateRejected", func() {
	f := newScheduleFixture()

	var req Request
	BeforeEach(func() { req = f.request(Settings{}) })

	// rejected reports a rejected certificate for a request made with the bundle used.
	rejected := func(used []byte) *Error {
		GinkgoHelper()
		err := f.resolver.CertificateRejected(context.Background(), req, used)
		var e *Error
		Expect(errors.As(err, &e)).To(BeTrue(), "want *Error, got %v", err)
		Expect(e.Provider).To(Equal(testProviderName))
		Expect(strings.Contains(err.Error(), "fake-spoke-")).To(BeFalse(), "the error holds the cluster credential")
		return e
	}
	lastMaxAge := func() time.Duration {
		d, _ := f.prov.calls()
		return d[len(d)-1].GetMaxAge().AsDuration()
	}

	It("asks the cloud and has the request retried in a second when the CA bundle changed", func() {
		used := f.mustResolve(req).CA
		next := selfSignedCA()
		f.cloud.SetCA(next)

		e := rejected(used)

		Expect(e.Reason).To(Equal(ReasonProviderUnavailable))
		Expect(e.RetryAfterSeconds).To(Equal(int32(1)))
		Expect(e.Status().Details.RetryAfterSeconds).To(Equal(int32(1)))
		Expect(f.describeCalls()).To(Equal(2))
		Expect(lastMaxAge()).To(Equal(time.Duration(0)))
		Expect(f.mustResolve(req).CA).To(Equal(append(append([]byte{}, next...), f.spokeCA...)))
	})

	It("has the request retried in a second when the endpoint changed", func() {
		used := f.mustResolve(req).CA
		f.prov.set(func() {
			f.prov.description = &v1alpha1.ClusterDescription{Endpoint: "https://moved.fake.invalid", CaPem: f.spokeCA}
		})

		e := rejected(used)

		Expect(e.Reason).To(Equal(ReasonProviderUnavailable))
		Expect(e.RetryAfterSeconds).To(Equal(int32(1)))
		Expect(f.mustResolve(req).Endpoint).To(Equal("https://moved.fake.invalid"))
	})

	It("returns CAMismatch, naming the cluster and the endpoint, when the cloud returns the same CA", func() {
		used := f.mustResolve(req).CA

		e := rejected(used)

		Expect(e.Reason).To(Equal(ReasonCAMismatch))
		Expect(e.Message).To(And(ContainSubstring("spoke"), ContainSubstring("https://spoke.fake.invalid")))
		Expect(e.Status().Code).To(Equal(int32(503)))
		Expect(lastMaxAge()).To(Equal(time.Duration(0)))
	})

	It("asks the cloud at most once a minute per cluster", func() {
		used := f.mustResolve(req).CA
		Expect(rejected(used).Reason).To(Equal(ReasonCAMismatch))
		f.cloud.SetCA(selfSignedCA())

		f.clk.Step(time.Minute - time.Millisecond)
		Expect(rejected(used).Reason).To(Equal(ReasonCAMismatch))
		Expect(f.describeCalls()).To(Equal(2))

		f.clk.Step(time.Millisecond)
		e := rejected(used)
		Expect(e.Reason).To(Equal(ReasonProviderUnavailable))
		Expect(e.RetryAfterSeconds).To(Equal(int32(1)))
		Expect(f.describeCalls()).To(Equal(3))
	})

	It("shares one describe between concurrent callers", func() {
		used := f.mustResolve(req).CA
		f.cloud.SetCA(selfSignedCA())
		hold, entered := make(chan struct{}), make(chan struct{}, 1)
		f.prov.set(func() { f.prov.describeHold, f.prov.describeEntered = hold, entered })
		first := make(chan Reason, 1)
		go func() {
			defer GinkgoRecover()
			first <- rejected(used).Reason
		}()
		Eventually(entered).Should(Receive())
		var wg sync.WaitGroup
		reasons := make(chan Reason, 9)
		for range 9 {
			wg.Go(func() {
				defer GinkgoRecover()
				reasons <- rejected(used).Reason
			})
		}

		close(hold)
		wg.Wait()
		close(reasons)

		Eventually(first).Should(Receive(Equal(ReasonProviderUnavailable)))
		for r := range reasons {
			Expect(r).To(Equal(ReasonProviderUnavailable))
		}
		Expect(f.describeCalls()).To(Equal(2))
	})

	It("returns ProviderUnavailable when the describe fails, and keeps the description", func() {
		first := f.mustResolve(req)
		f.prov.set(func() { f.prov.describeErr = status.Error(codes.Unavailable, "cloud throttled") })

		e := rejected(first.CA)

		Expect(e.Reason).To(Equal(ReasonProviderUnavailable))
		Expect(e.RetryAfterSeconds).To(Equal(int32(0)))
		Expect(e.Message).To(ContainSubstring("DescribeCluster"))
		Expect(f.mustResolve(req)).To(Equal(first))
	})

	It("returns ProviderUnavailable, not CAMismatch, inside the minute after a failed describe", func() {
		used := f.mustResolve(req).CA
		f.prov.set(func() { f.prov.describeErr = status.Error(codes.Unavailable, "cloud throttled") })
		Expect(rejected(used).Reason).To(Equal(ReasonProviderUnavailable))

		f.clk.Step(10 * time.Second)
		e := rejected(used)

		Expect(e.Reason).To(Equal(ReasonProviderUnavailable))
		Expect(e.Message).To(ContainSubstring("DescribeCluster"))
		Expect(f.describeCalls()).To(Equal(2))

		f.prov.set(func() { f.prov.describeErr = nil })
		f.clk.Step(time.Minute)
		Expect(rejected(used).Reason).To(Equal(ReasonCAMismatch))
		f.clk.Step(10 * time.Second)
		Expect(rejected(used).Reason).To(Equal(ReasonCAMismatch))
		Expect(f.describeCalls()).To(Equal(3))
	})

	It("returns ProviderUnavailable without a provider call when nothing is held for the cluster", func() {
		e := rejected(nil)

		Expect(e.Reason).To(Equal(ReasonProviderUnavailable))
		Expect(f.describeCalls()).To(Equal(0))
	})

	It("has the request retried in a second, without a provider call, when the bundle changed since the request used it", func() {
		stale := f.mustResolve(req).CA
		f.cloud.SetCA(selfSignedCA())
		Expect(rejected(stale).RetryAfterSeconds).To(Equal(int32(1)))
		Expect(f.describeCalls()).To(Equal(2))

		e := rejected(stale)

		Expect(e.Reason).To(Equal(ReasonProviderUnavailable))
		Expect(e.RetryAfterSeconds).To(Equal(int32(1)))
		Expect(f.describeCalls()).To(Equal(2))
	})

	It("returns the error Resolve would return when the cluster's provider-config is no longer valid", func() {
		used := f.mustResolve(req).CA
		req.Config = []byte("not json")

		e := rejected(used)

		Expect(e.Reason).To(Equal(ReasonConfigInvalid))
		Expect(f.describeCalls()).To(Equal(1))
	})
})
