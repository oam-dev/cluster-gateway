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
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2"
	"k8s.io/utils/strings/slices"

	"github.com/oam-dev/cluster-gateway/pkg/config"
)

const (
	AnnotationClusterGatewayProxyConfiguration = "cluster.core.oam.dev/cluster-gateway-proxy-configuration"
)

type ClusterGatewayProxyConfiguration struct {
	metav1.TypeMeta `json:",inline"`
	Spec            ClusterGatewayProxyConfigurationSpec `json:"spec"`
}

type ClusterGatewayProxyConfigurationSpec struct {
	ClientIdentityExchanger `json:"clientIdentityExchanger"`
	// ClientIdentityPenetration forwards the identity of the callers it lists
	// to the managed cluster, as the ClientIdentityPenetration feature gate
	// does for every caller. It is read from the global configuration
	// (--cluster-gateway-proxy-config) only.
	ClientIdentityPenetration *ClientIdentityPenetrationConfig `json:"clientIdentityPenetration,omitempty"`
}

// ClientIdentityPenetrationConfig selects the callers whose requests are sent
// to the managed cluster as themselves, impersonated with the cluster's
// credential, instead of as the credential's own identity. A caller in any of
// Groups is selected. The ClientIdentityExchanger rules still apply first.
type ClientIdentityPenetrationConfig struct {
	Groups []string `json:"groups,omitempty"`
}

type ClientIdentityExchanger struct {
	Rules []ClientIdentityExchangeRule `json:"rules,omitempty"`
}

type ClientIdentityExchangeType string

const (
	PrivilegedIdentityExchanger    ClientIdentityExchangeType = "PrivilegedIdentityExchanger"
	StaticMappingIdentityExchanger ClientIdentityExchangeType = "StaticMappingIdentityExchanger"
	ExternalIdentityExchanger      ClientIdentityExchangeType = "ExternalIdentityExchanger"
)

type ClientIdentityExchangeRule struct {
	Name   string                     `json:"name"`
	Type   ClientIdentityExchangeType `json:"type"`
	Source *IdentityExchangerSource   `json:"source"`

	Target *IdentityExchangerTarget `json:"target,omitempty"`
	URL    *string                  `json:"url,omitempty"`
}

type IdentityExchangerTarget struct {
	User   string   `json:"user,omitempty"`
	Groups []string `json:"groups,omitempty"`
	UID    string   `json:"uid,omitempty"`
}

type IdentityExchangerSource struct {
	User    *string `json:"user,omitempty"`
	Group   *string `json:"group,omitempty"`
	UID     *string `json:"uid,omitempty"`
	Cluster *string `json:"cluster,omitempty"`

	UserPattern    *string `json:"userPattern,omitempty"`
	GroupPattern   *string `json:"groupPattern,omitempty"`
	ClusterPattern *string `json:"clusterPattern,omitempty"`
}

var GlobalClusterGatewayProxyConfiguration = &ClusterGatewayProxyConfiguration{}

func LoadGlobalClusterGatewayProxyConfig() error {
	if config.ClusterGatewayProxyConfigPath == "" {
		return nil
	}
	bs, err := os.ReadFile(config.ClusterGatewayProxyConfigPath)
	if err != nil {
		return err
	}
	if err := yaml.Unmarshal(bs, GlobalClusterGatewayProxyConfiguration); err != nil {
		return err
	}
	// An unknown key is only logged, so that a file written for another
	// version still loads; a misspelled key would otherwise be dropped unseen.
	if err := decodeStrict(bs); err != nil {
		klog.Warningf("proxy config %s: %v", config.ClusterGatewayProxyConfigPath, err)
	}
	if err := GlobalClusterGatewayProxyConfiguration.Validate(); err != nil {
		return fmt.Errorf("proxy config %s: %w", config.ClusterGatewayProxyConfigPath, err)
	}
	if penetration := GlobalClusterGatewayProxyConfiguration.Spec.ClientIdentityPenetration; penetration != nil && len(penetration.Groups) > 0 {
		klog.Infof("proxy config %s: callers in groups %v are impersonated", config.ClusterGatewayProxyConfigPath, penetration.Groups)
	} else {
		klog.Infof("proxy config %s: no client identity penetration groups", config.ClusterGatewayProxyConfigPath)
	}
	return nil
}

func decodeStrict(bs []byte) error {
	js, err := yaml.ToJSON(bs)
	if err != nil {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(js))
	decoder.DisallowUnknownFields()
	return decoder.Decode(&ClusterGatewayProxyConfiguration{})
}

