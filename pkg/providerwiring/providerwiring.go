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

func install(ctx context.Context, identity credentialprovider.Identity) {
	r := credentialprovider.New(credentialprovider.Options{
		Enabled: func() bool {
			return utilfeature.DefaultMutableFeatureGate.Enabled(featuregates.ClusterCredentialProviders)
		},
		Secrets:  listRegistrations,
		Client:   singleton.GetKubeClient(),
		Identity: identity,
	})
	v1alpha1.SetProviderResolver(resolver{r})
	go func() {
		<-ctx.Done()
		closeResolver(r)
	}()
}

// resolver adapts the credential resolver to v1alpha1.ProviderResolver.
type resolver struct{ r *credentialprovider.Resolver }

func (a resolver) Resolve(ctx context.Context, req v1alpha1.ProviderRequest) (*v1alpha1.ProviderAccess, error) {
	access, err := a.r.Resolve(ctx, toRequest(req))
	if err != nil {
		var e *credentialprovider.Error
		if errors.As(err, &e) {
			return nil, &apierrors.StatusError{ErrStatus: *e.Status()}
		}
		return nil, apierrors.NewInternalError(err)
	}
	return &v1alpha1.ProviderAccess{
		Endpoint:          access.Endpoint,
		CA:                access.CA,
		Token:             access.Token,
		ClientCertificate: access.ClientCertificate,
		ClientKey:         access.ClientKey,
	}, nil
}

func (a resolver) Endpoint(req v1alpha1.ProviderRequest) string {
	endpoint, _ := a.r.Endpoint(toRequest(req))
	return endpoint
}

func toRequest(req v1alpha1.ProviderRequest) credentialprovider.Request {
	return credentialprovider.Request{Cluster: req.Cluster, Provider: req.Provider, Config: req.Config, TriggeredBy: req.TriggeredBy}
}

// closeResolver closes the resolver's provider connections.
// shortcut: Resolver.Close is added in a parallel change with a signature not known here; until it is there
// this closes nothing. Once it is, call it directly.
func closeResolver(r any) {
	switch c := r.(type) {
	case interface{ Close() error }:
		if err := c.Close(); err != nil {
			klog.ErrorS(err, "Closing the credential resolver")
		}
	case interface{ Close() }:
		c.Close()
	}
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
