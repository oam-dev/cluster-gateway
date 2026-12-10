package sdk

import (
	"errors"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type codedError struct {
	code codes.Code
	err  error
}

func (e *codedError) Error() string { return e.err.Error() }
func (e *codedError) Unwrap() error { return e.err }

func wrap(code codes.Code, err error) error {
	if err == nil {
		return nil
	}
	return &codedError{code: code, err: err}
}

func codeOf(err error) (codes.Code, bool) {
	var ce *codedError
	if errors.As(err, &ce) {
		return ce.code, true
	}
	return codes.Unknown, false
}

func is(err error, code codes.Code) bool {
	c, ok := codeOf(err)
	return ok && c == code
}

// InvalidConfig marks err as caused by a bad provider-config; the caller should not retry.
func InvalidConfig(err error) error { return wrap(codes.InvalidArgument, err) }

// PermissionDenied marks err as the cloud or Authorize refusing the request.
func PermissionDenied(err error) error { return wrap(codes.PermissionDenied, err) }

// Unavailable marks err as transient; the caller may retry.
func Unavailable(err error) error { return wrap(codes.Unavailable, err) }

func IsInvalidConfig(err error) bool    { return is(err, codes.InvalidArgument) }
func IsPermissionDenied(err error) bool { return is(err, codes.PermissionDenied) }
func IsUnavailable(err error) bool      { return is(err, codes.Unavailable) }

// toStatus converts a provider error to a gRPC status; unmarked errors are Unavailable.
func toStatus(err error) error {
	return statusOr(err, codes.Unavailable)
}

// authorizeToStatus converts an Authorize error to a gRPC status; unmarked errors are PermissionDenied.
func authorizeToStatus(err error) error {
	return statusOr(err, codes.PermissionDenied)
}

func statusOr(err error, fallback codes.Code) error {
	if err == nil {
		return nil
	}
	code, ok := codeOf(err)
	if !ok {
		code = fallback
	}
	return status.Error(code, err.Error())
}

func validateCredential(c Credential, now time.Time) error {
	hasCert, hasKey := len(c.ClientCertPEM) > 0, len(c.ClientKeyPEM) > 0
	switch {
	case c.Token == "" && !hasCert && !hasKey:
		return errors.New("credential has neither a token nor a client certificate")
	case c.Token != "" && (hasCert || hasKey):
		return errors.New("credential has both a token and a client certificate")
	case hasCert != hasKey:
		return errors.New("credential client certificate and key must be set together")
	case !c.Expiration.IsZero() && !c.Expiration.After(now):
		return errors.New("credential is already expired")
	}
	return nil
}
