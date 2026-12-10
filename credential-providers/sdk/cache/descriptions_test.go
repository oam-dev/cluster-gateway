package cache

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	clocktesting "k8s.io/utils/clock/testing"
)

var _ = Describe("Descriptions", func() {
	var (
		clk      *clocktesting.FakeClock
		descs    *Descriptions[string]
		key      Key
		calls    atomic.Int32
		fail     error
		describe func(context.Context) (string, error)
	)

	BeforeEach(func() {
		clk = clocktesting.NewFakeClock(start)
		descs = NewDescriptions[string](clk)
		key = NewKey("c1", []byte(`{}`))
		calls.Store(0)
		fail = nil
		describe = func(context.Context) (string, error) {
			n := calls.Add(1)
			if fail != nil {
				return "", fail
			}
			return []string{"", "d1", "d2", "d3"}[n], nil
		}
	})

	get := func(maxAge time.Duration) (string, time.Time, bool, error) {
		return descs.Get(context.Background(), key, maxAge, describe)
	}

	It("describes on the first call and stamps the clock time", func() {
		v, observedAt, fromCache, err := get(5 * time.Minute)
		Expect(err).NotTo(HaveOccurred())
		Expect(v).To(Equal("d1"))
		Expect(observedAt).To(Equal(start))
		Expect(fromCache).To(BeFalse())
	})

	It("serves answers younger than maxAge from the cache", func() {
		_, _, _, err := get(5 * time.Minute)
		Expect(err).NotTo(HaveOccurred())

		clk.SetTime(start.Add(4*time.Minute + 59*time.Second))
		v, observedAt, fromCache, err := get(5 * time.Minute)
		Expect(err).NotTo(HaveOccurred())
		Expect(v).To(Equal("d1"))
		Expect(observedAt).To(Equal(start))
		Expect(fromCache).To(BeTrue())

		clk.SetTime(start.Add(5 * time.Minute))
		v, observedAt, fromCache, err = get(5 * time.Minute)
		Expect(err).NotTo(HaveOccurred())
		Expect(v).To(Equal("d2"))
		Expect(observedAt).To(Equal(start.Add(5 * time.Minute)))
		Expect(fromCache).To(BeFalse())
		Expect(calls.Load()).To(BeEquivalentTo(2))
	})

	It("always describes for maxAge 0", func() {
		_, _, _, err := get(0)
		Expect(err).NotTo(HaveOccurred())
		v, _, fromCache, err := get(0)
		Expect(err).NotTo(HaveOccurred())
		Expect(v).To(Equal("d2"))
		Expect(fromCache).To(BeFalse())
		Expect(calls.Load()).To(BeEquivalentTo(2))
	})

	It("returns the error and keeps the previous answer", func() {
		_, _, _, err := get(0)
		Expect(err).NotTo(HaveOccurred())
		failure := errors.New("cloud unavailable")
		fail = failure
		clk.SetTime(start.Add(time.Minute))
		_, _, _, err = get(0)
		Expect(err).To(MatchError(failure))

		v, observedAt, fromCache, err := get(time.Hour)
		Expect(err).NotTo(HaveOccurred())
		Expect(v).To(Equal("d1"))
		Expect(observedAt).To(Equal(start))
		Expect(fromCache).To(BeTrue())
	})

	It("shares one describe call between concurrent callers", func() {
		release := make(chan struct{})
		describe = func(context.Context) (string, error) {
			calls.Add(1)
			<-release
			return "shared", nil
		}
		results := make(chan string, 2)
		for range 2 {
			go func() {
				defer GinkgoRecover()
				v, _, _, err := get(5 * time.Minute)
				Expect(err).NotTo(HaveOccurred())
				results <- v
			}()
		}
		Eventually(calls.Load).Should(BeEquivalentTo(1))
		close(release)
		Eventually(results).Should(Receive(Equal("shared")))
		Eventually(results).Should(Receive(Equal("shared")))
		Expect(calls.Load()).To(BeEquivalentTo(1))
	})

	It("does not store a describe that was in flight when Clear ran", func() {
		release := make(chan struct{})
		started := make(chan struct{})
		inner := describe
		describe = func(ctx context.Context) (string, error) {
			if calls.Load() == 0 {
				close(started)
				<-release
			}
			return inner(ctx)
		}
		done := make(chan error, 1)
		go func() {
			_, _, _, err := get(5 * time.Minute)
			done <- err
		}()
		Eventually(started).Should(BeClosed())
		descs.Clear()
		close(release)
		Eventually(done).Should(Receive(BeNil()))

		v, _, fromCache, err := get(5 * time.Minute)
		Expect(err).NotTo(HaveOccurred())
		Expect(v).To(Equal("d2"))
		Expect(fromCache).To(BeFalse())
	})
})
