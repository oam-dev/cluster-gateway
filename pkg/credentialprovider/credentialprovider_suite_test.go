package credentialprovider

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestCredentialProvider(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "CredentialProvider Suite")
}
