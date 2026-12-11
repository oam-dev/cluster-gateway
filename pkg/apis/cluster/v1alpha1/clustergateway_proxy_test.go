package v1alpha1

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	gopath "path"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/apiserver/pkg/registry/rest"
	"k8s.io/apiserver/pkg/util/feature"
	clientgorest "k8s.io/client-go/rest"
	"k8s.io/component-base/featuregate"
	k8stesting "k8s.io/component-base/featuregate/testing"
	"k8s.io/utils/pointer"
)

func TestProxyHandler(t *testing.T) {
	cases := []struct {
		name                  string
		parent                *fakeParentStorage
		featureGate           featuregate.Feature
		objName               string
		inputOption           *ClusterGatewayProxyOptions
		reqInfo               request.RequestInfo
		query                 string
		expectedQuery         string
		endpointPath          string
		inputAuthorization    string
		expectedAuthorization string
		expectedFailure       bool
		errorAssertFunc       func(t *testing.T, err error)
	}{
		{
			name: "configured credential overrides incoming authorization",
			parent: &fakeParentStorage{
				obj: &ClusterGateway{
					ObjectMeta: metav1.ObjectMeta{
						Name: "myName",
					},
					Spec: ClusterGatewaySpec{
						Access: ClusterAccess{
							Credential: &ClusterAccessCredential{
								Type:                CredentialTypeServiceAccountToken,
								ServiceAccountToken: "scoped-test-token",
							},
						},
					},
				},
			},
			objName: "myName",
			inputOption: &ClusterGatewayProxyOptions{
				Path: "/abc",
			},
			inputAuthorization:    "Bearer caller-test-token",
			expectedAuthorization: "Bearer scoped-test-token",
			reqInfo: request.RequestInfo{
				Verb: "get",
			},
		},
		{
			name: "normal proxy should work",
			parent: &fakeParentStorage{
				obj: &ClusterGateway{
					ObjectMeta: metav1.ObjectMeta{
						Name: "myName",
					},
					Spec: ClusterGatewaySpec{
						Access: ClusterAccess{
							Credential: &ClusterAccessCredential{
								Type:                CredentialTypeServiceAccountToken,
								ServiceAccountToken: "myToken",
							},
						},
					},
				},
			},
			objName: "myName",
			inputOption: &ClusterGatewayProxyOptions{
				Path: "/abc",
			},
			reqInfo: request.RequestInfo{
				Verb: "get",
			},
		},
		{
			name: "not found",
			parent: &fakeParentStorage{
				err: apierrors.NewNotFound(schema.GroupResource{}, ""),
			},
			objName: "myName",
			inputOption: &ClusterGatewayProxyOptions{
				Path: "/abc",
			},
			reqInfo: request.RequestInfo{
				Verb: "get",
			},
			expectedFailure: true,
			errorAssertFunc: func(t *testing.T, err error) {
				assert.True(t, strings.HasPrefix(err.Error(), "no such cluster"))
			},
		},
		{
			name: "normal proxy with sub-path in endpoint should work",
			parent: &fakeParentStorage{
				obj: &ClusterGateway{
					ObjectMeta: metav1.ObjectMeta{
						Name: "myName",
					},
					Spec: ClusterGatewaySpec{
						Access: ClusterAccess{
							Credential: &ClusterAccessCredential{
								Type:                CredentialTypeServiceAccountToken,
								ServiceAccountToken: "myToken",
							},
						},
					},
				},
			},
			endpointPath: "/extra",
			objName:      "myName",
			inputOption: &ClusterGatewayProxyOptions{
				Path: "/abc",
			},
			reqInfo: request.RequestInfo{
				Verb: "get",
			},
		},
		{
			name: "normal proxy with query in endpoint should work",
			parent: &fakeParentStorage{
				obj: &ClusterGateway{
					ObjectMeta: metav1.ObjectMeta{
						Name: "myName",
					},
					Spec: ClusterGatewaySpec{
						Access: ClusterAccess{
							Credential: &ClusterAccessCredential{
								Type:                CredentialTypeServiceAccountToken,
								ServiceAccountToken: "myToken",
							},
						},
					},
				},
			},
			objName: "myName",
			inputOption: &ClusterGatewayProxyOptions{
				Path: "/abc",
			},
			query:         "__dryRun=All&fieldValidation=Strict",
			expectedQuery: "dryRun=All&fieldValidation=Strict",
			reqInfo: request.RequestInfo{
				Verb: "get",
			},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if len(c.featureGate) > 0 {
				k8stesting.SetFeatureGateDuringTest(t, feature.DefaultMutableFeatureGate, c.featureGate, true)
			}
			text := "ok"
			var receivingReq *http.Request
			endpointSvr := httptest.NewTLSServer(http.HandlerFunc(func(resp http.ResponseWriter, req *http.Request) {
				resp.WriteHeader(200)
				resp.Write([]byte(text))
				receivingReq = req
			}))
			defer endpointSvr.Close()
			if c.parent.obj != nil {
				c.parent.obj.Spec.Access.Endpoint = &ClusterEndpoint{
					Type: ClusterEndpointTypeConst,
					Const: &ClusterEndpointConst{
						Address:  endpointSvr.URL + c.endpointPath,
						Insecure: pointer.Bool(true),
					},
				}
			}

			ctx := context.TODO()
			ctx = request.WithRequestInfo(ctx, &c.reqInfo)

			gwProxy := &ClusterGatewayProxy{Parent: c.parent}
			handler, err := gwProxy.Connect(ctx, c.objName, c.inputOption, nil)
			if c.expectedFailure {
				if c.errorAssertFunc != nil {
					c.errorAssertFunc(t, err)
				}
				return
			}
			require.NoError(t, err)
			svr := httptest.NewServer(handler)
			defer svr.Close()
			path := "/foo"
			targetPath := apiPrefix + c.objName + apiSuffix + path
			proxyReq, err := http.NewRequest(http.MethodGet, svr.URL+targetPath+"?"+c.query, nil)
			require.NoError(t, err)
			if c.inputAuthorization != "" {
				proxyReq.Header.Set("Authorization", c.inputAuthorization)
			}
			resp, err := svr.Client().Do(proxyReq)
			require.NoError(t, err)
			defer resp.Body.Close()
			data, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			assert.Equal(t, text, string(data))
			assert.Equal(t, 200, resp.StatusCode)
			assert.Equal(t, gopath.Join(c.endpointPath, path), receivingReq.URL.Path)
			assert.Equal(t, c.expectedQuery, receivingReq.URL.RawQuery)
			if c.expectedAuthorization != "" {
				assert.Equal(t, []string{c.expectedAuthorization}, receivingReq.Header.Values("Authorization"))
			}
		})
	}
}

