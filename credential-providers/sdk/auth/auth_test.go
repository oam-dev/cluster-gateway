package auth

import (
	"bytes"
	"context"
	"errors"
	"log/slog"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	authnv1 "k8s.io/api/authentication/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

const (
	token  = "s3cr3t-token-value"
	caller = "system:serviceaccount:vela-system:cluster-gateway"
)

var audience = Audience("aws")

var _ = Describe("Audience", func() {
	It("prefixes the provider name", func() {
		Expect(Audience("aws")).To(Equal("cluster-gateway.cluster.core.oam.dev/credential-provider/aws"))
	})
})

var _ = Describe("Authenticator", func() {
	var (
		client    *fake.Clientset
		sent      []*authnv1.TokenReview
		reply     authnv1.TokenReviewStatus
		replyErr  error
		authn     *Authenticator
		ctxWithMD = func(values ...string) context.Context {
			md := metadata.MD{}
			for _, v := range values {
				md.Append("authorization", v)
			}
			return metadata.NewIncomingContext(context.Background(), md)
		}
		expectCode = func(err error, code codes.Code) {
			Expect(status.Code(err)).To(Equal(code))
			Expect(err.Error()).NotTo(ContainSubstring(token))
		}
	)

	BeforeEach(func() {
		sent = nil
		replyErr = nil
		reply = authnv1.TokenReviewStatus{
			Authenticated: true,
			User:          authnv1.UserInfo{Username: caller},
			Audiences:     []string{audience},
		}
		client = fake.NewClientset()
		client.PrependReactor("create", "tokenreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
			tr := action.(k8stesting.CreateAction).GetObject().(*authnv1.TokenReview)
			sent = append(sent, tr)
			if replyErr != nil {
				return true, nil, replyErr
			}
			out := tr.DeepCopy()
			out.Status = reply
			return true, out, nil
		})
		authn = New(client, audience, caller)
	})

	It("accepts the allowed caller and sends the token and audience", func() {
		Expect(authn.Authenticate(ctxWithMD("Bearer " + token))).To(Succeed())
		Expect(sent).To(HaveLen(1))
		Expect(sent[0].Spec.Token).To(Equal(token))
		Expect(sent[0].Spec.Audiences).To(Equal([]string{audience}))
	})

	It("accepts a lower case scheme", func() {
		Expect(authn.Authenticate(ctxWithMD("bearer " + token))).To(Succeed())
		Expect(sent).To(HaveLen(1))
		Expect(sent[0].Spec.Token).To(Equal(token))
	})

	DescribeTable("rejects a bad review as Unauthenticated with a fixed cause, and logs the details on the server",
		func(mutate func(*authnv1.TokenReviewStatus), message string, logged ...string) {
			var buf bytes.Buffer
			authn.WithLogger(slog.New(slog.NewTextHandler(&buf, nil)))
			mutate(&reply)
			err := authn.Authenticate(ctxWithMD("Bearer " + token))
			expectCode(err, codes.Unauthenticated)
			Expect(status.Convert(err).Message()).To(Equal(message))
			Expect(status.Convert(err).Message()).NotTo(ContainSubstring(caller), "a refused caller must not learn the allowed caller")
			Expect(status.Convert(err).Message()).NotTo(ContainSubstring(audience), "a refused caller must not learn the expected audience")
			for _, l := range logged {
				Expect(buf.String()).To(ContainSubstring(l))
			}
			Expect(buf.String()).NotTo(ContainSubstring(token))
		},
		Entry("not authenticated", func(s *authnv1.TokenReviewStatus) { s.Authenticated = false },
			"caller not allowed: token not authenticated", "cause=\"token not authenticated\""),
		Entry("different username", func(s *authnv1.TokenReviewStatus) { s.User.Username = "system:serviceaccount:default:other" },
			"caller not allowed: not the allowed caller",
			"username=system:serviceaccount:default:other", "allowed_caller="+caller),
		Entry("audience missing", func(s *authnv1.TokenReviewStatus) { s.Audiences = []string{"other"} },
			"caller not allowed: token audience not accepted", "audiences=[other]", "expected_audience="+audience),
		Entry("status error message carrying the token", func(s *authnv1.TokenReviewStatus) {
			s.Authenticated = false
			s.Error = "invalid token " + token
		}, "caller not allowed: token not authenticated"),
	)

	DescribeTable("rejects bad metadata as Unauthenticated without a TokenReview",
		func(ctx context.Context) {
			expectCode(authn.Authenticate(ctx), codes.Unauthenticated)
			Expect(sent).To(BeEmpty())
		},
		Entry("no metadata", context.Background()),
		Entry("no authorization key", metadata.NewIncomingContext(context.Background(), metadata.Pairs("other", "x"))),
		Entry("basic scheme", ctxWithMD("Basic "+token)),
		Entry("empty bearer token", ctxWithMD("Bearer ")),
		Entry("two authorization values", ctxWithMD("Bearer "+token, "Bearer "+token)),
	)

	DescribeTable("returns Unavailable with the safe reason when the TokenReview call fails",
		func(err error, message string) {
			replyErr = err
			got := authn.Authenticate(ctxWithMD("Bearer " + token))
			expectCode(got, codes.Unavailable)
			Expect(status.Convert(got).Message()).To(Equal(message))
		},
		Entry("a plain error", errors.New("connection refused while reviewing "+token), "token review failed: unknown"),
		Entry("an API error whose text holds the token",
			apierrors.NewForbidden(schema.GroupResource{Group: "authentication.k8s.io", Resource: "tokenreviews"}, "", errors.New("token "+token+" may not create")),
			"token review failed: Forbidden"),
	)
})
