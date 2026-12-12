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
	feature "k8s.io/apiserver/pkg/util/feature"
	k8stesting "k8s.io/component-base/featuregate/testing"
	"k8s.io/utils/pointer"

	"github.com/oam-dev/cluster-gateway/pkg/featuregates"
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
		Name:   "platform",
		Type:   PrivilegedIdentityExchanger,
		Source: &IdentityExchangerSource{Group: pointer.String("platform")},
	}}}
	cases := map[string]struct {
		global        *ClusterGatewayProxyConfiguration
		cluster       *ClusterGatewayProxyConfiguration
		caller        string
		groups        []string
		query         string
		gate          bool
		header        http.Header
		expectedUser  string
		expectedGroup []string
		expectedCode  int
	}{
		"no configuration keeps the credential's identity": {
			global: &ClusterGatewayProxyConfiguration{},
			groups: []string{"team-a"},
		},
		"a caller in a configured group is impersonated": {
			global:        penetrate("team-a"),
			groups:        []string{"team-a", "system:authenticated"},
			expectedUser:  "alice",
			expectedGroup: []string{"team-a", "system:authenticated"},
		},
		"a caller in no configured group keeps the credential's identity": {
			global: penetrate("team-a"),
			groups: []string{"other"},
		},
		"groups are read from the global configuration only": {
			global:  &ClusterGatewayProxyConfiguration{},
			cluster: penetrate("team-a"),
			groups:  []string{"team-a"},
		},
		"a matching rule that fails refuses the request": {
			global: func() *ClusterGatewayProxyConfiguration {
				c := penetrate("team-a")
				c.Spec.ClientIdentityExchanger = ClientIdentityExchanger{Rules: []ClientIdentityExchangeRule{{
					Name:   "external",
					Type:   ExternalIdentityExchanger,
					Source: &IdentityExchangerSource{Group: pointer.String("team-a")},
				}}}
				return c
			}(),
			groups:       []string{"team-a"},
			expectedCode: http.StatusInternalServerError,
		},
		"a mapped identity with groups but no user name is refused": {
			global: func() *ClusterGatewayProxyConfiguration {
				c := penetrate("team-a")
				c.Spec.ClientIdentityExchanger = ClientIdentityExchanger{Rules: []ClientIdentityExchangeRule{{
					Name:   "groups-only",
					Type:   StaticMappingIdentityExchanger,
					Source: &IdentityExchangerSource{Group: pointer.String("team-a")},
					Target: &IdentityExchangerTarget{Groups: []string{"mapped"}},
				}}}
				return c
			}(),
			groups:       []string{"team-a"},
			expectedCode: http.StatusInternalServerError,
		},
		"a static mapping without a target in the cluster's configuration is refused": {
			global: &ClusterGatewayProxyConfiguration{},
			cluster: &ClusterGatewayProxyConfiguration{Spec: ClusterGatewayProxyConfigurationSpec{
				ClientIdentityExchanger: ClientIdentityExchanger{Rules: []ClientIdentityExchangeRule{{
					Name:   "no-target",
					Type:   StaticMappingIdentityExchanger,
					Source: &IdentityExchangerSource{Group: pointer.String("team-a")},
				}}},
			}},
			groups:       []string{"team-a"},
			gate:         true,
			expectedCode: http.StatusInternalServerError,
		},
		"a static mapping to an empty target is refused": {
			global: func() *ClusterGatewayProxyConfiguration {
				c := penetrate("team-a")
				c.Spec.ClientIdentityExchanger = ClientIdentityExchanger{Rules: []ClientIdentityExchangeRule{{
					Name:   "empty-target",
					Type:   StaticMappingIdentityExchanger,
					Source: &IdentityExchangerSource{Group: pointer.String("team-a")},
					Target: &IdentityExchangerTarget{},
				}}}
				return c
			}(),
			groups:       []string{"team-a"},
			expectedCode: http.StatusInternalServerError,
		},
		"an exchanger rule still applies first": {
			global: func() *ClusterGatewayProxyConfiguration {
				c := penetrate("team-a")
				c.Spec.ClientIdentityExchanger = privileged
				return c
			}(),
			groups: []string{"team-a", "platform"},
		},
		"the feature gate still impersonates every caller": {
			global:        &ClusterGatewayProxyConfiguration{},
			groups:        []string{"other"},
			gate:          true,
			expectedUser:  "alice",
			expectedGroup: []string{"other"},
		},
		"impersonation headers from the caller are not forwarded": {
			global: &ClusterGatewayProxyConfiguration{},
			groups: []string{"other"},
			header: http.Header{"Impersonate-User": {"admin"}, "Impersonate-Group": {"system:masters"}},
		},
		"impersonation headers from the caller do not add to the impersonated identity": {
			global:        penetrate("team-a"),
			groups:        []string{"team-a"},
			header:        http.Header{"Impersonate-User": {"admin"}, "Impersonate-Group": {"system:masters"}},
			expectedUser:  "alice",
			expectedGroup: []string{"team-a"},
		},
		"a caller with no user name is refused": {
			global:       penetrate("team-a"),
			caller:       "-",
			groups:       []string{"team-a"},
			expectedCode: http.StatusInternalServerError,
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
			if c.gate {
				k8stesting.SetFeatureGateDuringTest(t, feature.DefaultMutableFeatureGate, featuregates.ClientIdentityPenetration, true)
			}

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
			name := "alice"
			if c.caller == "-" {
				name = ""
			}
			caller := &user.DefaultInfo{Name: name, Groups: c.groups}
			svr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				handler.ServeHTTP(w, r.WithContext(request.WithUser(r.Context(), caller)))
			}))
			defer svr.Close()

			req, err := http.NewRequest(http.MethodGet, svr.URL+apiPrefix+"myName"+apiSuffix+"/foo", nil)
			require.NoError(t, err)
			for key, values := range c.header {
				req.Header[key] = values
			}
			resp, err := svr.Client().Do(req)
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
