package v1alpha1

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGeneratedContract(t *testing.T) {
	require.Equal(t, "credentialprovider.cluster.core.oam.dev.v1alpha1.CredentialProvider",
		CredentialProvider_ServiceDesc.ServiceName)
	require.Len(t, CredentialProvider_ServiceDesc.Methods, 2)
	c := &Credential{Value: &Credential_Token{Token: "t"}}
	require.Equal(t, "t", c.GetToken())
	require.Equal(t, int32(4), int32(Phase_PHASE_UNAVAILABLE))
}
