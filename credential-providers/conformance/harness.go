// Package conformance checks a credential provider against the behaviour cluster-gateway relies
// on, by serving it with sdk.Run and calling it over gRPC. Its specs run against a fake cloud.
package conformance

import (
	"k8s.io/utils/clock"

	"github.com/oam-dev/cluster-gateway/credential-providers/sdk"
)

// FakeCloud is the provider's cloud, controlled by the specs. Refuse and MakeUnavailable may
// also make the provider's HealthChecker.Check fail; the suite does not rely on health while
// the cloud is down.
type FakeCloud interface {
	Refuse()          // cloud calls are refused until Reset
	MakeUnavailable() // cloud calls fail as unavailable until Reset
	Reset()           // ends Refuse and MakeUnavailable
	// Calls returns the number of credential mints the cloud was asked for so far, failed ones
	// included. The specs only compare it where every mint succeeds or none reaches the cloud.
	Calls() int
}

// Harness is one provider under test, with its fake cloud and sample configs.
// The provider's credentials must live longer than 60s, twice the SDK's 30s stale margin.
// The provider must log through slog.Default() (or the log package) so that
// KeepsCredentialOutOfLogs sees its output.
type Harness struct {
	Provider      sdk.Provider
	Cloud         FakeCloud
	ValidConfig   []byte // passes the provider's schema
	InvalidConfig []byte // fails it
	Cluster       string
	// Endpoint is the spoke cluster's API server URL. The suite sends it in every GetCredential
	// call, so a provider that checks the endpoint in Authorize can allow it.
	Endpoint string
}

// Factory builds a fresh provider. The provider must use clk for every expiry it computes.
type Factory func(clk clock.Clock) Harness
