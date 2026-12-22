package v1alpha1

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/internalversion"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/registry/rest"
	"k8s.io/apiserver/pkg/util/feature"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/component-base/featuregate/testing"

	"github.com/oam-dev/cluster-gateway/pkg/common"
	"github.com/oam-dev/cluster-gateway/pkg/config"
	"github.com/oam-dev/cluster-gateway/pkg/featuregates"
	"github.com/oam-dev/cluster-gateway/pkg/options"
	"github.com/oam-dev/cluster-gateway/pkg/util/cert"
	"github.com/oam-dev/cluster-gateway/pkg/util/singleton"
)

// credentialFieldNames are the JSON keys that carry credential material.
var credentialFieldNames = []string{"serviceAccountToken", "x509", "certificate", "privateKey"}

// useClusterSecrets points the storage at a fake secret namespace holding the
// given secrets and restores the previous state when the test ends.
func useClusterSecrets(t *testing.T, secrets ...*corev1.Secret) {
	t.Helper()
	prevOCM := options.OCMIntegration
	prevNamespace := config.SecretNamespace
	prevSecretControl := singleton.GetSecretControl()
	prevKubeClient := singleton.GetKubeClient()
	t.Cleanup(func() {
		options.OCMIntegration = prevOCM
		config.SecretNamespace = prevNamespace
		singleton.SetSecretControl(prevSecretControl)
		singleton.SetKubeClient(prevKubeClient)
	})

	options.OCMIntegration = false
	config.SecretNamespace = testNamespace
	fakeKubeClient := fake.NewSimpleClientset()
	for _, secret := range secrets {
		_, err := fakeKubeClient.CoreV1().Secrets(testNamespace).Create(context.TODO(), secret, metav1.CreateOptions{})
		require.NoError(t, err)
	}
	singleton.SetSecretControl(cert.NewDirectApiSecretControl(testNamespace, fakeKubeClient))
	singleton.SetKubeClient(fakeKubeClient)
}

func clusterSecret(name string, credentialType CredentialType, data map[string][]byte) *corev1.Secret {
	data["endpoint"] = []byte(testEndpoint)
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: testNamespace,
			Name:      name,
			Labels: map[string]string{
				common.LabelKeyClusterCredentialType: string(credentialType),
			},
		},
		Data: data,
	}
}

// assertRedacted checks the object a read returned: the credential type is
// kept, and no credential material is present in the object or its JSON form.
func assertRedacted(t *testing.T, gw *ClusterGateway, credentialType CredentialType) {
	t.Helper()
	assert.Equal(t, &ClusterAccessCredential{Type: credentialType}, gw.Spec.Access.Credential)
	raw, err := json.Marshal(gw)
	require.NoError(t, err)
	for _, field := range credentialFieldNames {
		assert.NotContains(t, string(raw), `"`+field+`"`)
	}
}

func TestReadsNeverReturnCredential(t *testing.T) {
	cases := []struct {
		name           string
		credentialType CredentialType
		data           map[string][]byte
		// expectedCredential is what the proxy must still be able to resolve.
		expectedCredential *ClusterAccessCredential
	}{
		{
			name:           "service account token",
			credentialType: CredentialTypeServiceAccountToken,
			data:           map[string][]byte{"token": []byte(testToken)},
			expectedCredential: &ClusterAccessCredential{
				Type:                CredentialTypeServiceAccountToken,
				ServiceAccountToken: testToken,
			},
		},
		{
			name:           "x509 certificate",
			credentialType: CredentialTypeX509Certificate,
			data: map[string][]byte{
				"tls.crt": []byte(testCertData),
				"tls.key": []byte(testKeyData),
			},
			expectedCredential: &ClusterAccessCredential{
				Type: CredentialTypeX509Certificate,
				X509: &X509{Certificate: []byte(testCertData), PrivateKey: []byte(testKeyData)},
			},
		},
		{
			name:           "dynamic issuing a token",
			credentialType: CredentialTypeDynamic,
			data:           map[string][]byte{"exec": []byte(testExecConfigForToken)},
			expectedCredential: &ClusterAccessCredential{
				Type:                CredentialTypeDynamic,
				ServiceAccountToken: testToken,
			},
		},
		{
			name:           "dynamic issuing a client certificate",
			credentialType: CredentialTypeDynamic,
			data:           map[string][]byte{"exec": []byte(testExecConfigForX509)},
			expectedCredential: &ClusterAccessCredential{
				Type: CredentialTypeDynamic,
				X509: &X509{Certificate: []byte(testCertData), PrivateKey: []byte(testKeyData)},
			},
		},
	}

	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			k8stesting.SetFeatureGateDuringTest(t, feature.DefaultMutableFeatureGate, featuregates.ExecCredentials, true)
			// The exec helper caches issued credentials by cluster name.
			name := "redaction-" + string(rune('a'+i))
			useClusterSecrets(t, clusterSecret(name, c.credentialType, c.data))
			storage := &ClusterGateway{}

			t.Run("get", func(t *testing.T) {
				obj, err := storage.Get(context.TODO(), name, &metav1.GetOptions{})
				require.NoError(t, err)
				assertRedacted(t, obj.(*ClusterGateway), c.credentialType)
			})

			t.Run("list", func(t *testing.T) {
				obj, err := storage.List(context.TODO(), &internalversion.ListOptions{})
				require.NoError(t, err)
				items := obj.(*ClusterGatewayList).Items
				require.Len(t, items, 1)
				assertRedacted(t, &items[0], c.credentialType)
			})

			health := &ClusterGatewayHealth{Parent: storage}

			t.Run("health get", func(t *testing.T) {
				obj, err := health.Get(context.TODO(), name, &metav1.GetOptions{})
				require.NoError(t, err)
				assertRedacted(t, obj.(*ClusterGateway), c.credentialType)
			})

			t.Run("health update", func(t *testing.T) {
				updating := &ClusterGateway{Status: ClusterGatewayStatus{Healthy: true}}
				obj, _, err := health.Update(context.TODO(), name, rest.DefaultUpdatedObjectInfo(updating), nil, nil, false, &metav1.UpdateOptions{})
				require.NoError(t, err)
				assertRedacted(t, obj.(*ClusterGateway), c.credentialType)
			})

			t.Run("proxy resolver keeps the credential", func(t *testing.T) {
				gw, err := storage.getWithCredential(context.TODO(), name)
				require.NoError(t, err)
				assert.Equal(t, c.expectedCredential, gw.Spec.Access.Credential)
			})
		})
	}
}

