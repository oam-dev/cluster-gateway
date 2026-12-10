package providerwiring

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestProviderWiring(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "ProviderWiring Suite")
}
