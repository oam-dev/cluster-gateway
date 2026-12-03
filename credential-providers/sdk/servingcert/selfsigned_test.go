package servingcert

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/tls"
	"crypto/x509"
	"net"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const host = "credential-provider-aws.vela-system.svc"

var _ = Describe("NewSelfSigned", func() {
	var (
		src   Source
		start time.Time
	)

	BeforeEach(func() {
		start = time.Now()
		var err error
		src, err = NewSelfSigned([]string{host, "127.0.0.1"})
		Expect(err).NotTo(HaveOccurred())
	})

	leaf := func() *x509.Certificate {
		cert, err := src.GetCertificate(&tls.ClientHelloInfo{})
		Expect(err).NotTo(HaveOccurred())
		parsed, err := x509.ParseCertificate(cert.Certificate[0])
		Expect(err).NotTo(HaveOccurred())
		return parsed
	}

	It("is verified by a client trusting CAPEM for the host", func() {
		_, err := handshake(src, src.CAPEM(), host)
		Expect(err).NotTo(HaveOccurred())
	})

	It("is rejected by a client with an empty root pool", func() {
		_, err := handshake(src, nil, host)
		Expect(err).To(HaveOccurred())
	})

	It("is rejected for another host name", func() {
		_, err := handshake(src, src.CAPEM(), "other.vela-system.svc")
		Expect(err).To(HaveOccurred())
	})

	It("generates a different CA on every call", func() {
		other, err := NewSelfSigned([]string{host})
		Expect(err).NotTo(HaveOccurred())
		Expect(other.CAPEM()).NotTo(Equal(src.CAPEM()))
	})

	It("issues an ECDSA P-256 server leaf valid for about ten years", func() {
		l := leaf()
		key, ok := l.PublicKey.(*ecdsa.PublicKey)
		Expect(ok).To(BeTrue())
		Expect(key.Curve).To(Equal(elliptic.P256()))
		// Certificate times have one-second precision.
		Expect(l.NotBefore).To(BeTemporally(">=", start.Add(-time.Minute).Truncate(time.Second)))
		Expect(l.NotAfter).To(BeTemporally(">=", start.AddDate(9, 0, 0)))
		Expect(l.ExtKeyUsage).To(ContainElement(x509.ExtKeyUsageServerAuth))
	})

	It("puts an IP host in the IP SANs", func() {
		l := leaf()
		Expect(l.IPAddresses).To(HaveLen(1))
		Expect(l.IPAddresses[0].Equal(net.ParseIP("127.0.0.1"))).To(BeTrue())
		Expect(l.DNSNames).To(ConsistOf(host))
	})
})
