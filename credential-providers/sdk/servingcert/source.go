// Package servingcert provides the TLS certificate a provider serves gRPC with.
// It is not the gateway's own serving certificate: that is pkg/util/servingcert in the
// gateway module, which keeps a CA in a Secret, renews it and sets the APIService caBundle.
package servingcert

import (
	"context"
	"crypto/tls"
	"time"
)

// DefaultPollInterval is how often NewFromFiles checks the files for changes.
const DefaultPollInterval = time.Minute

// Source supplies the serving certificate and the CA clients must trust.
type Source interface {
	// GetCertificate is used as tls.Config.GetCertificate.
	GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error)
	// CAPEM is the CA a client must trust. It may change after onChange fires.
	CAPEM() []byte
	// Run blocks until ctx ends. It calls onChange after the certificate or CA changed.
	Run(ctx context.Context, onChange func()) error
}