// A read must not run the external command of a Dynamic credential: nothing
// in the response needs it, and it would mint a credential per read.
func TestReadsDoNotIssueDynamicCredential(t *testing.T) {
	k8stesting.SetFeatureGateDuringTest(t, feature.DefaultMutableFeatureGate, featuregates.ExecCredentials, true)
	const name = "redaction-no-exec"
	execConfig := `{"apiVersion": "client.authentication.k8s.io/v1beta1", "kind": "ExecConfig", "command": "/nonexistent/cluster-gateway-test-command"}`
	useClusterSecrets(t, clusterSecret(name, CredentialTypeDynamic, map[string][]byte{"exec": []byte(execConfig)}))
	storage := &ClusterGateway{}

	obj, err := storage.Get(context.TODO(), name, &metav1.GetOptions{})
	require.NoError(t, err)
	assertRedacted(t, obj.(*ClusterGateway), CredentialTypeDynamic)

	list, err := storage.List(context.TODO(), &internalversion.ListOptions{})
	require.NoError(t, err)
	require.Len(t, list.(*ClusterGatewayList).Items, 1)

	_, err = storage.getWithCredential(context.TODO(), name)
	assert.Error(t, err, "resolving the credential runs the command, which does not exist")
}

func TestReadRejectsUnrecognizedCredentialType(t *testing.T) {
	const name = "redaction-unknown-type"
	useClusterSecrets(t, clusterSecret(name, CredentialType("Unknown"), map[string][]byte{}))
	storage := &ClusterGateway{}

	_, err := storage.Get(context.TODO(), name, &metav1.GetOptions{})
	assert.Error(t, err)
	_, err = storage.getWithCredential(context.TODO(), name)
	assert.Error(t, err)
}

// Without the ExecCredentials feature gate, which is off by default, the command in a Dynamic cluster's secret
// never runs. The cluster can still be read, and a proxied request says why it is refused.
func TestExecCredentialsAreOffByDefault(t *testing.T) {
	const name = "exec-off"
	marker := filepath.Join(t.TempDir(), "ran")
	execConfig := `{"apiVersion": "client.authentication.k8s.io/v1", "kind": "ExecConfig", "command": "touch", "args": ["` + marker + `"]}`
	useClusterSecrets(t, clusterSecret(name, CredentialTypeDynamic, map[string][]byte{"exec": []byte(execConfig)}))
	storage := &ClusterGateway{}

	obj, err := storage.Get(context.TODO(), name, &metav1.GetOptions{})
	require.NoError(t, err)
	assertRedacted(t, obj.(*ClusterGateway), CredentialTypeDynamic)

	_, err = (&ClusterGatewayProxy{Parent: storage}).Connect(context.TODO(), name, &ClusterGatewayProxyOptions{}, nil)
	assert.ErrorContains(t, err, "cluster "+name)
	assert.ErrorContains(t, err, "--feature-gates=ExecCredentials=true")
	assert.NoFileExists(t, marker)
}
