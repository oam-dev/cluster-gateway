package credentialprovider

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/oam-dev/cluster-gateway/pkg/util/dialpolicy"
)

func selfSignedCA() []byte {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	Expect(err).NotTo(HaveOccurred())
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	Expect(err).NotTo(HaveOccurred())
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

var _ = Describe("CheckEndpoint", func() {
	ca := selfSignedCA()

	DescribeTable("accepts",
		func(endpoint string) {
			Expect(CheckEndpoint(endpoint, ca)).To(Succeed())
		},
		Entry("a name with a port", "https://spoke.example.com:443"),
		Entry("a private IPv4 address", "https://10.0.0.5"),
		Entry("a private IPv4 address with a port", "https://192.168.1.1:6443"),
		Entry("a name with a trailing dot", "https://spoke.example.com.:443"),
		Entry("a name that starts with digits", "https://1password.example.com"),
		Entry("a name whose labels are digits but not the last", "https://10.0.0.5.nip.example.com"),
		Entry("the shared address space next to the Alibaba metadata address", "https://100.100.100.201"),
	)

	It("refuses a literal private address under --spoke-dial-policy=private, as the dial would", func() {
		DeferCleanup(SetDialPolicy, dialPolicy)
		Expect(CheckEndpoint("https://10.0.0.5", ca)).To(Succeed(), "private addresses are allowed by default")
		SetDialPolicy(dialpolicy.Private)
		Expect(CheckEndpoint("https://10.0.0.5", ca)).To(MatchError(ContainSubstring("address 10.0.0.5 is denied (private 10.0.0.0/8, --spoke-dial-policy=private)")))
	})

	DescribeTable("refuses",
		func(endpoint string, caPEM []byte, want string) {
			err := CheckEndpoint(endpoint, caPEM)
			Expect(err).To(MatchError(ContainSubstring(want)))
		},
		Entry("http", "http://spoke.example.com", ca, "scheme must be https"),
		Entry("no host", "https://", ca, "no host"),
		Entry("no host with a port", "https://:443", ca, "no host"),
		Entry("user info", "https://admin@spoke.example.com", ca, "user info"),
		Entry("an empty CA", "https://spoke.example.com", []byte(nil), "CA holds no PEM certificate"),
		Entry("a garbage CA", "https://spoke.example.com", []byte("not a certificate"), "CA holds no PEM certificate"),
		Entry("a PEM block that is not a certificate", "https://spoke.example.com",
			pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("garbage")}), "CA holds no PEM certificate"),
		Entry("localhost", "https://localhost", ca, "localhost is denied"),
		Entry("LOCALHOST. with a trailing dot", "https://LOCALHOST.", ca, "localhost is denied"),
		Entry("IPv4 loopback", "https://127.0.0.1", ca, "address 127.0.0.1 is denied"),
		Entry("IPv6 loopback", "https://[::1]", ca, "address ::1 is denied"),
		Entry("the cloud metadata address", "https://169.254.169.254", ca, "address 169.254.169.254 is denied"),
		Entry("IPv6 link-local", "https://[fe80::1]", ca, "address fe80::1 is denied"),
		Entry("IPv6 link-local with a zone", "https://[fe80::1%25eth0]", ca, "address fe80::1%eth0 is denied"),
		Entry("IPv4 unspecified", "https://0.0.0.0", ca, "address 0.0.0.0 is denied"),
		Entry("IPv6 unspecified", "https://[::]", ca, "address :: is denied"),
		Entry("IPv4 multicast", "https://224.0.0.1", ca, "address 224.0.0.1 is denied"),
		Entry("IPv6 multicast", "https://[ff02::1]", ca, "address ff02::1 is denied"),
		Entry("IPv4-mapped loopback", "https://[::ffff:127.0.0.1]", ca, "address ::ffff:127.0.0.1 is denied"),
		Entry("IPv4-mapped metadata address", "https://[::ffff:169.254.169.254]", ca, "address ::ffff:169.254.169.254 is denied"),
		Entry("localhost with two trailing dots", "https://localhost..", ca, "localhost is denied"),
		Entry("a name under .localhost", "https://api.LocalHost", ca, "localhost is denied"),
		Entry("a name under .localhost with a trailing dot", "https://spoke.localhost.:6443", ca, "localhost is denied"),
		Entry("loopback with a trailing dot", "https://127.0.0.1.", ca, "address 127.0.0.1 is denied"),
		Entry("loopback as one decimal number", "https://2130706433", ca, "not a valid IP address"),
		Entry("loopback in short form", "https://127.1", ca, "not a valid IP address"),
		Entry("loopback in hex", "https://0x7f.1", ca, "not a valid IP address"),
		Entry("loopback as one hex number", "https://0x7F000001", ca, "not a valid IP address"),
		Entry("loopback in octal", "https://0177.0.0.1", ca, "not a valid IP address"),
		Entry("this network", "https://0.1.2.3", ca, "address 0.1.2.3 is denied"),
		Entry("the IPv6 cloud metadata address", "https://[fd00:ec2::254]", ca, "address fd00:ec2::254 is denied"),
		Entry("the AWS Pod Identity address", "https://[fd00:ec2::23]", ca, "address fd00:ec2::23 is denied"),
		Entry("the AWS IPv6 DNS address", "https://[fd00:ec2::2]", ca, "address fd00:ec2::2 is denied"),
		Entry("the IPv6 cloud metadata address with a zone", "https://[fd00:ec2::254%25eth0]", ca, "address fd00:ec2::254%eth0 is denied"),
		Entry("the Alibaba Cloud metadata address", "https://100.100.100.200", ca, "address 100.100.100.200 is denied"),
		Entry("the IPv4-mapped Alibaba Cloud metadata address", "https://[::ffff:100.100.100.200]", ca, "address ::ffff:100.100.100.200 is denied"),
	)

	It("quotes no more than 256 characters of the endpoint", func() {
		err := CheckEndpoint("http://"+strings.Repeat("a", 1000)+".example.com", ca)

		Expect(err).To(MatchError(ContainSubstring("scheme must be https")))
		Expect(len(err.Error())).To(BeNumerically("<", 300))
	})

	It("does not echo a password from the endpoint", func() {
		err := CheckEndpoint("https://admin:s3cret@spoke.example.com", ca)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).NotTo(ContainSubstring("s3cret"))
	})
})

