package v1alpha1

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/apiserver/pkg/registry/rest"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"k8s.io/utils/pointer"

	"github.com/oam-dev/cluster-gateway/pkg/common"
	"github.com/oam-dev/cluster-gateway/pkg/config"
	"github.com/oam-dev/cluster-gateway/pkg/featuregates"
	"github.com/oam-dev/cluster-gateway/pkg/options"
	"github.com/oam-dev/cluster-gateway/pkg/util/exec"
	"github.com/oam-dev/cluster-gateway/pkg/util/singleton"

	"github.com/pkg/errors"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/internalversion"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apiserver/pkg/endpoints/request"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	"k8s.io/klog/v2"
	clusterv1 "open-cluster-management.io/api/cluster/v1"
)

var _ rest.Getter = &ClusterGateway{}
var _ rest.Lister = &ClusterGateway{}

// Conversion between corev1.Secret and ClusterGateway:
//  1. Storing credentials under the secret's data including X.509 key-pair or token.
//  2. Extending the spec of ClusterGateway by the secret's label.
//  3. Extending the status of ClusterGateway by the secrets' annotation.
//
// NOTE: Because the secret resource is designed to have no "metadata.generation" field,
// the ClusterGateway resource also misses the generation tracking.
const (
	AnnotationKeyClusterGatewayStatusHealthy       = "status.cluster.core.oam.dev/healthy"
	AnnotationKeyClusterGatewayStatusHealthyReason = "status.cluster.core.oam.dev/healthy-reason"
)

// The settings of a Provider cluster. Each is a Go duration and overrides the hub default for the cluster.
const (
	AnnotationTokenRefreshInterval = "cluster.core.oam.dev/token-refresh-interval"
	AnnotationDescribeInterval     = "cluster.core.oam.dev/describe-interval"
	AnnotationCARetention          = "cluster.core.oam.dev/ca-retention"
)

// credentialResolver resolves a ClusterGateway together with the credential
// used to reach the managed cluster. The method is unexported so that only
// in-process callers (the proxy subresource) can obtain credential material;
// it is never registered as a REST handler.
type credentialResolver interface {
	getWithCredential(ctx context.Context, name string) (*ClusterGateway, error)
}

var _ credentialResolver = &ClusterGateway{}

// Get serves reads of the ClusterGateway resource. The returned object carries
// the credential type only, never the token, certificate or private key.
func (in *ClusterGateway) Get(ctx context.Context, name string, _ *metav1.GetOptions) (runtime.Object, error) {
	gw, err := in.get(ctx, name, false)
	if err != nil {
		return nil, err
	}
	return gw, nil
}

// getWithCredential returns the ClusterGateway including its credential. It
// must not be used to build a response for an API client.
func (in *ClusterGateway) getWithCredential(ctx context.Context, name string) (*ClusterGateway, error) {
	return in.get(ctx, name, true)
}

func (in *ClusterGateway) get(ctx context.Context, name string, withCredential bool) (*ClusterGateway, error) {
	if singleton.GetSecretControl() == nil {
		return nil, fmt.Errorf("loopback secret client are not inited")
	}

	clusterSecret, err := singleton.GetSecretControl().Get(ctx, name)
	if err != nil {
		klog.Warningf("Failed getting secret %q/%q: %v", config.SecretNamespace, name, err)
		return nil, err
	}

	if options.OCMIntegration {
		if singleton.GetClusterControl() == nil {
			return nil, fmt.Errorf("loopback cluster client are not inited")
		}
		managedCluster, err := singleton.GetClusterControl().Get(ctx, name)
		if err != nil {
			return convertFromSecret(ctx, clusterSecret, withCredential)
		}
		return convertFromManagedClusterAndSecret(ctx, managedCluster, clusterSecret, withCredential)
	}

	return convertFromSecret(ctx, clusterSecret, withCredential)
}

func (in *ClusterGateway) List(ctx context.Context, opt *internalversion.ListOptions) (runtime.Object, error) {
	if opt.Watch {
		// TODO: convert watch events from both Secret and ManagedCluster
		return nil, fmt.Errorf("watch not supported")
	}
	clusterSecrets, err := singleton.GetSecretControl().List(ctx)
	if err != nil {
		return nil, err
	}
	list := &ClusterGatewayList{
		Items: []ClusterGateway{},
	}

	if options.OCMIntegration {
		clusters, err := singleton.GetClusterControl().List(ctx)
		if err != nil {
			return nil, err
		}
		clustersByName := make(map[string]*clusterv1.ManagedCluster)
		for _, cluster := range clusters {
			clustersByName[cluster.Name] = cluster
		}

		for _, secret := range clusterSecrets {
			if cluster, ok := clustersByName[secret.Name]; ok {
				gw, err := convertFromManagedClusterAndSecret(ctx, cluster, secret, false)
				if err != nil {
					klog.Warningf("skipping %v: failed converting clustergateway resource", secret.Name)
					continue
				}
				list.Items = append(list.Items, *gw)
			} else {
				gw, err := convertFromSecret(ctx, secret, false)
				if err != nil {
					klog.Warningf("skipping %v: failed converting clustergateway resource", secret.Name)
					continue
				}
				list.Items = append(list.Items, *gw)
			}
		}
		return list, nil
	}

	for _, secret := range clusterSecrets {
		gw, err := convertFromSecret(ctx, secret, false)
		if err != nil {
			klog.Errorf("failed converting secret to gateway: %v", err)
			continue
		}
		list.Items = append(list.Items, *gw)
	}
	return list, nil
}

