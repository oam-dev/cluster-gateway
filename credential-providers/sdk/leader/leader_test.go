package leader

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	coordinationv1 "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	coordinationv1client "k8s.io/client-go/kubernetes/typed/coordination/v1"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"
)

const (
	ns    = "vela-system"
	lease = "credential-provider-aws"
)

type recorder struct {
	mu     sync.Mutex
	events []string
}

func (r *recorder) add(e string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, e)
}

func (r *recorder) list() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.events...)
}

func config(client kubernetes.Interface, id string, r *recorder) Config {
	return Config{
		Client:        client,
		Namespace:     ns,
		LeaseName:     lease,
		Identity:      id,
		LeaseDuration: time.Second,
		RenewDeadline: 400 * time.Millisecond,
		RetryPeriod:   100 * time.Millisecond,
		OnStarted: func(ctx context.Context) {
			r.add("started:" + id)
			<-ctx.Done()
		},
		OnStopped: func() { r.add("stopped:" + id) },
	}
}

type hangingClient struct {
	*fake.Clientset
	hang *atomic.Bool
}

func (h hangingClient) CoordinationV1() coordinationv1client.CoordinationV1Interface {
	return hangingCoordination{h.Clientset.CoordinationV1(), h.hang}
}

type hangingCoordination struct {
	coordinationv1client.CoordinationV1Interface
	hang *atomic.Bool
}

func (h hangingCoordination) Leases(namespace string) coordinationv1client.LeaseInterface {
	return hangingLeases{h.CoordinationV1Interface.Leases(namespace), h.hang}
}

type hangingLeases struct {
	coordinationv1client.LeaseInterface
	hang *atomic.Bool
}

