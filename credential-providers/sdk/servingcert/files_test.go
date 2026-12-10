package servingcert

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"log/slog"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

type pemSet struct{ cert, key, ca []byte }

// newPEMSet issues a CA and a leaf for host, as cert-manager would write them.
func newPEMSet() pemSet {
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	Expect(err).NotTo(HaveOccurred())
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: "test-ca"},
		NotBefore:             time.Now().Add(-time.Minute),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	Expect(err).NotTo(HaveOccurred())
	caCert, err := x509.ParseCertificate(caDER)
	Expect(err).NotTo(HaveOccurred())

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	Expect(err).NotTo(HaveOccurred())
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: host},
		DNSNames:     []string{host},
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &key.PublicKey, caKey)
	Expect(err).NotTo(HaveOccurred())
	keyDER, err := x509.MarshalECPrivateKey(key)
	Expect(err).NotTo(HaveOccurred())
	return pemSet{
		cert: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}),
		key:  pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}),
		ca:   pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}),
	}
}

// syncBuffer is a bytes.Buffer safe to write from Run's goroutine while a spec reads it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func leafDER(set pemSet) []byte {
	block, _ := pem.Decode(set.cert)
	return block.Bytes
}

var _ = Describe("NewFromFiles", func() {
	const poll = 20 * time.Millisecond
	var (
		dir                       string
		certFile, keyFile, caFile string
		version                   int
	)

	// publish writes set into a fresh directory and atomically repoints the
	// "current" symlink at it, as a Kubernetes Secret volume does.
	publish := func(set pemSet) {
		version++
		data := filepath.Join(dir, fmt.Sprintf("v%d", version))
		Expect(os.Mkdir(data, 0o700)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(data, "tls.crt"), set.cert, 0o600)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(data, "tls.key"), set.key, 0o600)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(data, "ca.crt"), set.ca, 0o600)).To(Succeed())
		tmp := filepath.Join(dir, "current.tmp")
		Expect(os.Symlink(data, tmp)).To(Succeed())
		Expect(os.Rename(tmp, filepath.Join(dir, "current"))).To(Succeed())
	}

	BeforeEach(func() {
		dir = GinkgoT().TempDir()
		version = 0
		certFile = filepath.Join(dir, "current", "tls.crt")
		keyFile = filepath.Join(dir, "current", "tls.key")
		caFile = filepath.Join(dir, "current", "ca.crt")
	})

	It("serves the certificate from disk and returns the CA file bytes", func() {
		set := newPEMSet()
		publish(set)
		src, err := NewFromFiles(certFile, keyFile, caFile, poll, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(src.CAPEM()).To(Equal(set.ca))
		leaf, err := handshake(src, src.CAPEM(), host)
		Expect(err).NotTo(HaveOccurred())
		Expect(leaf.Raw).To(Equal(leafDER(set)))
	})

	Context("when running", func() {
		var (
			src     Source
			first   pemSet
			changes atomic.Int32
			cancel  context.CancelFunc
			done    chan error
		)

		BeforeEach(func() {
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(GinkgoWriter, nil)))
			DeferCleanup(func() { slog.SetDefault(prev) })
			first = newPEMSet()
			publish(first)
			var err error
			src, err = NewFromFiles(certFile, keyFile, caFile, poll, nil)
			Expect(err).NotTo(HaveOccurred())
			changes.Store(0)
			var ctx context.Context
			ctx, cancel = context.WithCancel(context.Background())
			done = make(chan error, 1)
			go func() { done <- src.Run(ctx, func() { changes.Add(1) }) }()
		})

		AfterEach(func() {
			cancel()
			Eventually(done).Should(Receive(BeNil()))
		})

		It("reloads replaced files and calls onChange once", func() {
			second := newPEMSet()
			publish(second)
			Eventually(changes.Load, 2*poll, poll/4).Should(BeEquivalentTo(1))
			Consistently(changes.Load, 5*poll, poll).Should(BeEquivalentTo(1))
			Expect(src.CAPEM()).To(Equal(second.ca))
			leaf, err := handshake(src, src.CAPEM(), host)
			Expect(err).NotTo(HaveOccurred())
			Expect(leaf.Raw).To(Equal(leafDER(second)))
		})

		It("keeps the previous set when the new CA does not sign the new certificate", func() {
			mixed := newPEMSet()
			mixed.ca = first.ca
			publish(mixed)
			Consistently(changes.Load, 5*poll, poll).Should(BeEquivalentTo(0))
			leaf, err := handshake(src, src.CAPEM(), host)
			Expect(err).NotTo(HaveOccurred())
			Expect(leaf.Raw).To(Equal(leafDER(first)))
		})

		It("keeps the previous certificate when the replacement is bad", func() {
			bad := newPEMSet()
			bad.key = newPEMSet().key
			publish(bad)
			Consistently(changes.Load, 5*poll, poll).Should(BeEquivalentTo(0))
			Expect(src.CAPEM()).To(Equal(first.ca))
			leaf, err := handshake(src, src.CAPEM(), host)
			Expect(err).NotTo(HaveOccurred())
			Expect(leaf.Raw).To(Equal(leafDER(first)))
		})

		It("warns once about a persistently bad replacement without key material", func() {
			var buf syncBuffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
			DeferCleanup(func() { slog.SetDefault(prev) })

			bad := newPEMSet()
			bad.key = newPEMSet().key
			publish(bad)
			Eventually(buf.String, 2*poll, poll/4).Should(ContainSubstring("serving certificate reload failed"))
			Consistently(func() int {
				return strings.Count(buf.String(), "serving certificate reload failed")
			}, 5*poll, poll).Should(Equal(1))
			Expect(buf.String()).NotTo(ContainSubstring("PRIVATE KEY"))
			Expect(buf.String()).NotTo(ContainSubstring(string(bad.key)))
		})

		Context("with the warnings captured", func() {
			var buf *syncBuffer
			warnings := func() int { return strings.Count(buf.String(), "serving certificate reload failed") }

			BeforeEach(func() {
				buf = &syncBuffer{}
				prev := slog.Default()
				slog.SetDefault(slog.New(slog.NewTextHandler(buf, nil)))
				DeferCleanup(func() { slog.SetDefault(prev) })
			})

			It("warns once when a file cannot be read", func() {
				Expect(os.Remove(certFile)).To(Succeed())
				Eventually(warnings, 2*poll, poll/4).Should(Equal(1))
				Consistently(warnings, 5*poll, poll).Should(Equal(1))
			})

			It("warns again when a bad set returns after a good reload", func() {
				bad := newPEMSet()
				bad.key = newPEMSet().key
				publish(bad)
				Eventually(warnings, 2*poll, poll/4).Should(Equal(1))
				publish(newPEMSet())
				Eventually(changes.Load, 2*poll, poll/4).Should(BeEquivalentTo(1))
				publish(bad)
				Eventually(warnings, 2*poll, poll/4).Should(Equal(2))
				Consistently(warnings, 5*poll, poll).Should(Equal(2))
			})
		})
	})

	It("fails when a file is missing", func() {
		publish(newPEMSet())
		_, err := NewFromFiles(certFile, keyFile, filepath.Join(dir, "missing.crt"), poll, nil)
		Expect(err).To(HaveOccurred())
	})

	It("fails when the CA does not sign the certificate", func() {
		set := newPEMSet()
		set.ca = newPEMSet().ca
		publish(set)
		_, err := NewFromFiles(certFile, keyFile, caFile, poll, nil)
		Expect(err).To(MatchError(ContainSubstring("not signed by the CA")))
	})

	It("loads a certificate whose CA was renewed with the same key after it was issued", func() {
		caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		Expect(err).NotTo(HaveOccurred())
		ca := func(notBefore time.Time) (*x509.Certificate, []byte) {
			tmpl := &x509.Certificate{
				SerialNumber:          big.NewInt(notBefore.UnixNano()),
				Subject:               pkix.Name{CommonName: "test-ca"},
				NotBefore:             notBefore,
				NotAfter:              time.Now().Add(time.Hour),
				IsCA:                  true,
				BasicConstraintsValid: true,
				KeyUsage:              x509.KeyUsageCertSign,
			}
			der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &caKey.PublicKey, caKey)
			Expect(err).NotTo(HaveOccurred())
			c, err := x509.ParseCertificate(der)
			Expect(err).NotTo(HaveOccurred())
			return c, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
		}
		original, _ := ca(time.Now().Add(-time.Hour))
		_, renewedPEM := ca(time.Now().Add(-10 * time.Minute))

		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		Expect(err).NotTo(HaveOccurred())
		leafDER, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
			SerialNumber: big.NewInt(time.Now().UnixNano()),
			Subject:      pkix.Name{CommonName: host},
			DNSNames:     []string{host},
			NotBefore:    time.Now().Add(-50 * time.Minute),
			NotAfter:     time.Now().Add(time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		}, original, &key.PublicKey, caKey)
		Expect(err).NotTo(HaveOccurred())
		keyDER, err := x509.MarshalECPrivateKey(key)
		Expect(err).NotTo(HaveOccurred())
		publish(pemSet{
			cert: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}),
			key:  pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}),
			ca:   renewedPEM,
		})

		_, err = NewFromFiles(certFile, keyFile, caFile, poll, nil)
		Expect(err).NotTo(HaveOccurred())
	})

	It("logs reload failures to the logger it was given", func() {
		publish(newPEMSet())
		var buf syncBuffer
		src, err := NewFromFiles(certFile, keyFile, caFile, poll, slog.New(slog.NewTextHandler(&buf, nil)))
		Expect(err).NotTo(HaveOccurred())
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- src.Run(ctx, func() {}) }()
		DeferCleanup(func() {
			cancel()
			Eventually(done).Should(Receive(BeNil()))
		})
		Expect(os.Remove(certFile)).To(Succeed())
		Eventually(buf.String, 2*poll, poll/4).Should(ContainSubstring("serving certificate reload failed"))
	})

	It("fails when the key does not match the certificate", func() {
		set := newPEMSet()
		set.key = newPEMSet().key
		publish(set)
		_, err := NewFromFiles(certFile, keyFile, caFile, poll, nil)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).NotTo(ContainSubstring("PRIVATE KEY"))
	})
})
