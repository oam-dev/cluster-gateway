// Package registration writes the Secret through which a credential provider
// announces itself to cluster-gateway.
package registration

import (
	"context"
	"fmt"
	"maps"
	"reflect"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"
)

const (
	LabelProvider       = "cluster.core.oam.dev/cluster-credential-provider"
	LabelCredentialType = "cluster.core.oam.dev/cluster-credential-type"
	KeyEndpoint         = "endpoint"
	KeyCA               = "ca.crt"
	KeyProtocolVersions = "protocolVersions"
	KeyCapabilities     = "capabilities"
	KeySchema           = "schema.json"
)

// SecretName is the name of the registration Secret of a provider.
func SecretName(provider string) string {
	return "cluster-credential-provider-" + provider
}

// Registration is what a provider announces to cluster-gateway.
type Registration struct {
	ProviderName     string
	Namespace        string
	Endpoint         string
	CAPEM            []byte
	ProtocolVersions []string
	Capabilities     []string
	SchemaJSON       []byte
	Extra            map[string]string
	DeploymentName   string
}

// Write creates or updates the registration Secret, owned by the provider's
// Deployment so that deleting the Deployment garbage-collects it.
func Write(ctx context.Context, client kubernetes.Interface, r Registration) error {
	data := map[string][]byte{
		KeyEndpoint:         []byte(r.Endpoint),
		KeyCA:               r.CAPEM,
		KeyProtocolVersions: []byte(strings.Join(r.ProtocolVersions, ",")),
		KeyCapabilities:     []byte(strings.Join(r.Capabilities, ",")),
		KeySchema:           r.SchemaJSON,
	}
	for k, v := range r.Extra {
		if _, reserved := data[k]; reserved {
			return fmt.Errorf("registration: extra key %q is reserved", k)
		}
		data[k] = []byte(v)
	}

	d, err := client.AppsV1().Deployments(r.Namespace).Get(ctx, r.DeploymentName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("registration: get Deployment %s/%s: %w", r.Namespace, r.DeploymentName, err)
	}
	owners := []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "Deployment", Name: d.Name, UID: d.UID}}

	secrets := client.CoreV1().Secrets(r.Namespace)
	name := SecretName(r.ProviderName)
	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		s, err := secrets.Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			_, err = secrets.Create(ctx, &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:            name,
					Namespace:       r.Namespace,
					Labels:          map[string]string{LabelProvider: r.ProviderName},
					OwnerReferences: owners,
				},
				Type: corev1.SecretTypeOpaque,
				Data: data,
			}, metav1.CreateOptions{})
			return err
		}
		if err != nil {
			return err
		}

		labels := maps.Clone(s.Labels)
		if labels == nil {
			labels = map[string]string{}
		}
		labels[LabelProvider] = r.ProviderName
		delete(labels, LabelCredentialType)
		if reflect.DeepEqual(labels, s.Labels) && reflect.DeepEqual(owners, s.OwnerReferences) && reflect.DeepEqual(data, s.Data) {
			return nil
		}

		updated := s.DeepCopy()
		updated.Labels = labels
		updated.OwnerReferences = owners
		updated.Data = data
		_, err = secrets.Update(ctx, updated, metav1.UpdateOptions{})
		return err
	})
	if err != nil {
		return fmt.Errorf("registration: write Secret %s/%s: %w", r.Namespace, name, err)
	}
	return nil
}
