package sdk

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
	authnv1 "k8s.io/api/authentication/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	clocktesting "k8s.io/utils/clock/testing"

	"github.com/oam-dev/cluster-gateway/credential-providers/api/v1alpha1"
	"github.com/oam-dev/cluster-gateway/credential-providers/sdk/auth"
	"github.com/oam-dev/cluster-gateway/credential-providers/sdk/schema"
)

const (
	testCaller  = "system:serviceaccount:vela-system:cluster-gateway"
	testRoleArn = "arn:aws:iam::123456789012:role/spoke"
	testToken   = "minted-token-value"
	testSchema  = `{"type":"object","required":["roleArn"],"properties":{"roleArn":{"type":"string","pattern":"^arn:"}}}`
)

var testAudience = auth.Audience("test")

type testProvider struct {
	getCredential func(context.Context, CredentialRequest) (Credential, error)
	getCalls      int
	authorize     func(context.Context, AuthorizeRequest) error
	authReqs      []AuthorizeRequest
}

func (p *testProvider) Schema() []byte { return []byte(testSchema) }

func (p *testProvider) GetCredential(ctx context.Context, r CredentialRequest) (Credential, error) {
	p.getCalls++
	return p.getCredential(ctx, r)
}

func (p *testProvider) Authorize(ctx context.Context, r AuthorizeRequest) error {
	p.authReqs = append(p.authReqs, r)
	if p.authorize == nil {
		return nil
	}
	return p.authorize(ctx, r)
}

type describingProvider struct {
	*testProvider
	describe      func(context.Context, DescribeRequest) (ClusterDescription, error)
	describeCalls int
}

func (p *describingProvider) DescribeCluster(ctx context.Context, r DescribeRequest) (ClusterDescription, error) {
	p.describeCalls++
	return p.describe(ctx, r)
}

