// Package auth authenticates the gRPC caller of a credential provider with a Kubernetes TokenReview.
package auth

import (
	"context"
	"log/slog"
	"slices"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	authnv1 "k8s.io/api/authentication/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// Audience returns the token audience cluster-gateway uses for the named provider.
func Audience(providerName string) string {
	return "cluster-gateway.cluster.core.oam.dev/credential-provider/" + providerName
}

// The causes of a refused caller, after the "caller not allowed: " prefix. They are fixed so a refused caller
// learns neither the allowed caller nor the expected audience; the details go to the provider's log only.
const (
	CauseNotAuthenticated = "token not authenticated"
	CauseNotAllowedCaller = "not the allowed caller"
	CauseWrongAudience    = "token audience not accepted"
)

// Authenticator admits only the allowed caller presenting a token for the audience.
type Authenticator struct {
	client        kubernetes.Interface
	audience      string
	allowedCaller string
	logger        *slog.Logger
}

// New returns an Authenticator. allowedCaller is the full username, e.g. system:serviceaccount:<ns>:<name>.
// Refusals are logged with slog.Default unless WithLogger sets another logger.
func New(client kubernetes.Interface, audience, allowedCaller string) *Authenticator {
	return &Authenticator{client: client, audience: audience, allowedCaller: allowedCaller}
}

// WithLogger sets the logger that records why a caller was refused, with the reviewed username and audiences.
// It returns the same *Authenticator, a, for chaining; a nil logger keeps slog.Default.
func (a *Authenticator) WithLogger(l *slog.Logger) *Authenticator {
	a.logger = l
	return a
}

func (a *Authenticator) log() *slog.Logger {
	if a.logger == nil {
		return slog.Default()
	}
	return a.logger
}

// refuse logs the details of a refusal on the server side and returns the status the caller gets, which names
// only the cause.
func (a *Authenticator) refuse(cause string, details ...any) error {
	a.log().Warn("refused a credential provider caller", append([]any{"cause", cause}, details...)...)
	return status.Error(codes.Unauthenticated, "caller not allowed: "+cause)
}

// Authenticate reads the gRPC metadata from ctx. It returns a gRPC status error.
// Error messages are fixed strings, plus the API reason when the TokenReview call fails, so the
// bearer token never leaks into them.
func (a *Authenticator) Authenticate(ctx context.Context) error {
	md, _ := metadata.FromIncomingContext(ctx)
	values := md.Get("authorization")
	if len(values) != 1 {
		return status.Error(codes.Unauthenticated, "expected exactly one authorization header")
	}
	scheme, token, _ := strings.Cut(values[0], " ")
	if !strings.EqualFold(scheme, "bearer") || token == "" {
		return status.Error(codes.Unauthenticated, "expected a bearer token")
	}

	review, err := a.client.AuthenticationV1().TokenReviews().Create(ctx, &authnv1.TokenReview{
		Spec: authnv1.TokenReviewSpec{Token: token, Audiences: []string{a.audience}},
	}, metav1.CreateOptions{})
	if err != nil {
		// Only the API reason (for example Forbidden): err.Error() may repeat the token.
		reason := string(apierrors.ReasonForError(err))
		if reason == "" {
			reason = "unknown"
		}
		return status.Error(codes.Unavailable, "token review failed: "+reason)
	}
	// The caller gets only the cause. The provider's log names the reviewed username and audiences, so a wrong
	// --allowed-caller or audience can be found there. status.Error is left out of both: it can repeat the token.
	s := review.Status
	switch {
	case !s.Authenticated:
		return a.refuse(CauseNotAuthenticated)
	case s.User.Username != a.allowedCaller:
		return a.refuse(CauseNotAllowedCaller, "username", s.User.Username, "allowed_caller", a.allowedCaller)
	case !slices.Contains(s.Audiences, a.audience):
		return a.refuse(CauseWrongAudience, "username", s.User.Username, "audiences", s.Audiences, "expected_audience", a.audience)
	}
	return nil
}
