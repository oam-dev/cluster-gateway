package conformance_test

import (
	"k8s.io/utils/clock"

	"github.com/oam-dev/cluster-gateway/credential-providers/conformance"
	"github.com/oam-dev/cluster-gateway/credential-providers/examples/fake"
)

var _ = conformance.Describe(func(clk clock.Clock) conformance.Harness {
	cloud := fake.NewCloud(clk)
	return conformance.Harness{
		Provider:      fake.NewProvider(cloud),
		Cloud:         cloud,
		ValidConfig:   []byte(`{"clusterName":"spoke-a"}`),
		InvalidConfig: []byte(`{"clusterName":""}`),
		Cluster:       "spoke-a",
		Endpoint:      "https://spoke-a.fake.invalid",
	}
})