func (h hangingLeases) Get(ctx context.Context, name string, opts metav1.GetOptions) (*coordinationv1.Lease, error) {
	if h.hang.Load() {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return h.LeaseInterface.Get(ctx, name, opts)
}

func (h hangingLeases) Update(ctx context.Context, l *coordinationv1.Lease, opts metav1.UpdateOptions) (*coordinationv1.Lease, error) {
	if h.hang.Load() {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return h.LeaseInterface.Update(ctx, l, opts)
}

type running struct {
	cancel   context.CancelFunc
	done     chan error
	finished chan struct{}
}

func start(c Config) running {
	ctx, cancel := context.WithCancel(context.Background())
	run := running{cancel: cancel, done: make(chan error, 1), finished: make(chan struct{})}
	go func() {
		run.done <- Run(ctx, c)
		close(run.finished)
	}()
	DeferCleanup(func() {
		cancel()
		Eventually(run.finished, 2*time.Second).Should(BeClosed())
	})
	return run
}

func holder(client *fake.Clientset) string {
	l, err := client.CoordinationV1().Leases(ns).Get(context.Background(), lease, metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred())
	return ptr.Deref(l.Spec.HolderIdentity, "")
}

var _ = Describe("LeaseName", func() {
	It("prefixes the provider name", func() {
		Expect(LeaseName("aws")).To(Equal(lease))
	})
})

var _ = Describe("Run", func() {
	var (
		client *fake.Clientset
		r      *recorder
	)

	BeforeEach(func() {
		client = fake.NewClientset()
		r = &recorder{}
	})

	It("becomes leader and holds the Lease", func() {
		start(config(client, "a", r))
		Eventually(r.list, 2*time.Second).Should(ContainElement("started:a"))
		Expect(holder(client)).To(Equal("a"))
	})

	It("hands leadership to the other instance when the leader stops", func() {
		a := start(config(client, "a", r))
		b := start(config(client, "b", r))
		Eventually(func() int { return len(r.list()) }, 2*time.Second).Should(Equal(1))
		Consistently(func() int { return len(r.list()) }, 300*time.Millisecond).Should(Equal(1))

		first, second := "a", "b"
		stop := a
		if r.list()[0] == "started:b" {
			first, second, stop = "b", "a", b
		}
		stop.cancel()
		Eventually(r.list, 3*time.Second).Should(ContainElement("started:" + second))
		Expect(r.list()).To(Equal([]string{"started:" + first, "stopped:" + first, "started:" + second}))
	})

	It("does not take a Lease another holder renews", func() {
		now := metav1.NewMicroTime(time.Now())
		_, err := client.CoordinationV1().Leases(ns).Create(context.Background(), &coordinationv1.Lease{
			ObjectMeta: metav1.ObjectMeta{Name: lease, Namespace: ns},
			Spec: coordinationv1.LeaseSpec{
				HolderIdentity:       ptr.To("other"),
				LeaseDurationSeconds: ptr.To[int32](15),
				AcquireTime:          &now,
				RenewTime:            &now,
			},
		}, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())

		start(config(client, "a", r))
		Consistently(r.list, 300*time.Millisecond).Should(BeEmpty())
	})

	It("returns nil and releases the Lease when ctx ends", func() {
		a := start(config(client, "a", r))
		Eventually(r.list, 2*time.Second).Should(ContainElement("started:a"))
		a.cancel()
		Eventually(a.done, 2*time.Second).Should(Receive(BeNil()))
		Expect(holder(client)).To(BeEmpty())
		Expect(r.list()).To(Equal([]string{"started:a", "stopped:a"}))
	})

	It("stops leading when renewal fails and leads again once the API recovers", func() {
		var failing atomic.Bool
		client.PrependReactor("update", "leases", func(k8stesting.Action) (bool, runtime.Object, error) {
			if failing.Load() {
				return true, nil, errors.New("api unavailable")
			}
			return false, nil, nil
		})
		c := config(client, "a", r)
		start(c)
		Eventually(r.list, 2*time.Second).Should(Equal([]string{"started:a"}))

		failing.Store(true)
		Eventually(r.list, c.RenewDeadline+2*c.RetryPeriod+100*time.Millisecond).
			Should(Equal([]string{"started:a", "stopped:a"}))

		failing.Store(false)
		Eventually(r.list, 3*time.Second).Should(Equal([]string{"started:a", "stopped:a", "started:a"}))
	})

	It("stops leading within the renew deadline when the API hangs", func() {
		var hang atomic.Bool
		var once sync.Once
		cancelled := make(chan struct{})
		c := config(hangingClient{client, &hang}, "a", r)
		c.OnStarted = func(ctx context.Context) {
			r.add("started:a")
			<-ctx.Done()
			once.Do(func() { close(cancelled) })
		}
		start(c)
		DeferCleanup(func() { hang.Store(false) })
		Eventually(r.list, 2*time.Second).Should(ContainElement("started:a"))

		hang.Store(true)
		Eventually(cancelled, c.RenewDeadline+2*c.RetryPeriod+100*time.Millisecond).Should(BeClosed())
	})

	It("rejects a renew deadline not shorter than the lease", func() {
		c := config(client, "a", r)
		c.RenewDeadline = c.LeaseDuration
		done := make(chan error, 1)
		go func() { done <- Run(context.Background(), c) }()
		Eventually(done, time.Second).Should(Receive(HaveOccurred()))
	})

	It("rejects a lease shorter than one second without touching the API", func() {
		c := config(client, "a", r)
		c.LeaseDuration = 600 * time.Millisecond
		done := make(chan error, 1)
		go func() { done <- Run(context.Background(), c) }()
		Eventually(done, time.Second).Should(Receive(MatchError(ContainSubstring("whole seconds"))))
		Expect(r.list()).To(BeEmpty())
		Expect(client.Actions()).To(BeEmpty())
	})

	It("rejects a lease that is not a whole number of seconds without touching the API", func() {
		c := config(client, "a", r)
		c.LeaseDuration = 1500 * time.Millisecond
		done := make(chan error, 1)
		go func() { done <- Run(context.Background(), c) }()
		Eventually(done, time.Second).Should(Receive(MatchError(ContainSubstring("whole number of seconds"))))
		Expect(client.Actions()).To(BeEmpty())
	})
})
