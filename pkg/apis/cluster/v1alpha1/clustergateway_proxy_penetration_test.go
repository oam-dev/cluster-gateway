/*
Copyright 2026 The KubeVela Authors.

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
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/utils/pointer"
)

// A matching rule that cannot exchange the identity refuses the request
// instead of dereferencing a missing result.
func TestGetImpersonationConfigRefusesAFailingRule(t *testing.T) {
	saved := GlobalClusterGatewayProxyConfiguration
	t.Cleanup(func() { GlobalClusterGatewayProxyConfiguration = saved })
	baseReq, err := http.NewRequest(http.MethodGet, "", nil)
	require.NoError(t, err)

	GlobalClusterGatewayProxyConfiguration = &ClusterGatewayProxyConfiguration{Spec: ClusterGatewayProxyConfigurationSpec{
		ClientIdentityExchanger: ClientIdentityExchanger{Rules: []ClientIdentityExchangeRule{{
			Name:   "external",
			Type:   ExternalIdentityExchanger,
			Source: &IdentityExchangerSource{User: pointer.String("tester")},
		}}},
	}}
	h := &proxyHandler{clusterGateway: &ClusterGateway{Spec: ClusterGatewaySpec{ProxyConfig: &ClusterGatewayProxyConfiguration{
		Spec: ClusterGatewayProxyConfigurationSpec{
			ClientIdentityExchanger: ClientIdentityExchanger{Rules: []ClientIdentityExchangeRule{{
				Name:   "group-matcher",
				Type:   "Unknown",
				Source: &IdentityExchangerSource{Group: pointer.String("group")},
			}}},
		},
	}}}}

	ctx := request.WithUser(context.Background(), &user.DefaultInfo{Name: "tester", Groups: []string{"other"}})
	_, err = h.getImpersonationConfig(baseReq.WithContext(ctx))
	require.ErrorContains(t, err, "rule `external`")

	ctx = request.WithUser(context.Background(), &user.DefaultInfo{Name: "test", Groups: []string{"group"}})
	_, err = h.getImpersonationConfig(baseReq.WithContext(ctx))
	require.ErrorContains(t, err, "rule `group-matcher`")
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
			// The handler is built directly rather than through Connect, whose
			// way of reaching the stored ClusterGateway differs between branches.
			handler := &proxyHandler{
				parentName:  "myName",
				path:        "/abc",
				impersonate: c.query == "impersonate=true",
				clusterGateway: &ClusterGateway{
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
				},
				finishFunc: func(int) {},
			}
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
