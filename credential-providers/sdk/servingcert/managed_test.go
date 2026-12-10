package servingcert

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"log/slog"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	testingclock "k8s.io/utils/clock/testing"
)

// certsOf parses every certificate of a PEM bundle.
func certsOf(bundlePEM []byte) []*x509.Certificate {
	GinkgoHelper()
	var out []*x509.Certificate
	for rest := bundlePEM; ; {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			return out
		}
		c, err := x509.ParseCertificate(block.Bytes)
		Expect(err).NotTo(HaveOccurred())
		out = append(out, c)
	}
}

// leafOf parses the serving certificate of data.
func leafOf(data map[string][]byte) *x509.Certificate {
	GinkgoHelper()
	pair, err := tls.X509KeyPair(data[KeyCert], data[KeyKey])
	Expect(err).NotTo(HaveOccurred())
	return pair.Leaf
}

// trusted reports whether the serving certificate of data verifies for host against bundle.
func trusted(data map[string][]byte, bundlePEM []byte, at time.Time) error {
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(bundlePEM) {
		return x509.UnknownAuthorityError{}
	}
	pair, err := tls.X509KeyPair(data[KeyCert], data[KeyKey])
	if err != nil {
		return err
	}
	_, err = pair.Leaf.Verify(x509.VerifyOptions{DNSName: host, Roots: pool, CurrentTime: at})
	return err
}

