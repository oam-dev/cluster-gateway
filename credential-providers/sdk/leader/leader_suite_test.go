package leader

import (
	"testing"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/klog/v2"
)

func TestLeader(t *testing.T) {
	klog.SetLogger(logr.Discard())
	RegisterFailHandler(Fail)
	RunSpecs(t, "Leader Suite")
}
