package v1alpha1

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/client-go/transport"

	"github.com/oam-dev/cluster-gateway/pkg/common"
	"github.com/oam-dev/cluster-gateway/pkg/util/dialpolicy"
)

// startConnectProxy is an HTTP CONNECT proxy that tunnels every request to target, whatever host it names.
func startConnectProxy(target string) net.Listener {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(l.Close)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer func() { _ = c.Close() }()
				br := bufio.NewReader(c)
				req, err := http.ReadRequest(br)
				if err != nil || req.Method != http.MethodConnect {
					return
				}
				up, err := net.Dial("tcp", target)
				if err != nil {
					return
				}
				defer func() { _ = up.Close() }()
				if _, err := io.WriteString(c, "HTTP/1.1 200 Connection established\r\n\r\n"); err != nil {
					return
				}
				go func() { _, _ = io.Copy(up, br) }()
				_, _ = io.Copy(c, up)
			}(c)
		}
	}()
	return l
}

var _ = Describe("Proxying to a Const cluster under --spoke-dial-policy", func() {
	const (
		constCluster = "spoke-c"
		publicProxy  = "203.0.113.20"
		publicSpoke  = "203.0.113.10"
	)
	var (
		target   *spoke
		tunnel   net.Listener
		gateway  *httptest.Server
		mu       sync.Mutex
		resolve  map[string]string // host -> address the fake DNS returns
		connects []string
		path     = apiPrefix + constCluster + apiSuffix + "/api/v1/namespaces"
	)

	setDNS := func(host, addr string) {
		mu.Lock()
		defer mu.Unlock()
		resolve[host] = addr
	}
	connected := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), connects...)
	}

	useSecret := func(proxyURL string) {
		GinkgoHelper()
		ca, serving := spokePair()
		target = startSpoke(serving)
		tunnel = startConnectProxy(target.Listener.Addr().String())
		data := map[string][]byte{
			"endpoint": []byte("https://spoke.example.test:6443"),
			"ca.crt":   ca,
			"token":    []byte("const-token"),
		}
		if proxyURL != "" {
			data["proxy-url"] = []byte(proxyURL)
		}
		_, client := useProviderSpecs()
		_, err := client.CoreV1().Secrets(testNamespace).Create(context.Background(), &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: constCluster, Labels: map[string]string{
				common.LabelKeyClusterCredentialType: string(CredentialTypeServiceAccountToken),
				common.LabelKeyClusterEndpointType:   string(ClusterEndpointTypeConst),
			}},
			Data: data,
		}, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
	}

	call := func() answer {
		GinkgoHelper()
		resp, err := gateway.Client().Get(gateway.URL + path)
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(resp.Body)
		Expect(err).NotTo(HaveOccurred())
		return readAnswer(resp, body)
	}

	upgrade := func() answer {
		GinkgoHelper()
		conn, err := net.Dial("tcp", gateway.Listener.Addr().String())
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(conn.Close)
		Expect(conn.SetDeadline(time.Now().Add(10 * time.Second))).To(Succeed())
		_, err = io.WriteString(conn, "GET "+path+" HTTP/1.1\r\nHost: gateway\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n")
		Expect(err).NotTo(HaveOccurred())
		reader := bufio.NewReader(conn)
		resp, err := http.ReadResponse(reader, nil)
		Expect(err).NotTo(HaveOccurred())
		if resp.StatusCode != http.StatusSwitchingProtocols {
			defer func() { _ = resp.Body.Close() }()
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

	start := func(policy dialpolicy.Policy, proxyURL string) {
		GinkgoHelper()
		useSecret(proxyURL)
		resolve = map[string]string{"proxy.example.test": publicProxy, "spoke.example.test": publicSpoke}
		connects = nil
		prev := SpokeDialHolder
		DeferCleanup(func() { SpokeDialHolder = prev })
		SpokeDialHolder = &transport.DialHolder{Dial: dialpolicy.Dialer{Policy: policy}.DialContext}
		DeferCleanup(dialpolicy.SetTestHooks(
			func(_ context.Context, host string) ([]net.IPAddr, error) {
				mu.Lock()
				defer mu.Unlock()
				return []net.IPAddr{{IP: net.ParseIP(resolve[host])}}, nil
			},
			// The stand-ins listen on loopback: connect to them instead of the checked public address.
			func(ctx context.Context, network, address string) (net.Conn, error) {
				mu.Lock()
				connects = append(connects, address)
				mu.Unlock()
				to := target.Listener.Addr().String()
				if _, port, _ := net.SplitHostPort(address); port == "3128" {
					to = tunnel.Addr().String()
				}
				return (&net.Dialer{}).DialContext(ctx, network, to)
			}))

		storage := &ClusterGateway{}
		gateway = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := request.WithUser(r.Context(), &user.DefaultInfo{Name: "alice"})
			ctx = request.WithRequestInfo(ctx, &request.RequestInfo{Verb: "get"})
			h, err := (&ClusterGatewayProxy{Parent: storage}).Connect(ctx, constCluster, &ClusterGatewayProxyOptions{Path: "/api/v1/namespaces"}, specResponder{w, r})
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			h.ServeHTTP(w, r.WithContext(ctx))
		}))
		DeferCleanup(gateway.Close)
	}

	expectDenied := func(a answer, address string) {
		GinkgoHelper()
		Expect(a.code).To(Equal(http.StatusForbidden), "body %s", a.body)
		Expect(a.status.Reason).To(Equal(metav1.StatusReasonForbidden))
		Expect(a.reason()).To(Equal(dialpolicy.CauseDialDenied))
		Expect(a.status.Message).To(HavePrefix("DialDenied: cluster " + constCluster + ": the gateway refuses the address of this cluster under --spoke-dial-policy="))
		host, _, _ := strings.Cut(address, " of host ")
		Expect(a.status.Message).NotTo(ContainSubstring(host), "the caller does not learn the resolved address")
	}

	It("reaches the spoke through the environment proxy when the proxy's address is allowed", func() {
		start(dialpolicy.Private, "")

		a := call()

		Expect(a.code).To(Equal(http.StatusOK), "body %s", a.body)
		Expect(a.body).To(Equal("spoke /api/v1/namespaces"))
		Expect(connected()).To(Equal([]string{publicProxy + ":3128"}))
	})

	It("keeps one connection for many requests, so the checked dialer does not defeat the transport cache", func() {
		start(dialpolicy.Private, "")

		for range 3 {
			Expect(call().code).To(Equal(http.StatusOK))
		}

		Expect(connected()).To(HaveLen(1))
	})

	It("refuses the proxy hop once its name resolves into a private range (DNS rebinding)", func() {
		start(dialpolicy.Private, "")
		Expect(call().code).To(Equal(http.StatusOK))

		setDNS("proxy.example.test", "10.0.0.9")
		target.CloseClientConnections()

		expectDenied(call(), "10.0.0.9 of host proxy.example.test")
		Expect(connected()).To(Equal([]string{publicProxy + ":3128"}))
	})

	It("checks the proxy-url hop of the cluster Secret", func() {
		start(dialpolicy.Private, "http://corp-proxy.example.test:3128")
		setDNS("corp-proxy.example.test", "10.1.1.1")

		expectDenied(call(), "10.1.1.1 of host corp-proxy.example.test")
		Expect(connected()).To(BeEmpty())
	})

	It("checks the dial of an upgrade request, which connects to the spoke itself", func() {
		start(dialpolicy.Metadata, "")
		Expect(upgrade().code).To(Equal(http.StatusSwitchingProtocols))
		Expect(connected()).To(ContainElement(publicSpoke + ":6443"))

		setDNS("spoke.example.test", "169.254.169.254")

		expectDenied(upgrade(), "169.254.169.254 of host spoke.example.test")
	})

	It("allows a private spoke behind the proxy under metadata", func() {
		start(dialpolicy.Metadata, "")
		setDNS("proxy.example.test", "10.0.0.9")

		Expect(call().code).To(Equal(http.StatusOK))
		Expect(connected()).To(Equal([]string{"10.0.0.9:3128"}))
	})
})

