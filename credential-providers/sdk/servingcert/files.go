package servingcert

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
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

	mu   sync.RWMutex
	sums [3][sha256.Size]byte
	cert *tls.Certificate
	ca   []byte
}

// NewFromFiles loads a PEM certificate, key and CA (for example from cert-manager)
// and, while Run is active, reloads them every pollInterval when their content changes.
func NewFromFiles(certFile, keyFile, caFile string, pollInterval time.Duration) (Source, error) {
	if pollInterval <= 0 {
		pollInterval = DefaultPollInterval
	}
	s := &fromFiles{certFile: certFile, keyFile: keyFile, caFile: caFile, interval: pollInterval}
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
	if !x509.NewCertPool().AppendCertsFromPEM(data[2]) {
		return sums, false, errors.New("no CA certificate in " + s.caFile)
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
				slog.Warn("serving certificate reload failed", "error", err)
			}
		}
	}
}
