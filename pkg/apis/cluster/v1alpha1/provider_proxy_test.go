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
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/endpoints/handlers/responsewriters"
	"k8s.io/apiserver/pkg/endpoints/request"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/transport"
	"k8s.io/utils/pointer"
)

// specProxy is the HTTPS_PROXY of this whole test binary. net/http reads the variable once per process, so it
// is set before any test runs. Loopback targets, which every other test here uses, are never proxied.
const specProxy = "http://proxy.example.test:3128"

func init() {
	if err := os.Setenv("HTTPS_PROXY", specProxy); err != nil {
		panic(err)
	}
}

// testCA is a CA for spoke stand-ins.
type testCA struct {
	pem  []byte
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

func newSpokeCA() testCA {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	Expect(err).NotTo(HaveOccurred())
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "spoke-ca"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	Expect(err).NotTo(HaveOccurred())
	cert, err := x509.ParseCertificate(der)
	Expect(err).NotTo(HaveOccurred())
	return testCA{pem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), cert: cert, key: key}
}

// serving returns a serving certificate the CA signed for name, valid until notAfter.
func (ca testCA) serving(name string, notAfter time.Time) tls.Certificate {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	Expect(err).NotTo(HaveOccurred())
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "spoke"},
		NotBefore: time.Now().Add(-2 * time.Hour), NotAfter: notAfter,
		DNSNames: []string{name},
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	Expect(err).NotTo(HaveOccurred())
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// spokePair returns a CA and a serving certificate it signed for spoke.example.test.
func spokePair() ([]byte, tls.Certificate) {
	ca := newSpokeCA()
	return ca.pem, ca.serving("spoke.example.test", time.Now().Add(time.Hour))
}

// spoke is a TLS server standing in for the managed cluster. It records the Authorization headers it got
// and the connections it accepted; an upgrade request is answered with 101 and then echoes one line.
type spoke struct {
	*httptest.Server
	mu          sync.Mutex
	authHeaders [][]string
	connections int
	certificate atomic.Pointer[tls.Certificate]
}

func startSpoke(serving tls.Certificate) *spoke {
	s := &spoke{}
	s.certificate.Store(&serving)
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
	s.TLS = &tls.Config{
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return s.certificate.Load(), nil },
		MinVersion:     tls.VersionTLS12,
	}
	s.StartTLS()
	DeferCleanup(s.Close)
	return s
}

// serve makes the spoke present serving from now on, also to the clients connected already.
func (s *spoke) serve(serving tls.Certificate) {
	s.certificate.Store(&serving)
	s.CloseClientConnections()
}

func (s *spoke) seen() ([][]string, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([][]string(nil), s.authHeaders...), s.connections
}

// specCodecs encode the API status the responder writes, as the API server's codecs would.
var specCodecs = func() serializer.CodecFactory {
	scheme := runtime.NewScheme()
	metav1.AddToGroupVersion(scheme, schema.GroupVersion{Version: "v1"})
	return serializer.NewCodecFactory(scheme)
}()

// specResponder writes an error of the proxy as the API server's responder for a connect request does.
type specResponder struct {
	w http.ResponseWriter
	r *http.Request
}

func (r specResponder) Object(code int, _ runtime.Object) { r.w.WriteHeader(code) }
func (r specResponder) Error(err error) {
	responsewriters.ErrorNegotiated(err, specCodecs, schema.GroupVersion{Version: "v1"}, r.w, r.r)
}

// answer is a response of the gateway, with the API status its body holds, if any.
type answer struct {
	code       int
	retryAfter string
	body       string
	status     metav1.Status
}

func (a answer) reason() string {
	if a.status.Details == nil || len(a.status.Details.Causes) == 0 {
		return ""
	}
	return string(a.status.Details.Causes[0].Type)
}

func readAnswer(resp *http.Response, body []byte) answer {
	a := answer{code: resp.StatusCode, retryAfter: resp.Header.Get("Retry-After"), body: string(body)}
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		Expect(json.Unmarshal(body, &a.status)).To(Succeed())
	}
	return a
}

