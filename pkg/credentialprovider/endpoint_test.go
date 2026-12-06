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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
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
	)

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
	)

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

	It("refuses a name that resolves to no address", func() {
		resolved = nil

		_, err := DialContext(context.Background(), "tcp", "spoke.example.com:443")

		Expect(err).To(MatchError(ContainSubstring("spoke.example.com")))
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
		dialDenied = func(netip.Addr) bool { return false }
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
