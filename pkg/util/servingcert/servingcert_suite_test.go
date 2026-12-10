package servingcert

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestServingCert(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Serving Certificate Suite")
}
