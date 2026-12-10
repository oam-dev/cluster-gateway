package credentialprovider

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/grpc/connectivity"
)

var _ = Describe("clients", func() {
	It("does not let callers holding an older and a newer registration close each other's connection", func() {
		DeferCleanup(func(d time.Duration) { retireAfter = d }, retireAfter)
		retireAfter = 100 * time.Millisecond
		ca, _ := newServingPair()
		c := newClients(time.Now)
		older := &registration{endpoint: "127.0.0.1:1001", ca: ca, seq: 1, secretName: "r"}
		newer := &registration{endpoint: "127.0.0.1:1002", ca: ca, seq: 2, secretName: "r"}
		cc, e := c.get("fake", newer)
		Expect(e).To(BeNil())
		DeferCleanup(func() { _ = cc.Close() }) // the spec ends with it closed

		again, e := c.get("fake", older)

		Expect(e).To(BeNil())
		Expect(again).To(BeIdenticalTo(cc))
		Expect(cc.GetState()).NotTo(Equal(connectivity.Shutdown))

		newest := &registration{endpoint: "127.0.0.1:1003", ca: ca, seq: 3, secretName: "r"}
		rebuilt, e := c.get("fake", newest)
		Expect(e).To(BeNil())
		DeferCleanup(rebuilt.Close)
		Expect(rebuilt).NotTo(BeIdenticalTo(cc))
		Eventually(cc.GetState).Should(Equal(connectivity.Shutdown))
	})

	It("keeps the old connection open for retireAfter when the CA bundle changes, so calls on it finish", func() {
		DeferCleanup(func(d time.Duration) { retireAfter = d }, retireAfter)
		retireAfter = 300 * time.Millisecond
		caA, _ := newServingPair()
		caB, _ := newServingPair()
		c := newClients(time.Now)
		cc, e := c.get("fake", &registration{endpoint: "127.0.0.1:1001", ca: caA, seq: 1, secretName: "r"})
		Expect(e).To(BeNil())
		DeferCleanup(func() { _ = cc.Close() })

		bundle := append(append([]byte{}, caA...), caB...) // step 1 of a provider CA change
		rebuilt, e := c.get("fake", &registration{endpoint: "127.0.0.1:1001", ca: bundle, seq: 2, secretName: "r"})
		Expect(e).To(BeNil())
		DeferCleanup(rebuilt.Close)
		Expect(rebuilt).NotTo(BeIdenticalTo(cc))
		Consistently(cc.GetState, 200*time.Millisecond).ShouldNot(Equal(connectivity.Shutdown))
		Eventually(cc.GetState).Should(Equal(connectivity.Shutdown))
	})

	It("keeps the connection when a newer registration is malformed", func() {
		ca, _ := newServingPair()
		c := newClients(time.Now)
		cc, e := c.get("fake", &registration{endpoint: "127.0.0.1:1001", ca: ca, seq: 1, secretName: "r"})
		Expect(e).To(BeNil())
		DeferCleanup(cc.Close)

		_, e = c.get("fake", &registration{endpoint: "no-port", ca: ca, seq: 2, secretName: "r"})
		Expect(e).NotTo(BeNil())
		Expect(e.Reason).To(Equal(ReasonProviderNotRegistered))
		_, e = c.get("fake", &registration{endpoint: "127.0.0.1:1002", ca: []byte("not a PEM"), seq: 3, secretName: "r"})
		Expect(e).NotTo(BeNil())

		Expect(cc.GetState()).NotTo(Equal(connectivity.Shutdown))
	})

	// gRPC redials a connection that is not Ready under backoff by itself; this spec checks only that
	// reset leaves such a connection in place instead of closing it.
	It("keeps a connection that is not Ready", func() {
		ca, _ := newServingPair()
		c := newClients(time.Now)
		reg := &registration{endpoint: "127.0.0.1:1001", ca: ca, seq: 1}
		cc, e := c.get("fake", reg)
		Expect(e).To(BeNil())
		DeferCleanup(cc.Close)

		c.reset("fake", cc)

		again, e := c.get("fake", reg)
		Expect(e).To(BeNil())
		Expect(again).To(BeIdenticalTo(cc))
		Expect(cc.GetState()).NotTo(Equal(connectivity.Shutdown))
	})
})
