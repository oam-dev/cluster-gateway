package v1alpha1

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8snet "k8s.io/apimachinery/pkg/util/net"
	"k8s.io/client-go/rest"
	"k8s.io/utils/pointer"
)

func TestClusterRestConfigConversion(t *testing.T) {
	testToken := "test-token"
	testCAData := []byte(`test-ca`)
	testCertData := []byte(`test-cert`)
	testKeyData := []byte(`test-key`)
	proxyURLData := []byte(`socks5://localhost:1080`)
	proxyURL, _ := url.Parse(string(proxyURLData))
	testDialFunc := func(ctx context.Context, net, addr string) (net.Conn, error) {
		return nil, nil
	}
	DialerGetter = func(ctx context.Context) (k8snet.DialFunc, error) {
		return testDialFunc, nil
	}
	cases := []struct {
		name           string
		clusterGateway *ClusterGateway
		expectedCfg    *rest.Config
		expectFailure  bool
	}{
		{
			name: "normal cluster-gateway with SA token + host-port should work",
			clusterGateway: &ClusterGateway{
				Spec: ClusterGatewaySpec{
					Access: ClusterAccess{
						Endpoint: &ClusterEndpoint{
							Type: ClusterEndpointTypeConst,
							Const: &ClusterEndpointConst{
								Address:  "https://foo.bar:33",
								CABundle: testCAData,
							},
						},
						Credential: &ClusterAccessCredential{
							Type:                CredentialTypeServiceAccountToken,
							ServiceAccountToken: testToken,
						},
					},
				},
			},
			expectedCfg: &rest.Config{
				Host:        "https://foo.bar:33",
				BearerToken: testToken,
				Timeout:     40 * time.Second,
				TLSClientConfig: rest.TLSClientConfig{
					ServerName: "foo.bar",
					CAData:     testCAData,
				},
			},
		},
		{
			name: "normal cluster-gateway with X509 + host-port should work",
			clusterGateway: &ClusterGateway{
				Spec: ClusterGatewaySpec{
					Access: ClusterAccess{
						Endpoint: &ClusterEndpoint{
							Type: ClusterEndpointTypeConst,
							Const: &ClusterEndpointConst{
								Address:  "https://foo.bar:33",
								CABundle: testCAData,
							},
						},
						Credential: &ClusterAccessCredential{
							Type: CredentialTypeX509Certificate,
							X509: &X509{
								Certificate: testCertData,
								PrivateKey:  testKeyData,
							},
						},
					},
				},
			},
			expectedCfg: &rest.Config{
				Host:    "https://foo.bar:33",
				Timeout: 40 * time.Second,
				TLSClientConfig: rest.TLSClientConfig{
					ServerName: "foo.bar",
					CAData:     testCAData,
					CertData:   testCertData,
					KeyData:    testKeyData,
				},
			},
		},
		{
			name: "https port defaulting should work",
			clusterGateway: &ClusterGateway{
				Spec: ClusterGatewaySpec{
					Access: ClusterAccess{
						Endpoint: &ClusterEndpoint{
							Type: ClusterEndpointTypeConst,
							Const: &ClusterEndpointConst{
								Address:  "https://foo.bar",
								CABundle: testCAData,
							},
						},
						Credential: &ClusterAccessCredential{
							Type:                CredentialTypeServiceAccountToken,
							ServiceAccountToken: testToken,
						},
					},
				},
			},
			expectedCfg: &rest.Config{
				Host:        "https://foo.bar",
				Timeout:     40 * time.Second,
				BearerToken: testToken,
				TLSClientConfig: rest.TLSClientConfig{
					ServerName: "foo.bar",
					CAData:     testCAData,
				},
			},
		},
		{
			name: "insecure (no CA bundle) should work",
			clusterGateway: &ClusterGateway{
				Spec: ClusterGatewaySpec{
					Access: ClusterAccess{
						Endpoint: &ClusterEndpoint{
							Type: ClusterEndpointTypeConst,
							Const: &ClusterEndpointConst{
								Address:  "https://foo.bar:33",
								Insecure: pointer.Bool(true),
							},
						},
						Credential: &ClusterAccessCredential{
							Type:                CredentialTypeServiceAccountToken,
							ServiceAccountToken: testToken,
						},
					},
				},
			},
			expectedCfg: &rest.Config{
				Host:        "https://foo.bar:33",
				Timeout:     40 * time.Second,
				BearerToken: testToken,
				TLSClientConfig: rest.TLSClientConfig{
					ServerName: "foo.bar",
					Insecure:   true,
				},
			},
		},
		{
			name: "cluster-proxy egress should verify the cluster's CA",
			clusterGateway: &ClusterGateway{
				ObjectMeta: metav1.ObjectMeta{
					Name: "my-cluster",
				},
				Spec: ClusterGatewaySpec{
					Access: ClusterAccess{
						Endpoint: &ClusterEndpoint{
							Type:         ClusterEndpointTypeClusterProxy,
							ClusterProxy: &ClusterEndpointClusterProxy{CABundle: testCAData},
						},
						Credential: &ClusterAccessCredential{
							Type:                CredentialTypeServiceAccountToken,
							ServiceAccountToken: testToken,
						},
					},
				},
			},
			expectedCfg: &rest.Config{
				Host:        "my-cluster",
				Timeout:     40 * time.Second,
				BearerToken: testToken,
				Dial:        testDialFunc,
				TLSClientConfig: rest.TLSClientConfig{
					ServerName: ClusterProxyServerName,
					CAData:     testCAData,
				},
			},
		},
		{
			name: "cluster-proxy egress set insecure should skip verifying",
			clusterGateway: &ClusterGateway{
				ObjectMeta: metav1.ObjectMeta{
					Name: "my-cluster",
				},
				Spec: ClusterGatewaySpec{
					Access: ClusterAccess{
						Endpoint: &ClusterEndpoint{
							Type:         ClusterEndpointTypeClusterProxy,
							ClusterProxy: &ClusterEndpointClusterProxy{Insecure: pointer.Bool(true)},
						},
						Credential: &ClusterAccessCredential{
							Type:                CredentialTypeServiceAccountToken,
							ServiceAccountToken: testToken,
						},
					},
				},
			},
			expectedCfg: &rest.Config{
				Host:        "my-cluster",
				Timeout:     40 * time.Second,
				BearerToken: testToken,
				Dial:        testDialFunc,
				TLSClientConfig: rest.TLSClientConfig{
					Insecure: true,
				},
			},
		},
		{
			name: "cluster-proxy egress with no CA should fail",
			clusterGateway: &ClusterGateway{
				ObjectMeta: metav1.ObjectMeta{
					Name: "my-cluster",
				},
				Spec: ClusterGatewaySpec{
					Access: ClusterAccess{
						Endpoint: &ClusterEndpoint{
							Type: ClusterEndpointTypeClusterProxy,
						},
						Credential: &ClusterAccessCredential{
							Type:                CredentialTypeServiceAccountToken,
							ServiceAccountToken: testToken,
						},
					},
				},
			},
			expectFailure: true,
		},
		{
			name: "proxy-url should work",
			clusterGateway: &ClusterGateway{
				ObjectMeta: metav1.ObjectMeta{
					Name: "my-cluster",
				},
				Spec: ClusterGatewaySpec{
					Access: ClusterAccess{
						Endpoint: &ClusterEndpoint{
							Type: ClusterEndpointTypeConst,
							Const: &ClusterEndpointConst{
								Address:  "https://foo.bar:33",
								ProxyURL: pointer.String(string(proxyURLData)),
							},
						},
						Credential: &ClusterAccessCredential{
							Type:                CredentialTypeServiceAccountToken,
							ServiceAccountToken: testToken,
						},
					},
				},
			},
			expectedCfg: &rest.Config{
				Host:        "https://foo.bar:33",
				Timeout:     40 * time.Second,
				BearerToken: testToken,
				Proxy:       http.ProxyURL(proxyURL),
				TLSClientConfig: rest.TLSClientConfig{
					ServerName: "foo.bar",
				},
			},
		},
		{
			name: "dynamic credential: service account token",
			clusterGateway: &ClusterGateway{
				ObjectMeta: metav1.ObjectMeta{
					Name: "my-cluster",
				},
				Spec: ClusterGatewaySpec{
					Access: ClusterAccess{
						Endpoint: &ClusterEndpoint{
							Type: ClusterEndpointTypeConst,
							Const: &ClusterEndpointConst{
								Address:  "https://k8s.example.com",
								CABundle: testCAData,
							},
						},
						Credential: &ClusterAccessCredential{
							Type:                CredentialTypeDynamic,
							ServiceAccountToken: testToken,
						},
					},
				},
			},
			expectedCfg: &rest.Config{
				Host:        "https://k8s.example.com",
				Timeout:     40 * time.Second,
				BearerToken: testToken,
				TLSClientConfig: rest.TLSClientConfig{
					ServerName: "k8s.example.com",
					CAData:     testCAData,
				},
			},
		},
		{
			name: "dynamic credential: certificate + private key",
			clusterGateway: &ClusterGateway{
				ObjectMeta: metav1.ObjectMeta{
					Name: "my-cluster",
				},
				Spec: ClusterGatewaySpec{
					Access: ClusterAccess{
						Endpoint: &ClusterEndpoint{
							Type: ClusterEndpointTypeConst,
							Const: &ClusterEndpointConst{
								Address:  "https://k8s.example.com",
								CABundle: testCAData,
							},
						},
						Credential: &ClusterAccessCredential{
							Type: CredentialTypeDynamic,
							X509: &X509{
								Certificate: testCertData,
								PrivateKey:  testKeyData,
							},
						},
					},
				},
			},
			expectedCfg: &rest.Config{
				Host:    "https://k8s.example.com",
				Timeout: 40 * time.Second,
				TLSClientConfig: rest.TLSClientConfig{
					ServerName: "k8s.example.com",
					CertData:   testCertData,
					KeyData:    testKeyData,
					CAData:     testCAData,
				},
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg, err := NewConfigFromCluster(context.TODO(), c.clusterGateway)
			if err != nil {
				if c.expectFailure {
					return
				}
				require.NoError(t, err)
			}
			if cfg.Dial != nil {
				assert.ObjectsAreEqual(c.expectedCfg.Dial, cfg.Dial)
				c.expectedCfg.Dial = nil
				cfg.Dial = nil
			}
			if cfg.Proxy != nil {
				assert.NotNil(t, c.expectedCfg.Proxy)
				cfg.Proxy = nil
				c.expectedCfg.Proxy = nil
			}
			assert.Equal(t, c.expectedCfg, cfg)
		})
	}

}

