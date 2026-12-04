package conformance_test

import (
	"context"
	"errors"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	"k8s.io/utils/clock"

	"github.com/oam-dev/cluster-gateway/credential-providers/conformance"
	"github.com/oam-dev/cluster-gateway/credential-providers/examples/fake"
	"github.com/oam-dev/cluster-gateway/credential-providers/sdk"
)

const strictEndpoint = "https://spoke-a.example:6443"

// strictProvider is a stricter provider shape: its health depends on its cloud, and it refuses a
// credential for an endpoint that is not the cluster's.
type strictProvider struct {
	*fake.Provider
}

func (p strictProvider) Authorize(ctx context.Context, req sdk.AuthorizeRequest) error {
	if req.Method == sdk.MethodGetCredential && req.Endpoint != strictEndpoint {
		return sdk.PermissionDenied(fmt.Errorf("endpoint %q is not the cluster's", req.Endpoint))
	}
	return p.Provider.Authorize(ctx, req)
}

func (p strictProvider) Check(context.Context) error {
	if p.Cloud.Failing() {
		return errors.New("cannot prove the cloud identity")
	}
	return nil
}

var _ = Describe("strict provider", func() {
	conformance.Describe(func(clk clock.Clock) conformance.Harness {
		cloud := fake.NewCloud(clk)
		return conformance.Harness{
			Provider:      strictProvider{fake.NewProvider(cloud)},
			Cloud:         cloud,
			ValidConfig:   []byte(`{"clusterName":"spoke-a"}`),
			InvalidConfig: []byte(`{"clusterName":""}`),
			Cluster:       "spoke-a",
			Endpoint:      strictEndpoint,
		}
	})
})

var (
	_ sdk.HealthChecker = strictProvider{}
	_ sdk.Authorizer    = strictProvider{}
)