var _ = Describe("DialContext", func() {
	var (
		listener net.Listener
		accepted chan net.Conn
		resolved []net.IPAddr
		lookedUp []string
	)

	BeforeEach(func() {
		var err error
		listener, err = net.Listen("tcp", "127.0.0.1:0")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(listener.Close)
		accepted = make(chan net.Conn, 1)
		// Locals: the goroutine can outlive the spec, and the next BeforeEach reassigns the variables.
		l, ch := listener, accepted
		go func() {
			defer GinkgoRecover()
			conn, err := l.Accept()
			if err == nil {
				ch <- conn
			}
		}()

		lookedUp = nil
		original := lookupIPAddr
		lookupIPAddr = func(_ context.Context, host string) ([]net.IPAddr, error) {
			lookedUp = append(lookedUp, host)
			return resolved, nil
		}
		DeferCleanup(func() { lookupIPAddr = original })
	})

	port := func() string {
		return strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)
	}

	It("refuses a name that resolves to a denied address and makes no connection", func() {
		resolved = []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}

		_, err := DialContext(context.Background(), "tcp", net.JoinHostPort("spoke.example.com", port()))

		Expect(err).To(MatchError(And(ContainSubstring("spoke.example.com"), ContainSubstring("127.0.0.1"))))
		Consistently(accepted, 200*time.Millisecond).ShouldNot(Receive())
	})

	It("refuses a name that resolves to one allowed and one denied address", func() {
		resolved = []net.IPAddr{{IP: net.ParseIP("10.0.0.5")}, {IP: net.ParseIP("169.254.169.254")}}

		_, err := DialContext(context.Background(), "tcp", "spoke.example.com:443")

		Expect(err).To(MatchError(And(ContainSubstring("spoke.example.com"), ContainSubstring("169.254.169.254"))))
	})

	It("allows a private address by default and refuses it with --spoke-dial-policy=private", func() {
		DeferCleanup(SetDialPolicy, dialPolicy)
		resolved = []net.IPAddr{{IP: net.ParseIP("10.0.0.5")}}
		originalDial := dialAddr
		dialAddr = func(context.Context, string, string) (net.Conn, error) {
			client, server := net.Pipe()
			DeferCleanup(server.Close)
			return client, nil
		}
		DeferCleanup(func() { dialAddr = originalDial })

		SetDialPolicy(dialpolicy.None)
		conn, err := DialContext(context.Background(), "tcp", "spoke.example.com:443")
		Expect(err).NotTo(HaveOccurred(), "none must still mean metadata only for Provider clusters")
		Expect(conn.Close()).To(Succeed())

		SetDialPolicy(dialpolicy.Private)
		_, err = DialContext(context.Background(), "tcp", "spoke.example.com:443")
		denied := dialpolicy.AsDenied(err)
		Expect(denied).NotTo(BeNil(), "err = %v", err)
		Expect(denied.Range).To(Equal("private 10.0.0.0/8"))
	})

	It("still refuses metadata addresses with --spoke-dial-policy=none", func() {
		DeferCleanup(SetDialPolicy, dialPolicy)
		SetDialPolicy(dialpolicy.None)
		resolved = []net.IPAddr{{IP: net.ParseIP("169.254.169.254")}}

		_, err := DialContext(context.Background(), "tcp", "spoke.example.com:443")

		Expect(dialpolicy.AsDenied(err)).NotTo(BeNil(), "err = %v", err)
	})

	It("refuses a name that resolves to no address and makes no connection", func() {
		resolved = nil

		_, err := DialContext(context.Background(), "tcp", net.JoinHostPort("spoke.example.com", port()))

		Expect(err).To(MatchError(ContainSubstring("spoke.example.com")))
		Consistently(accepted, 200*time.Millisecond).ShouldNot(Receive())
	})

	DescribeTable("refuses a denied address in another form and makes no connection",
		func(ia net.IPAddr, want string) {
			resolved = []net.IPAddr{ia}

			_, err := DialContext(context.Background(), "tcp", net.JoinHostPort("spoke.example.com", port()))

			Expect(err).To(MatchError(ContainSubstring("address " + want + " of host spoke.example.com is refused")))
			Consistently(accepted, 200*time.Millisecond).ShouldNot(Receive())
		},
		Entry("a 16-byte IPv4-mapped metadata address", net.IPAddr{IP: net.ParseIP("::ffff:169.254.169.254").To16()}, "169.254.169.254"),
		Entry("a 16-byte IPv4-mapped loopback address", net.IPAddr{IP: net.IPv4(127, 0, 0, 1).To16()}, "127.0.0.1"),
		Entry("a zoned IPv6 link-local address", net.IPAddr{IP: net.ParseIP("fe80::1"), Zone: "eth0"}, "fe80::1%eth0"),
		Entry("a zoned IPv6 metadata address", net.IPAddr{IP: net.ParseIP("fd00:ec2::254"), Zone: "eth0"}, "fd00:ec2::254%eth0"),
	)

	It("gives each address its own share of the deadline, so a blackholed first address does not use all of it", func() {
		original := dialDenied
		dialDenied = func(netip.Addr) string { return "" }
		DeferCleanup(func() { dialDenied = original })
		resolved = []net.IPAddr{{IP: net.ParseIP("10.255.255.1")}, {IP: net.ParseIP("127.0.0.1")}}
		originalDial := dialAddr
		dialAddr = func(ctx context.Context, network, address string) (net.Conn, error) {
			if address == net.JoinHostPort("10.255.255.1", port()) {
				<-ctx.Done() // blackholed: no answer until the attempt's own time is up
				return nil, ctx.Err()
			}
			return originalDial(ctx, network, address)
		}
		DeferCleanup(func() { dialAddr = originalDial })
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		DeferCleanup(cancel)

		conn, err := DialContext(ctx, "tcp", net.JoinHostPort("spoke.example.com", port()))

		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(conn.Close)
		Expect(conn.RemoteAddr().String()).To(Equal(listener.Addr().String()))
		var server net.Conn
		Eventually(accepted).Should(Receive(&server))
		DeferCleanup(server.Close)
	})

	It("returns the lookup error", func() {
		lookupIPAddr = func(context.Context, string) ([]net.IPAddr, error) {
			return nil, errors.New("no such host")
		}

		_, err := DialContext(context.Background(), "tcp", "spoke.example.com:443")

		Expect(err).To(MatchError(ContainSubstring("no such host")))
	})

	It("connects to the resolved address when it is allowed", func() {
		original := dialDenied
		dialDenied = func(netip.Addr) string { return "" }
		DeferCleanup(func() { dialDenied = original })
		resolved = []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}

		conn, err := DialContext(context.Background(), "tcp", net.JoinHostPort("spoke.example.com", port()))

		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(conn.Close)
		Expect(lookedUp).To(Equal([]string{"spoke.example.com"}))
		Expect(conn.RemoteAddr().String()).To(Equal(listener.Addr().String()))
		var server net.Conn
		Eventually(accepted).Should(Receive(&server))
		DeferCleanup(server.Close)
	})
})
