package servingcert

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"log/slog"
	"math/big"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

var _ = Describe("NewFromSecret", func() {
	const ns, name = "vela-system", "credential-provider-aws-serving-cert"
	var (
		client  *fake.Clientset
		src     Source
		changes atomic.Int32
	)

	planned := func(at time.Time) map[string][]byte {
		GinkgoHelper()
		d, _, _, _, err := Plan(nil, nil, []string{host}, Lifetimes{}, at)
		Expect(err).NotTo(HaveOccurred())
		return d
	}
	write := func(data map[string][]byte) {
		GinkgoHelper()
		s, err := client.CoreV1().Secrets(ns).Get(context.Background(), name, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		s.Data = data
		_, err = client.CoreV1().Secrets(ns).Update(context.Background(), s, metav1.UpdateOptions{})
		Expect(err).NotTo(HaveOccurred())
	}

	BeforeEach(func() {
		client = fake.NewClientset(
			&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}},
			&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: ns}, Data: planned(time.Now())},
		)
		changes.Store(0)
		src = NewFromSecret(client, ns, name, slog.New(slog.DiscardHandler))
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- src.Run(ctx, func() { changes.Add(1) }) }()
		DeferCleanup(func() {
			cancel()
			Eventually(done).Should(Receive(BeNil()))
		})
	})

	It("is not ready and refuses handshakes while the Secret is empty, and ignores other Secrets", func() {
		Consistently(src.Ready, 300*time.Millisecond).Should(BeFalse())
		_, err := src.GetCertificate(nil)
		Expect(err).To(MatchError(errNoCertificate))
		Expect(changes.Load()).To(BeZero())
	})

	It("loads the certificate once the Secret holds one, and serves it", func() {
		data := planned(time.Now())
		write(data)
		Eventually(src.Ready).Should(BeTrue())
		Expect(src.CAPEM()).To(Equal(data[KeyCA]))
		leaf, err := handshake(src, src.CAPEM(), host)
		Expect(err).NotTo(HaveOccurred())
		Expect(leaf.Raw).To(Equal(leafOf(data).Raw))
		Expect(changes.Load()).To(BeEquivalentTo(1))
	})

	It("reloads a new certificate without a restart", func() {
		write(planned(time.Now()))
		Eventually(src.Ready).Should(BeTrue())
		next := planned(time.Now())
		write(next)
		Eventually(src.CAPEM).Should(Equal(next[KeyCA]))
		leaf, err := handshake(src, next[KeyCA], host)
		Expect(err).NotTo(HaveOccurred())
		Expect(leaf.Raw).To(Equal(leafOf(next).Raw))
		Expect(changes.Load()).To(BeEquivalentTo(2))
	})

	DescribeTable("does not load a set clients would refuse",
		func(data func() map[string][]byte) {
			write(data())
			Consistently(src.Ready, 300*time.Millisecond).Should(BeFalse())
			Expect(changes.Load()).To(BeZero())
		},
		Entry("a certificate the bundle does not sign", func() map[string][]byte {
			d := planned(time.Now())
			d[KeyCA] = planned(time.Now())[KeyCA]
			return d
		}),
		Entry("an expired certificate", func() map[string][]byte {
			return planned(time.Now().Add(-2 * 365 * 24 * time.Hour))
		}),
		Entry("a set issued by a leader whose clock runs 10 minutes ahead", func() map[string][]byte {
			return planned(time.Now().Add(10 * time.Minute))
		}),
		Entry("a certificate for TLS clients only", func() map[string][]byte {
			d := planned(time.Now())
			ca, caKey, err := parseCA(d[KeySigningCert], d[KeySigningKey])
			Expect(err).NotTo(HaveOccurred())
			key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			Expect(err).NotTo(HaveOccurred())
			der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
				SerialNumber: big.NewInt(time.Now().UnixNano()),
				Subject:      pkix.Name{CommonName: host},
				DNSNames:     []string{host},
				NotBefore:    time.Now().Add(-time.Minute),
				NotAfter:     time.Now().Add(time.Hour),
				KeyUsage:     x509.KeyUsageDigitalSignature,
				ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
			}, ca, &key.PublicKey, caKey)
			Expect(err).NotTo(HaveOccurred())
			keyDER, err := x509.MarshalECPrivateKey(key)
			Expect(err).NotTo(HaveOccurred())
			d[KeyCert] = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
			d[KeyKey] = pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
			return d
		}),
	)

	It("loads a set issued by a leader whose clock runs 3 minutes ahead", func() {
		data := planned(time.Now().Add(3 * time.Minute))
		write(data)
		Eventually(src.Ready).Should(BeTrue())
		Expect(src.CAPEM()).To(Equal(data[KeyCA]))
	})

	It("keeps the certificate it has when the Secret is emptied", func() {
		data := planned(time.Now())
		write(data)
		Eventually(src.Ready).Should(BeTrue())
		write(nil)
		Consistently(src.CAPEM, 300*time.Millisecond).Should(Equal(data[KeyCA]))
		Expect(src.Ready()).To(BeTrue())
	})
})
