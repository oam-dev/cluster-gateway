package controllers

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	corev1lister "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	addonv1alpha1 "open-cluster-management.io/api/addon/v1alpha1"

	clusterv1alpha1 "github.com/oam-dev/cluster-gateway/pkg/apis/cluster/v1alpha1"
	proxyv1alpha1 "github.com/oam-dev/cluster-gateway/pkg/apis/proxy/v1alpha1"
	"github.com/oam-dev/cluster-gateway/pkg/common"
)

// The cluster secret's CA is what the gateway verifies the cluster's
// kube-apiserver with through the cluster-proxy tunnel, so it follows the
// managed service account's CA, also when the token is unchanged.
func TestCopySecretForManagedServiceAccountCopiesCA(t *testing.T) {
	const cluster, gatewayNamespace, msaName = "s2", "vela-system", "cluster-gateway"
	config := &proxyv1alpha1.ClusterGatewayConfiguration{
		Spec: proxyv1alpha1.ClusterGatewayConfigurationSpec{
			SecretNamespace: gatewayNamespace,
			Egress: proxyv1alpha1.ClusterGatewayTrafficEgress{
				Type: proxyv1alpha1.EgressTypeClusterProxy,
			},
			SecretManagement: proxyv1alpha1.ClusterGatewaySecretManagement{
				Type:                  proxyv1alpha1.SecretManagementTypeManagedServiceAccount,
				ManagedServiceAccount: &proxyv1alpha1.SecretManagementManagedServiceAccount{Name: msaName},
			},
		},
	}
	msaSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: cluster, Name: msaName},
		Data: map[string][]byte{
			corev1.ServiceAccountTokenKey:  []byte("token"),
			corev1.ServiceAccountRootCAKey: []byte("new-ca"),
		},
	}
	cases := map[string]*corev1.Secret{
		"new cluster secret": nil,
		"CA changed, token unchanged": {
			ObjectMeta: metav1.ObjectMeta{Namespace: gatewayNamespace, Name: cluster},
			Data: map[string][]byte{
				corev1.ServiceAccountTokenKey:  []byte("token"),
				corev1.ServiceAccountRootCAKey: []byte("old-ca"),
			},
		},
	}
	for name, existing := range cases {
		t.Run(name, func(t *testing.T) {
			indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			nativeClient := fake.NewSimpleClientset(msaSecret)
			require.NoError(t, indexer.Add(msaSecret))
			if existing != nil {
				require.NoError(t, indexer.Add(existing))
				_, err := nativeClient.CoreV1().Secrets(gatewayNamespace).Create(context.TODO(), existing, metav1.CreateOptions{})
				require.NoError(t, err)
			}
			installer := &ClusterGatewayInstaller{
				nativeClient: nativeClient,
				secretLister: corev1lister.NewSecretLister(indexer),
			}

			require.NoError(t, installer.copySecretForManagedServiceAccount(&addonv1alpha1.ClusterManagementAddOn{}, config, cluster))

			got, err := nativeClient.CoreV1().Secrets(gatewayNamespace).Get(context.TODO(), cluster, metav1.GetOptions{})
			require.NoError(t, err)
			assert.Equal(t, "new-ca", string(got.Data[corev1.ServiceAccountRootCAKey]))
			assert.Equal(t, "token", string(got.Data[corev1.ServiceAccountTokenKey]))
			if existing == nil {
				assert.Equal(t, string(clusterv1alpha1.ClusterEndpointTypeClusterProxy), got.Labels[common.LabelKeyClusterEndpointType])
			} else {
				// The lister's objects are shared, so the copy leaves them alone.
				assert.Equal(t, "old-ca", string(existing.Data[corev1.ServiceAccountRootCAKey]))
			}
		})
	}
}
