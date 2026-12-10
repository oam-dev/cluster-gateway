package credentialprovider

import (
	"cmp"
	"fmt"
	"net/http"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Reason says why a credential could not be resolved. It is the cause type of the API status.
type Reason string

const (
	ReasonFeatureDisabled       Reason = "FeatureDisabled"
	ReasonProviderNotRegistered Reason = "ProviderNotRegistered"
	ReasonProviderIncompatible  Reason = "ProviderIncompatible"
	ReasonProviderUnavailable   Reason = "ProviderUnavailable"
	ReasonAccessDenied          Reason = "AccessDenied"
	ReasonConfigInvalid         Reason = "ConfigInvalid"
	// ReasonCAMismatch: the spoke's certificate does not verify against the CA bundle the provider returns.
	ReasonCAMismatch Reason = "CAMismatch"
)

// Error is the only error type Resolve returns. Message never holds credential material.
type Error struct {
	Reason   Reason
	Provider string
	Message  string
	// RetryAfterSeconds is the retry hint of a ProviderUnavailable error; zero means 5.
	RetryAfterSeconds int32

	code      string // the gRPC code when a provider call failed, for the log
	requestID string // the request_id of the provider call the error came from, for the log
}

func (e *Error) Error() string {
	return fmt.Sprintf("%s: provider %s: %s", e.Reason, e.Provider, e.Message)
}

// Status is the API status a proxied caller gets: 403 for AccessDenied, 503 otherwise.
func (e *Error) Status() *metav1.Status {
	s := &metav1.Status{
		Status:  metav1.StatusFailure,
		Code:    http.StatusServiceUnavailable,
		Reason:  metav1.StatusReasonServiceUnavailable,
		Message: e.Error(),
		Details: &metav1.StatusDetails{
			Causes: []metav1.StatusCause{{Type: metav1.CauseType(e.Reason), Message: e.Message}},
		},
	}
	switch e.Reason {
	case ReasonAccessDenied:
		s.Code = http.StatusForbidden
		s.Reason = metav1.StatusReasonForbidden
	case ReasonProviderUnavailable:
		s.Details.RetryAfterSeconds = cmp.Or(e.RetryAfterSeconds, 5)
	}
	return s
}