// testCA issues serving certificates for tests.
type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

func newTestCA(t *testing.T) *testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return &testCA{cert: cert, key: key, pem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

func (ca *testCA) issue(t *testing.T, dnsName string) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "kube-apiserver"},
		DNSNames:     []string{dnsName},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	require.NoError(t, err)
	keyDER, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)
	cert, err := tls.X509KeyPair(
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}))
	require.NoError(t, err)
	return cert
}

// TestClusterProxyVerifiesClusterCA stands a TLS server in for whatever the
// tunnel connects to, and checks the gateway trusts it only when it presents
// a certificate from the cluster's own CA for the in-cluster API server name.
func TestClusterProxyVerifiesClusterCA(t *testing.T) {
	ca := newTestCA(t)
	clusterCA := ca.pem
	clusterCert := ca.issue(t, ClusterProxyServerName)
	otherCACert := newTestCA(t).issue(t, ClusterProxyServerName)
	// The cluster's CA, but a certificate for the cluster's name, which is
	// what the tunnel routes by and not what kube-apiserver serves.
	wrongNameCert := ca.issue(t, "s2")

	serve := func(t *testing.T, cert tls.Certificate) *httptest.Server {
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("ok"))
		}))
		srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
		srv.StartTLS()
		t.Cleanup(srv.Close)
		return srv
	}
	gateway := func(endpoint *ClusterEndpointClusterProxy) *ClusterGateway {
		return &ClusterGateway{
			ObjectMeta: metav1.ObjectMeta{Name: "s2"},
			Spec: ClusterGatewaySpec{
				Access: ClusterAccess{
					Endpoint: &ClusterEndpoint{
						Type:         ClusterEndpointTypeClusterProxy,
						ClusterProxy: endpoint,
					},
					Credential: &ClusterAccessCredential{
						Type:                CredentialTypeServiceAccountToken,
						ServiceAccountToken: "s2-token",
					},
				},
			},
		}
	}
	// request sends a request through a tunnel that lands on srv, whatever
	// address the gateway asks for.
	request := func(t *testing.T, srv *httptest.Server, gw *ClusterGateway) error {
		defer func(orig func(context.Context) (k8snet.DialFunc, error)) { DialerGetter = orig }(DialerGetter)
		DialerGetter = func(ctx context.Context) (k8snet.DialFunc, error) {
			return func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
			}, nil
		}
		cfg, err := NewConfigFromCluster(context.Background(), gw)
		if err != nil {
			return err
		}
		rt, err := rest.TransportFor(cfg)
		require.NoError(t, err)
		u, err := GetEndpointURL(gw)
		require.NoError(t, err)
		req, err := http.NewRequest(http.MethodGet, u.String()+"/healthz", nil)
		require.NoError(t, err)
		resp, err := rt.RoundTrip(req)
		if err != nil {
			return err
		}
		_ = resp.Body.Close()
		return nil
	}

	t.Run("a server with the cluster's CA is trusted", func(t *testing.T) {
		srv := serve(t, clusterCert)
		assert.NoError(t, request(t, srv, gateway(&ClusterEndpointClusterProxy{CABundle: clusterCA})))
	})
	t.Run("a server with another CA's certificate is refused", func(t *testing.T) {
		srv := serve(t, otherCACert)
		err := request(t, srv, gateway(&ClusterEndpointClusterProxy{CABundle: clusterCA}))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "certificate signed by unknown authority")
	})
	t.Run("the certificate is verified for the in-cluster API server name", func(t *testing.T) {
		srv := serve(t, wrongNameCert)
		err := request(t, srv, gateway(&ClusterEndpointClusterProxy{CABundle: clusterCA}))
		require.Error(t, err)
		assert.Contains(t, err.Error(), ClusterProxyServerName)
	})
	t.Run("a cluster with no CA is refused", func(t *testing.T) {
		srv := serve(t, otherCACert)
		for _, endpoint := range []*ClusterEndpointClusterProxy{nil, {}, {Insecure: pointer.Bool(false)}} {
			err := request(t, srv, gateway(endpoint))
			require.Error(t, err)
			assert.Contains(t, err.Error(), "no CA")
		}
	})
	t.Run("a cluster set insecure explicitly is not verified", func(t *testing.T) {
		srv := serve(t, otherCACert)
		assert.NoError(t, request(t, srv, gateway(&ClusterEndpointClusterProxy{Insecure: pointer.Bool(true)})))
		// The opt-out wins over a CA: the addon manager writes the CA back.
		assert.NoError(t, request(t, srv, gateway(&ClusterEndpointClusterProxy{Insecure: pointer.Bool(true), CABundle: clusterCA})))
	})
}