var _ = Describe("Plan", func() {
	It("waits a full stage before it promotes a new CA, also with sub-second stages", func() {
		lt := Lifetimes{Cert: 3 * time.Second, CA: 10 * time.Second} // a stage of 500ms
		t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		d, a, _, _, err := Plan(nil, nil, []string{host}, lt, t0)
		Expect(err).NotTo(HaveOccurred())
		due := t0.Add(6900 * time.Millisecond) // past two thirds of the CA's life, at .9s
		d, a, _, _, err = Plan(d, a, []string{host}, lt, due)
		Expect(err).NotTo(HaveOccurred())
		Expect(d).To(HaveKey(KeyNextCert), "the CA is due, so a new CA joins the bundle")

		d, _, _, _, err = Plan(d, a, []string{host}, lt, due.Add(100*time.Millisecond))

		Expect(err).NotTo(HaveOccurred())
		Expect(d).To(HaveKey(KeyNextCert), "100ms is less than the 500ms stage: the new CA must not be promoted yet")
	})

	var (
		lt    Lifetimes
		now   time.Time
		hosts = []string{"credential-provider-aws", host, "127.0.0.1"}
	)

	BeforeEach(func() {
		lt = Lifetimes{Cert: 30 * time.Minute, CA: 3 * time.Hour} // stage 9m
		now = time.Now().Truncate(time.Second)
	})

	plan := func(data map[string][]byte, annotations map[string]string, at time.Time) (map[string][]byte, map[string]string, bool, time.Time) {
		GinkgoHelper()
		d, a, changed, next, err := Plan(data, annotations, hosts, lt, at)
		Expect(err).NotTo(HaveOccurred())
		return d, a, changed, next
	}

	It("creates a CA and a serving certificate for every host in an empty Secret", func() {
		d, a, changed, next := plan(nil, nil, now)
		Expect(changed).To(BeTrue())
		Expect(a).To(BeEmpty())
		Expect(d).To(HaveKey(KeySigningKey))
		Expect(d).NotTo(HaveKey(KeyNextCert))
		Expect(d[KeyCA]).To(Equal(d[KeySigningCert]))
		leaf := leafOf(d)
		Expect(leaf.DNSNames).To(ConsistOf("credential-provider-aws", host))
		Expect(leaf.IPAddresses).To(HaveLen(1))
		Expect(leaf.NotAfter.Sub(now)).To(BeNumerically("~", lt.Cert, time.Second))
		Expect(trusted(d, d[KeyCA], now)).To(Succeed())
		// The next step is the serving certificate renewal at two thirds of its life.
		Expect(next).To(BeTemporally("~", leaf.NotBefore.Add((leaf.NotAfter.Sub(leaf.NotBefore))*2/3), time.Second))
	})

	It("changes nothing in a Secret it planned already", func() {
		d, a, _, next := plan(nil, nil, now)
		d2, a2, changed, next2 := plan(d, a, now.Add(time.Minute))
		Expect(changed).To(BeFalse())
		Expect(d2).To(Equal(d))
		Expect(a2).To(Equal(a))
		Expect(next2).To(Equal(next))
	})

	It("renews the serving certificate with the same CA, so no trust changes", func() {
		d, a, _, next := plan(nil, nil, now)
		d2, _, changed, _ := plan(d, a, next)
		Expect(changed).To(BeTrue())
		Expect(d2[KeyCert]).NotTo(Equal(d[KeyCert]))
		Expect(d2[KeyCA]).To(Equal(d[KeyCA]))
		Expect(trusted(d2, d[KeyCA], next)).To(Succeed())
	})

	It("reissues a serving certificate that lacks a host", func() {
		d, a, _, _ := plan(nil, nil, now)
		hosts = append(hosts, "credential-provider-aws.vela-system")
		DeferCleanup(func() { hosts = hosts[:3] })
		d2, _, changed, _ := plan(d, a, now)
		Expect(changed).To(BeTrue())
		Expect(leafOf(d2).DNSNames).To(ContainElement("credential-provider-aws.vela-system"))
		Expect(d2[KeySigningCert]).To(Equal(d[KeySigningCert]))
	})

	It("changes the CA in three steps, and every certificate served is trusted by the bundle published before it", func() {
		d, a, _, _ := plan(nil, nil, now)
		oldCA := d[KeySigningCert]
		caDue := renewAt(certsOf(oldCA)[0])
		stage := lt.Stage()
		Expect(stage).To(Equal(9 * time.Minute))

		// Step 1: the new CA joins the bundle; the serving certificate is still from the old CA.
		at := caDue
		d1, a1, changed, next := plan(d, a, at)
		Expect(changed).To(BeTrue())
		Expect(d1).To(HaveKey(KeyNextCert))
		Expect(a1).To(HaveKeyWithValue(AnnotationNext, at.Format(time.RFC3339)))
		Expect(certsOf(d1[KeyCA])).To(HaveLen(2))
		Expect(d1[KeySigningCert]).To(Equal(oldCA))
		Expect(trusted(d1, d[KeyCA], at)).To(Succeed(), "clients that still hold the old bundle trust the certificate")
		Expect(next).To(Equal(at.Add(stage)))

		// Nothing more happens within the stage.
		_, _, changed, _ = plan(d1, a1, at.Add(stage-time.Second))
		Expect(changed).To(BeFalse())

		// Step 2: the new CA signs; the old CA stays in the bundle.
		at = next
		d2, a2, changed, next := plan(d1, a1, at)
		Expect(changed).To(BeTrue())
		Expect(d2[KeySigningCert]).To(Equal(d1[KeyNextCert]))
		Expect(d2[KeyPreviousCert]).To(Equal(oldCA))
		Expect(d2).NotTo(HaveKey(KeyNextCert))
		Expect(a2).To(HaveKeyWithValue(AnnotationPrevious, at.Add(stage).Format(time.RFC3339)))
		Expect(d2[KeyCA]).To(Equal(d1[KeyCA]), "the bundle does not change in step 2, so clients do not reconnect")
		Expect(trusted(d2, d1[KeyCA], at)).To(Succeed(), "clients that hold the step-1 bundle trust the new certificate")
		Expect(trusted(d1, d2[KeyCA], at)).To(Succeed(), "pods that still serve the old certificate stay trusted")
		Expect(next).To(Equal(at.Add(stage)))

		// Step 3: the old CA leaves the bundle.
		at = next
		d3, a3, changed, _ := plan(d2, a2, at)
		Expect(changed).To(BeTrue())
		Expect(d3).NotTo(HaveKey(KeyPreviousCert))
		Expect(a3).To(BeEmpty())
		Expect(d3[KeyCA]).To(Equal(d3[KeySigningCert]))
		Expect(trusted(d3, d3[KeyCA], at)).To(Succeed())
	})

	It("starts over with a new CA when the signing key is gone, and keeps the old bundle trusted for a stage", func() {
		d, a, _, _ := plan(nil, nil, now)
		delete(d, KeySigningKey)
		d2, a2, changed, _ := plan(d, a, now)
		Expect(changed).To(BeTrue())
		Expect(d2[KeySigningCert]).NotTo(Equal(d[KeySigningCert]))
		Expect(d2[KeyPreviousCert]).To(Equal(d[KeyCA]))
		Expect(a2).To(HaveKey(AnnotationPrevious))
		Expect(trusted(d, d2[KeyCA], now)).To(Succeed(), "pods still serving the old certificate stay trusted")
	})

	It("never issues a serving certificate that outlives its CA", func() {
		lt = Lifetimes{Cert: 3 * time.Hour, CA: 3 * time.Hour}
		d, _, _, _ := plan(nil, nil, now)
		Expect(leafOf(d).NotAfter).NotTo(BeTemporally(">", certsOf(d[KeySigningCert])[0].NotAfter))
	})

	DescribeTable("refuses lifetimes that leave no room for a change",
		func(l Lifetimes, want string) {
			Expect(l.Validate()).To(MatchError(ContainSubstring(want)))
		},
		Entry("too short", Lifetimes{Cert: time.Second, CA: time.Hour}, "at least 3s"),
		Entry("certificate longer than its CA", Lifetimes{Cert: 2 * time.Hour, CA: time.Hour}, "must not be longer"),
	)

	It("uses a stage of at most 10 minutes", func() {
		Expect(DefaultLifetimes.Stage()).To(Equal(10 * time.Minute))
		Expect(Lifetimes{}.Validate()).To(Succeed())
	})
})