func (in *ClusterGateway) ConvertToTable(ctx context.Context, object runtime.Object, tableOptions runtime.Object) (*metav1.Table, error) {
	switch object.(type) {
	case *ClusterGateway:
		return printClusterGateway(object.(*ClusterGateway)), nil
	case *ClusterGatewayList:
		return printClusterGatewayList(object.(*ClusterGatewayList)), nil
	default:
		return nil, fmt.Errorf("unknown type %T", object)
	}
}

// convertFromSecret builds a ClusterGateway from its backing secret. With
// withCredential false the result carries the credential type only, which is
// the form that is safe to serve to API clients.
func convertFromSecret(ctx context.Context, clusterSecret *v1.Secret, withCredential bool) (*ClusterGateway, error) {
	caData, endpoint, err := getEndpointFromSecret(clusterSecret)
	if err != nil {
		return nil, err
	}
	return convert(ctx, caData, endpoint, caData == nil, clusterSecret, withCredential)
}

func convertFromManagedClusterAndSecret(ctx context.Context, managedCluster *clusterv1.ManagedCluster, clusterSecret *v1.Secret, withCredential bool) (*ClusterGateway, error) {
	caData, endpoint, err := getEndpointFromManagedCluster(managedCluster)
	if err != nil {
		return nil, err
	}
	return convert(ctx, caData, endpoint, false, clusterSecret, withCredential)
}

func getEndpointFromManagedCluster(managedCluster *clusterv1.ManagedCluster) ([]byte, string, error) {
	if len(managedCluster.Spec.ManagedClusterClientConfigs) == 0 {
		return nil, "", nil
	}
	cfg := managedCluster.Spec.ManagedClusterClientConfigs[0]
	return cfg.CABundle, cfg.URL, nil
}

func getEndpointFromSecret(secret *v1.Secret) ([]byte, string, error) {
	endpoint := secret.Data["endpoint"]
	endpointStr := string(endpoint)
	endpointStr = strings.TrimSuffix(endpointStr, "\n")

	var caData []byte = nil
	if caCrt, ok := secret.Data["ca.crt"]; ok {
		caData = caCrt
	} else if ca, ok := secret.Data["ca"]; ok {
		caData = ca
	} else {
		caData = nil
	}
	return caData, endpointStr, nil
}

func convert(ctx context.Context, caData []byte, apiServerEndpoint string, insecure bool, secret *v1.Secret, withCredential bool) (*ClusterGateway, error) {
	if CredentialType(secret.Labels[common.LabelKeyClusterCredentialType]) == CredentialTypeProvider {
		return convertProvider(ctx, secret, withCredential)
	}
	c := &ClusterGateway{
		ObjectMeta: metav1.ObjectMeta{
			Name:              secret.Name,
			CreationTimestamp: secret.CreationTimestamp,
		},
		Spec: ClusterGatewaySpec{
			Access: ClusterAccess{},
		},
	}

	// converting endpoint
	endpointType, ok := secret.Labels[common.LabelKeyClusterEndpointType]
	if !ok {
		endpointType = string(ClusterEndpointTypeConst)
	}
	var proxyURL *string
	if url, useProxy := secret.Data["proxy-url"]; useProxy && len(url) > 0 {
		proxyURL = pointer.String(string(url))
	}
	switch ClusterEndpointType(endpointType) {
	case ClusterEndpointTypeClusterProxy:
		c.Spec.Access.Endpoint = &ClusterEndpoint{
			Type: ClusterEndpointType(endpointType),
		}
	case ClusterEndpointTypeConst:
		fallthrough // backward compatibility
	default:
		if len(apiServerEndpoint) == 0 {
			return nil, errors.New("missing label key: api-endpoint")
		}
		if insecure {
			c.Spec.Access.Endpoint = &ClusterEndpoint{
				Type: ClusterEndpointType(endpointType),
				Const: &ClusterEndpointConst{
					Address:  apiServerEndpoint,
					Insecure: &insecure,
					ProxyURL: proxyURL,
				},
			}
		} else {
			c.Spec.Access.Endpoint = &ClusterEndpoint{
				Type: ClusterEndpointType(endpointType),
				Const: &ClusterEndpointConst{
					Address:  apiServerEndpoint,
					CABundle: caData,
					ProxyURL: proxyURL,
				},
			}
		}
	}

	// converting credential
	credentialType, ok := secret.Labels[common.LabelKeyClusterCredentialType]
	if !ok {
		return nil, apierrors.NewNotFound(schema.GroupResource{
			Group:    config.MetaApiGroupName,
			Resource: config.MetaApiResourceName,
		}, secret.Name)
	}
	credential, err := buildCredential(CredentialType(credentialType), secret, withCredential)
	if err != nil {
		return nil, err
	}
	c.Spec.Access.Credential = credential
	return withStatus(c, secret)
}

