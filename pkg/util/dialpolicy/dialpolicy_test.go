package dialpolicy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"sync"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestDialPolicy(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Spoke dial policy Suite")
}

var _ = Describe("Parse", func() {
	DescribeTable("accepts the three policies", func(s string, want Policy) {
		Expect(Parse(s)).To(Equal(want))
	},
		Entry(nil, "none", None),
		Entry(nil, "metadata", Metadata),
		Entry(nil, "private", Private),
	)

	DescribeTable("refuses anything else", func(s string) {
		_, err := Parse(s)
		Expect(err).To(MatchError(ContainSubstring("want none, metadata or private")))
	},
		Entry(nil, ""),
		Entry(nil, "Private"),
		Entry(nil, "all"),
	)

	It("raises none to metadata for Provider clusters and keeps the others", func() {
		Expect(AtLeastMetadata(None)).To(Equal(Metadata))
		Expect(AtLeastMetadata(Metadata)).To(Equal(Metadata))
		Expect(AtLeastMetadata(Private)).To(Equal(Private))
	})
})

var _ = Describe("Refuses", func() {
	DescribeTable("what each policy refuses", func(addr string, none, metadata, private bool) {
		a := netip.MustParseAddr(addr)
		Expect(Refuses(None, a) != "").To(Equal(none), "none %s", addr)
		Expect(Refuses(Metadata, a) != "").To(Equal(metadata), "metadata %s", addr)
		Expect(Refuses(Private, a) != "").To(Equal(private), "private %s", addr)
	},
		Entry("IPv4 loopback", "127.0.0.1", false, true, true),
		Entry("IPv6 loopback", "::1", false, true, true),
		Entry("AWS, GCP and Azure IMDS", "169.254.169.254", false, true, true),
		Entry("IPv6 link-local", "fe80::1", false, true, true),
		Entry("unspecified", "0.0.0.0", false, true, true),
		Entry("this network", "0.1.2.3", false, true, true),
		Entry("multicast", "224.0.0.1", false, true, true),
		Entry("AWS IMDS IPv6", "fd00:ec2::254", false, true, true),
		Entry("Alibaba Cloud metadata", "100.100.100.200", false, true, true),
		Entry("IPv4-mapped IMDS", "::ffff:169.254.169.254", false, true, true),
		Entry("RFC 1918 10/8", "10.0.0.7", false, false, true),
		Entry("RFC 1918 172.16/12", "172.31.255.1", false, false, true),
		Entry("RFC 1918 192.168/16", "192.168.1.10", false, false, true),
		Entry("CGNAT", "100.64.0.1", false, false, true),
		Entry("IPv6 ULA", "fd12:3456::1", false, false, true),
		Entry("IPv4-mapped RFC 1918", "::ffff:10.0.0.7", false, false, true),
		Entry("public IPv4", "203.0.113.10", false, false, false),
		Entry("just outside 172.16/12", "172.32.0.1", false, false, false),
		Entry("public IPv6", "2001:db8::1", false, false, false),
	)
})

var _ = Describe("DeniedError", func() {
	denied := &DeniedError{Host: "spoke.example.com", Address: "10.0.0.7", Policy: Private, Range: "private 10.0.0.0/8"}

	It("becomes a 403 API status with the stable cause DialDenied that names neither the address nor the host", func() {
		s := denied.Status("spoke-a").ErrStatus
		Expect(s.Code).To(Equal(int32(http.StatusForbidden)))
		Expect(s.Reason).To(Equal(metav1.StatusReasonForbidden))
		Expect(s.Message).To(Equal("DialDenied: cluster spoke-a: the gateway refuses the address of this cluster under --spoke-dial-policy=private; the gateway log names it"))
		Expect(s.Details.Causes).To(ConsistOf(metav1.StatusCause{Type: CauseDialDenied,
			Message: "the gateway refuses the address of this cluster under --spoke-dial-policy=private; the gateway log names it"}))
		for _, secret := range []string{"10.0.0.7", "spoke.example.com", "10.0.0.0/8"} {
			Expect(s.Message).NotTo(ContainSubstring(secret))
			Expect(s.Details.Causes[0].Message).NotTo(ContainSubstring(secret))
		}
	})

	It("keeps the details in Error, for the gateway log", func() {
		Expect(denied.Error()).To(Equal("address 10.0.0.7 of host spoke.example.com is refused by --spoke-dial-policy=private (private 10.0.0.0/8)"))
	})

	It("is found through the wrapping of net.Dialer and net/http", func() {
		wrapped := &url.Error{Op: "Get", URL: "https://spoke.example.com", Err: &net.OpError{Op: "dial", Err: denied}}
		Expect(AsDenied(wrapped)).To(BeIdenticalTo(denied))
		Expect(AsDenied(fmt.Errorf("x: %w", errors.New("other")))).To(BeNil())
	})
})