var _ rest.Storage = &fakeParentStorage{}
var _ rest.Getter = &fakeParentStorage{}
var _ credentialResolver = &fakeParentStorage{}

// fakeParentStorage mirrors the real storage: Get serves the object without
// credential material, getWithCredential returns it in full. A proxy that
// resolved its target through Get would therefore fail to authenticate.
type fakeParentStorage struct {
	obj *ClusterGateway
	err error
}

func (f *fakeParentStorage) New() runtime.Object {
	return f.obj
}

func (f *fakeParentStorage) Destroy() {}

func (f *fakeParentStorage) Get(ctx context.Context, name string, options *metav1.GetOptions) (runtime.Object, error) {
	if f.err != nil || f.obj == nil {
		return nil, f.err
	}
	redacted := f.obj.DeepCopy()
	if cred := redacted.Spec.Access.Credential; cred != nil {
		redacted.Spec.Access.Credential = &ClusterAccessCredential{Type: cred.Type}
	}
	return redacted, nil
}

func (f *fakeParentStorage) getWithCredential(ctx context.Context, name string) (*ClusterGateway, error) {
	return f.obj, f.err
}

var _ rest.Responder = &fakeResponder{}

type fakeResponder struct {
	receivingCode int
	receivingObj  runtime.Object
	receivingErr  error
}

func (f *fakeResponder) Object(statusCode int, obj runtime.Object) {
	f.receivingCode = statusCode
	f.receivingObj = obj
}

func (f *fakeResponder) Error(err error) {
	f.receivingErr = err
}

