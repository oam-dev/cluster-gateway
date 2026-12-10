package cache

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	clocktesting "k8s.io/utils/clock/testing"
)

var (
	errUnavailable = errors.New("cloud unavailable")
	errDenied      = errors.New("access denied")
	classifier     = Classifier{
		IsUnavailable: func(err error) bool { return errors.Is(err, errUnavailable) },
		IsDenied:      func(err error) bool { return errors.Is(err, errDenied) },
	}
	start = time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
)

var _ = Describe("NewKey", func() {
	It("matches for the same input and differs for another cluster or config", func() {
		Expect(NewKey("c1", []byte(`{"a":1}`))).To(Equal(NewKey("c1", []byte(`{"a":1}`))))
		Expect(NewKey("c1", []byte(`{"a":1}`))).NotTo(Equal(NewKey("c1", []byte(`{"a":2}`))))
		Expect(NewKey("c1", []byte(`{"a":1}`))).NotTo(Equal(NewKey("c2", []byte(`{"a":1}`))))
	})
})

var _ = Describe("Credentials", func() {
	var (
		clk   *clocktesting.FakeClock
		creds *Credentials[string]
		key   Key
		calls atomic.Int32
		value string
		exp   func() time.Time
		fail  error
		mint  func(context.Context) (string, time.Time, error)
	)

	BeforeEach(func() {
		clk = clocktesting.NewFakeClock(start)
		creds = NewCredentials[string](clk, classifier)
		key = NewKey("c1", []byte(`{"role":"a"}`))
		calls.Store(0)
		value = "token-1"
		exp = func() time.Time { return clk.Now().Add(14 * time.Minute) }
		fail = nil
		mint = func(context.Context) (string, time.Time, error) {
			calls.Add(1)
			if fail != nil {
				return "", time.Time{}, fail
			}
			return value, exp(), nil
		}
	})

	get := func() (string, bool, error) { return creds.Get(context.Background(), key, mint) }

	It("serves from the cache while half of the life is left", func() {
		v, fromCache, err := get()
		Expect(err).NotTo(HaveOccurred())
		Expect(v).To(Equal("token-1"))
		Expect(fromCache).To(BeFalse())
		Expect(calls.Load()).To(BeEquivalentTo(1))

		clk.SetTime(start.Add(6*time.Minute + 59*time.Second))
		value = "token-2"
		v, fromCache, err = get()
		Expect(err).NotTo(HaveOccurred())
		Expect(v).To(Equal("token-1"))
		Expect(fromCache).To(BeTrue())
		Expect(calls.Load()).To(BeEquivalentTo(1))

		clk.SetTime(start.Add(7*time.Minute + 1*time.Second))
		v, fromCache, err = get()
		Expect(err).NotTo(HaveOccurred())
		Expect(v).To(Equal("token-2"))
		Expect(fromCache).To(BeFalse())
		Expect(calls.Load()).To(BeEquivalentTo(2))
	})

	It("mints for a changed config", func() {
		_, _, err := get()
		Expect(err).NotTo(HaveOccurred())
		key = NewKey("c1", []byte(`{"role":"b"}`))
		_, fromCache, err := get()
		Expect(err).NotTo(HaveOccurred())
		Expect(fromCache).To(BeFalse())
		Expect(calls.Load()).To(BeEquivalentTo(2))
	})

	It("mints every time and stores nothing for a zero expiry", func() {
		exp = func() time.Time { return time.Time{} }
		for range 3 {
			_, fromCache, err := get()
			Expect(err).NotTo(HaveOccurred())
			Expect(fromCache).To(BeFalse())
		}
		Expect(calls.Load()).To(BeEquivalentTo(3))
		fail = errUnavailable
		_, _, err := get()
		Expect(err).To(MatchError(errUnavailable))
	})

	It("runs one mint for 50 concurrent callers", func() {
		release := make(chan struct{})
		mint = func(context.Context) (string, time.Time, error) {
			calls.Add(1)
			<-release
			return "shared", clk.Now().Add(14 * time.Minute), nil
		}
		results := make([]string, 50)
		var wg sync.WaitGroup
		for i := range results {
			wg.Go(func() {
				defer GinkgoRecover()
				v, _, err := get()
				Expect(err).NotTo(HaveOccurred())
				results[i] = v
			})
		}
		Eventually(calls.Load).Should(BeEquivalentTo(1))
		close(release)
		wg.Wait()
		Expect(calls.Load()).To(BeEquivalentTo(1))
		Expect(results).To(HaveEach("shared"))
	})

	It("serves the cached value when the cloud is unavailable and 30 seconds are left", func() {
		_, _, err := get()
		Expect(err).NotTo(HaveOccurred())
		fail = errUnavailable

		clk.SetTime(start.Add(8 * time.Minute))
		v, fromCache, err := get()
		Expect(err).NotTo(HaveOccurred())
		Expect(v).To(Equal("token-1"))
		Expect(fromCache).To(BeTrue())
		Expect(calls.Load()).To(BeEquivalentTo(2))

		clk.SetTime(start.Add(13*time.Minute + 31*time.Second))
		_, _, err = get()
		Expect(err).To(MatchError(errUnavailable))
	})

	It("returns the unavailable error without a cached entry", func() {
		fail = errUnavailable
		_, _, err := get()
		Expect(err).To(MatchError(errUnavailable))
	})

	It("drops the entry when the mint is denied", func() {
		_, _, err := get()
		Expect(err).NotTo(HaveOccurred())
		clk.SetTime(start.Add(8 * time.Minute))
		fail = errDenied
		_, _, err = get()
		Expect(err).To(MatchError(errDenied))

		fail = nil
		value = "token-2"
		v, fromCache, err := get()
		Expect(err).NotTo(HaveOccurred())
		Expect(v).To(Equal("token-2"))
		Expect(fromCache).To(BeFalse())
		Expect(calls.Load()).To(BeEquivalentTo(3))
	})

	DescribeTable("removes entries",
		func(remove func()) {
			_, _, err := get()
			Expect(err).NotTo(HaveOccurred())
			remove()
			_, fromCache, err := get()
			Expect(err).NotTo(HaveOccurred())
			Expect(fromCache).To(BeFalse())
			Expect(calls.Load()).To(BeEquivalentTo(2))
		},
		Entry("Drop", func() { creds.Drop(key) }),
		Entry("Clear", func() { creds.Clear() }),
	)

	DescribeTable("does not store a mint that was in flight when entries were removed",
		func(remove func()) {
			release := make(chan struct{})
			started := make(chan struct{})
			mint = func(context.Context) (string, time.Time, error) {
				if calls.Add(1) == 1 {
					close(started)
					<-release
				}
				return value, exp(), nil
			}
			done := make(chan error, 1)
			go func() {
				_, _, err := get()
				done <- err
			}()
			Eventually(started).Should(BeClosed())
			remove()
			close(release)
			Eventually(done).Should(Receive(BeNil()))

			_, fromCache, err := get()
			Expect(err).NotTo(HaveOccurred())
			Expect(fromCache).To(BeFalse())
			Expect(calls.Load()).To(BeEquivalentTo(2))
		},
		Entry("Drop", func() { creds.Drop(key) }),
		Entry("Clear", func() { creds.Clear() }),
	)

	It("evicts expired entries of other keys when it stores a new one", func() {
		_, _, err := get()
		Expect(err).NotTo(HaveOccurred())
		clk.Step(15 * time.Minute)
		other := NewKey("c2", []byte(`{"role":"a"}`))
		_, _, err = creds.Get(context.Background(), other, mint)
		Expect(err).NotTo(HaveOccurred())
		_, ok := creds.lookup(key)
		Expect(ok).To(BeFalse(), "the expired entry of c1 is gone")
		_, ok = creds.lookup(other)
		Expect(ok).To(BeTrue())
	})

	It("finishes the mint for other waiters when the first caller is cancelled", func() {
		release := make(chan struct{})
		mintCtx := make(chan context.Context, 1)
		mint = func(ctx context.Context) (string, time.Time, error) {
			calls.Add(1)
			mintCtx <- ctx
			<-release
			return "shared", clk.Now().Add(14 * time.Minute), nil
		}

		ctx1, cancel := context.WithCancel(context.Background())
		first := make(chan error, 1)
		go func() {
			_, _, err := creds.Get(ctx1, key, mint)
			first <- err
		}()
		var shared context.Context
		Eventually(mintCtx).Should(Receive(&shared))

		second := make(chan string, 1)
		go func() {
			defer GinkgoRecover()
			v, _, err := get()
			Expect(err).NotTo(HaveOccurred())
			second <- v
		}()

		cancel()
		Eventually(first).Should(Receive(MatchError(context.Canceled)))
		Expect(shared.Err()).NotTo(HaveOccurred())
		deadline, ok := shared.Deadline()
		Expect(ok).To(BeTrue())
		Expect(deadline).To(BeTemporally("~", time.Now().Add(MintTimeout), 5*time.Second))

		close(release)
		Eventually(second).Should(Receive(Equal("shared")))
		Expect(calls.Load()).To(BeEquivalentTo(1))
	})
})