var _ = Describe("Dialer", func() {
	var (
		mu       sync.Mutex
		answers  [][]net.IPAddr
		lookups  int
		connects []string
	)

	BeforeEach(func() {
		answers, lookups, connects = nil, 0, nil
		DeferCleanup(SetTestHooks(
			func(context.Context, string) ([]net.IPAddr, error) {
				mu.Lock()
				defer mu.Unlock()
				a := answers[min(lookups, len(answers)-1)]
				lookups++
				return a, nil
			},
			func(_ context.Context, _, address string) (net.Conn, error) {
				mu.Lock()
				connects = append(connects, address)
				mu.Unlock()
				client, server := net.Pipe()
				DeferCleanup(server.Close)
				return client, nil
			}))
	})

	ip := func(s ...string) []net.IPAddr {
		out := make([]net.IPAddr, 0, len(s))
		for _, x := range s {
			out = append(out, net.IPAddr{IP: net.ParseIP(x)})
		}
		return out
	}

	It("refuses a name that resolved to a public address before and to a private one now (DNS rebinding)", func() {
		answers = [][]net.IPAddr{ip("203.0.113.10"), ip("10.0.0.7")}
		d := Dialer{Policy: Private}

		conn, err := d.DialContext(context.Background(), "tcp", "spoke.example.com:6443")
		Expect(err).NotTo(HaveOccurred())
		Expect(conn.Close()).To(Succeed())

		_, err = d.DialContext(context.Background(), "tcp", "spoke.example.com:6443")
		denied := AsDenied(err)
		Expect(denied).NotTo(BeNil(), "err = %v", err)
		Expect(*denied).To(Equal(DeniedError{Host: "spoke.example.com", Address: "10.0.0.7", Policy: Private, Range: "private 10.0.0.0/8"}))
		Expect(connects).To(Equal([]string{"203.0.113.10:6443"}), "only the checked public address may be connected to")
	})

	It("connects to the address it checked, not to one from a second lookup", func() {
		answers = [][]net.IPAddr{ip("203.0.113.10"), ip("169.254.169.254")}

		_, err := Dialer{Policy: Metadata}.DialContext(context.Background(), "tcp", "spoke.example.com:443")

		Expect(err).NotTo(HaveOccurred())
		Expect(lookups).To(Equal(1))
		Expect(connects).To(Equal([]string{"203.0.113.10:443"}))
	})

	It("refuses a name with one allowed and one refused address and connects to neither", func() {
		answers = [][]net.IPAddr{ip("203.0.113.10", "169.254.169.254")}

		_, err := Dialer{Policy: Metadata}.DialContext(context.Background(), "tcp", "spoke.example.com:443")

		Expect(AsDenied(err)).NotTo(BeNil())
		Expect(connects).To(BeEmpty())
	})

	It("refuses an IP literal without a lookup", func() {
		_, err := Dialer{Policy: Metadata}.DialContext(context.Background(), "tcp", "169.254.169.254:80")

		Expect(AsDenied(err)).NotTo(BeNil())
		Expect(lookups).To(BeZero())
		Expect(connects).To(BeEmpty())
	})

	It("allows a private address under metadata, so in-VPC spokes keep working", func() {
		answers = [][]net.IPAddr{ip("10.0.0.7")}

		_, err := Dialer{Policy: Metadata}.DialContext(context.Background(), "tcp", "spoke.example.com:6443")

		Expect(err).NotTo(HaveOccurred())
		Expect(connects).To(Equal([]string{"10.0.0.7:6443"}))
	})
})

var _ = Describe("Dialer on a real socket", func() {
	var listener net.Listener

	BeforeEach(func() {
		var err error
		listener, err = net.Listen("tcp", "127.0.0.1:0")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(listener.Close)
		go func() {
			for {
				c, err := listener.Accept()
				if err != nil {
					return
				}
				_ = c.Close()
			}
		}()
	})

	It("connects with policy none, as a plain dialer", func() {
		conn, err := Dialer{Policy: None}.DialContext(context.Background(), "tcp", listener.Addr().String())
		Expect(err).NotTo(HaveOccurred())
		Expect(conn.Close()).To(Succeed())
	})

	It("checks the address in the Control hook, right before the socket connects", func() {
		ctrl := Dialer{Policy: Metadata}.control("spoke.example.com")
		nd := &net.Dialer{Control: ctrl}

		_, err := nd.DialContext(context.Background(), "tcp", listener.Addr().String())

		denied := AsDenied(err)
		Expect(denied).NotTo(BeNil(), "err = %v", err)
		Expect(denied.Host).To(Equal("spoke.example.com"))
		Expect(denied.Address).To(Equal("127.0.0.1"))
		Expect(denied.Range).To(Equal("loopback"))
	})
})
