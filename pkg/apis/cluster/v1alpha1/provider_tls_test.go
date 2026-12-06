/*
Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package v1alpha1

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"math/big"
	"net"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// issued is a certificate and its key.
type issued struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

// issue signs tmpl with parent, or by itself when parent is nil. A zero validity becomes the last and the next hour.
func issue(tmpl *x509.Certificate, parent *issued) issued {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	Expect(err).NotTo(HaveOccurred())
	tmpl.SerialNumber = big.NewInt(time.Now().UnixNano())
	if tmpl.NotBefore.IsZero() {
		tmpl.NotBefore = time.Now().Add(-time.Hour)
	}
	if tmpl.NotAfter.IsZero() {
		tmpl.NotAfter = time.Now().Add(time.Hour)
	}
	signer, signerKey := tmpl, key
	if parent != nil {
		signer, signerKey = parent.cert, parent.key
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, signer, &key.PublicKey, signerKey)
	Expect(err).NotTo(HaveOccurred())
	cert, err := x509.ParseCertificate(der)
	Expect(err).NotTo(HaveOccurred())
	return issued{cert: cert, key: key}
}

func caTemplate(name string) *x509.Certificate {
	return &x509.Certificate{Subject: pkix.Name{CommonName: name}, IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
}

func leafTemplate(dns ...string) *x509.Certificate {
	return &x509.Certificate{Subject: pkix.Name{CommonName: "spoke"}, DNSNames: dns,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
}

// handshake runs a TLS handshake over loopback of a client with config against a server presenting chain, the leaf
// first, and returns the client's error.
func handshake(config *tls.Config, chain []issued, version uint16) error {
	serving := tls.Certificate{PrivateKey: chain[0].key}
	for _, c := range chain {
		serving.Certificate = append(serving.Certificate, c.cert.Raw)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	Expect(err).NotTo(HaveOccurred())
	defer l.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := l.Accept()
		if err != nil {
			return
		}
		s := tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{serving}, MinVersion: version, MaxVersion: version})
		_ = s.Handshake()
		_ = s.Close()
	}()
	client, err := net.Dial("tcp", l.Addr().String())
	Expect(err).NotTo(HaveOccurred())
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c := tls.Client(client, config)
	err = c.HandshakeContext(ctx)
	_ = c.Close()
	<-done
	return err
}

var _ = Describe("recordingTLS", func() {
	DescribeTable("returns a config it cannot check exactly as crypto/tls does unchanged",
		func(config *tls.Config, host string) {
			var failed error
			Expect(recordingTLS(config, host, &failed)).To(BeIdenticalTo(config))
		},
		Entry("nil", nil, "spoke.test"),
		Entry("already insecure", &tls.Config{InsecureSkipVerify: true}, "spoke.test"),
		Entry("no server name and no host", &tls.Config{RootCAs: x509.NewCertPool()}, ""),
	)

	It("does not accept a certificate for any name when there is no name to check", func() {
		root := issue(caTemplate("root"), nil)
		roots := x509.NewCertPool()
		roots.AddCert(root.cert)
		var failed error

		err := handshake(recordingTLS(&tls.Config{RootCAs: roots}, "", &failed), []issued{issue(leafTemplate("x.test"), &root)}, tls.VersionTLS13)

		Expect(err).To(MatchError(ContainSubstring("ServerName")))
	})

	It("checks the configured server name, not the host", func() {
		root := issue(caTemplate("root"), nil)
		roots := x509.NewCertPool()
		roots.AddCert(root.cert)
		var failed error

		accepted := handshake(recordingTLS(&tls.Config{RootCAs: roots, ServerName: "spoke.test"}, "other.test", &failed),
			[]issued{issue(leafTemplate("spoke.test"), &root)}, tls.VersionTLS13)
		refused := handshake(recordingTLS(&tls.Config{RootCAs: roots, ServerName: "spoke.test"}, "other.test", &failed),
			[]issued{issue(leafTemplate("other.test"), &root)}, tls.VersionTLS13)

		Expect(accepted).NotTo(HaveOccurred())
		var verification *tls.CertificateVerificationError
		Expect(errors.As(refused, &verification)).To(BeTrue(), "%v", refused)
		Expect(errors.As(failed, &verification)).To(BeTrue(), "%v", failed)
	})

	// Every case is checked against crypto/tls itself, the oracle, on both TLS versions.
	DescribeTable("decides as crypto/tls does and records every refusal as a certificate verification error",
		func(build func(root issued) (chain []issued, name string), accepted bool) {
			root := issue(caTemplate("root"), nil)
			roots := x509.NewCertPool()
			roots.AddCert(root.cert)
			chain, name := build(root)

			for _, version := range []uint16{tls.VersionTLS12, tls.VersionTLS13} {
				oracle := handshake(&tls.Config{RootCAs: roots, ServerName: name, MinVersion: version, MaxVersion: version}, chain, version)
				Expect(oracle == nil).To(Equal(accepted), "crypto/tls on version %x: %v", version, oracle)

				var failed error
				err := handshake(recordingTLS(&tls.Config{RootCAs: roots, MinVersion: version, MaxVersion: version}, name, &failed), chain, version)

				Expect(err == nil).To(Equal(accepted), "recordingTLS on version %x: %v", version, err)
				if accepted {
					Expect(failed).NotTo(HaveOccurred())
					continue
				}
				var verification *tls.CertificateVerificationError
				Expect(errors.As(failed, &verification)).To(BeTrue(), "recorded on version %x: %v", version, failed)
				Expect(errors.As(err, &verification)).To(BeTrue(), "returned on version %x: %v", version, err)
			}
		},
		Entry("a valid certificate", func(root issued) ([]issued, string) {
			return []issued{issue(leafTemplate("spoke.test"), &root)}, "spoke.test"
		}, true),
		Entry("an unknown authority", func(issued) ([]issued, string) {
			other := issue(caTemplate("other"), nil)
			return []issued{issue(leafTemplate("spoke.test"), &other)}, "spoke.test"
		}, false),
		Entry("another host name", func(root issued) ([]issued, string) {
			return []issued{issue(leafTemplate("other.test"), &root)}, "spoke.test"
		}, false),
		Entry("an expired certificate", func(root issued) ([]issued, string) {
			t := leafTemplate("spoke.test")
			t.NotBefore, t.NotAfter = time.Now().Add(-2*time.Hour), time.Now().Add(-time.Hour)
			return []issued{issue(t, &root)}, "spoke.test"
		}, false),
		Entry("a certificate not valid yet", func(root issued) ([]issued, string) {
			t := leafTemplate("spoke.test")
			t.NotBefore, t.NotAfter = time.Now().Add(time.Hour), time.Now().Add(2*time.Hour)
			return []issued{issue(t, &root)}, "spoke.test"
		}, false),
		Entry("a certificate without the server-auth key usage", func(root issued) ([]issued, string) {
			t := leafTemplate("spoke.test")
			t.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
			return []issued{issue(t, &root)}, "spoke.test"
		}, false),
		Entry("a chain through an intermediate the spoke sends", func(root issued) ([]issued, string) {
			inter := issue(caTemplate("intermediate"), &root)
			return []issued{issue(leafTemplate("spoke.test"), &inter), inter}, "spoke.test"
		}, true),
		Entry("a chain through an intermediate the spoke does not send", func(root issued) ([]issued, string) {
			inter := issue(caTemplate("intermediate"), &root)
			return []issued{issue(leafTemplate("spoke.test"), &inter)}, "spoke.test"
		}, false),
		Entry("a name the intermediate's name constraints exclude", func(root issued) ([]issued, string) {
			t := caTemplate("intermediate")
			t.PermittedDNSDomains = []string{"allowed.test"}
			inter := issue(t, &root)
			return []issued{issue(leafTemplate("spoke.test"), &inter), inter}, "spoke.test"
		}, false),
		Entry("an issuer that is not a CA", func(root issued) ([]issued, string) {
			t := caTemplate("intermediate")
			t.IsCA = false
			inter := issue(t, &root)
			return []issued{issue(leafTemplate("spoke.test"), &inter), inter}, "spoke.test"
		}, false),
		Entry("an IP SAN that matches", func(root issued) ([]issued, string) {
			t := leafTemplate()
			t.IPAddresses = []net.IP{net.ParseIP("10.0.0.5")}
			return []issued{issue(t, &root)}, "10.0.0.5"
		}, true),
		Entry("an IP SAN that does not match", func(root issued) ([]issued, string) {
			t := leafTemplate()
			t.IPAddresses = []net.IP{net.ParseIP("10.0.0.6")}
			return []issued{issue(t, &root)}, "10.0.0.5"
		}, false),
		Entry("an IP host and a DNS SAN only", func(root issued) ([]issued, string) {
			return []issued{issue(leafTemplate("spoke.test"), &root)}, "10.0.0.5"
		}, false),
		Entry("a common name without a SAN", func(root issued) ([]issued, string) {
			t := leafTemplate()
			t.Subject.CommonName = "spoke.test"
			return []issued{issue(t, &root)}, "spoke.test"
		}, false),
	)
})
