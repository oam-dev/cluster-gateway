package credentialprovider

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/grpc/connectivity"
)

var _ = Describe("clients", func() {
	It("does not let callers holding an older and a newer registration close each other's connection", func() {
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
		Expect(cc.GetState()).To(Equal(connectivity.Shutdown))
	})

	It("keeps a connection that is not Ready, which redials under backoff by itself", func() {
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