var _ = Describe("Manage", func() {
	const ns, name = "vela-system", "credential-provider-aws-serving-cert"
	var (
		client *fake.Clientset
		clk    *testingclock.FakeClock
		cfg    ManageConfig
	)

	BeforeEach(func() {
		client = fake.NewClientset()
		clk = testingclock.NewFakeClock(time.Now())
		cfg = ManageConfig{
			Client: client, Namespace: ns, Name: name, Hosts: []string{host},
			Lifetimes: Lifetimes{Cert: time.Hour, CA: 10 * time.Hour}, Clock: clk,
			Logger: slog.New(slog.DiscardHandler), RetryPeriod: time.Second,
		}
	})

	secret := func() *corev1.Secret {
		GinkgoHelper()
		s, err := client.CoreV1().Secrets(ns).Get(context.Background(), name, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		return s
	}

	It("fills a Secret given in advance and keeps its labels", func() {
		_, err := client.CoreV1().Secrets(ns).Create(context.Background(), &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: map[string]string{"app": "x"}},
		}, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		_, err = manageOnce(context.Background(), cfg, client.CoreV1().Secrets(ns))
		Expect(err).NotTo(HaveOccurred())
		s := secret()
		Expect(s.Labels).To(HaveKeyWithValue("app", "x"))
		Expect(trusted(s.Data, s.Data[KeyCA], clk.Now())).To(Succeed())
	})

	It("creates the Secret when it is missing", func() {
		_, err := manageOnce(context.Background(), cfg, client.CoreV1().Secrets(ns))
		Expect(err).NotTo(HaveOccurred())
		Expect(secret().Data).To(HaveKey(KeyCert))
	})

	It("says to create the Secret in advance when it may not create it", func() {
		client.PrependReactor("create", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, name, nil)
		})
		_, err := manageOnce(context.Background(), cfg, client.CoreV1().Secrets(ns))
		Expect(err).To(MatchError(ContainSubstring("create it empty in advance")))
	})

	It("does not write a Secret that needs no change", func() {
		_, err := manageOnce(context.Background(), cfg, client.CoreV1().Secrets(ns))
		Expect(err).NotTo(HaveOccurred())
		rv := secret().ResourceVersion
		_, err = manageOnce(context.Background(), cfg, client.CoreV1().Secrets(ns))
		Expect(err).NotTo(HaveOccurred())
		Expect(secret().ResourceVersion).To(Equal(rv))
	})

	It("fills an empty Secret once, whichever pod comes first, and leaves a filled one alone", func() {
		_, err := client.CoreV1().Secrets(ns).Create(context.Background(), &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		}, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		done := make(chan struct{})
		for range 3 {
			go func() {
				defer GinkgoRecover()
				Bootstrap(context.Background(), cfg)
				done <- struct{}{}
			}()
		}
		for range 3 {
			Eventually(done).WithTimeout(5 * time.Second).Should(Receive())
		}
		filled := secret()
		Expect(trusted(filled.Data, filled.Data[KeyCA], clk.Now())).To(Succeed())
		Bootstrap(context.Background(), cfg)
		Expect(secret().ResourceVersion).To(Equal(filled.ResourceVersion))
	})

	DescribeTable("repairs a Secret whose certificate clients would refuse, leader or not",
		func(data func() map[string][]byte) {
			_, err := client.CoreV1().Secrets(ns).Create(context.Background(), &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}, Data: data(),
			}, metav1.CreateOptions{})
			Expect(err).NotTo(HaveOccurred())

			Bootstrap(context.Background(), cfg)

			repaired := secret()
			Expect(trusted(repaired.Data, repaired.Data[KeyCA], clk.Now())).To(Succeed())
		},
		Entry("a tls.crt that is not a certificate", func() map[string][]byte {
			return map[string][]byte{KeyCert: []byte("not a certificate"), KeyKey: []byte("not a key")}
		}),
		Entry("a certificate from a CA the bundle does not hold", func() map[string][]byte {
			d, _, _, _, err := Plan(nil, nil, []string{host}, Lifetimes{}, clk.Now())
			Expect(err).NotTo(HaveOccurred())
			other, _, _, _, err := Plan(nil, nil, []string{host}, Lifetimes{}, clk.Now())
			Expect(err).NotTo(HaveOccurred())
			d[KeyCA] = other[KeyCA]
			return d
		}),
	)

	It("renews on time and stops when ctx ends", func() {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- Manage(ctx, cfg) }()
		Eventually(func() []byte {
			s, err := client.CoreV1().Secrets(ns).Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				return nil
			}
			return s.Data[KeyCert]
		}).ShouldNot(BeEmpty())
		first := secret().Data[KeyCert]
		// Past two thirds of the hour; Manage looks at least every minute.
		Eventually(func() []byte {
			clk.Step(time.Minute)
			return secret().Data[KeyCert]
		}).WithTimeout(5 * time.Second).ShouldNot(Equal(first))
		cancel()
		Eventually(done).Should(Receive(BeNil()))
	})
})
