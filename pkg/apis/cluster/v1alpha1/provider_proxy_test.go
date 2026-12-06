/*
Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package v1alpha1

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/client-go/transport"
)

// specProxy is the HTTPS_PROXY of this whole test binary. net/http reads the variable once per process, so it
// is set before any test runs. Loopback targets, which every other test here uses, are never proxied.
const specProxy = "http://proxy.example.test:3128"

func init() {
	if err := os.Setenv("HTTPS_PROXY", specProxy); err != nil {
		panic(err)
	}
}

// spokePair returns a CA and a serving certificate it signed for spoke.example.test.
func spokePair() ([]byte, tls.Certificate) {
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	Expect(err).NotTo(HaveOccurred())
	caTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "spoke-ca"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	Expect(err).NotTo(HaveOccurred())
	caCert, err := x509.ParseCertificate(caDER)
	Expect(err).NotTo(HaveOccurred())
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	Expect(err).NotTo(HaveOccurred())
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "spoke"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		DNSNames: []string{"spoke.example.test"},
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, &key.PublicKey, caKey)
	Expect(err).NotTo(HaveOccurred())
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// spoke is a TLS server standing in for the managed cluster. It records the Authorization headers it got
// and the connections it accepted; an upgrade request is answered with 101 and then echoes one line.
type spoke struct {
	*httptest.Server
	mu          sync.Mutex
	authHeaders [][]string
	connections int
}

func startSpoke(serving tls.Certificate) *spoke {
	s := &spoke{}
	s.Server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.authHeaders = append(s.authHeaders, r.Header.Values("Authorization"))
		s.mu.Unlock()
		if r.Header.Get("Upgrade") == "" {
			_, _ = io.WriteString(w, "spoke "+r.URL.Path)
			return
		}
		conn, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = buf.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n")
		_ = buf.Flush()
		line, _ := buf.ReadString('\n')
		_, _ = buf.WriteString(line)
		_ = buf.Flush()
	}))
	s.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			s.mu.Lock()
			s.connections++
			s.mu.Unlock()
		}
	}
	s.TLS = &tls.Config{Certificates: []tls.Certificate{serving}, MinVersion: tls.VersionTLS12}
	s.StartTLS()
	DeferCleanup(s.Close)
	return s
}

func (s *spoke) seen() ([][]string, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([][]string(nil), s.authHeaders...), s.connections
}

// specResponder writes an error of the proxy as 502, as the API server's responder would write a status.
type specResponder struct{ w http.ResponseWriter }

func (r specResponder) Object(code int, _ runtime.Object) { r.w.WriteHeader(code) }
func (r specResponder) Error(err error)                   { http.Error(r.w, err.Error(), http.StatusBadGateway) }

var _ = Describe("Proxying to a Provider cluster", func() {
	var (
		resolver *fakeResolver
		spokeCA  []byte
		target   *spoke
		dialed   []string
		dialMu   sync.Mutex
		gateway  *httptest.Server
		path     = apiPrefix + providerCluster + apiSuffix + "/api/v1/namespaces"
	)

	dials := func() []string {
		dialMu.Lock()
		defer dialMu.Unlock()
		return append([]string(nil), dialed...)
	}

	get := func() (int, string) {
		req, err := http.NewRequest(http.MethodGet, gateway.URL+path, nil)
		Expect(err).NotTo(HaveOccurred())
		req.Header.Set("Authorization", "Bearer caller-token")
		resp, err := gateway.Client().Do(req)
		Expect(err).NotTo(HaveOccurred())
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		Expect(err).NotTo(HaveOccurred())
		return resp.StatusCode, string(body)
	}

	BeforeEach(func() {
		resolver, _ = useProviderSpecs()
		var serving tls.Certificate
		spokeCA, serving = spokePair()
		target = startSpoke(serving)
		resolver.set(func() { resolver.access = ProviderAccess{Endpoint: providerSpoke, CA: spokeCA, Token: providerToken} })

		// The guarded dialer refuses loopback, where the stand-in spoke listens: this dialer records the
		// address the gateway asked for and connects to the spoke instead.
		dialed = nil
		prevDial := ProviderDial
		DeferCleanup(func() { ProviderDial = prevDial })
		ProviderDial = func(ctx context.Context, network, address string) (net.Conn, error) {
			dialMu.Lock()
			dialed = append(dialed, address)
			dialMu.Unlock()
			return (&net.Dialer{}).DialContext(ctx, network, target.Listener.Addr().String())
		}

		storage := &ClusterGateway{}
		gateway = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := request.WithUser(r.Context(), &user.DefaultInfo{Name: "alice"})
			ctx = request.WithRequestInfo(ctx, &request.RequestInfo{Verb: "get"})
			h, err := (&ClusterGatewayProxy{Parent: storage}).Connect(ctx, providerCluster, &ClusterGatewayProxyOptions{Path: "/api/v1/namespaces"}, specResponder{w})
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			h.ServeHTTP(w, r.WithContext(ctx))
		}))
		DeferCleanup(gateway.Close)
	})

	It("reaches the spoke with the provider's token and without the caller's own Authorization header", func() {
		code, body := get()

		Expect(code).To(Equal(http.StatusOK))
		Expect(body).To(Equal("spoke /api/v1/namespaces"))
		headers, _ := target.seen()
		Expect(headers).To(Equal([][]string{{"Bearer " + providerToken}}))
		Expect(dials()).To(Equal([]string{"spoke.example.test:6443"}))
	})

	It("dials the spoke itself, never the HTTPS_PROXY of the environment", func() {
		probe, err := http.NewRequest(http.MethodGet, providerSpoke, nil)
		Expect(err).NotTo(HaveOccurred())
		proxy, err := http.ProxyFromEnvironment(probe)
		Expect(err).NotTo(HaveOccurred())
		Expect(proxy).NotTo(BeNil(), "the environment proxy must be active for this spec to mean anything")

		code, _ := get()

		Expect(code).To(Equal(http.StatusOK))
		Expect(dials()).To(ConsistOf("spoke.example.test:6443"))
	})

	It("refuses a spoke whose certificate the provider's CA did not sign", func() {
		otherCA, _ := spokePair()
		resolver.set(func() { resolver.access.CA = otherCA })

		code, body := get()

		Expect(code).To(Equal(http.StatusBadGateway))
		Expect(body).To(ContainSubstring("certificate"))
		headers, _ := target.seen()
		Expect(headers).To(BeEmpty())
	})

	It("sends many requests to one cluster over one connection", func() {
		for range 5 {
			code, _ := get()
			Expect(code).To(Equal(http.StatusOK))
		}

		headers, connections := target.seen()
		Expect(headers).To(HaveLen(5))
		Expect(connections).To(Equal(1))
	})

	It("still uses the provider's new token on a shared connection", func() {
		code, _ := get()
		Expect(code).To(Equal(http.StatusOK))
		resolver.set(func() { resolver.access.Token = "provider-next-token" })

		code, _ = get()

		Expect(code).To(Equal(http.StatusOK))
		headers, connections := target.seen()
		Expect(headers).To(Equal([][]string{{"Bearer " + providerToken}, {"Bearer provider-next-token"}}))
		Expect(connections).To(Equal(1))
	})

	It("does not reuse a connection the provider's previous CA trusted", func() {
		code, _ := get()
		Expect(code).To(Equal(http.StatusOK))
		otherCA, _ := spokePair()
		resolver.set(func() { resolver.access.CA = otherCA })

		code, _ = get()

		Expect(code).To(Equal(http.StatusBadGateway))
		headers, _ := target.seen()
		Expect(headers).To(HaveLen(1))
	})

	It("proxies an upgrade request through the provider dialer with the provider's token", func() {
		conn, err := net.Dial("tcp", gateway.Listener.Addr().String())
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(conn.Close)
		Expect(conn.SetDeadline(time.Now().Add(10 * time.Second))).To(Succeed())

		_, err = io.WriteString(conn, "GET "+path+" HTTP/1.1\r\nHost: gateway\r\nConnection: Upgrade\r\nUpgrade: echo\r\nAuthorization: Bearer caller-token\r\n\r\n")
		Expect(err).NotTo(HaveOccurred())
		reader := bufio.NewReader(conn)
		resp, err := http.ReadResponse(reader, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.StatusCode).To(Equal(http.StatusSwitchingProtocols))
		_, err = io.WriteString(conn, "ping\n")
		Expect(err).NotTo(HaveOccurred())
		line, err := reader.ReadString('\n')

		Expect(err).NotTo(HaveOccurred())
		Expect(line).To(Equal("ping\n"))
		headers, _ := target.seen()
		Expect(headers).To(Equal([][]string{{"Bearer " + providerToken}}))
		Expect(dials()).To(Equal([]string{"spoke.example.test:6443"}))
	})
})

var _ = Describe("providerTransport", func() {
	It("removes a cluster's pool once it has been idle for 30 minutes and closes its idle connections", func() {
		var closed sync.WaitGroup
		closed.Add(1)
		spoke := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		spoke.Config.ConnState = func(_ net.Conn, s http.ConnState) {
			if s == http.StateClosed {
				closed.Done()
			}
		}
		spoke.StartTLS()
		DeferCleanup(spoke.Close)
		tlsConfig := spoke.Client().Transport.(*http.Transport).TLSClientConfig
		tc := &transport.Config{DialHolder: &transport.DialHolder{Dial: (&net.Dialer{}).DialContext}}
		DeferCleanup(func() {
			providerTransports.Lock()
			defer providerTransports.Unlock()
			delete(providerTransports.m, "idle-a")
			delete(providerTransports.m, "idle-b")
			providerTransports.lastSweep = time.Time{}
		})
		start := time.Now()

		rt := providerTransport(start, "idle-a", tc, tlsConfig)
		resp, err := rt.RoundTrip(httptest.NewRequest(http.MethodGet, spoke.URL, nil).WithContext(context.Background()))
		Expect(err).NotTo(HaveOccurred())
		_, _ = io.Copy(io.Discard, resp.Body)
		Expect(resp.Body.Close()).To(Succeed())

		providerTransport(start.Add(29*time.Minute), "idle-b", tc, tlsConfig)
		Expect(providerTransport(start.Add(29*time.Minute), "idle-a", tc, tlsConfig)).To(BeIdenticalTo(rt))

		providerTransport(start.Add(time.Hour), "idle-b", tc, tlsConfig)

		providerTransports.Lock()
		_, held := providerTransports.m["idle-a"]
		providerTransports.Unlock()
		Expect(held).To(BeFalse())
		done := make(chan struct{})
		go func() {
			closed.Wait()
			close(done)
		}()
		Eventually(done).Should(BeClosed())
	})
})
