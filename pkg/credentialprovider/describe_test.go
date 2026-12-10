package credentialprovider

import (
	"context"
	"encoding/base64"
	"slices"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/oam-dev/cluster-gateway/credential-providers/api/v1alpha1"
)

var _ = Describe("Resolver describe schedule", func() {
	f := newScheduleFixture()
	const interval = 5 * time.Minute

	var req Request
	BeforeEach(func() { req = f.request(Settings{}) })

	// settle waits for a scheduled describe that is running.
	settle := func() {
		key := cacheKey(testProviderName, "spoke", []byte(`{"clusterName":"spoke"}`))
		_, _, _ = f.resolver.cache.group.Do(key+"/describe", func() (any, error) { return nil, nil })
	}
	// resolveAndSettle resolves, then waits for the describe the request may have started.
	resolveAndSettle := func() *Access {
		GinkgoHelper()
		a := f.mustResolve(req)
		settle()
		return a
	}
	described := func() Description {
		GinkgoHelper()
		d, ok := f.resolver.Describe(req)
		Expect(ok).To(BeTrue())
		return d
	}
	maxAges := func() []time.Duration {
		d, _ := f.prov.calls()
		out := make([]time.Duration, 0, len(d))
		for _, r := range d {
			out = append(out, r.GetMaxAge().AsDuration())
		}
		return out
	}
	describeWith := func(d *v1alpha1.ClusterDescription) {
		f.prov.set(func() { f.prov.description = d })
	}

	It("describes again on the first request after the interval, in one shared call the requests do not wait for", func() {
		first := f.mustResolve(req)
		f.clk.Step(interval - time.Millisecond)
		resolveAndSettle()
		Expect(f.describeCalls()).To(Equal(1))

		hold, entered := make(chan struct{}), make(chan struct{}, 1)
		f.prov.set(func() { f.prov.describeHold, f.prov.describeEntered = hold, entered })
		f.clk.Step(time.Millisecond)
		Expect(f.mustResolve(req)).To(Equal(first))
		Eventually(entered).Should(Receive())
		var wg sync.WaitGroup
		for range 20 {
			wg.Go(func() {
				defer GinkgoRecover()
				Expect(f.mustResolve(req).Token).To(Equal(first.Token))
			})
		}
		wg.Wait()
		close(hold)
		settle()

		Expect(maxAges()).To(Equal([]time.Duration{interval / 2, interval / 2}))
		Expect(f.credentialCalls()).To(Equal(1))
		f.clk.Step(interval - time.Millisecond)
		resolveAndSettle()
		Expect(f.describeCalls()).To(Equal(2))
	})

	It("does not describe at a credential refresh, and a describe keeps the credential", func() {
		long := f.request(Settings{DescribeInterval: time.Hour})
		first := f.mustResolve(long)
		f.clk.Step(14 * time.Minute * 8 / 10)
		refreshed := f.mustResolve(long)
		Expect(refreshed.Token).NotTo(Equal(first.Token))
		Expect(f.describeCalls()).To(Equal(1))

		f.clk.Step(interval)
		resolveAndSettle()

		Expect(f.describeCalls()).To(Equal(2))
		Expect(f.credentialCalls()).To(Equal(2))
		Expect(f.mustResolve(req).Token).To(Equal(refreshed.Token))
	})

	It("keeps the description after a failed describe and tries again with the credential backoff", func() {
		first := f.mustResolve(req)
		f.prov.set(func() { f.prov.describeErr = status.Error(codes.Unavailable, "cloud throttled") })
		f.clk.Step(interval)
		Expect(resolveAndSettle()).To(Equal(first))
		Expect(f.describeCalls()).To(Equal(2))

		for _, wait := range []time.Duration{5, 10, 20} {
			wait *= time.Second
			calls := f.describeCalls()
			f.clk.Step(wait - time.Millisecond)
			resolveAndSettle()
			Expect(f.describeCalls()).To(Equal(calls), "a describe inside the backoff")
			f.clk.Step(time.Millisecond)
			Expect(resolveAndSettle()).To(Equal(first))
			Expect(f.describeCalls()).To(Equal(calls+1), "no describe after the backoff of %s", wait)
		}
		Expect(described().Endpoint).To(Equal("https://spoke.fake.invalid"))
		Expect(f.logLines("Provider describe failed", `reason="ProviderUnavailable"`, `code="Unavailable"`)).To(Equal(4))

		f.prov.set(func() { f.prov.describeErr = nil })
		f.clk.Step(40 * time.Second)
		resolveAndSettle()
		f.clk.Step(interval - time.Millisecond)
		resolveAndSettle()
		Expect(f.describeCalls()).To(Equal(6))
	})

	It("starts the describe backoff from its first step again after a successful describe", func() {
		f.mustResolve(req)
		f.prov.set(func() { f.prov.describeErr = status.Error(codes.Unavailable, "cloud throttled") })
		f.clk.Step(interval)
		resolveAndSettle()
		f.clk.Step(5 * time.Second)
		resolveAndSettle()
		f.prov.set(func() { f.prov.describeErr = nil })
		f.clk.Step(10 * time.Second)
		resolveAndSettle()
		Expect(f.describeCalls()).To(Equal(4))

		f.prov.set(func() { f.prov.describeErr = status.Error(codes.Unavailable, "cloud throttled") })
		f.clk.Step(interval)
		resolveAndSettle()
		f.clk.Step(5 * time.Second)
		resolveAndSettle()

		Expect(f.describeCalls()).To(Equal(6))
	})

	It("does not describe again when a describe that ended just before already described the cluster", func() {
		f.mustResolve(req)
		f.clk.Step(interval)
		resolveAndSettle()
		Expect(f.describeCalls()).To(Equal(2))

		// A request that found the describe due before that one ended.
		reg, config, err := f.resolver.admit(context.Background(), req)
		Expect(err).NotTo(HaveOccurred())
		f.resolver.describeLater(context.Background(), reg, req, config, slot{testProviderName, "spoke"},
			cacheKey(testProviderName, "spoke", config), f.resolver.settings(req))
		settle()

		Expect(f.describeCalls()).To(Equal(2))
	})

	Context("while the cluster moves", func() {
		key := func() string { return cacheKey(testProviderName, "spoke", []byte(`{"clusterName":"spoke"}`)) }
		moveNow := func(used []byte) {
			GinkgoHelper()
			f.prov.set(func() {
				f.prov.describeHold, f.prov.hold = nil, nil
				f.prov.description = &v1alpha1.ClusterDescription{Endpoint: "https://moved.fake.invalid", CaPem: f.spokeCA}
			})
			Expect(f.resolver.CertificateRejected(context.Background(), req, used)).To(MatchError(ContainSubstring("retry the request")))
		}

		It("does not apply a describe that started before another describe moved the cluster", func() {
			used := f.mustResolve(req).CA
			hold, entered := make(chan struct{}), make(chan struct{}, 1)
			f.prov.set(func() { f.prov.describeHold, f.prov.describeEntered = hold, entered })
			f.clk.Step(interval)
			f.mustResolve(req)
			Eventually(entered).Should(Receive())

			moveNow(used)
			moved, _ := f.resolver.cache.peek(slot{testProviderName, "spoke"}, key())
			close(hold)
			settle()

			a := f.mustResolve(req)
			Expect(a.Endpoint).To(Equal("https://moved.fake.invalid"))
			Expect(a.Token).To(Equal(moved.access.Token))
		})

		It("does not apply a slower describe that moves the cluster after another describe moved it", func() {
			used := f.mustResolve(req).CA
			hold, entered := make(chan struct{}), make(chan struct{}, 1)
			f.prov.set(func() {
				f.prov.describeHold, f.prov.describeEntered = hold, entered
				f.prov.description = &v1alpha1.ClusterDescription{Endpoint: "https://slow.fake.invalid", CaPem: f.spokeCA}
			})
			f.clk.Step(interval)
			f.mustResolve(req)
			Eventually(entered).Should(Receive())

			moveNow(used)
			moved, _ := f.resolver.cache.peek(slot{testProviderName, "spoke"}, key())
			close(hold)
			settle()

			a := f.mustResolve(req)
			Expect(a.Endpoint).To(Equal("https://moved.fake.invalid"))
			Expect(a.Token).To(Equal(moved.access.Token))
		})

		It("asks for a retry, not CAMismatch, when another describe moved the cluster during the forced describe", func() {
			used := f.mustResolve(req).CA
			hold, entered := make(chan struct{}), make(chan struct{}, 1)
			f.prov.set(func() {
				f.prov.describeHold, f.prov.describeEntered = hold, entered
				f.prov.description = &v1alpha1.ClusterDescription{Endpoint: "https://slow.fake.invalid", CaPem: f.spokeCA}
			})
			rejected := make(chan error, 1)
			go func() {
				defer GinkgoRecover()
				rejected <- f.resolver.CertificateRejected(context.Background(), req, used)
			}()
			Eventually(entered).Should(Receive())

			// The scheduled describe moves the cluster while the forced one is held.
			f.prov.set(func() {
				f.prov.describeHold = nil
				f.prov.description = &v1alpha1.ClusterDescription{Endpoint: "https://moved.fake.invalid", CaPem: f.spokeCA}
			})
			f.clk.Step(interval)
			resolveAndSettle()
			Expect(described().Endpoint).To(Equal("https://moved.fake.invalid"))
			close(hold)

			var err error
			Eventually(rejected).Should(Receive(&err))
			Expect(err).To(MatchError(ContainSubstring("retry the request")))
			Expect(described().Endpoint).To(Equal("https://moved.fake.invalid"))
		})

		It("does not apply a credential refresh for the endpoint the cluster moved from", func() {
			used := f.mustResolve(req).CA
			hold, entered := make(chan struct{}), make(chan struct{}, 1)
			f.prov.set(func() { f.prov.hold, f.prov.entered = hold, entered })
			f.clk.Step(14 * time.Minute * 8 / 10)
			refreshed := make(chan *Access, 1)
			go func() {
				defer GinkgoRecover()
				refreshed <- f.mustResolve(req)
			}()
			Eventually(entered).Should(Receive())

			moveNow(used)
			moved, _ := f.resolver.cache.peek(slot{testProviderName, "spoke"}, key())
			close(hold)
			Eventually(refreshed).Should(Receive())
			settle()

			a := f.mustResolve(req)
			Expect(a.Endpoint).To(Equal("https://moved.fake.invalid"))
			Expect(a.Token).To(Equal(moved.access.Token))
		})
	})

	DescribeTable("treats a refused answer as a failed describe and keeps the description",
		func(answer func() *v1alpha1.ClusterDescription) {
			first := f.mustResolve(req)
			describeWith(answer())
			f.clk.Step(interval)

			Expect(resolveAndSettle()).To(Equal(first))

			Expect(f.describeCalls()).To(Equal(2))
			Expect(f.credentialCalls()).To(Equal(1))
			Expect(described()).To(Equal(Description{Endpoint: first.Endpoint, CA: first.CA, Cloud: &CloudStatus{Phase: "Ready"}}))
		},
		Entry("a denied endpoint", func() *v1alpha1.ClusterDescription {
			return &v1alpha1.ClusterDescription{Endpoint: "https://169.254.169.254", CaPem: f.spokeCA}
		}),
		Entry("an empty CA", func() *v1alpha1.ClusterDescription {
			return &v1alpha1.ClusterDescription{Endpoint: "https://spoke.fake.invalid"}
		}),
	)

	It("updates the cloud status when the endpoint and the CA are the same", func() {
		f.mustResolve(req)
		observed := f.clk.Now().Add(-time.Minute)
		describeWith(&v1alpha1.ClusterDescription{
			Endpoint: "https://spoke.fake.invalid", CaPem: f.spokeCA, Phase: v1alpha1.Phase_PHASE_UPDATING, Version: "1.35",
			Issues:     []*v1alpha1.Issue{{Code: "Upgrade", Message: "control plane upgrade", Severity: "Warning"}},
			ObservedAt: timestamppb.New(observed),
		})
		f.clk.Step(interval)

		resolveAndSettle()

		Expect(described()).To(Equal(Description{Endpoint: "https://spoke.fake.invalid", CA: f.spokeCA, Cloud: &CloudStatus{
			Phase: "Updating", Version: "1.35", ObservedAt: observed,
			Issues: []Issue{{Code: "Upgrade", Message: "control plane upgrade", Severity: "Warning"}},
		}}))
		Expect(f.credentialCalls()).To(Equal(1))
	})

	DescribeTable("maps the cloud phase",
		func(phase v1alpha1.Phase, want string) {
			describeWith(&v1alpha1.ClusterDescription{Endpoint: "https://spoke.fake.invalid", CaPem: f.spokeCA, Phase: phase})
			f.mustResolve(req)
			Expect(described().Cloud.Phase).To(Equal(want))
		},
		Entry("unknown", v1alpha1.Phase_PHASE_UNKNOWN, "Unknown"),
		Entry("ready", v1alpha1.Phase_PHASE_READY, "Ready"),
		Entry("updating", v1alpha1.Phase_PHASE_UPDATING, "Updating"),
		Entry("degraded", v1alpha1.Phase_PHASE_DEGRADED, "Degraded"),
		Entry("unavailable", v1alpha1.Phase_PHASE_UNAVAILABLE, "Unavailable"),
		Entry("a value the contract does not name", v1alpha1.Phase(42), "Unknown"),
	)

	It("keeps 20 issues with messages of at most 256 characters, and leaves out the details", func() {
		issues := make([]*v1alpha1.Issue, 25)
		for i := range issues {
			issues[i] = &v1alpha1.Issue{Code: "C", Message: strings.Repeat("é", 300), Severity: "Error"}
		}
		describeWith(&v1alpha1.ClusterDescription{Endpoint: "https://spoke.fake.invalid", CaPem: f.spokeCA, Issues: issues,
			DetailsJson: []byte(`{"secret-detail":"s3cr3t"}`)})

		f.mustResolve(req)

		c := described().Cloud
		Expect(c.Issues).To(HaveLen(20))
		Expect(c.Issues[0]).To(Equal(Issue{Code: "C", Message: strings.Repeat("é", 256), Severity: "Error"}))
	})

	It("keeps at most 64 characters of the version and of an issue's code and severity", func() {
		long := strings.Repeat("é", 100)
		describeWith(&v1alpha1.ClusterDescription{Endpoint: "https://spoke.fake.invalid", CaPem: f.spokeCA, Version: long,
			Issues: []*v1alpha1.Issue{{Code: long, Message: "m", Severity: long}}})

		f.mustResolve(req)

		c := described().Cloud
		Expect(c.Version).To(Equal(strings.Repeat("é", 64)))
		Expect(c.Issues).To(Equal([]Issue{{Code: strings.Repeat("é", 64), Message: "m", Severity: strings.Repeat("é", 64)}}))
	})

	It("returns copies from Describe and never calls a provider there", func() {
		_, ok := f.resolver.Describe(req)
		Expect(ok).To(BeFalse())
		describeWith(&v1alpha1.ClusterDescription{Endpoint: "https://spoke.fake.invalid", CaPem: f.spokeCA,
			Issues: []*v1alpha1.Issue{{Code: "C"}}})
		f.mustResolve(req)
		f.clk.Step(time.Hour)

		d := described()
		d.CA[0], d.Cloud.Issues[0].Code, d.Cloud.Phase = 'X', "X", "X"

		Expect(described()).To(Equal(Description{Endpoint: "https://spoke.fake.invalid", CA: f.spokeCA,
			Cloud: &CloudStatus{Phase: "Unknown", Issues: []Issue{{Code: "C"}}}}))
		Expect(f.describeCalls()).To(Equal(1))
		Expect(f.credentialCalls()).To(Equal(1))
	})

	It("moves to a changed endpoint and fetches the credential again for it", func() {
		first := f.mustResolve(req)
		describeWith(&v1alpha1.ClusterDescription{Endpoint: "https://moved.fake.invalid", CaPem: f.spokeCA})
		f.clk.Step(interval)

		Expect(resolveAndSettle()).To(Equal(first))

		a := f.mustResolve(req)
		Expect(a.Endpoint).To(Equal("https://moved.fake.invalid"))
		Expect(a.Token).NotTo(Equal(first.Token))
		_, c := f.prov.calls()
		Expect(c).To(HaveLen(2))
		Expect(c[1].GetEndpoint()).To(Equal("https://moved.fake.invalid"))
	})

	It("keeps the old endpoint when the credential for a changed one cannot be fetched", func() {
		first := f.mustResolve(req)
		describeWith(&v1alpha1.ClusterDescription{Endpoint: "https://moved.fake.invalid", CaPem: f.spokeCA})
		f.prov.set(func() { f.prov.credentialErr = status.Error(codes.Unavailable, "cloud throttled") })
		f.clk.Step(interval)

		resolveAndSettle()

		Expect(f.mustResolve(req)).To(Equal(first))
		Expect(described().Endpoint).To(Equal("https://spoke.fake.invalid"))
	})

	Context("a CA rotation", func() {
		var caA, caB []byte
		BeforeEach(func() {
			caA, caB = f.spokeCA, selfSignedCA()
		})
		bundle := func(pem ...[]byte) []byte {
			var out []byte
			for _, p := range pem {
				out = append(out, p...)
			}
			return out
		}
		rotate := func(pem ...[]byte) { f.cloud.SetCA(bundle(pem...)) }

		It("adds a new CA and keeps one the provider dropped for the retention after the new one was first seen", func() {
			req = f.request(Settings{CARetention: duration(12 * time.Minute)})
			f.mustResolve(req)

			rotate(caA, caB)
			f.clk.Step(interval)
			resolveAndSettle()
			Expect(described().CA).To(Equal(bundle(caA, caB)))

			rotate(caB)
			f.clk.Step(interval)
			resolveAndSettle()
			Expect(described().CA).To(Equal(bundle(caB, caA)))
			Expect(f.mustResolve(req).CA).To(Equal(bundle(caB, caA)))

			// B was first seen 10 minutes ago: A is kept 2 more minutes, not 12 from when the provider dropped it.
			f.clk.Step(interval)
			resolveAndSettle()
			Expect(described().CA).To(Equal(bundle(caB, caA)))
			f.clk.Step(interval)
			resolveAndSettle()
			Expect(described().CA).To(Equal(caB))
		})

		It("keeps a new CA for the retention when the provider answers with the older CA again", func() {
			req = f.request(Settings{CARetention: duration(12 * time.Minute)})
			f.mustResolve(req)
			f.clk.Step(4 * interval)
			resolveAndSettle()

			rotate(caB)
			f.clk.Step(interval)
			resolveAndSettle()
			Expect(described().CA).To(Equal(bundle(caB, caA)))

			rotate(caA)
			f.clk.Step(interval)
			resolveAndSettle()
			Expect(described().CA).To(Equal(bundle(caA, caB)))

			// B was first seen 10 minutes ago: it is kept 2 more minutes.
			f.clk.Step(interval)
			resolveAndSettle()
			Expect(described().CA).To(Equal(bundle(caA, caB)))
			f.clk.Step(interval)
			resolveAndSettle()
			Expect(described().CA).To(Equal(caA))
		})

		It("holds at most 16 CAs: the ones the provider returned, then the newest it dropped", func() {
			f.mustResolve(req)
			cas := [][]byte{caA}
			for range 40 {
				cas = append(cas, selfSignedCA())
				rotate(cas[len(cas)-1])
				f.clk.Step(interval)
				resolveAndSettle()
				held := splitPEM(described().CA)
				Expect(len(held)).To(BeNumerically("<=", 16))
				Expect(held[0]).To(Equal(cas[len(cas)-1]))
			}

			newest := slices.Clone(cas[len(cas)-16:])
			slices.Reverse(newest)
			Expect(described().CA).To(Equal(bundle(newest...)))
		})

		It("treats an answer with more than 16 CAs as a failed describe and keeps the description", func() {
			first := f.mustResolve(req)
			many := make([][]byte, 17)
			for i := range many {
				many[i] = selfSignedCA()
			}
			rotate(many...)
			f.clk.Step(interval)

			resolveAndSettle()

			Expect(described().CA).To(Equal(first.CA))
			Expect(f.logLines("Provider describe failed", `reason="ConfigInvalid"`)).To(Equal(1))
		})

		It("names the count and the cap when a first answer holds more than 16 CAs", func() {
			many := make([][]byte, 17)
			for i := range many {
				many[i] = selfSignedCA()
			}
			rotate(many...)

			_, err := f.resolver.Resolve(context.Background(), req)

			Expect(err).To(MatchError(ContainSubstring("the CA bundle holds 17 certificates, more than 16")))
			Expect(f.logLines("Provider CA bundle refused", "certificates=17", "limit=16")).To(Equal(1))
		})

		It("holds at most 16 CAs and does not panic when the answer alone holds more", func() {
			e := &entry{desc: description{bundle: []heldCA{{pem: caA, firstSeen: f.clk.Now()}, {pem: caB, firstSeen: f.clk.Now()}}}}
			a := answer{endpoint: "https://spoke.test"}
			for range 20 {
				a.cas = append(a.cas, selfSignedCA())
			}

			Expect(func() { e.described(a, f.clk.Now(), time.Hour) }).NotTo(Panic())

			Expect(e.desc.bundle).To(HaveLen(16))
		})

		It("holds a CA the answer repeats once", func() {
			f.mustResolve(req)
			rotate(caB, caB)
			f.clk.Step(interval)

			resolveAndSettle()

			Expect(described().CA).To(Equal(bundle(caB, caA)))
		})

		It("holds exactly what the provider returned with a retention of 0", func() {
			req = f.request(Settings{CARetention: duration(0)})
			f.mustResolve(req)
			rotate(caB)
			f.clk.Step(interval)

			resolveAndSettle()

			Expect(described().CA).To(Equal(caB))
		})

		It("holds only the current CA after a restart", func() {
			f.mustResolve(req)
			rotate(caB)
			f.clk.Step(interval)
			resolveAndSettle()
			Expect(described().CA).To(Equal(bundle(caB, caA)))

			f.resolver = New(Options{
				Enabled: func() bool { return true }, Secrets: listRegistrations(f.client), Client: f.client,
				Identity: func() (string, string, error) { return "vela-system", "cluster-gateway", nil }, Now: f.clk.Now,
			})

			Expect(f.mustResolve(req).CA).To(Equal(caB))
		})
	})

	It("holds no cloud status for a provider that does not describe clusters", func() {
		writeRegistration(f.client, "2", f.prov.addr, f.prov.ca, "credential")
		req = Request{Cluster: "spoke", Provider: testProviderName, Config: []byte(`{"clusterName":"spoke","endpoint":"https://10.0.0.5:6443","caData":"` +
			base64.StdEncoding.EncodeToString(f.spokeCA) + `"}`)}

		f.mustResolve(req)

		Expect(described()).To(Equal(Description{Endpoint: "https://10.0.0.5:6443", CA: f.spokeCA}))
		Expect(f.describeCalls()).To(Equal(0))
	})
})
