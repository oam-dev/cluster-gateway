package credentialprovider

import (
	"context"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	authnv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/oam-dev/cluster-gateway/credential-providers/sdk/auth"
)

var _ = Describe("MountedIdentity", func() {
	var saved string

	BeforeEach(func() {
		saved = tokenPath
		tokenPath = filepath.Join(GinkgoT().TempDir(), "token")
		DeferCleanup(func() { tokenPath = saved })
	})

	writeToken := func(payload string) {
		enc := base64.RawURLEncoding.EncodeToString
		jwt := enc([]byte(`{"alg":"RS256"}`)) + "." + enc([]byte(payload)) + ".c2lnbmF0dXJl\n"
		Expect(os.WriteFile(tokenPath, []byte(jwt), 0o600)).To(Succeed())
	}

	It("reads the namespace and name from the token subject", func() {
		writeToken(`{"sub":"system:serviceaccount:vela-system:cluster-gateway"}`)

		ns, name, err := MountedIdentity()

		Expect(err).NotTo(HaveOccurred())
		Expect(ns).To(Equal("vela-system"))
		Expect(name).To(Equal("cluster-gateway"))
	})

	DescribeTable("refuses a token it cannot read an identity from",
		func(payload string) {
			writeToken(payload)
			_, _, err := MountedIdentity()
			Expect(err).To(HaveOccurred())
		},
		Entry("a user subject", `{"sub":"system:user:alice"}`),
		Entry("a user subject shaped like a ServiceAccount", `{"sub":"system:user:vela-system:cluster-gateway"}`),
		Entry("an empty namespace", `{"sub":"system:serviceaccount::cluster-gateway"}`),
		Entry("an empty name", `{"sub":"system:serviceaccount:vela-system:"}`),
		Entry("extra parts", `{"sub":"system:serviceaccount:a:b:c"}`),
		Entry("no subject", `{}`),
		Entry("a payload that is not JSON", `not json`),
	)

	DescribeTable("refuses a file that is not a JWT, without quoting it",
		func(content string) {
			Expect(os.WriteFile(tokenPath, []byte(content), 0o600)).To(Succeed())

			_, _, err := MountedIdentity()

			Expect(err).To(HaveOccurred())
			for _, part := range strings.Split(strings.TrimSpace(content), ".") {
				Expect(strings.Contains(err.Error(), part)).To(BeFalse(), "the error quotes the token file")
			}
		},
		Entry("one opaque value", "opaque-secret-value"),
		Entry("two segments", "eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJzeXN0ZW06c2VydmljZWFjY291bnQ6YTpiIn0"),
		Entry("a padded base64 payload",
			"eyJhbGciOiJSUzI1NiJ9."+base64.URLEncoding.EncodeToString([]byte(`{"sub":"system:serviceaccount:vela-system:gw"}`))+".c2lnbmF0dXJlLXNlY3JldA"),
		Entry("a payload that is not JSON", "eyJhbGciOiJSUzI1NiJ9.bm90LWpzb24tc2VjcmV0.c2lnbmF0dXJlLXNlY3JldA"),
	)

	It("returns an error when the token file is missing", func() {
		_, _, err := MountedIdentity()
		Expect(err).To(HaveOccurred())
	})
})