var _ = Describe("Service", func() {
	var (
		clk      *clocktesting.FakeClock
		client   *fake.Clientset
		reviews  int
		provider *testProvider
		logs     *bytes.Buffer
		svc      *service
		ctx      context.Context
		config   = []byte(`{"roleArn":"` + testRoleArn + `"}`)
	)

	newSvc := func(p Provider) *service {
		validator, err := schema.Compile([]byte(testSchema))
		Expect(err).NotTo(HaveOccurred())
		s := newService(serviceConfig{
			Provider:      p,
			Authenticator: auth.New(client, testAudience, testCaller),
			Validator:     validator,
			Clock:         clk,
			Logger:        slog.New(slog.NewTextHandler(logs, nil)),
		})
		s.setLeading(true)
		return s
	}

	credReq := func() *v1alpha1.CredentialRequest {
		return &v1alpha1.CredentialRequest{
			Cluster: "spoke-1", ConfigJson: config, Endpoint: "https://spoke-1.example",
			RequestId: "req-123", TriggeredBy: "alice",
		}
	}

	expectCode := func(err error, code codes.Code) {
		GinkgoHelper()
		Expect(status.Code(err)).To(Equal(code), "error: %v", err)
	}

	BeforeEach(func() {
		clk = clocktesting.NewFakeClock(time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC))
		reviews = 0
		client = fake.NewClientset()
		client.PrependReactor("create", "tokenreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
			reviews++
			out := action.(k8stesting.CreateAction).GetObject().(*authnv1.TokenReview).DeepCopy()
			if out.Spec.Token == "good" {
				out.Status = authnv1.TokenReviewStatus{
					Authenticated: true,
					User:          authnv1.UserInfo{Username: testCaller},
					Audiences:     []string{testAudience},
				}
			}
			return true, out, nil
		})
		provider = &testProvider{getCredential: func(context.Context, CredentialRequest) (Credential, error) {
			return Credential{Token: testToken, Expiration: clk.Now().Add(time.Hour)}, nil
		}}
		logs = &bytes.Buffer{}
		ctx = metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "Bearer good"))
		svc = newSvc(provider)
	})

	It("refuses with Unavailable when not leading and creates no TokenReview", func() {
		svc.setLeading(false)
		_, err := svc.GetCredential(ctx, credReq())
		expectCode(err, codes.Unavailable)
		_, err = svc.DescribeCluster(ctx, &v1alpha1.DescribeClusterRequest{Cluster: "spoke-1", ConfigJson: config})
		expectCode(err, codes.Unavailable)
		Expect(reviews).To(BeZero())
	})

	It("refuses a caller without a token and does not call the provider", func() {
		_, err := svc.GetCredential(context.Background(), credReq())
		expectCode(err, codes.Unauthenticated)
		Expect(provider.getCalls).To(BeZero())
		Expect(provider.authReqs).To(BeEmpty())
	})

	DescribeTable("refuses a config that fails the schema without calling Authorize or the provider",
		func(configJSON string) {
			r := credReq()
			r.ConfigJson = []byte(configJSON)
			_, err := svc.GetCredential(ctx, r)
			expectCode(err, codes.InvalidArgument)
			Expect(provider.authReqs).To(BeEmpty())
			Expect(provider.getCalls).To(BeZero())
		},
		Entry("missing required key", `{}`),
		Entry("empty config_json", ``),
		Entry("not an object", `[1]`),
	)

	It("returns the validation message to the caller but keeps config values out of the log", func() {
		r := credReq()
		r.ConfigJson = []byte(`{"roleArn":"not-an-arn-secret-value"}`)
		_, err := svc.GetCredential(ctx, r)
		expectCode(err, codes.InvalidArgument)
		Expect(err.Error()).To(ContainSubstring("not-an-arn-secret-value"))
		Expect(logs.String()).NotTo(ContainSubstring("not-an-arn-secret-value"))
		Expect(logs.String()).To(ContainSubstring("InvalidArgument"))
		Expect(logs.String()).NotTo(ContainSubstring("error="))
	})

	It("logs the status message of a failed call", func() {
		provider.getCredential = func(context.Context, CredentialRequest) (Credential, error) {
			return Credential{}, errors.New("cloud said no")
		}
		_, err := svc.GetCredential(ctx, credReq())
		expectCode(err, codes.Unavailable)
		Expect(logs.String()).To(ContainSubstring(`error="cloud said no"`))
	})

	DescribeTable("logs only the method, code and error for a call refused before the caller is authenticated",
		func(refuse func() context.Context, code, message string) {
			_, err := svc.GetCredential(refuse(), credReq())
			Expect(err).To(HaveOccurred())
			line := logs.String()
			Expect(line).To(ContainSubstring("method=GetCredential"))
			Expect(line).To(ContainSubstring("code=" + code))
			Expect(line).To(ContainSubstring(message))
			for _, key := range []string{"request_id=", "cluster=", "triggered_by=", "from_cache="} {
				Expect(line).NotTo(ContainSubstring(key))
			}
		},
		Entry("not leading", func() context.Context { svc.setLeading(false); return ctx }, "Unavailable", `error="not the leader"`),
		Entry("no token", context.Background, "Unauthenticated", `error="expected exactly one authorization header"`),
	)

	It("truncates the request fields it logs to 256 bytes", func() {
		r := credReq()
		r.RequestId, r.Cluster, r.TriggeredBy = strings.Repeat("r", 1000), strings.Repeat("c", 1000), strings.Repeat("t", 1000)
		_, err := svc.GetCredential(ctx, r)
		Expect(err).NotTo(HaveOccurred())
		for _, c := range []string{"r", "c", "t"} {
			Expect(logs.String()).To(ContainSubstring(strings.Repeat(c, 256)))
			Expect(logs.String()).NotTo(ContainSubstring(strings.Repeat(c, 257)))
		}
	})

	It("hides the caller's metadata from Authorize and GetCredential", func() {
		var seen []metadata.MD
		record := func(c context.Context) {
			md, _ := metadata.FromIncomingContext(c)
			seen = append(seen, md)
		}
		provider.authorize = func(c context.Context, _ AuthorizeRequest) error {
			record(c)
			return nil
		}
		good := provider.getCredential
		provider.getCredential = func(c context.Context, r CredentialRequest) (Credential, error) {
			record(c)
			return good(c, r)
		}
		_, err := svc.GetCredential(ctx, credReq())
		Expect(err).NotTo(HaveOccurred())
		Expect(seen).To(HaveLen(2))
		for _, md := range seen {
			Expect(md.Get("authorization")).To(BeEmpty())
		}
	})

	It("returns the provider's token and expiry and serves the second call from the cache", func() {
		expiry := clk.Now().Add(time.Hour)
		c, err := svc.GetCredential(ctx, credReq())
		Expect(err).NotTo(HaveOccurred())
		Expect(c.GetToken()).To(Equal(testToken))
		Expect(c.GetExpiration().AsTime()).To(BeTemporally("==", expiry))

		c, err = svc.GetCredential(ctx, credReq())
		Expect(err).NotTo(HaveOccurred())
		Expect(c.GetToken()).To(Equal(testToken))
		Expect(provider.getCalls).To(Equal(1))
		Expect(provider.authReqs).To(HaveLen(2))
	})

	It("passes the request fields to Authorize", func() {
		_, err := svc.GetCredential(ctx, credReq())
		Expect(err).NotTo(HaveOccurred())
		Expect(provider.authReqs).To(Equal([]AuthorizeRequest{{
			Method: MethodGetCredential, Cluster: "spoke-1", ConfigJSON: config,
			Endpoint: "https://spoke-1.example", RequestID: "req-123", TriggeredBy: "alice",
		}}))
	})

	It("maps an Authorize refusal to PermissionDenied and drops the cached credential", func() {
		_, err := svc.GetCredential(ctx, credReq())
		Expect(err).NotTo(HaveOccurred())

		provider.authorize = func(context.Context, AuthorizeRequest) error { return errors.New("no") }
		_, err = svc.GetCredential(ctx, credReq())
		expectCode(err, codes.PermissionDenied)

		provider.authorize = nil
		_, err = svc.GetCredential(ctx, credReq())
		Expect(err).NotTo(HaveOccurred())
		Expect(provider.getCalls).To(Equal(2))
	})

	It("keeps the cached credential when Authorize is unavailable", func() {
		_, err := svc.GetCredential(ctx, credReq())
		Expect(err).NotTo(HaveOccurred())

		provider.authorize = func(context.Context, AuthorizeRequest) error {
			return Unavailable(errors.New("allowlist lookup failed"))
		}
		_, err = svc.GetCredential(ctx, credReq())
		expectCode(err, codes.Unavailable)

		provider.authorize = nil
		c, err := svc.GetCredential(ctx, credReq())
		Expect(err).NotTo(HaveOccurred())
		Expect(c.GetToken()).To(Equal(testToken))
		Expect(provider.getCalls).To(Equal(1), "served from the cache")
	})

	It("maps a panic in Authorize to Unavailable", func() {
		provider.authorize = func(context.Context, AuthorizeRequest) error { panic("authorize exploded") }
		_, err := svc.GetCredential(ctx, credReq())
		expectCode(err, codes.Unavailable)
		Expect(provider.getCalls).To(BeZero())
	})

	DescribeTable("maps provider errors to status codes",
		func(provErr error, code codes.Code, msg string) {
			provider.getCredential = func(context.Context, CredentialRequest) (Credential, error) {
				return Credential{}, provErr
			}
			_, err := svc.GetCredential(ctx, credReq())
			expectCode(err, code)
			Expect(status.Convert(err).Message()).To(Equal(msg))
		},
		Entry("PermissionDenied", PermissionDenied(errors.New("denied")), codes.PermissionDenied, "denied"),
		Entry("InvalidConfig", InvalidConfig(errors.New("bad role")), codes.InvalidArgument, "bad role"),
		Entry("unmarked", errors.New("boom"), codes.Unavailable, "boom"),
	)

	DescribeTable("refuses a bad credential with Unavailable and does not cache it",
		func(bad func(now time.Time) Credential) {
			provider.getCredential = func(context.Context, CredentialRequest) (Credential, error) {
				return bad(clk.Now()), nil
			}
			_, err := svc.GetCredential(ctx, credReq())
			expectCode(err, codes.Unavailable)

			_, err = svc.GetCredential(ctx, credReq())
			expectCode(err, codes.Unavailable)
			Expect(provider.getCalls).To(Equal(2))
		},
		Entry("empty", func(time.Time) Credential { return Credential{} }),
		Entry("token and certificate", func(time.Time) Credential {
			return Credential{Token: "t", ClientCertPEM: []byte("c"), ClientKeyPEM: []byte("k")}
		}),
		Entry("certificate without key", func(time.Time) Credential { return Credential{ClientCertPEM: []byte("c")} }),
		Entry("already expired", func(now time.Time) Credential { return Credential{Token: "t", Expiration: now} }),
	)

	It("maps a provider panic to Unavailable and keeps serving", func() {
		good := provider.getCredential
		provider.getCredential = func(context.Context, CredentialRequest) (Credential, error) { panic("cloud exploded") }
		_, err := svc.GetCredential(ctx, credReq())
		expectCode(err, codes.Unavailable)

		provider.getCredential = good
		c, err := svc.GetCredential(ctx, credReq())
		Expect(err).NotTo(HaveOccurred())
		Expect(c.GetToken()).To(Equal(testToken))
	})

	It("clears the caches when leadership is lost", func() {
		_, err := svc.GetCredential(ctx, credReq())
		Expect(err).NotTo(HaveOccurred())
		svc.setLeading(false)
		svc.setLeading(true)
		_, err = svc.GetCredential(ctx, credReq())
		Expect(err).NotTo(HaveOccurred())
		Expect(provider.getCalls).To(Equal(2))
	})

	It("does not serve a credential stored by a fetch that was running when leadership was lost", func() {
		entered, release := make(chan struct{}), make(chan struct{})
		good := provider.getCredential
		provider.getCredential = func(c context.Context, r CredentialRequest) (Credential, error) {
			close(entered)
			<-release
			return good(c, r)
		}
		done := make(chan error, 1)
		go func() {
			_, err := svc.GetCredential(ctx, credReq())
			done <- err
		}()
		Eventually(entered).Should(BeClosed())
		svc.setLeading(false)
		close(release)
		Eventually(done).Should(Receive(Not(HaveOccurred())))

		provider.getCredential = good
		svc.setLeading(true)
		_, err := svc.GetCredential(ctx, credReq())
		Expect(err).NotTo(HaveOccurred())
		Expect(provider.getCalls).To(Equal(2))
	})

	Context("when the cached credential is past half its life", func() {
		BeforeEach(func() {
			_, err := svc.GetCredential(ctx, credReq())
			Expect(err).NotTo(HaveOccurred())
		})

		failWith := func(provErr error) {
			provider.getCredential = func(context.Context, CredentialRequest) (Credential, error) {
				return Credential{}, provErr
			}
		}

		It("serves it when a plain error arrives with more than 30s left", func() {
			clk.Step(31 * time.Minute)
			failWith(errors.New("boom"))
			c, err := svc.GetCredential(ctx, credReq())
			Expect(err).NotTo(HaveOccurred())
			Expect(c.GetToken()).To(Equal(testToken))
			Expect(provider.getCalls).To(Equal(2))
		})

		It("returns Unavailable for a plain error with less than 30s left", func() {
			clk.Step(time.Hour - 20*time.Second)
			failWith(errors.New("boom"))
			_, err := svc.GetCredential(ctx, credReq())
			expectCode(err, codes.Unavailable)
			Expect(status.Convert(err).Message()).To(Equal("boom"))
		})

		It("does not serve it for InvalidConfig", func() {
			clk.Step(31 * time.Minute)
			failWith(InvalidConfig(errors.New("bad role")))
			_, err := svc.GetCredential(ctx, credReq())
			expectCode(err, codes.InvalidArgument)
		})
	})

	It("logs the request ID and cluster but not the token or config values", func() {
		_, err := svc.GetCredential(ctx, credReq())
		Expect(err).NotTo(HaveOccurred())
		Expect(logs.String()).To(ContainSubstring("req-123"))
		Expect(logs.String()).To(ContainSubstring("spoke-1"))
		Expect(logs.String()).NotTo(ContainSubstring(testToken))
		Expect(logs.String()).NotTo(ContainSubstring(testRoleArn))
	})

	Context("DescribeCluster", func() {
		var describer *describingProvider

		descReq := func(maxAge time.Duration) *v1alpha1.DescribeClusterRequest {
			return &v1alpha1.DescribeClusterRequest{
				Cluster: "spoke-1", ConfigJson: config, RequestId: "req-456", MaxAge: durationpb.New(maxAge),
			}
		}

		BeforeEach(func() {
			describer = &describingProvider{testProvider: provider, describe: func(context.Context, DescribeRequest) (ClusterDescription, error) {
				return ClusterDescription{Endpoint: "https://spoke-1.example", Phase: PhaseReady}, nil
			}}
			svc = newSvc(describer)
		})

		It("returns Unimplemented when the provider is not a Describer", func() {
			_, err := newSvc(provider).DescribeCluster(ctx, descReq(0))
			expectCode(err, codes.Unimplemented)
		})

		It("authorizes with the DescribeCluster method", func() {
			_, err := svc.DescribeCluster(ctx, descReq(0))
			Expect(err).NotTo(HaveOccurred())
			Expect(provider.authReqs).To(Equal([]AuthorizeRequest{{
				Method: MethodDescribeCluster, Cluster: "spoke-1", ConfigJSON: config, RequestID: "req-456",
			}}))
		})

		It("serves a second call within max_age from the cache with the same observed_at", func() {
			first, err := svc.DescribeCluster(ctx, descReq(5*time.Minute))
			Expect(err).NotTo(HaveOccurred())
			clk.Step(time.Minute)
			second, err := svc.DescribeCluster(ctx, descReq(5*time.Minute))
			Expect(err).NotTo(HaveOccurred())
			Expect(describer.describeCalls).To(Equal(1))
			Expect(second.GetObservedAt().AsTime()).To(Equal(first.GetObservedAt().AsTime()))
			Expect(second.GetEndpoint()).To(Equal("https://spoke-1.example"))
		})

		It("asks the cloud every time with max_age 0", func() {
			_, err := svc.DescribeCluster(ctx, descReq(0))
			Expect(err).NotTo(HaveOccurred())
			_, err = svc.DescribeCluster(ctx, descReq(0))
			Expect(err).NotTo(HaveOccurred())
			Expect(describer.describeCalls).To(Equal(2))
		})

		It("stamps a zero ObservedAt with the clock time of the cloud call", func() {
			d, err := svc.DescribeCluster(ctx, descReq(0))
			Expect(err).NotTo(HaveOccurred())
			Expect(d.GetObservedAt().AsTime()).To(BeTemporally("==", clk.Now()))
		})

		It("maps a describe panic to Unavailable and keeps serving", func() {
			good := describer.describe
			describer.describe = func(context.Context, DescribeRequest) (ClusterDescription, error) { panic("boom") }
			_, err := svc.DescribeCluster(ctx, descReq(0))
			expectCode(err, codes.Unavailable)
			describer.describe = good
			_, err = svc.DescribeCluster(ctx, descReq(0))
			Expect(err).NotTo(HaveOccurred())
		})
	})
})
