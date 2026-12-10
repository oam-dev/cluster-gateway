package servingcert

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"
)

type fromFiles struct {
	certFile, keyFile, caFile string
	interval                  time.Duration
	logger                    *slog.Logger // nil: slog.Default() at the time of the warning

	mu   sync.RWMutex
	sums [3][sha256.Size]byte
	cert *tls.Certificate
	ca   []byte
}

// NewFromFiles loads a PEM certificate, key and CA (for example from cert-manager)
// and, while Run is active, reloads them every pollInterval when their content changes.
// Reload failures are logged to logger, or to slog.Default() when logger is nil.
func NewFromFiles(certFile, keyFile, caFile string, pollInterval time.Duration, logger *slog.Logger) (Source, error) {
	if pollInterval <= 0 {
		pollInterval = DefaultPollInterval
	}
	s := &fromFiles{certFile: certFile, keyFile: keyFile, caFile: caFile, interval: pollInterval, logger: logger}
	if _, _, err := s.load(); err != nil {
		return nil, err
	}
	return s, nil
}

// load reads the three files and swaps them in if they changed and form a valid set.
// A failed load keeps the previous certificate. It returns the hashes of what it read.
func (s *fromFiles) load() ([3][sha256.Size]byte, bool, error) {
	var data [3][]byte
	var sums [3][sha256.Size]byte
	for i, f := range []string{s.certFile, s.keyFile, s.caFile} {
		b, err := os.ReadFile(f)
		if err != nil {
			return sums, false, fmt.Errorf("read serving certificate file: %w", err)
		}
		data[i], sums[i] = b, sha256.Sum256(b)
	}
	s.mu.RLock()
	unchanged := sums == s.sums
	s.mu.RUnlock()
	if unchanged {
		return sums, false, nil
	}
	cert, err := tls.X509KeyPair(data[0], data[1])
	if err != nil {
		return sums, false, fmt.Errorf("load serving certificate %s: %w", s.certFile, err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(data[2]) {
		return sums, false, errors.New("no CA certificate in " + s.caFile)
	}
	// Clients trust only this CA, so a set whose CA does not sign the certificate (a half-done
	// rotation, or files from different generations) would break every dial: keep the previous set.
	if err := verifyChain(cert, roots, notBefores(data[2])); err != nil {
		return sums, false, fmt.Errorf("serving certificate %s is not signed by the CA in %s: %w", s.certFile, s.caFile, err)
	}
	s.mu.Lock()
	s.sums, s.cert, s.ca = sums, &cert, data[2]
	s.mu.Unlock()
	return sums, true, nil
}

func (s *fromFiles) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cert, nil
}

// Ready is true: NewFromFiles fails unless the files hold a certificate.
func (s *fromFiles) Ready() bool { return true }

func (s *fromFiles) CAPEM() []byte {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.ca
}

func (s *fromFiles) Run(ctx context.Context, onChange func()) error {
	t := time.NewTicker(s.interval)
	defer t.Stop()
	// lastWarned is the failure last warned about: the content read plus the error text, which
	// tells read failures apart when there is no content hash. A good load resets it.
	lastWarned := ""
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			// A bad or partial set on disk is retried on the next tick; warn once per failure.
			sums, changed, err := s.load()
			if err == nil {
				lastWarned = ""
				if changed {
					onChange()
				}
				continue
			}
			if failure := fmt.Sprintf("%x %s", sums, err); failure != lastWarned {
				lastWarned = failure
				logger := s.logger
				if logger == nil {
					logger = slog.Default()
				}
				logger.Warn("serving certificate reload failed", "error", err)
			}
		}
	}
}

// verifyChain checks that the leaf of cert chains to roots, using the rest of cert as
// intermediates. Only the signatures decide: expiry is cert-manager's concern, not a reason to
// refuse a reload. The chain is checked at the leaf's NotBefore and, failing that, at the NotBefore
// of each intermediate and CA (caTimes), so a CA renewed with the same key after the leaf was
// issued still loads.
func verifyChain(cert tls.Certificate, roots *x509.CertPool, caTimes []time.Time) error {
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		return err
	}
	intermediates := x509.NewCertPool()
	times := append([]time.Time{leaf.NotBefore}, caTimes...)
	for _, der := range cert.Certificate[1:] {
		c, err := x509.ParseCertificate(der)
		if err != nil {
			return err
		}
		intermediates.AddCert(c)
		times = append(times, c.NotBefore)
	}
	for _, at := range times {
		if _, err = leaf.Verify(x509.VerifyOptions{
			Roots:         roots,
			Intermediates: intermediates,
			CurrentTime:   at,
			KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageAny},
		}); err == nil {
			return nil
		}
	}
	return err
}

// notBefores returns the NotBefore of every certificate in a PEM bundle; blocks that do not
// parse are skipped, since AppendCertsFromPEM skips them too.
func notBefores(bundle []byte) []time.Time {
	var out []time.Time
	for {
		var block *pem.Block
		block, bundle = pem.Decode(bundle)
		if block == nil {
			return out
		}
		if c, err := x509.ParseCertificate(block.Bytes); err == nil && block.Type == "CERTIFICATE" {
			out = append(out, c.NotBefore)
		}
	}
}