var _ = Describe("tokenSource", func() {
	var (
		client   *fake.Clientset
		now      time.Time
		requests []*k8stesting.CreateActionImpl
		issued   int
		failWith error
		life     time.Duration // the life the API server gives each token
		empty    bool          // the API server answers without a token
		src      *tokenSource
	)

	BeforeEach(func() {
		now = time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
		requests, issued, failWith, life, empty = nil, 0, nil, 10*time.Minute, false
		client = fake.NewClientset()
		client.PrependReactor("create", "serviceaccounts", func(a k8stesting.Action) (bool, runtime.Object, error) {
			ca := a.(k8stesting.CreateActionImpl)
			requests = append(requests, &ca)
			if failWith != nil {
				return true, nil, failWith
			}
			issued++
			tr := ca.GetObject().(*authnv1.TokenRequest).DeepCopy()
			tr.Status = authnv1.TokenRequestStatus{
				Token:               "secret-token-" + string(rune('0'+issued)),
				ExpirationTimestamp: metav1.NewTime(now.Add(life)),
			}
			if empty {
				tr.Status.Token = ""
			}
			return true, tr, nil
		})
		src = newTokenSource(client, func() (string, string, error) { return "vela-system", "cluster-gateway", nil }, func() time.Time { return now })
	})

	It("requests a token for its own ServiceAccount with the provider audience and a 600 second life", func() {
		tok, err := src.token(context.Background(), "aws")

		Expect(err).NotTo(HaveOccurred())
		Expect(tok).To(Equal("secret-token-1"))
		Expect(requests).To(HaveLen(1))
		r := requests[0]
		Expect(r.GetSubresource()).To(Equal("token"))
		Expect(r.GetNamespace()).To(Equal("vela-system"))
		Expect(r.Name).To(Equal("cluster-gateway"))
		spec := r.GetObject().(*authnv1.TokenRequest).Spec
		Expect(spec.Audiences).To(Equal([]string{auth.Audience("aws")}))
		Expect(spec.ExpirationSeconds).NotTo(BeNil())
		Expect(*spec.ExpirationSeconds).To(Equal(int64(600)))
	})

	It("reuses the token until 80% of its life has passed", func() {
		first, err := src.token(context.Background(), "aws")
		Expect(err).NotTo(HaveOccurred())

		now = now.Add(8*time.Minute - time.Second)
		again, err := src.token(context.Background(), "aws")
		Expect(err).NotTo(HaveOccurred())
		Expect(again).To(Equal(first))
		Expect(requests).To(HaveLen(1))

		now = now.Add(time.Second)
		fresh, err := src.token(context.Background(), "aws")
		Expect(err).NotTo(HaveOccurred())
		Expect(fresh).To(Equal("secret-token-2"))
		Expect(requests).To(HaveLen(2))
	})

	It("assumes no more than the requested 600 seconds of life when the API server grants more", func() {
		life = 15 * time.Minute
		first, err := src.token(context.Background(), "aws")
		Expect(err).NotTo(HaveOccurred())

		now = now.Add(8*time.Minute - time.Second)
		Expect(src.token(context.Background(), "aws")).To(Equal(first))
		now = now.Add(time.Second)
		Expect(src.token(context.Background(), "aws")).To(Equal("secret-token-2"))
		Expect(requests).To(HaveLen(2))
	})

	DescribeTable("refuses a token it cannot use, and keeps none",
		func(setup func()) {
			setup()

			_, err := src.token(context.Background(), "aws")
			Expect(err).To(HaveOccurred())
			_, err = src.token(context.Background(), "aws")
			Expect(err).To(HaveOccurred())

			Expect(requests).To(HaveLen(2))
		},
		Entry("one that expires when it is issued", func() { life = 0 }),
		Entry("one that expired before it was issued", func() { life = -time.Minute }),
		Entry("an empty token", func() { empty = true }),
	)

	It("requests a new token after the provider refused the cached one", func() {
		first, err := src.token(context.Background(), "aws")
		Expect(err).NotTo(HaveOccurred())

		src.forget("aws")

		fresh, err := src.token(context.Background(), "aws")
		Expect(err).NotTo(HaveOccurred())
		Expect(fresh).NotTo(Equal(first))
		Expect(requests).To(HaveLen(2))
	})

	It("makes one TokenRequest for concurrent callers", func() {
		var count atomic.Int32
		hold, entered := make(chan struct{}), make(chan struct{}, 1)
		client.PrependReactor("create", "serviceaccounts", func(a k8stesting.Action) (bool, runtime.Object, error) {
			count.Add(1)
			entered <- struct{}{}
			<-hold
			tr := a.(k8stesting.CreateActionImpl).GetObject().(*authnv1.TokenRequest).DeepCopy()
			tr.Status = authnv1.TokenRequestStatus{Token: "shared-token", ExpirationTimestamp: metav1.NewTime(now.Add(10 * time.Minute))}
			return true, tr, nil
		})
		var started, done sync.WaitGroup
		tokens := make(chan string, 20)
		for range 20 {
			started.Add(1)
			done.Go(func() {
				defer GinkgoRecover()
				started.Done()
				tok, err := src.token(context.Background(), "aws")
				Expect(err).NotTo(HaveOccurred())
				tokens <- tok
			})
		}
		started.Wait()
		Eventually(entered).Should(Receive())
		close(hold)
		done.Wait()
		close(tokens)

		Expect(count.Load()).To(Equal(int32(1)))
		for tok := range tokens {
			Expect(tok).To(Equal("shared-token"))
		}
	})

	It("keeps one token per provider", func() {
		_, err := src.token(context.Background(), "aws")
		Expect(err).NotTo(HaveOccurred())
		_, err = src.token(context.Background(), "gcp")
		Expect(err).NotTo(HaveOccurred())

		Expect(requests).To(HaveLen(2))
		Expect(requests[1].GetObject().(*authnv1.TokenRequest).Spec.Audiences).To(Equal([]string{auth.Audience("gcp")}))
	})

	It("returns the TokenRequest error", func() {
		failWith = errors.New("serviceaccounts \"cluster-gateway\" is forbidden")

		_, err := src.token(context.Background(), "aws")

		Expect(err).To(MatchError(ContainSubstring("is forbidden")))
	})

	It("returns the identity error without a request", func() {
		src = newTokenSource(client, func() (string, string, error) { return "", "", errors.New("no mounted token") }, func() time.Time { return now })

		_, err := src.token(context.Background(), "aws")

		Expect(err).To(MatchError(ContainSubstring("no mounted token")))
		Expect(requests).To(BeEmpty())
	})

	It("lets a caller give up without failing the round the others share", func() {
		hold, entered := make(chan struct{}), make(chan struct{}, 1)
		client.PrependReactor("create", "serviceaccounts", func(k8stesting.Action) (bool, runtime.Object, error) {
			entered <- struct{}{}
			<-hold
			return false, nil, nil
		})
		ctx, cancel := context.WithCancel(context.Background())
		first := make(chan error, 1)
		go func() {
			_, err := src.token(ctx, "aws")
			first <- err
		}()
		Eventually(entered).Should(Receive())

		cancel()
		Eventually(first).Should(Receive(MatchError(context.Canceled)))

		second := make(chan string, 1)
		go func() {
			defer GinkgoRecover()
			tok, err := src.token(context.Background(), "aws")
			Expect(err).NotTo(HaveOccurred())
			second <- tok
		}()
		close(hold)
		Eventually(second).Should(Receive(Equal("secret-token-1")))
		Expect(requests).To(HaveLen(1))
	})

	It("never puts the token in an error", func() {
		_, err := src.token(context.Background(), "aws")
		Expect(err).NotTo(HaveOccurred())

		now = now.Add(9 * time.Minute)
		failWith = errors.New("apiserver unavailable")
		_, err = src.token(context.Background(), "aws")

		Expect(err).To(HaveOccurred())
		Expect(err.Error()).NotTo(ContainSubstring("secret-token"))
	})
})
