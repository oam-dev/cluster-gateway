// Package sdk is the author-facing SDK for writing a cluster credential provider.
package sdk

import (
	"context"
	"time"
)

// Provider issues credentials for spoke clusters. Every provider implements it.
type Provider interface {
	// Schema returns the JSON Schema of the provider-config this provider accepts.
	Schema() []byte
	GetCredential(ctx context.Context, req CredentialRequest) (Credential, error)
}

// Describer is optionally implemented by a Provider that can describe a cluster.
type Describer interface {
	DescribeCluster(ctx context.Context, req DescribeRequest) (ClusterDescription, error)
}

// Authorizer is optionally implemented by a Provider to authorize each call.
type Authorizer interface {
	Authorize(ctx context.Context, req AuthorizeRequest) error
}

// HealthChecker is optionally implemented by a Provider to report readiness. The leader calls
// Check at the start of its term and then every Options.HealthCheckInterval. Check must return
// within that interval and honour ctx, whose deadline is the interval: a Check that has not
// returned by then counts as failed, and its late result is ignored.
type HealthChecker interface {
	Check(ctx context.Context) error
}

type CredentialRequest struct {
	Cluster     string
	ConfigJSON  []byte
	Endpoint    string
	RequestID   string
	TriggeredBy string
}

// Credential holds either Token or ClientCertPEM and ClientKeyPEM, never both.
type Credential struct {
	Token         string
	ClientCertPEM []byte
	ClientKeyPEM  []byte
	Expiration    time.Time // zero = no expiry
}

type DescribeRequest struct {
	Cluster    string
	ConfigJSON []byte
	RequestID  string
	MaxAge     time.Duration
}

type ClusterDescription struct {
	Endpoint    string
	CAPEM       []byte
	Phase       Phase
	Version     string
	Issues      []Issue
	DetailsJSON []byte
	ObservedAt  time.Time
}

type Issue struct{ Code, Message, Severity string }

type Phase string

const (
	PhaseUnknown     Phase = "Unknown"
	PhaseReady       Phase = "Ready"
	PhaseUpdating    Phase = "Updating"
	PhaseDegraded    Phase = "Degraded"
	PhaseUnavailable Phase = "Unavailable"
)

type AuthorizeRequest struct {
	Method      string // MethodGetCredential or MethodDescribeCluster
	Cluster     string
	ConfigJSON  []byte
	Endpoint    string
	RequestID   string
	TriggeredBy string
}

const (
	MethodGetCredential   = "GetCredential"
	MethodDescribeCluster = "DescribeCluster"
)
