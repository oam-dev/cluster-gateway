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
	"context"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/apiserver/pkg/registry/rest"

	"github.com/oam-dev/cluster-gateway/pkg/config"
)

// +genclient
// +genclient:nonNamespaced
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
//
// ClusterGateway is an extension model for ManagedCluster which implements
// the Tier-II cluster model based on OCM's original abstraction of
// ManagedCluster. The Tier-II cluster model should be highly protected under
// RBAC policies and only the admin shall have the access to view the content
// of cluster credentials.
// +k8s:openapi-gen=true
type ClusterGateway struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ClusterGatewaySpec   `json:"spec,omitempty"`
	Status ClusterGatewayStatus `json:"status,omitempty"`
}

// ClusterGatewayList
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
type ClusterGatewayList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []ClusterGateway `json:"items"`
}

// ClusterGatewaySpec defines the desired state of ClusterGateway
type ClusterGatewaySpec struct {
	Provider    string                            `json:"provider"`
	Access      ClusterAccess                     `json:"access"`
	ProxyConfig *ClusterGatewayProxyConfiguration `json:"-"`
}

type ClusterAccess struct {
	// Endpoint is a qualified URL string for accessing the cluster.
	// e.g. https://example.com:6443/
	Endpoint *ClusterEndpoint `json:"endpoint"`
	// Credential holds authentication configuration for
	// accessing the target cluster.
	Credential *ClusterAccessCredential `json:"credential,omitempty"`
}

type CredentialType string

const (
	// CredentialTypeServiceAccountToken means the cluster is accessible via
	// ServiceAccountToken.
	CredentialTypeServiceAccountToken CredentialType = "ServiceAccountToken"
	// CredentialTypeX509Certificate means the cluster is accessible via
	// X509 certificate and key.
	CredentialTypeX509Certificate CredentialType = "X509Certificate"
	// CredentialTypeDynamic means that a credential will be issued before
	// accessing the cluster. The generated credential can be either a service
	// account token or X509 certificate and key.
	CredentialTypeDynamic CredentialType = "Dynamic"
	// CredentialTypeProvider means that a registered credential provider
	// returns the endpoint, the CA and a short-lived credential of the
	// cluster. The gateway caches them in memory for the requests that
	// follow, fetches them again as they age, and never persists them.
	CredentialTypeProvider CredentialType = "Provider"
)

type ClusterEndpointType string

type ClusterEndpoint struct {
	// Type is the union discriminator for prescribing apiserver endpoint.
	Type ClusterEndpointType `json:"type"`
	// Const prescribes fixed endpoint for requesting target clusters.
	Const *ClusterEndpointConst `json:"const,omitempty"`
}

const (
	// ClusterEndpointTypeConst prescribes requesting kube-apiserver via
	// a fixed endpoint url.
	ClusterEndpointTypeConst ClusterEndpointType = "Const"
	// ClusterEndpointTypeClusterProxy prescribes requesting kube-apiserver
	// through the konnectivity tunnel. Note that no explicit endpoint are
	// required under ClusterProxy mode.
	ClusterEndpointTypeClusterProxy ClusterEndpointType = "ClusterProxy"
)

type ClusterEndpointConst struct {
	// Address is a qualified hostname for accessing the local kube-apiserver.
	Address string `json:"address"`
	// CABundle is used for verifying cluster's serving CA certificate.
	CABundle []byte `json:"caBundle,omitempty"`
	// Insecure indicates the cluster should be access'd w/o verifying
	// CA certificate at client-side.
	Insecure *bool `json:"insecure,omitempty"`
	// ProxyURL indicates the proxy url of the server
	ProxyURL *string `json:"proxy-url,omitempty"`
}

type ClusterAccessCredential struct {
	// Type is the union discriminator for credential contents.
	Type                CredentialType `json:"type"`
	ServiceAccountToken string         `json:"serviceAccountToken,omitempty"`
	X509                *X509          `json:"x509,omitempty"`
}

type X509 struct {
	Certificate []byte `json:"certificate"`
	PrivateKey  []byte `json:"privateKey"`
}

var _ rest.Storage = &ClusterGateway{}
var _ rest.Scoper = &ClusterGateway{}

func (in *ClusterGateway) GetObjectMeta() *metav1.ObjectMeta {
	return &in.ObjectMeta
}

func (in *ClusterGateway) NamespaceScoped() bool {
	return false
}

func (in *ClusterGateway) New() runtime.Object {
	return &ClusterGateway{}
}

func (in *ClusterGateway) Destroy() {}

func (in *ClusterGateway) NewList() runtime.Object {
	return &ClusterGatewayList{}
}

func (in *ClusterGateway) GetGroupVersionResource() schema.GroupVersionResource {
	return schema.GroupVersionResource{
		Group:    config.MetaApiGroupName,
		Version:  config.MetaApiVersionName,
		Resource: config.MetaApiResourceName,
	}
}

func (in *ClusterGateway) IsStorageVersion() bool {
	return true
}

func (in *ClusterGateway) Validate(ctx context.Context) field.ErrorList {
	return ValidateClusterGateway(in)
}

// GetSingularName implements SingularNameProvider
func (in *ClusterGateway) GetSingularName() string {
	return "clustergateway"
}

func (in *ClusterGatewayList) GetListMeta() *metav1.ListMeta {
	return &in.ListMeta
}

type HealthyReasonType string

const (
	HealthyReasonTypeClusterGatewayNotRegistered HealthyReasonType = "ClusterGatewayNotRegistered"
	HealthyReasonTypeCertificateMismatch         HealthyReasonType = "CertificateMismatch"
	HealthyReasonTypeConnectionTimeout           HealthyReasonType = "ConnectionTimeout"
	HealthyReasonTypeUnknownPrefix               HealthyReasonType = "Unknown:"
)

// ClusterGatewayStatus defines the observed state of ClusterGateway
type ClusterGatewayStatus struct {
	// Healthy indicates whether the cluster is healthy.
	// If the `HealthinessCheck` feature gate is enabled, calling proxy
	// subresource upon unhealthy clusters will be rejected.
	Healthy bool `json:"healthy"`
	// HealthyReason is the reason explaining the cluster's healthiness.
	HealthyReason HealthyReasonType `json:"healthyReason,omitempty"`
	// Cloud is the cloud's view of the control plane of a cluster of the
	// credential type Provider, as last described by its provider. It is
	// absent while the gateway holds no description of the cluster.
	// +optional
	Cloud *ClusterGatewayCloudStatus `json:"cloud,omitempty"`
}

// ClusterGatewayCloudStatus is the cloud's view of a cluster's control plane.
type ClusterGatewayCloudStatus struct {
	// Phase is one of Ready, Updating, Degraded, Unavailable or Unknown.
	Phase string `json:"phase"`
	// Version is the control plane's version as the cloud reports it.
	// +optional
	Version string `json:"version,omitempty"`
	// Issues the cloud reports for the control plane, at most 20.
	// +optional
	Issues []ClusterGatewayCloudIssue `json:"issues,omitempty"`
	// ObservedAt is when the cloud observed this status.
	// +optional
	ObservedAt *metav1.Time `json:"observedAt,omitempty"`
}

// ClusterGatewayCloudIssue is one issue the cloud reports for a cluster's control plane.
type ClusterGatewayCloudIssue struct {
	Code string `json:"code"`
	// Message is cut to 256 characters.
	Message string `json:"message"`
	// Severity is Error or Warning.
	Severity string `json:"severity"`
}