// convertProvider builds a ClusterGateway for a Provider cluster. The endpoint, CA and credential come from the
// credential provider, never from the Secret or a ManagedCluster, and the endpoint is never insecure. With
// withCredential false no provider is called: the endpoint, the CA bundle and the cloud status are shown only
// when the resolver already holds them.
func convertProvider(ctx context.Context, secret *v1.Secret, withCredential bool) (*ClusterGateway, error) {
	req := providerRequest(secret)
	// The name becomes part of a label selector and of the registration Secret's name.
	validName := len(validation.IsDNS1123Label(req.Provider)) == 0
	resolver := getProviderResolver()
	endpoint := &ClusterEndpointConst{}
	credential := &ClusterAccessCredential{Type: CredentialTypeProvider}
	var cloud *ClusterGatewayCloudStatus
	switch {
	case !withCredential:
		if resolver != nil && validName {
			d := resolver.Describe(req)
			endpoint.Address, endpoint.CABundle, cloud = d.Endpoint, d.CA, d.Cloud
		}
	case req.Provider == "":
		return nil, providerStatus("ConfigInvalid", "", "cluster "+secret.Name+": missing secret data key: provider", 0)
	case !validName:
		return nil, providerStatus("ConfigInvalid", "", fmt.Sprintf("cluster %s: the provider name %q is not a DNS-1123 label", secret.Name, truncateName(req.Provider)), 0)
	case ClusterEndpointType(secret.Labels[common.LabelKeyClusterEndpointType]) == ClusterEndpointTypeClusterProxy:
		return nil, providerStatus("ConfigInvalid", req.Provider, "cluster "+secret.Name+": the endpoint type ClusterProxy is not supported with the credential type Provider", 0)
	case resolver == nil:
		return nil, providerStatus("ProviderUnavailable", req.Provider, "the credential resolver is not initialized", 5)
	default:
		if u, ok := request.UserFrom(ctx); ok {
			req.TriggeredBy = u.GetName()
		}
		access, err := resolver.Resolve(ctx, req)
		if err != nil {
			return nil, providerError{err}
		}
		endpoint.Address, endpoint.CABundle = access.Endpoint, access.CA
		credential.ServiceAccountToken = access.Token
		if len(access.ClientCertificate) > 0 {
			credential.X509 = &X509{Certificate: access.ClientCertificate, PrivateKey: access.ClientKey}
		}
	}
	c := &ClusterGateway{
		ObjectMeta: metav1.ObjectMeta{Name: secret.Name, CreationTimestamp: secret.CreationTimestamp},
		Spec: ClusterGatewaySpec{Access: ClusterAccess{
			Endpoint:   &ClusterEndpoint{Type: ClusterEndpointTypeConst, Const: endpoint},
			Credential: credential,
		}},
		Status: ClusterGatewayStatus{Cloud: cloud},
	}
	if validName {
		c.Spec.Provider = req.Provider
	}
	return withStatus(c, secret)
}

// providerRequest names a Provider cluster to the resolver, with the settings its Secret's annotations hold.
func providerRequest(secret *v1.Secret) ProviderRequest {
	req := ProviderRequest{
		Cluster:  secret.Name,
		Provider: strings.TrimSuffix(string(secret.Data["provider"]), "\n"),
		Config:   bytes.TrimSuffix(secret.Data["provider-config"], []byte("\n")),
	}
	req.Settings.TokenRefreshInterval, _ = annotationDuration(secret, AnnotationTokenRefreshInterval)
	req.Settings.DescribeInterval, _ = annotationDuration(secret, AnnotationDescribeInterval)
	if d, ok := annotationDuration(secret, AnnotationCARetention); ok {
		req.Settings.CARetention = &d
	}
	return req
}

// loggedAnnotations holds the annotation values already logged as unparsable, so each is logged once per cluster.
// Past 1024 values it is emptied.
var (
	loggedAnnotations     sync.Map
	loggedAnnotationCount atomic.Int64
)