var _ = Describe("NewConfigFromCluster and --spoke-dial-policy", func() {
	cluster := func(t CredentialType) *ClusterGateway {
		return &ClusterGateway{Spec: ClusterGatewaySpec{Access: ClusterAccess{
			Endpoint:   &ClusterEndpoint{Type: ClusterEndpointTypeConst, Const: &ClusterEndpointConst{Address: "https://spoke.example.test:6443", CABundle: []byte("ca")}},
			Credential: &ClusterAccessCredential{Type: t, ServiceAccountToken: "t"},
		}}}
	}

	It("leaves client-go's dialer with policy none", func() {
		prev := SpokeDialHolder
		DeferCleanup(func() { SpokeDialHolder = prev })
		SpokeDialHolder = nil

		cfg, err := NewConfigFromCluster(context.Background(), cluster(CredentialTypeServiceAccountToken))

		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.Dial).To(BeNil())
	})

	It("uses the checked dialer for a Const cluster and the Provider dialer for a Provider cluster", func() {
		prev, prevProvider := SpokeDialHolder, ProviderDial
		DeferCleanup(func() { SpokeDialHolder, ProviderDial = prev, prevProvider })
		var used string
		SpokeDialHolder = &transport.DialHolder{Dial: func(context.Context, string, string) (net.Conn, error) {
			used = "spoke"
			return nil, io.EOF
		}}
		ProviderDial = func(context.Context, string, string) (net.Conn, error) {
			used = "provider"
			return nil, io.EOF
		}

		cfg, err := NewConfigFromCluster(context.Background(), cluster(CredentialTypeServiceAccountToken))
		Expect(err).NotTo(HaveOccurred())
		_, _ = cfg.Dial(context.Background(), "tcp", "x:1")
		Expect(used).To(Equal("spoke"))

		cfg, err = NewConfigFromCluster(context.Background(), cluster(CredentialTypeProvider))
		Expect(err).NotTo(HaveOccurred())
		_, _ = cfg.Dial(context.Background(), "tcp", "x:1")
		Expect(used).To(Equal("provider"))
	})
})