func TestGetImpersonationConfig(t *testing.T) {
	baseReq, err := http.NewRequest(http.MethodGet, "", nil)
	require.NoError(t, err)
	base := context.Background()

	GlobalClusterGatewayProxyConfiguration = &ClusterGatewayProxyConfiguration{
		Spec: ClusterGatewayProxyConfigurationSpec{
			ClientIdentityExchanger: ClientIdentityExchanger{Rules: []ClientIdentityExchangeRule{{
				Name:   "name-matcher",
				Type:   StaticMappingIdentityExchanger,
				Source: &IdentityExchangerSource{User: pointer.String("test")},
				Target: &IdentityExchangerTarget{User: "global"},
			}}},
		},
	}

	h := &proxyHandler{clusterGateway: &ClusterGateway{Spec: ClusterGatewaySpec{ProxyConfig: &ClusterGatewayProxyConfiguration{
		Spec: ClusterGatewayProxyConfigurationSpec{
			ClientIdentityExchanger: ClientIdentityExchanger{Rules: []ClientIdentityExchangeRule{{
				Name:   "group-matcher",
				Type:   StaticMappingIdentityExchanger,
				Source: &IdentityExchangerSource{Group: pointer.String("group")},
				Target: &IdentityExchangerTarget{User: "local"},
			}}},
		},
	}}}}

	ctx := request.WithUser(base, &user.DefaultInfo{Name: "test", Groups: []string{"group"}})
	got, err := h.getImpersonationConfig(baseReq.WithContext(ctx))
	require.NoError(t, err)
	require.Equal(t, clientgorest.ImpersonationConfig{UserName: "local"}, got)

	ctx = request.WithUser(base, &user.DefaultInfo{Name: "test", Groups: []string{"group-test"}})
	got, err = h.getImpersonationConfig(baseReq.WithContext(ctx))
	require.NoError(t, err)
	require.Equal(t, clientgorest.ImpersonationConfig{UserName: "global"}, got)

	ctx = request.WithUser(base, &user.DefaultInfo{Name: "tester", Groups: []string{"group-test"}})
	got, err = h.getImpersonationConfig(baseReq.WithContext(ctx))
	require.NoError(t, err)
	require.Equal(t, clientgorest.ImpersonationConfig{UserName: "tester", Groups: []string{"group-test"}}, got)

	// A matching rule that cannot exchange the identity refuses the request
	// instead of dereferencing a missing result.
	GlobalClusterGatewayProxyConfiguration.Spec.ClientIdentityExchanger.Rules = []ClientIdentityExchangeRule{{
		Name:   "external",
		Type:   ExternalIdentityExchanger,
		Source: &IdentityExchangerSource{User: pointer.String("tester")},
	}}
	_, err = h.getImpersonationConfig(baseReq.WithContext(ctx))
	require.ErrorContains(t, err, "rule `external`")
	h.clusterGateway.Spec.ProxyConfig.Spec.ClientIdentityExchanger.Rules[0].Type = "Unknown"
	ctx = request.WithUser(base, &user.DefaultInfo{Name: "test", Groups: []string{"group"}})
	_, err = h.getImpersonationConfig(baseReq.WithContext(ctx))
	require.ErrorContains(t, err, "rule `group-matcher`")
}

func TestClusterGatewayProxyRequestEscaper(t *testing.T) {
	testCases := []struct {
		name          string
		path          string
		query         string
		expectedQuery string
	}{
		{
			name:          "standard cluster name escapes dryRun",
			path:          apiPrefix + "my-cluster" + apiSuffix + "/api/v1/pods",
			query:         "dryRun=All&foo=bar",
			expectedQuery: "__dryRun=All&foo=bar",
		},
		{
			name:          "cluster name with dots escapes dryRun",
			path:          apiPrefix + "cluster.location" + apiSuffix + "/api/v1/pods",
			query:         "dryRun=All&foo=bar",
			expectedQuery: "__dryRun=All&foo=bar",
		},
		{
			name:          "multi-level domain cluster name escapes dryRun",
			path:          apiPrefix + "my.prod.cluster.k8s.local" + apiSuffix + "/api/v1/pods",
			query:         "dryRun=All",
			expectedQuery: "__dryRun=All",
		},
		{
			name:          "non-matching path does not escape dryRun",
			path:          "/api/v1/namespaces/default/pods",
			query:         "dryRun=All",
			expectedQuery: "dryRun=All",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			var recordedReq *http.Request
			delegate := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				recordedReq = req
				w.WriteHeader(http.StatusOK)
			})

			escaper := NewClusterGatewayProxyRequestEscaper(delegate)
			req := httptest.NewRequest(http.MethodGet, tc.path+"?"+tc.query, nil)
			w := httptest.NewRecorder()

			escaper.ServeHTTP(w, req)

			require.NotNil(t, recordedReq)
			assert.Equal(t, tc.expectedQuery, recordedReq.URL.RawQuery)
		})
	}
}