// annotationDuration reads a duration annotation of a cluster Secret. A value that does not parse is ignored, with
// one log line per cluster and value. A negative value is passed on: the resolver ignores and logs it.
func annotationDuration(secret *v1.Secret, key string) (time.Duration, bool) {
	v, ok := secret.Annotations[key]
	if !ok {
		return 0, false
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		if _, logged := loggedAnnotations.LoadOrStore(secret.Name+"\x00"+key+"\x00"+v, true); !logged {
			if loggedAnnotationCount.Add(1) > 1024 {
				loggedAnnotations.Clear()
				loggedAnnotationCount.Store(0)
			}
			klog.InfoS("Ignoring an annotation that is not a Go duration; the hub default applies", "cluster", secret.Name, "annotation", key, "value", v)
		}
		return 0, false
	}
	return d, true
}

// withStatus adds the health status and the proxy configuration the Secret's annotations hold.
func withStatus(c *ClusterGateway, secret *v1.Secret) (*ClusterGateway, error) {
	if utilfeature.DefaultMutableFeatureGate.Enabled(featuregates.HealthinessCheck) {
		if healthyRaw, ok := secret.Annotations[AnnotationKeyClusterGatewayStatusHealthy]; ok {
			healthy, err := strconv.ParseBool(healthyRaw)
			if err != nil {
				return nil, fmt.Errorf("unrecogized healthiness status: %v", healthyRaw)
			}
			c.Status.Healthy = healthy
		}
		if healthyReason, ok := secret.Annotations[AnnotationKeyClusterGatewayStatusHealthyReason]; ok {
			c.Status.HealthyReason = HealthyReasonType(healthyReason)
		}
	}

	if utilfeature.DefaultMutableFeatureGate.Enabled(featuregates.ClientIdentityPenetration) {
		if proxyConfigRaw, ok := secret.Annotations[AnnotationClusterGatewayProxyConfiguration]; ok {
			proxyConfig := &ClusterGatewayProxyConfiguration{}
			if err := yaml.Unmarshal([]byte(proxyConfigRaw), proxyConfig); err == nil {
				for _, rule := range proxyConfig.Spec.Rules {
					rule.Source.Cluster = pointer.String(c.Name)
				}
				c.Spec.ProxyConfig = proxyConfig
			}
		}
	}

	return c, nil
}

// buildCredential reads the credential of the given type from the secret.
// With withCredential false it returns the type only: no secret data is copied
// and, for the Dynamic type, the external command is not run.
func buildCredential(credentialType CredentialType, secret *v1.Secret, withCredential bool) (*ClusterAccessCredential, error) {
	switch credentialType {
	case CredentialTypeX509Certificate, CredentialTypeServiceAccountToken, CredentialTypeDynamic:
	default:
		return nil, fmt.Errorf("unrecognized secret credential type %v", credentialType)
	}
	if !withCredential {
		return &ClusterAccessCredential{Type: credentialType}, nil
	}

	switch credentialType {
	case CredentialTypeX509Certificate:
		return &ClusterAccessCredential{
			Type: CredentialTypeX509Certificate,
			X509: &X509{
				Certificate: secret.Data[v1.TLSCertKey],
				PrivateKey:  secret.Data[v1.TLSPrivateKeyKey],
			},
		}, nil

	case CredentialTypeServiceAccountToken:
		return &ClusterAccessCredential{
			Type:                CredentialTypeServiceAccountToken,
			ServiceAccountToken: string(secret.Data[v1.ServiceAccountTokenKey]),
		}, nil

	default: // CredentialTypeDynamic
		credential, err := buildCredentialFromExecConfig(secret)
		if err != nil {
			return nil, fmt.Errorf("failed to issue credential from external command: %s", err)
		}
		return credential, nil
	}
}

func buildCredentialFromExecConfig(secret *v1.Secret) (*ClusterAccessCredential, error) {
	execConfigRaw := secret.Data["exec"]
	if len(execConfigRaw) == 0 {
		return nil, errors.New("missing secret data key: exec")
	}

	var ec clientcmdapi.ExecConfig
	if err := json.Unmarshal(execConfigRaw, &ec); err != nil {
		return nil, fmt.Errorf("failed to decode exec config JSON from secret data: %v", err)
	}

	cred, err := exec.IssueClusterCredential(secret.Name, &ec)
	if err != nil {
		return nil, err
	}

	if token := cred.Status.Token; len(token) > 0 {
		return &ClusterAccessCredential{
			Type:                CredentialTypeDynamic,
			ServiceAccountToken: token,
		}, nil
	}

	if cert, key := cred.Status.ClientCertificateData, cred.Status.ClientKeyData; len(cert) > 0 && len(key) > 0 {
		return &ClusterAccessCredential{
			Type: CredentialTypeDynamic,
			X509: &X509{
				Certificate: []byte(cert),
				PrivateKey:  []byte(key),
			},
		}, nil

	}

	return nil, fmt.Errorf("no credential type available")
}
