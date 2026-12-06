// Package providerwiring connects the credential resolver to the Provider clusters of the API types. Only the
// server binary imports it, so that importing the API types does not pull in the provider SDK.
package providerwiring

import (
	"context"
	"errors"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apiserver/pkg/server"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	"k8s.io/klog/v2"

	"github.com/oam-dev/cluster-gateway/credential-providers/sdk/registration"
	"github.com/oam-dev/cluster-gateway/pkg/apis/cluster/v1alpha1"
	"github.com/oam-dev/cluster-gateway/pkg/config"
	"github.com/oam-dev/cluster-gateway/pkg/credentialprovider"
	"github.com/oam-dev/cluster-gateway/pkg/featuregates"
	"github.com/oam-dev/cluster-gateway/pkg/util/singleton"
)

// Register installs the credential resolver for Provider clusters and closes it when the server stops. It
// runs in the post-start hook after singleton.InitLoopbackClient, which sets up the clients it uses.
func Register(ctx server.PostStartHookContext) error {
	install(ctx, credentialprovider.MountedIdentity)
	return nil
}

func install(ctx context.Context, identity credentialprovider.Identity) v1alpha1.ProviderResolver {
	r := credentialprovider.New(credentialprovider.Options{
		Enabled: func() bool {
			return utilfeature.DefaultMutableFeatureGate.Enabled(featuregates.ClusterCredentialProviders)
		},
		Secrets:  listRegistrations,
		Client:   singleton.GetKubeClient(),
		Identity: identity,
		Defaults: defaults(),
	})
	v1alpha1.SetProviderResolver(resolver{r})
	go func() {
		<-ctx.Done()
		if err := r.Close(); err != nil {
			klog.ErrorS(err, "Closing the credential resolver")
		}
	}()
	return resolver{r}
}

// defaults are the hub defaults the flags set.
func defaults() credentialprovider.Settings {
	retention := config.CARetention
	return credentialprovider.Settings{
		TokenRefreshInterval: config.TokenRefreshInterval,
		DescribeInterval:     config.DescribeInterval,
		CARetention:          &retention,
	}
}

// resolver adapts the credential resolver to v1alpha1.ProviderResolver.
type resolver struct{ r *credentialprovider.Resolver }

func (a resolver) Resolve(ctx context.Context, req v1alpha1.ProviderRequest) (*v1alpha1.ProviderAccess, error) {
	access, err := a.r.Resolve(ctx, toRequest(req))
	if err != nil {
		return nil, statusError(err)
	}
	return &v1alpha1.ProviderAccess{
		Endpoint:          access.Endpoint,
		CA:                access.CA,
		Token:             access.Token,
		ClientCertificate: access.ClientCertificate,
		ClientKey:         access.ClientKey,
	}, nil
}

func (a resolver) Describe(req v1alpha1.ProviderRequest) v1alpha1.ProviderDescription {
	d, _ := a.r.Describe(toRequest(req))
	out := v1alpha1.ProviderDescription{Endpoint: d.Endpoint, CA: d.CA}
	if c := d.Cloud; c != nil {
		out.Cloud = &v1alpha1.ClusterGatewayCloudStatus{Phase: c.Phase, Version: c.Version}
		for _, i := range c.Issues {
			out.Cloud.Issues = append(out.Cloud.Issues, v1alpha1.ClusterGatewayCloudIssue{Code: i.Code, Message: i.Message, Severity: i.Severity})
		}
		if !c.ObservedAt.IsZero() {
			out.Cloud.ObservedAt = &metav1.Time{Time: c.ObservedAt}
		}
	}
	return out
}

func (a resolver) CertificateRejected(ctx context.Context, req v1alpha1.ProviderRequest, usedCA []byte) error {
	return statusError(a.r.CertificateRejected(ctx, toRequest(req), usedCA))
}

// statusError returns a resolver error as the API status the proxy subresource answers with, retry hint included.
func statusError(err error) error {
	var e *credentialprovider.Error
	if errors.As(err, &e) {
		return &apierrors.StatusError{ErrStatus: *e.Status()}
	}
	return apierrors.NewInternalError(err)
}

func toRequest(req v1alpha1.ProviderRequest) credentialprovider.Request {
	return credentialprovider.Request{Cluster: req.Cluster, Provider: req.Provider, Config: req.Config, TriggeredBy: req.TriggeredBy,
		Settings: credentialprovider.Settings(req.Settings)}
}

// listRegistrations lists the provider's registration Secrets in the secret namespace, through the Secret
// informer when the SecretCache gate is on and the API otherwise.
func listRegistrations(ctx context.Context, provider string) ([]*corev1.Secret, error) {
	selector := labels.SelectorFromSet(labels.Set{registration.LabelProvider: provider})
	if l := singleton.GetSecretLister(); l != nil {
		return l.Secrets(config.SecretNamespace).List(selector)
	}
	l, err := singleton.GetKubeClient().CoreV1().Secrets(config.SecretNamespace).List(ctx, metav1.ListOptions{LabelSelector: selector.String()})
	if err != nil {
		return nil, err
	}
	out := make([]*corev1.Secret, 0, len(l.Items))
	for i := range l.Items {
		out = append(out, &l.Items[i])
	}
	return out, nil
}