func TestProxyHandlerPenetratesConfiguredGroups(t *testing.T) {
	penetrate := func(groups ...string) *ClusterGatewayProxyConfiguration {
		return &ClusterGatewayProxyConfiguration{Spec: ClusterGatewayProxyConfigurationSpec{
			ClientIdentityPenetration: &ClientIdentityPenetrationConfig{Groups: groups},
		}}
	}
	privileged := ClientIdentityExchanger{Rules: []ClientIdentityExchangeRule{{
		Name:   "ux",
		Type:   PrivilegedIdentityExchanger,
		Source: &IdentityExchangerSource{Group: pointer.String("ux")},
	}}}
	cases := map[string]struct {
		global        *ClusterGatewayProxyConfiguration
		cluster       *ClusterGatewayProxyConfiguration
		groups        []string
		query         string
		expectedUser  string
		expectedGroup []string
		expectedCode  int
	}{
		"no configuration keeps the credential's identity": {
			global: &ClusterGatewayProxyConfiguration{},
			groups: []string{"client"},
		},
		"a caller in a configured group is impersonated": {
			global:        penetrate("client"),
			groups:        []string{"client", "system:authenticated"},
			expectedUser:  "alice",
			expectedGroup: []string{"client", "system:authenticated"},
		},
		"a caller in no configured group keeps the credential's identity": {
			global: penetrate("client"),
			groups: []string{"other"},
		},
		"groups are read from the global configuration only": {
			global:  &ClusterGatewayProxyConfiguration{},
			cluster: penetrate("client"),
			groups:  []string{"client"},
		},
		"a matching rule that fails refuses the request": {
			global: func() *ClusterGatewayProxyConfiguration {
				c := penetrate("client")
				c.Spec.ClientIdentityExchanger = ClientIdentityExchanger{Rules: []ClientIdentityExchangeRule{{
					Name:   "external",
					Type:   ExternalIdentityExchanger,
					Source: &IdentityExchangerSource{Group: pointer.String("client")},
				}}}
				return c
			}(),
			groups:       []string{"client"},
			expectedCode: http.StatusInternalServerError,
		},
		"an exchanger rule still applies first": {
			global: func() *ClusterGatewayProxyConfiguration {
				c := penetrate("client")
				c.Spec.ClientIdentityExchanger = privileged
				return c
			}(),
			groups: []string{"client", "ux"},
		},
		"impersonate=true without a configured group is unchanged": {
			global:        &ClusterGatewayProxyConfiguration{},
			groups:        []string{"other"},
			query:         "impersonate=true",
			expectedUser:  "alice",
			expectedGroup: []string{"other"},
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			saved := GlobalClusterGatewayProxyConfiguration
			GlobalClusterGatewayProxyConfiguration = c.global
			t.Cleanup(func() { GlobalClusterGatewayProxyConfiguration = saved })

			var receivingReq *http.Request
			endpointSvr := httptest.NewTLSServer(http.HandlerFunc(func(resp http.ResponseWriter, req *http.Request) {
				receivingReq = req
				resp.WriteHeader(200)
			}))
			defer endpointSvr.Close()
			parent := &fakeParentStorage{obj: &ClusterGateway{
				ObjectMeta: metav1.ObjectMeta{Name: "myName"},
				Spec: ClusterGatewaySpec{
					ProxyConfig: c.cluster,
					Access: ClusterAccess{
						Endpoint: &ClusterEndpoint{Type: ClusterEndpointTypeConst, Const: &ClusterEndpointConst{
							Address: endpointSvr.URL, Insecure: pointer.Bool(true),
						}},
						Credential: &ClusterAccessCredential{Type: CredentialTypeServiceAccountToken, ServiceAccountToken: "myToken"},
					},
				},
			}}
			ctx := request.WithRequestInfo(context.TODO(), &request.RequestInfo{Verb: "get"})
			opts := &ClusterGatewayProxyOptions{Path: "/abc", Impersonate: c.query == "impersonate=true"}
			handler, err := (&ClusterGatewayProxy{Parent: parent}).Connect(ctx, "myName", opts, nil)
			require.NoError(t, err)
			caller := &user.DefaultInfo{Name: "alice", Groups: c.groups}
			svr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				handler.ServeHTTP(w, r.WithContext(request.WithUser(r.Context(), caller)))
			}))
			defer svr.Close()

			resp, err := svr.Client().Get(svr.URL + apiPrefix + "myName" + apiSuffix + "/foo")
			require.NoError(t, err)
			defer resp.Body.Close()
			if c.expectedCode != 0 {
				require.Equal(t, c.expectedCode, resp.StatusCode)
				assert.Nil(t, receivingReq, "a refused request does not reach the cluster")
				return
			}
			require.Equal(t, 200, resp.StatusCode)
			assert.Equal(t, c.expectedUser, receivingReq.Header.Get("Impersonate-User"))
			assert.Equal(t, c.expectedGroup, receivingReq.Header.Values("Impersonate-Group"))
			assert.Equal(t, []string{"Bearer myToken"}, receivingReq.Header.Values("Authorization"))
		})
	}
}