// Validate refuses a configuration with an empty penetration group, or an
// exchange rule that cannot produce an identity: an unknown type, a static
// mapping without a target user, or a pattern that is not a valid regular
// expression. An ExternalIdentityExchanger rule is accepted; a request it
// matches is refused.
func (in *ClusterGatewayProxyConfiguration) Validate() error {
	if penetration := in.Spec.ClientIdentityPenetration; penetration != nil {
		for i, group := range penetration.Groups {
			if strings.TrimSpace(group) == "" {
				return fmt.Errorf("spec.clientIdentityPenetration.groups[%d] is empty", i)
			}
			if strings.TrimSpace(group) != group {
				return fmt.Errorf("spec.clientIdentityPenetration.groups[%d] %q has surrounding spaces", i, group)
			}
		}
	}
	for i, rule := range in.Spec.ClientIdentityExchanger.Rules {
		switch rule.Type {
		case PrivilegedIdentityExchanger, ExternalIdentityExchanger:
		case StaticMappingIdentityExchanger:
			if rule.Target == nil {
				return fmt.Errorf("spec.clientIdentityExchanger.rules[%d] (%s): %s has no target", i, rule.Name, rule.Type)
			}
			if rule.Target.User == "" {
				return fmt.Errorf("spec.clientIdentityExchanger.rules[%d] (%s): target has no user", i, rule.Name)
			}
		default:
			return fmt.Errorf("spec.clientIdentityExchanger.rules[%d] (%s): unknown type %q", i, rule.Name, rule.Type)
		}
		if rule.Source == nil {
			continue
		}
		for _, source := range []struct {
			field   string
			pattern *string
		}{
			{"userPattern", rule.Source.UserPattern},
			{"groupPattern", rule.Source.GroupPattern},
			{"clusterPattern", rule.Source.ClusterPattern},
		} {
			if source.pattern == nil {
				continue
			}
			if _, err := regexp.Compile(*source.pattern); err != nil {
				return fmt.Errorf("spec.clientIdentityExchanger.rules[%d] (%s) source.%s: %w", i, rule.Name, source.field, err)
			}
		}
	}
	return nil
}

// PenetratesFor reports whether the configuration forwards the identity of
// userInfo: whether userInfo is in one of the ClientIdentityPenetration groups.
func (in *ClusterGatewayProxyConfiguration) PenetratesFor(userInfo user.Info) bool {
	if in == nil || in.Spec.ClientIdentityPenetration == nil || userInfo == nil {
		return false
	}
	for _, group := range in.Spec.ClientIdentityPenetration.Groups {
		if slices.Contains(userInfo.GetGroups(), group) {
			return true
		}
	}
	return false
}

func ExchangeIdentity(exchanger *ClientIdentityExchanger, userInfo user.Info, cluster string) (matched bool, ruleName string, projected *rest.ImpersonationConfig, err error) {
	for _, rule := range exchanger.Rules {
		if matched, projected, err = exchangeIdentity(&rule, userInfo, cluster); matched {
			return matched, rule.Name, projected, err
		}
	}
	return false, "", nil, nil
}

func exchangeIdentity(rule *ClientIdentityExchangeRule, userInfo user.Info, cluster string) (matched bool, projected *rest.ImpersonationConfig, err error) {
	if !matchIdentity(rule.Source, userInfo, cluster) {
		return false, nil, nil
	}
	switch rule.Type {
	case PrivilegedIdentityExchanger:
		return true, &rest.ImpersonationConfig{}, nil
	case StaticMappingIdentityExchanger:
		// An empty target would send the request as the cluster's credential.
		if rule.Target == nil || (rule.Target.User == "" && len(rule.Target.Groups) == 0 && rule.Target.UID == "") {
			return true, nil, fmt.Errorf("StaticMappingIdentityExchanger has no target")
		}
		return true, &rest.ImpersonationConfig{
			UserName: rule.Target.User,
			Groups:   rule.Target.Groups,
			UID:      rule.Target.UID,
		}, nil
	case ExternalIdentityExchanger:
		return true, nil, fmt.Errorf("ExternalIdentityExchanger is not implemented")
	}
	return true, nil, fmt.Errorf("unknown exchanger type: %s", rule.Type)
}

// denyQuery return true when the given query does not match the pattern. A
// pattern that is not a valid regular expression matches no query.
func (in *IdentityExchangerSource) denyQuery(pattern *string, query string) bool {
	if pattern == nil {
		return false
	}
	matched, err := regexp.Match(*pattern, []byte(query))
	if err != nil {
		return true
	}
	return !matched
}

// denyGroups return true if none of the group matches the given pattern
func (in *IdentityExchangerSource) denyGroups(groupPattern *string, groups []string) bool {
	if groupPattern == nil {
		return false
	}
	for _, group := range groups {
		if !in.denyQuery(groupPattern, group) {
			return false
		}
	}
	return true
}

func matchIdentity(in *IdentityExchangerSource, userInfo user.Info, cluster string) bool {
	if in == nil {
		return false
	}
	switch {
	case in.User != nil && userInfo.GetName() != *in.User:
		return false
	case in.Group != nil && !slices.Contains(userInfo.GetGroups(), *in.Group):
		return false
	case in.UID != nil && userInfo.GetUID() != *in.UID:
		return false
	case in.Cluster != nil && cluster != *in.Cluster:
		return false
	case in.denyQuery(in.UserPattern, userInfo.GetName()):
		return false
	case in.denyGroups(in.GroupPattern, userInfo.GetGroups()):
		return false
	case in.denyQuery(in.ClusterPattern, cluster):
		return false
	}
	return true
}
