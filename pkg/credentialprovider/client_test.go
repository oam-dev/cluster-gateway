package credentialprovider

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/grpc/connectivity"
)

var _ = Describe("clients", func() {
	It("does not let callers holding an older and a newer registration close each other's connection", func() {
		ca, _ := newServingPair()
		c := newClients()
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
		Expect(cc.GetState()).To(Equal(connectivity.Shutdown))
	})

	It("closes the connection a failed call used, and only that one", func() {
		ca, _ := newServingPair()
		c := newClients()
		first, e := c.get("fake", &registration{endpoint: "127.0.0.1:1001", ca: ca, seq: 1})
		Expect(e).To(BeNil())

		c.reset("fake", first)
		Expect(first.GetState()).To(Equal(connectivity.Shutdown))
		second, e := c.get("fake", &registration{endpoint: "127.0.0.1:1001", ca: ca, seq: 1})
		Expect(e).To(BeNil())
		DeferCleanup(second.Close)
		Expect(second).NotTo(BeIdenticalTo(first))

		c.reset("fake", first)
		Expect(second.GetState()).NotTo(Equal(connectivity.Shutdown))
	})
})