var _ = Describe("Proxying to a Provider cluster", func() {
	var (
		resolver *fakeResolver
		client   *k8sfake.Clientset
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

	call := func() answer {
		GinkgoHelper()
		req, err := http.NewRequest(http.MethodGet, gateway.URL+path, nil)
		Expect(err).NotTo(HaveOccurred())
		req.Header.Set("Authorization", "Bearer caller-token")
		resp, err := gateway.Client().Do(req)
		Expect(err).NotTo(HaveOccurred())
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		Expect(err).NotTo(HaveOccurred())
		return readAnswer(resp, body)
	}
	get := func() (int, string) {
		GinkgoHelper()
		a := call()
		return a.code, a.body
	}

	// upgrade sends an upgrade request; on 101 it checks that the spoke echoes a line.
	upgrade := func() answer {
		GinkgoHelper()
		conn, err := net.Dial("tcp", gateway.Listener.Addr().String())
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(conn.Close)
		Expect(conn.SetDeadline(time.Now().Add(10 * time.Second))).To(Succeed())

		_, err = io.WriteString(conn, "GET "+path+" HTTP/1.1\r\nHost: gateway\r\nConnection: Upgrade\r\nUpgrade: echo\r\nAuthorization: Bearer caller-token\r\n\r\n")
		Expect(err).NotTo(HaveOccurred())
		reader := bufio.NewReader(conn)
		resp, err := http.ReadResponse(reader, nil)
		Expect(err).NotTo(HaveOccurred())
		if resp.StatusCode != http.StatusSwitchingProtocols {
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			Expect(err).NotTo(HaveOccurred())
			return readAnswer(resp, body)
		}
		_, err = io.WriteString(conn, "ping\n")
		Expect(err).NotTo(HaveOccurred())
		line, err := reader.ReadString('\n')
		Expect(err).NotTo(HaveOccurred())
		Expect(line).To(Equal("ping\n"))
		return answer{code: resp.StatusCode}
	}

	BeforeEach(func() {
		resolver, client = useProviderSpecs()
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
			h, err := (&ClusterGatewayProxy{Parent: storage}).Connect(ctx, providerCluster, &ClusterGatewayProxyOptions{Path: "/api/v1/namespaces"}, specResponder{w, r})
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

		Expect(code).To(Equal(http.StatusServiceUnavailable))
		headers, _ := target.seen()
		Expect(headers).To(HaveLen(1))
	})

	It("proxies an upgrade request through the provider dialer with the provider's token", func() {
		Expect(upgrade().code).To(Equal(http.StatusSwitchingProtocols))

		headers, _ := target.seen()
		Expect(headers).To(Equal([][]string{{"Bearer " + providerToken}}))
		Expect(dials()).To(Equal([]string{"spoke.example.test:6443"}))
	})

	Context("when the spoke's certificate does not verify", func() {
		var (
			ca      testCA
			valid   = func() time.Time { return time.Now().Add(time.Hour) }
			request = ProviderRequest{Cluster: providerCluster, Provider: providerName, Config: []byte(providerConfig)}
		)
		BeforeEach(func() {
			ca = newSpokeCA()
			resolver.set(func() { resolver.access.CA = ca.pem })
		})

		DescribeTable("answers with the resolver's status for the CA bundle the request used, and the spoke sees nothing",
			func(send func() answer, serving func() tls.Certificate) {
				target.serve(serving())

				a := send()

				Expect(a.code).To(Equal(http.StatusServiceUnavailable))
				Expect(a.reason()).To(Equal("CAMismatch"))
				Expect(resolver.rejected()).To(Equal([]rejection{{req: request, usedCA: ca.pem}}))
				headers, _ := target.seen()
				Expect(headers).To(BeEmpty())
			},
			Entry("an unknown authority", func() answer { return call() }, func() tls.Certificate {
				return newSpokeCA().serving("spoke.example.test", valid())
			}),
			Entry("an unknown authority, upgrade request", func() answer { return upgrade() }, func() tls.Certificate {
				return newSpokeCA().serving("spoke.example.test", valid())
			}),
			Entry("another host name", func() answer { return call() }, func() tls.Certificate {
				return ca.serving("other.example.test", valid())
			}),
			Entry("another host name, upgrade request", func() answer { return upgrade() }, func() tls.Certificate {
				return ca.serving("other.example.test", valid())
			}),
			Entry("an expired certificate", func() answer { return call() }, func() tls.Certificate {
				return ca.serving("spoke.example.test", time.Now().Add(-time.Hour))
			}),
			Entry("an expired certificate, upgrade request", func() answer { return upgrade() }, func() tls.Certificate {
				return ca.serving("spoke.example.test", time.Now().Add(-time.Hour))
			}),
		)

		It("passes the cluster's settings to the resolver", func() {
			secret, err := client.CoreV1().Secrets(testNamespace).Get(context.Background(), providerCluster, metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			secret.Annotations = map[string]string{AnnotationCARetention: "1h"}
			_, err = client.CoreV1().Secrets(testNamespace).Update(context.Background(), secret, metav1.UpdateOptions{})
			Expect(err).NotTo(HaveOccurred())
			target.serve(newSpokeCA().serving("spoke.example.test", valid()))

			call()

			Expect(resolver.rejected()).To(HaveLen(1))
			Expect(resolver.rejected()[0].req.Settings).To(Equal(ProviderSettings{CARetention: pointer.Duration(time.Hour)}))
		})

		It("answers with Retry-After when the resolver has the request retried", func() {
			resolver.set(func() {
				resolver.reject = func([]byte) error { return providerStatusError(503, "ProviderUnavailable", 1) }
			})
			target.serve(newSpokeCA().serving("spoke.example.test", valid()))

			a := call()

			Expect(a.code).To(Equal(http.StatusServiceUnavailable))
			Expect(a.reason()).To(Equal("ProviderUnavailable"))
			Expect(a.retryAfter).To(Equal("1"))
		})
	})

	DescribeTable("answers any other failure as before, without asking the resolver",
		func(send func() answer) {
			target.Close()

			a := send()

			Expect(a.code).To(Equal(http.StatusInternalServerError))
			Expect(a.body).To(ContainSubstring("connection refused"))
			Expect(resolver.rejected()).To(BeEmpty())
		},
		Entry("a request", func() answer { return call() }),
		Entry("an upgrade request", func() answer { return upgrade() }),
	)

	Context("across a CA rotation of the spoke", func() {
		var oldCA, newCA testCA
		BeforeEach(func() {
			oldCA, newCA = newSpokeCA(), newSpokeCA()
			target.serve(oldCA.serving("spoke.example.test", time.Now().Add(time.Hour)))
			resolver.set(func() { resolver.access.CA = oldCA.pem })
		})

		It("keeps serving requests when the provider returns the new CA before the spoke switches to it", func() {
			Expect(call().code).To(Equal(http.StatusOK))

			resolver.set(func() { resolver.access.CA = append(slices.Clone(oldCA.pem), newCA.pem...) })
			Expect(call().code).To(Equal(http.StatusOK))
			Expect(upgrade().code).To(Equal(http.StatusSwitchingProtocols))

			target.serve(newCA.serving("spoke.example.test", time.Now().Add(time.Hour)))
			Expect(call().code).To(Equal(http.StatusOK))
			Expect(upgrade().code).To(Equal(http.StatusSwitchingProtocols))

			Expect(resolver.rejected()).To(BeEmpty())
		})

		It("has one request retried when the spoke switched first, and serves the next with the new bundle", func() {
			resolver.set(func() {
				resolver.reject = func(used []byte) error {
					if !bytes.Equal(used, oldCA.pem) {
						return providerStatusError(503, "CAMismatch", 0)
					}
					resolver.access.CA = append(slices.Clone(oldCA.pem), newCA.pem...)
					return providerStatusError(503, "ProviderUnavailable", 1)
				}
			})
			target.serve(newCA.serving("spoke.example.test", time.Now().Add(time.Hour)))

			a := call()
			Expect(a.code).To(Equal(http.StatusServiceUnavailable))
			Expect(a.reason()).To(Equal("ProviderUnavailable"))
			Expect(a.retryAfter).To(Equal("1"))

			Expect(call().code).To(Equal(http.StatusOK))
			Expect(upgrade().code).To(Equal(http.StatusSwitchingProtocols))
			Expect(resolver.rejected()).To(HaveLen(1))
		})

		It("answers CAMismatch when the spoke presents a CA the provider never returns", func() {
			target.serve(newSpokeCA().serving("spoke.example.test", time.Now().Add(time.Hour)))

			a := call()

			Expect(a.code).To(Equal(http.StatusServiceUnavailable))
			var body struct {
				Details struct {
					Causes []struct {
						Reason string `json:"reason"`
					} `json:"causes"`
				} `json:"details"`
			}
			Expect(json.Unmarshal([]byte(a.body), &body)).To(Succeed())
			Expect(body.Details.Causes[0].Reason).To(Equal("CAMismatch"))
		})
	})
})

var _ = DescribeTable("certificateFailure",
	func(err error, want bool) {
		Expect(certificateFailure(err)).To(Equal(want))
		Expect(certificateFailure(fmt.Errorf("round trip: %w", err))).To(Equal(want))
	},
	Entry("an unknown authority", x509.UnknownAuthorityError{}, true),
	Entry("an invalid certificate", x509.CertificateInvalidError{Reason: x509.Expired}, true),
	Entry("another host name", x509.HostnameError{Host: "other.example.test", Certificate: &x509.Certificate{}}, true),
	Entry("a verification error", &tls.CertificateVerificationError{Err: errors.New("bad")}, true),
	Entry("a refused connection", &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}, false),
	Entry("a handshake timeout", errors.New("net/http: TLS handshake timeout"), false),
)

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
