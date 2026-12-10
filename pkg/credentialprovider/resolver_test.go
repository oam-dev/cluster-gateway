package credentialprovider

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/gbytes"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/validation/field"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/klog/v2"
	"k8s.io/klog/v2/textlogger"
	testingclock "k8s.io/utils/clock/testing"

	"github.com/oam-dev/cluster-gateway/credential-providers/api/v1alpha1"
	"github.com/oam-dev/cluster-gateway/credential-providers/examples/fake"
	sdkreg "github.com/oam-dev/cluster-gateway/credential-providers/sdk/registration"
)

var _ = Describe("Resolver", func() {
	const (
		fakeEndpoint = "https://spoke.fake.invalid"
		// fakeTokenPrefix starts every token the fake cloud mints for clusterName "spoke".
		fakeTokenPrefix = "fake-spoke-"
		// refreshAfter is 80% of the fake provider's 14 minute credential life.
		refreshAfter = 14 * time.Minute * 8 / 10
	)

	var (
		clk      *testingclock.FakeClock
		cloud    *fake.Cloud
		client   *k8sfake.Clientset
		reject   *atomic.Bool
		enabled  *atomic.Bool
		prov     *testProvider
		spokeCA  []byte
		resolver *Resolver
	)

	BeforeEach(func() {
		clk = testingclock.NewFakeClock(time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC))
		cloud = fake.NewCloud(clk)
		spokeCA = selfSignedCA()
		cloud.SetCA(spokeCA)
		reject, enabled = &atomic.Bool{}, &atomic.Bool{}
		enabled.Store(true)
		client = gatewayClient(reject, clk.Now)
		prov = startTestProvider("127.0.0.1:0", client, fake.NewProvider(cloud))
		writeRegistration(client, "1", prov.addr, prov.ca, "credential,describe")
		resolver = New(Options{
			Enabled:  enabled.Load,
			Secrets:  listRegistrations(client),
			Client:   client,
			Identity: func() (string, string, error) { return "vela-system", "cluster-gateway", nil },
			Now:      clk.Now,
			// The describe schedule has its own specs; here it stays out of the call counts.
			Defaults: Settings{DescribeInterval: 24 * time.Hour},
		})
	})

	requestFor := func(config string) Request {
		return Request{Cluster: "spoke", Provider: testProviderName, Config: []byte(config), TriggeredBy: "alice"}
	}
	request := func() Request { return requestFor(`{ "clusterName": "spoke" }`) }
	mustResolve := func(req Request) *Access {
		GinkgoHelper()
		a, err := resolver.Resolve(context.Background(), req)
		Expect(err).NotTo(HaveOccurred())
		return a
	}
	// expectError checks the reason, and that no token reached the error text.
	expectError := func(err error, reason Reason) *Error {
		GinkgoHelper()
		var e *Error
		Expect(errors.As(err, &e)).To(BeTrue(), "want *Error, got %v", err)
		Expect(e.Reason).To(Equal(reason), e.Message)
		Expect(e.Provider).To(Equal(testProviderName))
		// Booleans, so a failure does not print a token.
		Expect(strings.Contains(err.Error(), gatewayToken)).To(BeFalse(), "the error holds the gateway's token")
		Expect(strings.Contains(err.Error(), fakeTokenPrefix)).To(BeFalse(), "the error holds the cluster credential")
		return e
	}
	resolveError := func(req Request, reason Reason) *Error {
		GinkgoHelper()
		_, err := resolver.Resolve(context.Background(), req)
		return expectError(err, reason)
	}
	callCounts := func() (int, int) {
		d, c := prov.calls()
		return len(d), len(c)
	}
	expectCalls := func(describes, credentials int) {
		GinkgoHelper()
		d, c := callCounts()
		Expect(d).To(Equal(describes), "DescribeCluster calls")
		Expect(c).To(Equal(credentials), "GetCredential calls")
	}

	It("returns the provider's endpoint, CA and token and sends the provider what it needs", func() {
		a := mustResolve(request())

		Expect(a.Endpoint).To(Equal(fakeEndpoint))
		Expect(a.CA).To(Equal(spokeCA))
		Expect(a.Token).To(HavePrefix(fakeTokenPrefix))
		Expect(a.ClientCertificate).To(BeEmpty())
		d, c := prov.calls()
		Expect(d).To(HaveLen(1))
		Expect(c).To(HaveLen(1))
		Expect(d[0].GetCluster()).To(Equal("spoke"))
		Expect(string(d[0].GetConfigJson())).To(Equal(`{"clusterName":"spoke"}`))
		Expect(c[0].GetCluster()).To(Equal("spoke"))
		Expect(string(c[0].GetConfigJson())).To(Equal(`{"clusterName":"spoke"}`))
		Expect(c[0].GetEndpoint()).To(Equal(fakeEndpoint))
		Expect(c[0].GetTriggeredBy()).To(Equal("alice"))
		Expect(c[0].GetRequestId()).NotTo(BeEmpty())
		Expect(d[0].GetRequestId()).NotTo(BeEmpty())
		Expect(c[0].GetRequestId()).NotTo(Equal(d[0].GetRequestId()))
		Expect(d[0].GetMaxAge()).NotTo(BeNil())
		Expect(d[0].GetMaxAge().AsDuration()).To(Equal(12 * time.Hour))
	})

	It("passes a client certificate credential through", func() {
		prov.set(func() {
			prov.credential = &v1alpha1.Credential{
				Value: &v1alpha1.Credential_ClientCertificate{ClientCertificate: &v1alpha1.ClientCertificate{
					CertPem: []byte("cert-pem"), KeyPem: []byte("key-pem"),
				}},
				Expiration: timestamppb.New(clk.Now().Add(time.Hour)),
			}
		})

		a := mustResolve(request())

		Expect(a.Token).To(BeEmpty())
		Expect(a.ClientCertificate).To(Equal([]byte("cert-pem")))
		Expect(a.ClientKey).To(Equal([]byte("key-pem")))
	})

	DescribeTable("refuses a credential that is neither a token nor a complete certificate and key, and keeps nothing",
		func(cred *v1alpha1.Credential) {
			prov.set(func() { prov.credential = cred })

			_, err := resolver.Resolve(context.Background(), request())

			e := expectError(err, ReasonProviderIncompatible)
			Expect(strings.Contains(err.Error(), "PRIVATE-KEY-MATERIAL")).To(BeFalse(), "the error holds the client key")
			Expect(e.Message).To(ContainSubstring("GetCredential"))
			_, cached := resolver.Describe(request())
			Expect(cached).To(BeFalse())
		},
		Entry("no value", &v1alpha1.Credential{}),
		Entry("an empty token", &v1alpha1.Credential{Value: &v1alpha1.Credential_Token{}}),
		Entry("a certificate without a key", &v1alpha1.Credential{Value: &v1alpha1.Credential_ClientCertificate{
			ClientCertificate: &v1alpha1.ClientCertificate{CertPem: []byte("cert-pem")}}}),
		Entry("a key without a certificate", &v1alpha1.Credential{Value: &v1alpha1.Credential_ClientCertificate{
			ClientCertificate: &v1alpha1.ClientCertificate{KeyPem: []byte("PRIVATE-KEY-MATERIAL")}}}),
		Entry("an empty certificate message", &v1alpha1.Credential{Value: &v1alpha1.Credential_ClientCertificate{
			ClientCertificate: &v1alpha1.ClientCertificate{}}}),
	)

	It("returns copies, so a caller that changes its Access does not change the cache", func() {
		prov.set(func() {
			prov.credential = &v1alpha1.Credential{
				Value: &v1alpha1.Credential_ClientCertificate{ClientCertificate: &v1alpha1.ClientCertificate{
					CertPem: []byte("cert-pem"), KeyPem: []byte("key-pem"),
				}},
				Expiration: timestamppb.New(clk.Now().Add(time.Hour)),
			}
		})
		for _, a := range []*Access{mustResolve(request()), mustResolve(request())} {
			a.CA[0], a.ClientCertificate[0], a.ClientKey[0] = 'X', 'X', 'X'
		}

		a := mustResolve(request())

		Expect(a.CA).To(Equal(spokeCA))
		Expect(a.ClientCertificate).To(Equal([]byte("cert-pem")))
		Expect(a.ClientKey).To(Equal([]byte("key-pem")))
		expectCalls(1, 1)
	})

	It("refuses with FeatureDisabled while the gate is off, without a provider call", func() {
		enabled.Store(false)

		e := resolveError(request(), ReasonFeatureDisabled)

		Expect(e.Message).To(ContainSubstring("ClusterCredentialProviders"))
		expectCalls(0, 0)
	})

	DescribeTable("stops serving a cached entry at once, without a provider call",
		func(change func(), reason Reason, dropped bool) {
			mustResolve(request())

			change()

			resolveError(request(), reason)
			expectCalls(1, 1)
			_, cached := resolver.Describe(request())
			Expect(cached).To(Equal(!dropped), "the entry is still cached")
		},
		Entry("when the gate is turned off", func() { enabled.Store(false) }, ReasonFeatureDisabled, true),
		Entry("when the registration is deleted", func() {
			Expect(client.CoreV1().Secrets("vela-system").Delete(context.Background(), sdkreg.SecretName(testProviderName), metav1.DeleteOptions{})).To(Succeed())
		}, ReasonProviderNotRegistered, true),
		Entry("when the schema no longer admits the config", func() {
			secrets := client.CoreV1().Secrets("vela-system")
			s, err := secrets.Get(context.Background(), sdkreg.SecretName(testProviderName), metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			s.ResourceVersion = "2"
			s.Data[sdkreg.KeySchema] = []byte(`{"type":"object","required":["clusterName","region"],"properties":{"clusterName":{"type":"string"},"region":{"type":"string"}}}`)
			_, err = secrets.Update(context.Background(), s, metav1.UpdateOptions{})
			Expect(err).NotTo(HaveOccurred())
		}, ReasonConfigInvalid, false),
	)

	It("keeps serving a cached entry while the registrations cannot be listed, and keeps it for after", func() {
		mustResolve(request())
		failing := &atomic.Bool{}
		failing.Store(true)
		client.PrependReactor("list", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
			if failing.Load() {
				return true, nil, errors.New("the informer is not synced")
			}
			return false, nil, nil
		})

		Expect(mustResolve(request()).Token).To(HavePrefix(fakeTokenPrefix))
		resolveError(Request{Cluster: "other", Provider: testProviderName, Config: []byte(`{"clusterName":"other"}`)}, ReasonProviderUnavailable)

		failing.Store(false)
		mustResolve(request())
		expectCalls(1, 1)
	})

	It("calls the provider again once the gate is back on", func() {
		mustResolve(request())
		enabled.Store(false)
		resolveError(request(), ReasonFeatureDisabled)

		enabled.Store(true)
		mustResolve(request())
		expectCalls(2, 2)
	})

	DescribeTable("refuses a config without a provider call",
		func(config string) {
			resolveError(requestFor(config), ReasonConfigInvalid)
			expectCalls(0, 0)
		},
		Entry("one that fails the schema", `{"clusterName":""}`),
		Entry("one with a key the schema does not know", `{"clusterName":"spoke","role":"admin"}`),
		Entry("one that is not JSON", `clusterName: spoke`),
	)

	DescribeTable("names the failing fields of a config the schema refuses, and their error types, without their values",
		func(config string, fields []string, value string) {
			e := resolveError(requestFor(config), ReasonConfigInvalid)

			for _, f := range fields {
				Expect(e.Message).To(ContainSubstring(f))
			}
			Expect(e.Message).To(MatchRegexp(`: (Invalid value|Forbidden|Required value|Unsupported value|Too long|Not found)`))
			Expect(e.Message).NotTo(ContainSubstring(value))
		},
		Entry("an empty value", `{"clusterName":""}`, []string{"config.clusterName"}, `""`),
		Entry("a value of the wrong type", `{"clusterName":12345678901}`, []string{"config.clusterName"}, "12345678901"),
		Entry("an unknown key (named only in the detail, which is left out)", `{"clusterName":"spoke","role":"admin-s3cr3t"}`, []string{"schema: config: Invalid value"}, "role"),
		Entry("two failing keys", `{"clusterName":"","region":["eu-s3cr3t"]}`, []string{"config.clusterName", "config.region"}, "eu-s3cr3t"),
	)

	DescribeTable("never ends the schema message in an empty list",
		func(err error, want string) {
			Expect(fieldErrors(err)).To(Equal(want))
		},
		Entry("an aggregate without field errors", utilerrors.NewAggregate([]error{errors.New("oneOf failed: s3cr3t")}), "does not match the provider's schema"),
		Entry("a field error", utilerrors.NewAggregate([]error{field.Required(field.NewPath("config", "region"), "s3cr3t")}),
			"does not match the provider's schema: config.region: Required value"),
		Entry("an error that is not an aggregate", errors.New("s3cr3t"), "is not a JSON object"),
	)

	It("serves the cache until 80% of the credential's life, then refreshes the credential only", func() {
		first := mustResolve(request())

		clk.Step(refreshAfter - time.Second)
		Expect(mustResolve(request())).To(Equal(first))
		expectCalls(1, 1)

		clk.Step(time.Second)
		refreshed := mustResolve(request())
		Expect(refreshed.Token).NotTo(Equal(first.Token))
		Expect(refreshed.Endpoint).To(Equal(first.Endpoint))
		expectCalls(1, 2)
	})

	It("refreshes a credential that lives less than five seconds at its expiry, not after it", func() {
		prov.set(func() { prov.provider.TokenLife = 3 * time.Second })
		first := mustResolve(request())

		clk.Step(2 * time.Second)
		Expect(mustResolve(request())).To(Equal(first))
		expectCalls(1, 1)

		clk.Step(time.Second)
		Expect(mustResolve(request()).Token).NotTo(Equal(first.Token))
		expectCalls(1, 2)
	})

	It("keys the cache on the canonical config", func() {
		mustResolve(requestFor(`{"clusterName":"spoke","region":"a"}`))
		mustResolve(requestFor(`{"region":"a",  "clusterName":"spoke"}`))
		expectCalls(1, 1)

		mustResolve(requestFor(`{"clusterName":"spoke","region":"b"}`))
		expectCalls(2, 2)
	})

	It("keeps one entry per provider and cluster, so a config change evicts the old entry", func() {
		before := requestFor(`{"clusterName":"spoke","region":"a"}`)
		mustResolve(before)
		other := Request{Cluster: "other", Provider: testProviderName, Config: []byte(`{"clusterName":"other"}`)}
		mustResolve(other)

		mustResolve(requestFor(`{"clusterName":"spoke","region":"b"}`))

		_, cached := resolver.Describe(before)
		Expect(cached).To(BeFalse(), "the entry of the old config is still cached")
		_, cached = resolver.Describe(other)
		Expect(cached).To(BeTrue(), "another cluster's entry was evicted")
		mustResolve(before)
		expectCalls(4, 4)
	})

	It("shares one provider round between concurrent first callers", func() {
		errs := make(chan error, 20)
		var wg sync.WaitGroup
		for range 20 {
			wg.Go(func() {
				_, err := resolver.Resolve(context.Background(), request())
				errs <- err
			})
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			Expect(err).NotTo(HaveOccurred())
		}
		expectCalls(1, 1)
	})

	It("finishes a shared round after the caller that started it gives up", func() {
		hold, entered := make(chan struct{}), make(chan struct{}, 1)
		prov.set(func() { prov.hold, prov.entered = hold, entered })
		ctx, cancel := context.WithCancel(context.Background())
		first := make(chan error, 1)
		go func() {
			_, err := resolver.Resolve(ctx, request())
			first <- err
		}()
		Eventually(entered).Should(Receive())

		cancel()
		var err error
		Eventually(first).Should(Receive(&err))
		expectError(err, ReasonProviderUnavailable)

		second := make(chan *Access, 1)
		go func() {
			defer GinkgoRecover()
			a, err := resolver.Resolve(context.Background(), request())
			Expect(err).NotTo(HaveOccurred())
			second <- a
		}()
		close(hold)
		var a *Access
		Eventually(second).Should(Receive(&a))
		Expect(a.Token).To(HavePrefix(fakeTokenPrefix))
		expectCalls(1, 1)
	})

	Context("when the endpoint and CA come from the config", func() {
		configWith := func(endpoint string) string {
			return `{"clusterName":"spoke","endpoint":"` + endpoint + `","caData":"` + base64.StdEncoding.EncodeToString(spokeCA) + `"}`
		}

		DescribeTable("uses them",
			func(setup func()) {
				setup()

				a := mustResolve(requestFor(configWith("https://10.0.0.5:6443")))

				Expect(a.Endpoint).To(Equal("https://10.0.0.5:6443"))
				Expect(a.CA).To(Equal(spokeCA))
				_, c := prov.calls()
				Expect(c).To(HaveLen(1))
				Expect(c[0].GetEndpoint()).To(Equal("https://10.0.0.5:6443"))
			},
			Entry("without the describe capability", func() {
				writeRegistration(client, "2", prov.addr, prov.ca, "credential")
			}),
			Entry("when DescribeCluster is UNIMPLEMENTED", func() {
				prov.set(func() { prov.describeErr = status.Error(codes.Unimplemented, "provider does not describe clusters") })
			}),
		)

		It("refuses a caData that is not base64, without quoting it", func() {
			writeRegistration(client, "2", prov.addr, prov.ca, "credential")

			e := resolveError(requestFor(`{"clusterName":"spoke","endpoint":"https://10.0.0.5:6443","caData":"not*base64*s3cr3t"}`), ReasonConfigInvalid)

			Expect(e.Message).To(ContainSubstring("caData is not base64"))
			Expect(e.Message).NotTo(ContainSubstring("s3cr3t"))
			expectCalls(0, 0)
		})

		It("refuses with ConfigInvalid when they are absent", func() {
			writeRegistration(client, "2", prov.addr, prov.ca, "credential")

			resolveError(request(), ReasonConfigInvalid)

			expectCalls(0, 0)
		})
	})

	It("refuses a denied endpoint before asking for a credential", func() {
		prov.set(func() {
			prov.description = &v1alpha1.ClusterDescription{Endpoint: "https://169.254.169.254", CaPem: spokeCA}
		})

		e := resolveError(request(), ReasonConfigInvalid)

		Expect(e.Message).To(ContainSubstring("169.254.169.254"))
		expectCalls(1, 0)
	})

	DescribeTable("maps failures to the reasons of the error table",
		func(setup func(), reason Reason) {
			setup()
			resolveError(request(), reason)
		},
		Entry("PERMISSION_DENIED", func() { cloud.Refuse() }, ReasonAccessDenied),
		Entry("PERMISSION_DENIED from Authorize", func() { cloud.Deny("spoke") }, ReasonAccessDenied),
		Entry("INVALID_ARGUMENT", func() {
			prov.set(func() { prov.credentialErr = status.Error(codes.InvalidArgument, "invalid provider config") })
		}, ReasonConfigInvalid),
		Entry("UNIMPLEMENTED on GetCredential", func() {
			prov.set(func() { prov.credentialErr = status.Error(codes.Unimplemented, "unknown method") })
		}, ReasonProviderIncompatible),
		Entry("UNAVAILABLE", func() { cloud.MakeUnavailable() }, ReasonProviderUnavailable),
		Entry("DEADLINE_EXCEEDED", func() {
			prov.set(func() { prov.credentialErr = status.Error(codes.DeadlineExceeded, "too slow") })
		}, ReasonProviderUnavailable),
		Entry("a caller token the provider rejects (UNAUTHENTICATED)", func() { reject.Store(true) }, ReasonProviderUnavailable),
		Entry("a provider that is not listening", func() {
			l, err := net.Listen("tcp", "127.0.0.1:0")
			Expect(err).NotTo(HaveOccurred())
			addr := l.Addr().String()
			Expect(l.Close()).To(Succeed())
			writeRegistration(client, "2", addr, prov.ca, "credential,describe")
		}, ReasonProviderUnavailable),
		Entry("a failed TokenRequest", func() {
			client.PrependReactor("create", "serviceaccounts", func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, errors.New("serviceaccounts \"cluster-gateway\" is forbidden")
			})
		}, ReasonProviderUnavailable),
		Entry("no registration", func() {
			Expect(client.CoreV1().Secrets("vela-system").Delete(context.Background(), sdkreg.SecretName(testProviderName), metav1.DeleteOptions{})).To(Succeed())
		}, ReasonProviderNotRegistered),
	)

	It("requests a new gateway token after the provider refused one (UNAUTHENTICATED)", func() {
		reject.Store(true)
		resolveError(request(), ReasonProviderUnavailable)

		reject.Store(false)
		Expect(mustResolve(request()).Token).To(HavePrefix(fakeTokenPrefix))
	})

	It("logs one line per failed load or refresh, with the reason, gRPC code and request ID and nothing secret", func() {
		log := gbytes.NewBuffer()
		klog.SetLogger(textlogger.NewLogger(textlogger.NewConfig(textlogger.Output(log))))
		DeferCleanup(klog.ClearLogger)
		lines := func() []string {
			return strings.Split(strings.TrimSpace(string(log.Contents())), "\n")
		}
		expectLine := func(line string, call *v1alpha1.CredentialRequest) {
			GinkgoHelper()
			for _, want := range []string{`provider="fake"`, `cluster="spoke"`, `reason="ProviderUnavailable"`, `code="Unavailable"`, `requestID="` + call.GetRequestId() + `"`} {
				Expect(line).To(ContainSubstring(want))
			}
			for _, secret := range []string{"provider-chosen-detail", gatewayToken, fakeTokenPrefix} {
				Expect(strings.Contains(line, secret)).To(BeFalse(), "the log line holds %q", secret)
			}
		}

		prov.set(func() { prov.credentialErr = status.Error(codes.Unavailable, "provider-chosen-detail") })
		resolveError(request(), ReasonProviderUnavailable)
		Expect(lines()).To(HaveLen(1))
		_, c := prov.calls()
		expectLine(lines()[0], c[0])

		prov.set(func() { prov.credentialErr = nil })
		mustResolve(request())
		Expect(lines()).To(HaveLen(1))

		prov.set(func() { prov.credentialErr = status.Error(codes.Unavailable, "provider-chosen-detail") })
		clk.Step(refreshAfter)
		mustResolve(request())
		Expect(lines()).To(HaveLen(2))
		_, c = prov.calls()
		expectLine(lines()[1], c[len(c)-1])
	})

	It("keeps no more than 256 characters of the provider's message", func() {
		long := strings.Repeat("é", 300)
		prov.set(func() { prov.credentialErr = status.Error(codes.InvalidArgument, long) })

		e := resolveError(request(), ReasonConfigInvalid)

		Expect(e.Message).To(ContainSubstring(strings.Repeat("é", 256)))
		Expect(e.Message).NotTo(ContainSubstring(strings.Repeat("é", 257)))
	})

	It("serves a stale credential while the provider is unavailable, backing off between calls", func() {
		first := mustResolve(request())
		cloud.MakeUnavailable()
		expectServed := func() {
			GinkgoHelper()
			Expect(mustResolve(request()).Token).To(Equal(first.Token))
		}
		credentialCalls := func() int {
			_, c := callCounts()
			return c
		}

		clk.Step(refreshAfter)
		expectServed()
		Expect(credentialCalls()).To(Equal(2))

		// Backoffs of 5, 10, 20, 40 and 60 seconds: no call before each has passed, one call after.
		for _, wait := range []time.Duration{5, 10, 20, 40, 60} {
			wait *= time.Second
			calls := credentialCalls()
			clk.Step(wait - time.Second)
			expectServed()
			Expect(credentialCalls()).To(Equal(calls), "a call inside the backoff")
			clk.Step(time.Second)
			expectServed()
			Expect(credentialCalls()).To(Equal(calls+1), "no call after the backoff of %s", wait)
		}
		// Now 135 s after the refresh point; the backoff is capped at 60 s, so the next call waits until 195 s.
		// The credential expires 168 s after the refresh point and is served until 30 s before that.
		clk.Step(2 * time.Second)
		expectServed()
		clk.Step(time.Second)
		resolveError(request(), ReasonProviderUnavailable)
		calls := credentialCalls()
		Expect(calls).To(Equal(7))

		// Back up, but no call until the backoff has passed. Then a success resets the backoff to 5 s.
		cloud.Reset()
		clk.Step(56 * time.Second)
		resolveError(request(), ReasonProviderUnavailable)
		Expect(credentialCalls()).To(Equal(calls))
		clk.Step(time.Second)
		fresh := mustResolve(request())
		Expect(fresh.Token).NotTo(Equal(first.Token))
		Expect(credentialCalls()).To(Equal(calls + 1))

		cloud.MakeUnavailable()
		clk.Step(refreshAfter)
		Expect(mustResolve(request()).Token).To(Equal(fresh.Token))
		clk.Step(5*time.Second - time.Second)
		mustResolve(request())
		Expect(credentialCalls()).To(Equal(calls + 2))
		clk.Step(time.Second)
		mustResolve(request())
		Expect(credentialCalls()).To(Equal(calls + 3))
	})

	It("serves a credential without an expiry that fails to refresh for one hour after its last fetch", func() {
		prov.set(func() {
			prov.credential = &v1alpha1.Credential{Value: &v1alpha1.Credential_Token{Token: "fake-spoke-forever"}}
		})
		mustResolve(request())

		prov.set(func() { prov.credentialErr = status.Error(codes.Unavailable, "down") })
		clk.Step(8 * time.Minute)
		Expect(mustResolve(request()).Token).To(Equal("fake-spoke-forever"))
		clk.Step(20 * time.Minute) // past the 10 minutes of life the cache gives a credential without an expiry
		Expect(mustResolve(request()).Token).To(Equal("fake-spoke-forever"))
		clk.Step(20 * time.Minute) // steps under 30 minutes, so the idle sweep keeps the entry
		Expect(mustResolve(request()).Token).To(Equal("fake-spoke-forever"))
		clk.Step(12*time.Minute - time.Second)
		Expect(mustResolve(request()).Token).To(Equal("fake-spoke-forever"))
		expectCalls(1, 5)

		clk.Step(time.Second)
		resolveError(request(), ReasonProviderUnavailable)
		expectCalls(1, 5)
	})

	Context("when the provider sets an expiry", func() {
		expiringAt := func(at time.Time) {
			prov.set(func() {
				prov.credential = &v1alpha1.Credential{Value: &v1alpha1.Credential_Token{Token: "fake-spoke-expiring"}, Expiration: timestamppb.New(at)}
			})
		}

		DescribeTable("refuses a credential that is already expired, and keeps nothing",
			func(offset time.Duration) {
				expiringAt(clk.Now().Add(offset))

				resolveError(request(), ReasonProviderUnavailable)
				resolveError(request(), ReasonProviderUnavailable)

				expectCalls(2, 2)
			},
			Entry("expiring now", time.Duration(0)),
			Entry("expired a minute ago", -time.Minute),
		)

		It("keeps serving the old credential, with the backoff, when a refresh returns an expired one", func() {
			first := mustResolve(request())
			clk.Step(refreshAfter)
			expiringAt(clk.Now().Add(-time.Second))

			Expect(mustResolve(request()).Token).To(Equal(first.Token))
			clk.Step(5*time.Second - time.Millisecond)
			Expect(mustResolve(request()).Token).To(Equal(first.Token))
			expectCalls(1, 2)
		})

		It("does not call the provider on every request for a credential about to expire", func() {
			expiringAt(clk.Now().Add(time.Second))
			mustResolve(request())

			clk.Step(900 * time.Millisecond)
			mustResolve(request())

			expectCalls(1, 1)
		})

		It("serves a credential with a far expiry from the cache", func() {
			expiringAt(time.Date(2300, 1, 1, 0, 0, 0, 0, time.UTC))
			mustResolve(request())

			clk.Step(29 * time.Minute)
			mustResolve(request())

			expectCalls(1, 1)
		})
	})

	DescribeTable("drops the entry when a refresh is refused",
		func(refuse func(), reason Reason) {
			mustResolve(request())
			clk.Step(refreshAfter)
			refuse()

			resolveError(request(), reason)

			cloud.Reset()
			prov.set(func() { prov.credentialErr = nil })
			mustResolve(request())
			expectCalls(2, 3)
		},
		Entry("PERMISSION_DENIED", func() { cloud.Refuse() }, ReasonAccessDenied),
		Entry("INVALID_ARGUMENT", func() {
			prov.set(func() { prov.credentialErr = status.Error(codes.InvalidArgument, "invalid provider config") })
		}, ReasonConfigInvalid),
	)

	Context("verifies the provider's TLS certificate", func() {
		It("refuses a provider whose certificate the registration CA did not sign", func() {
			otherCA, _ := newServingPair()
			writeRegistration(client, "2", prov.addr, otherCA, "credential,describe")

			e := resolveError(request(), ReasonProviderUnavailable)

			Expect(e.Message).To(ContainSubstring("certificate"))
			expectCalls(0, 0)
		})

		It("refuses a provider whose certificate does not name the registration endpoint's host", func() {
			_, port, err := net.SplitHostPort(prov.addr)
			Expect(err).NotTo(HaveOccurred())
			// localhost may resolve to ::1 first; serve there too so every attempt reaches the TLS handshake.
			if lis6, err := net.Listen("tcp", net.JoinHostPort("::1", port)); err == nil {
				go func() { _ = prov.server.Serve(lis6) }()
			}
			writeRegistration(client, "2", net.JoinHostPort("localhost", port), prov.ca, "credential,describe")

			e := resolveError(request(), ReasonProviderUnavailable)

			Expect(e.Message).To(And(ContainSubstring("x509"), ContainSubstring("localhost")))
			expectCalls(0, 0)
		})
	})

	It("dials again after UNAVAILABLE, so a provider that lost leadership but kept the connection is left", func() {
		prov.set(func() { prov.refuseFirstConn = true })
		resolveError(request(), ReasonProviderUnavailable)

		a := mustResolve(request())

		Expect(a.Token).To(HavePrefix(fakeTokenPrefix))
		expectCalls(1, 1)
	})

	It("does not fail a call for another cluster on the same connection when one cluster's call is UNAVAILABLE", func() {
		hold, entered := make(chan struct{}), make(chan struct{}, 1)
		prov.set(func() { prov.hold, prov.entered = hold, entered })
		done := make(chan error, 1)
		go func() {
			_, err := resolver.Resolve(context.Background(), request())
			done <- err
		}()
		Eventually(entered).Should(Receive())
		prov.set(func() { prov.hold, prov.credentialErr = nil, status.Error(codes.Unavailable, "cloud throttled") })

		resolveError(Request{Cluster: "other", Provider: testProviderName, Config: []byte(`{"clusterName":"other"}`)}, ReasonProviderUnavailable)
		close(hold)

		Eventually(done).Should(Receive(BeNil()))
	})

	DescribeTable("does not build a new connection for each call during a provider outage",
		func(serve func(net.Listener)) {
			lis, err := net.Listen("tcp", "127.0.0.1:0")
			Expect(err).NotTo(HaveOccurred())
			counted := &countingListener{Listener: lis}
			DeferCleanup(func() { _ = lis.Close() })
			serve(counted)
			writeRegistration(client, "2", lis.Addr().String(), prov.ca, "credential,describe")

			for i := range 20 {
				cluster := fmt.Sprintf("c%d", i)
				resolveError(Request{Cluster: cluster, Provider: testProviderName, Config: []byte(`{"clusterName":"` + cluster + `"}`)}, ReasonProviderUnavailable)
			}

			Expect(counted.accepted.Load()).To(BeNumerically("<=", 2))
		},
		Entry("a provider that drops every connection", func(l net.Listener) {
			go func() {
				for {
					c, err := l.Accept()
					if err != nil {
						return
					}
					_ = c.Close()
				}
			}()
		}),
		Entry("a provider that answers UNAVAILABLE", func(l net.Listener) {
			cloud.MakeUnavailable()
			go func() { _ = prov.server.Serve(l) }()
		}),
	)

	It("builds a new connection when only the registration endpoint changes", func() {
		mustResolve(request())
		lis, err := net.Listen("tcp", "127.0.0.1:0")
		Expect(err).NotTo(HaveOccurred())
		second := &countingListener{Listener: lis}
		go func() { _ = prov.server.Serve(second) }() // same server and certificate, so the CA is unchanged
		writeRegistration(client, "2", lis.Addr().String(), prov.ca, "credential,describe")
		clk.Step(refreshAfter)

		mustResolve(request())

		Expect(second.accepted.Load()).To(Equal(int32(1)))
		expectCalls(1, 2)
	})

	DescribeTable("never puts the client key in an error",
		func(cred *v1alpha1.Credential) {
			prov.set(func() { prov.credential = cred })

			_, err := resolver.Resolve(context.Background(), request())

			Expect(err).To(HaveOccurred())
			Expect(strings.Contains(err.Error(), "PRIVATE-KEY-MATERIAL")).To(BeFalse(), "the error holds the client key")
			var e *Error
			Expect(errors.As(err, &e)).To(BeTrue())
			Expect(strings.Contains(fmt.Sprintf("%+v", *e), "PRIVATE-KEY-MATERIAL")).To(BeFalse(), "the Error holds the client key")
		},
		Entry("an expired certificate and key", &v1alpha1.Credential{
			Value: &v1alpha1.Credential_ClientCertificate{ClientCertificate: &v1alpha1.ClientCertificate{
				CertPem: []byte("cert-pem"), KeyPem: []byte("PRIVATE-KEY-MATERIAL")}},
			Expiration: timestamppb.New(time.Date(2026, 12, 6, 11, 0, 0, 0, time.UTC)),
		}),
		Entry("a key without a certificate", &v1alpha1.Credential{
			Value: &v1alpha1.Credential_ClientCertificate{ClientCertificate: &v1alpha1.ClientCertificate{KeyPem: []byte("PRIVATE-KEY-MATERIAL")}},
		}),
	)

	It("builds a new connection when the registration CA changes", func() {
		mustResolve(request())
		prov.server.Stop()
		next := startTestProvider(prov.addr, client, fake.NewProvider(cloud))
		writeRegistration(client, "2", next.addr, next.ca, "credential,describe")
		clk.Step(refreshAfter)

		a := mustResolve(request())

		Expect(a.Token).To(HavePrefix(fakeTokenPrefix))
		_, c := next.calls()
		Expect(c).To(HaveLen(1))
	})

	Context("per-provider state", func() {
		conn := func() *grpc.ClientConn {
			resolver.clients.mu.Lock()
			defer resolver.clients.mu.Unlock()
			if pc := resolver.clients.conns[testProviderName]; pc != nil {
				return pc.cc
			}
			return nil
		}

		It("is closed by Close", func() {
			mustResolve(request())
			cc := conn()
			Expect(cc).NotTo(BeNil())

			Expect(resolver.Close()).To(Succeed())

			Expect(cc.GetState()).To(Equal(connectivity.Shutdown))
			Expect(conn()).To(BeNil())
		})

		It("is released when the provider's registration is gone", func() {
			mustResolve(request())
			cc := conn()
			Expect(cc).NotTo(BeNil())

			Expect(client.CoreV1().Secrets("vela-system").Delete(context.Background(), sdkreg.SecretName(testProviderName), metav1.DeleteOptions{})).To(Succeed())
			resolveError(request(), ReasonProviderNotRegistered)

			Expect(cc.GetState()).To(Equal(connectivity.Shutdown))
			Expect(conn()).To(BeNil())
			resolver.registry.mu.Lock()
			Expect(resolver.registry.parsed).NotTo(HaveKey(testProviderName))
			resolver.registry.mu.Unlock()
			resolver.tokens.mu.Lock()
			Expect(resolver.tokens.tokens).NotTo(HaveKey(testProviderName))
			resolver.tokens.mu.Unlock()
			_, cached := resolver.Describe(request())
			Expect(cached).To(BeFalse())
		})
	})

	It("removes an entry idle for 30 minutes, and Describe reads the cache only", func() {
		other := Request{Cluster: "other", Provider: testProviderName, Config: []byte(`{"clusterName":"other"}`)}
		_, ok := resolver.Describe(request())
		Expect(ok).To(BeFalse())

		mustResolve(request())
		d, ok := resolver.Describe(request())
		Expect(ok).To(BeTrue())
		Expect(d.Endpoint).To(Equal(fakeEndpoint))

		clk.Step(29 * time.Minute)
		mustResolve(other)
		_, ok = resolver.Describe(request())
		Expect(ok).To(BeTrue())

		clk.Step(time.Minute)
		mustResolve(other)
		_, ok = resolver.Describe(request())
		Expect(ok).To(BeFalse())
		expectCalls(2, 2)
	})
})
