/*
Copyright 2022 The KubeVela Authors.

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
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/client-go/rest"
	"k8s.io/utils/pointer"

	"github.com/oam-dev/cluster-gateway/pkg/config"
)

func TestExchangeIdentity(t *testing.T) {
	testcases := map[string]struct {
		Exchanger *ClientIdentityExchanger
		UserInfo  user.Info
		Cluster   string
		Matched   bool
		RuleName  string
		Projected *rest.ImpersonationConfig
		Error     error
	}{
		"match-user": {
			Exchanger: &ClientIdentityExchanger{Rules: []ClientIdentityExchangeRule{{
				Name:   "user-match",
				Type:   PrivilegedIdentityExchanger,
				Source: &IdentityExchangerSource{User: pointer.String("test")},
			}}},
			UserInfo:  &user.DefaultInfo{Name: "test"},
			Matched:   true,
			RuleName:  "user-match",
			Projected: &rest.ImpersonationConfig{},
			Error:     nil,
		},
		"match-group": {
			Exchanger: &ClientIdentityExchanger{Rules: []ClientIdentityExchangeRule{{
				Name:   "group-match",
				Type:   StaticMappingIdentityExchanger,
				Source: &IdentityExchangerSource{Group: pointer.String("test-group")},
				Target: &IdentityExchangerTarget{Groups: []string{"projected"}},
			}}},
			UserInfo:  &user.DefaultInfo{Name: "test", Groups: []string{"group", "test-group"}},
			Matched:   true,
			RuleName:  "group-match",
			Projected: &rest.ImpersonationConfig{Groups: []string{"projected"}},
			Error:     nil,
		},
		"match-uid": {
			Exchanger: &ClientIdentityExchanger{Rules: []ClientIdentityExchangeRule{{
				Name:   "uid-match",
				Type:   PrivilegedIdentityExchanger,
				Source: &IdentityExchangerSource{UID: pointer.String("12345")},
			}}},
			UserInfo:  &user.DefaultInfo{Name: "abc", UID: "12345"},
			Matched:   true,
			RuleName:  "uid-match",
			Projected: &rest.ImpersonationConfig{},
			Error:     nil,
		},
		"match-cluster": {
			Exchanger: &ClientIdentityExchanger{Rules: []ClientIdentityExchangeRule{{
				Name:   "name-match",
				Type:   PrivilegedIdentityExchanger,
				Source: &IdentityExchangerSource{User: pointer.String("test"), Cluster: pointer.String("c1")},
			}, {
				Name:   "group-match",
				Type:   StaticMappingIdentityExchanger,
				Source: &IdentityExchangerSource{Group: pointer.String("test-group"), Cluster: pointer.String("c2")},
				Target: &IdentityExchangerTarget{Groups: []string{"projected"}},
			}}},
			UserInfo:  &user.DefaultInfo{Name: "test", Groups: []string{"group", "test-group"}},
			Cluster:   "c2",
			Matched:   true,
			RuleName:  "group-match",
			Projected: &rest.ImpersonationConfig{Groups: []string{"projected"}},
			Error:     nil,
		},
		"match-user-pattern": {
			Exchanger: &ClientIdentityExchanger{Rules: []ClientIdentityExchangeRule{{
				Name:   "user-pattern-match",
				Type:   PrivilegedIdentityExchanger,
				Source: &IdentityExchangerSource{UserPattern: pointer.String("test-.*")},
			}}},
			UserInfo:  &user.DefaultInfo{Name: "test-1234"},
			Matched:   true,
			RuleName:  "user-pattern-match",
			Projected: &rest.ImpersonationConfig{},
			Error:     nil,
		},
		"match-group-pattern": {
			Exchanger: &ClientIdentityExchanger{Rules: []ClientIdentityExchangeRule{{
				Name:   "group-pattern-match",
				Type:   StaticMappingIdentityExchanger,
				Source: &IdentityExchangerSource{GroupPattern: pointer.String("test-group:.+")},
				Target: &IdentityExchangerTarget{Groups: []string{"projected"}},
			}}},
			UserInfo:  &user.DefaultInfo{Name: "test", Groups: []string{"group:1", "test-group:2"}},
			Matched:   true,
			RuleName:  "group-pattern-match",
			Projected: &rest.ImpersonationConfig{Groups: []string{"projected"}},
			Error:     nil,
		},
		"match-cluster-pattern": {
			Exchanger: &ClientIdentityExchanger{Rules: []ClientIdentityExchangeRule{{
				Name:   "cluster-pattern-match",
				Type:   StaticMappingIdentityExchanger,
				Source: &IdentityExchangerSource{ClusterPattern: pointer.String("cluster-\\d+")},
				Target: &IdentityExchangerTarget{User: "special"},
			}}},
			UserInfo:  &user.DefaultInfo{Name: "test"},
			Cluster:   "cluster-1",
			Matched:   true,
			RuleName:  "cluster-pattern-match",
			Projected: &rest.ImpersonationConfig{UserName: "special"},
			Error:     nil,
		},
		"not-implemented": {
			Exchanger: &ClientIdentityExchanger{Rules: []ClientIdentityExchangeRule{{
				Name:   "external-identity-exchange",
				Type:   ExternalIdentityExchanger,
				Source: &IdentityExchangerSource{ClusterPattern: pointer.String("cluster-\\d+")},
				URL:    pointer.String("http://1.2.3.4:5000"),
			}}},
			UserInfo:  &user.DefaultInfo{Name: "test"},
			Cluster:   "cluster-1",
			Matched:   true,
			RuleName:  "external-identity-exchange",
			Projected: nil,
			Error:     fmt.Errorf("ExternalIdentityExchanger is not implemented"),
		},
		"invalid-pattern-matches-no-caller": {
			Exchanger: &ClientIdentityExchanger{Rules: []ClientIdentityExchangeRule{{
				Name:   "invalid-pattern",
				Type:   PrivilegedIdentityExchanger,
				Source: &IdentityExchangerSource{GroupPattern: pointer.String("team-[a")},
			}}},
			UserInfo: &user.DefaultInfo{Name: "test", Groups: []string{"team-a"}},
			Matched:  false,
		},
		"no-match": {
			Exchanger: &ClientIdentityExchanger{Rules: []ClientIdentityExchangeRule{{
				Name:   "cluster-pattern-match",
				Type:   StaticMappingIdentityExchanger,
				Source: &IdentityExchangerSource{ClusterPattern: pointer.String("cluster-\\d+")},
				Target: &IdentityExchangerTarget{User: "special"},
			}}},
			UserInfo: &user.DefaultInfo{Name: "test"},
			Cluster:  "cluster-other",
			Matched:  false,
		},
	}
	for name, tt := range testcases {
		t.Run(name, func(t *testing.T) {
			matched, ruleName, projected, err := ExchangeIdentity(tt.Exchanger, tt.UserInfo, tt.Cluster)
			if tt.Error != nil {
				require.Error(t, tt.Error, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.Matched, matched)
			require.Equal(t, tt.RuleName, ruleName)
			require.Equal(t, tt.Projected, projected)
		})
	}
}

func TestPenetratesFor(t *testing.T) {
	config := &ClusterGatewayProxyConfiguration{Spec: ClusterGatewayProxyConfigurationSpec{
		ClientIdentityPenetration: &ClientIdentityPenetrationConfig{Groups: []string{"team-a", "team-b"}},
	}}
	require.True(t, config.PenetratesFor(&user.DefaultInfo{Name: "a", Groups: []string{"system:authenticated", "team-b"}}))
	require.False(t, config.PenetratesFor(&user.DefaultInfo{Name: "a", Groups: []string{"team-a-admin"}}))
	require.False(t, config.PenetratesFor(nil))
	require.False(t, (&ClusterGatewayProxyConfiguration{}).PenetratesFor(&user.DefaultInfo{Groups: []string{"team-a"}}))
	var unset *ClusterGatewayProxyConfiguration
	require.False(t, unset.PenetratesFor(&user.DefaultInfo{Groups: []string{"team-a"}}))
}

func TestLoadGlobalClusterGatewayProxyConfig(t *testing.T) {
	cases := map[string]struct {
		file   string
		groups []string
		rules  int
		err    string
	}{
		"groups and rules": {
			file: `apiVersion: cluster.core.oam.dev/v1alpha1
kind: ClusterGatewayProxyConfiguration
spec:
  clientIdentityPenetration:
    groups: [team-a]
  clientIdentityExchanger:
    rules:
      - name: platform
        type: PrivilegedIdentityExchanger
        source:
          groupPattern: "platform-.*"
`,
			groups: []string{"team-a"},
			rules:  1,
		},
		"a misspelled key loads without groups": {
			file: `spec:
  clientIdentityPenetrations:
    groups: [team-a]
`,
		},
		"an empty group is refused": {
			file: `spec:
  clientIdentityPenetration:
    groups: [team-a, ""]
`,
			err: "spec.clientIdentityPenetration.groups[1] is empty",
		},
		"a group with surrounding spaces is refused": {
			file: `spec:
  clientIdentityPenetration:
    groups: [" team-a"]
`,
			err: "spec.clientIdentityPenetration.groups[0] \" team-a\" has surrounding spaces",
		},
		"an unknown rule type is refused": {
			file: `spec:
  clientIdentityExchanger:
    rules:
      - name: platform
        type: Privileged
        source:
          group: platform
`,
			err: "rules[0] (platform): unknown type \"Privileged\"",
		},
		"a static mapping without a target is refused": {
			file: `spec:
  clientIdentityExchanger:
    rules:
      - name: mapping
        type: StaticMappingIdentityExchanger
        source:
          group: platform
`,
			err: "rules[0] (mapping): StaticMappingIdentityExchanger has no target",
		},
		"a static mapping to groups without a user is refused": {
			file: `spec:
  clientIdentityExchanger:
    rules:
      - name: mapping
        type: StaticMappingIdentityExchanger
        source:
          group: platform
        target:
          groups: [mapped]
`,
			err: "rules[0] (mapping): target has no user",
		},
		"a static mapping to an empty target is refused": {
			file: `spec:
  clientIdentityExchanger:
    rules:
      - name: mapping
        type: StaticMappingIdentityExchanger
        source:
          group: platform
        target: {}
`,
			err: "rules[0] (mapping): target has no user",
		},
		"a pattern that does not compile is refused": {
			file: `spec:
  clientIdentityExchanger:
    rules:
      - name: platform
        type: PrivilegedIdentityExchanger
        source:
          userPattern: "platform-[a"
`,
			err: "rules[0] (platform) source.userPattern",
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			savedConfig, savedPath := GlobalClusterGatewayProxyConfiguration, config.ClusterGatewayProxyConfigPath
			t.Cleanup(func() {
				GlobalClusterGatewayProxyConfiguration, config.ClusterGatewayProxyConfigPath = savedConfig, savedPath
			})
			GlobalClusterGatewayProxyConfiguration = &ClusterGatewayProxyConfiguration{}
			config.ClusterGatewayProxyConfigPath = filepath.Join(t.TempDir(), "config.yaml")
			require.NoError(t, os.WriteFile(config.ClusterGatewayProxyConfigPath, []byte(c.file), 0o600))

			err := LoadGlobalClusterGatewayProxyConfig()
			if c.err != "" {
				require.ErrorContains(t, err, c.err)
				return
			}
			require.NoError(t, err)
			var groups []string
			if penetration := GlobalClusterGatewayProxyConfiguration.Spec.ClientIdentityPenetration; penetration != nil {
				groups = penetration.Groups
			}
			require.Equal(t, c.groups, groups)
			require.Len(t, GlobalClusterGatewayProxyConfiguration.Spec.Rules, c.rules)
		})
	}
}
