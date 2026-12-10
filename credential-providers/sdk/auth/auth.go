// Package auth authenticates the gRPC caller of a credential provider with a Kubernetes TokenReview.
package auth

import (
	"context"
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

// Authenticator admits only the allowed caller presenting a token for the audience.
type Authenticator struct {
	client        kubernetes.Interface
	audience      string
	allowedCaller string
}

// New returns an Authenticator. allowedCaller is the full username, e.g. system:serviceaccount:<ns>:<name>.
func New(client kubernetes.Interface, audience, allowedCaller string) *Authenticator {
	return &Authenticator{client: client, audience: audience, allowedCaller: allowedCaller}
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
	// The denial names the reviewed username and audiences so a wrong --allowed-caller or audience
	// shows in the call log. status.Error is left out: it can repeat the token.
	s := review.Status
	switch {
	case !s.Authenticated:
		return status.Error(codes.Unauthenticated, "caller not allowed: token not authenticated")
	case s.User.Username != a.allowedCaller:
		return status.Errorf(codes.Unauthenticated, "caller not allowed: username %q is not the allowed caller %q", s.User.Username, a.allowedCaller)
	case !slices.Contains(s.Audiences, a.audience):
		return status.Errorf(codes.Unauthenticated, "caller not allowed: token audiences %q do not include %q", s.Audiences, a.audience)
	}
	return nil
}
