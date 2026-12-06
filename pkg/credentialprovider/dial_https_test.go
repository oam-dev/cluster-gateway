package credentialprovider

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The gateway's proxy transport for a Provider cluster is an HTTPS client with DialContext and the provider's CA.
// The spoke stand-in listens on loopback, so the seams let the deny check pass for it.
var _ = Describe("DialContext in an HTTPS client", func() {
	var (
		spoke    *httptest.Server
		received chan string
		port     string
	)

	BeforeEach(func() {
		received = make(chan string, 1)
		ch := received
		spoke = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ch <- r.Header.Get("Authorization")
		}))
		DeferCleanup(spoke.Close)
		_, port, _ = net.SplitHostPort(spoke.Listener.Addr().String())

		originalLookup, originalDenied := lookupIPAddr, dialDenied
		lookupIPAddr = func(context.Context, string) ([]net.IPAddr, error) {
			return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, nil
		}
		dialDenied = func(netip.Addr) bool { return false }
		DeferCleanup(func() { lookupIPAddr, dialDenied = originalLookup, originalDenied })
	})

	client := func(roots *x509.CertPool) *http.Client {
		return &http.Client{Transport: &http.Transport{DialContext: DialContext, TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}}
	}

	get := func(c *http.Client) (*http.Response, error) {
		req, err := http.NewRequest(http.MethodGet, "https://"+net.JoinHostPort("example.com", port)+"/api", nil)
		Expect(err).NotTo(HaveOccurred())
		req.Header.Set("Authorization", "Bearer provider-token")
		return c.Do(req)
	}

	It("reaches the spoke with the provider's CA and sends the bearer token", func() {
		roots := x509.NewCertPool()
		roots.AddCert(spoke.Certificate())

		resp, err := get(client(roots))

		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(resp.Body.Close)
		Expect(resp.StatusCode).To(Equal(http.StatusOK))
		Expect(received).To(Receive(Equal("Bearer provider-token")))
	})

	It("refuses the spoke when its certificate is not signed by the CA it was given", func() {
		otherCA, _ := newServingPair()
		roots := x509.NewCertPool()
		Expect(roots.AppendCertsFromPEM(otherCA)).To(BeTrue())

		_, err := get(client(roots))

		Expect(err).To(MatchError(ContainSubstring("certificate")))
		Expect(received).NotTo(Receive())
	})
})
