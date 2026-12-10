package servingcert

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"log/slog"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
)

// errNoCertificate is what GetCertificate returns before the Secret holds a certificate.
var errNoCertificate = errors.New("no serving certificate loaded yet")

type fromSecret struct {
	client          kubernetes.Interface
	namespace, name string
	logger          *slog.Logger

	mu   sync.RWMutex
	cert *tls.Certificate
	ca   []byte
	raw  [2][]byte // the tls.crt and tls.key loaded last
}

// NewFromSecret returns a Source that serves the certificate in the Secret namespace/name
// (keys tls.crt, tls.key and ca.crt) and reloads it whenever the Secret changes. It watches
// that one Secret, so it needs get, list and watch on it only. Until the Secret holds a
// certificate, GetCertificate fails and Ready is false.
func NewFromSecret(client kubernetes.Interface, namespace, name string, logger *slog.Logger) Source {
	if logger == nil {
		logger = slog.Default()
	}
	return &fromSecret{client: client, namespace: namespace, name: name, logger: logger}
}

func (s *fromSecret) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.cert == nil {
		return nil, errNoCertificate
	}
	return s.cert, nil
}

func (s *fromSecret) CAPEM() []byte {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.ca
}

func (s *fromSecret) Ready() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cert != nil && len(s.ca) > 0
}

// load takes the certificate and the bundle from the Secret. A Secret without a valid pair
// keeps the certificate loaded last: an emptied Secret must not stop a pod that serves.
func (s *fromSecret) load(secret *corev1.Secret, onChange func()) {
	if secret.Namespace != s.namespace || secret.Name != s.name {
		return
	}
	certPEM, keyPEM, ca := secret.Data[KeyCert], secret.Data[KeyKey], secret.Data[KeyCA]
	s.mu.RLock()
	same := bytes.Equal(certPEM, s.raw[0]) && bytes.Equal(keyPEM, s.raw[1]) && bytes.Equal(ca, s.ca)
	s.mu.RUnlock()
	if same {
		return
	}
	pair, err := usableSet(certPEM, keyPEM, ca, time.Now())
	if err != nil {
		if len(certPEM)+len(keyPEM) > 0 {
			s.logger.Warn("the serving certificate Secret holds no usable certificate; keeping the one loaded", "secret", s.namespace+"/"+s.name, "error", err)
		}
		return
	}
	s.mu.Lock()
	s.cert, s.ca, s.raw = pair, ca, [2][]byte{certPEM, keyPEM}
	s.mu.Unlock()
	s.logger.Info("loaded the serving certificate", "secret", s.namespace+"/"+s.name, "not_after", pair.Leaf.NotAfter.UTC().Format(time.RFC3339))
	onChange()
}

// Run watches the Secret until ctx ends.
func (s *fromSecret) Run(ctx context.Context, onChange func()) error {
	factory := informers.NewSharedInformerFactoryWithOptions(s.client, 0,
		informers.WithNamespace(s.namespace),
		informers.WithTweakListOptions(func(o *metav1.ListOptions) {
			o.FieldSelector = fields.OneTermEqualSelector("metadata.name", s.name).String()
		}))
	informer := factory.Core().V1().Secrets().Informer()
	handle := func(obj any) {
		if secret, ok := obj.(*corev1.Secret); ok {
			s.load(secret, onChange)
		}
	}
	if _, err := informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    handle,
		UpdateFunc: func(_, obj any) { handle(obj) },
	}); err != nil {
		return err
	}
	factory.Start(ctx.Done())
	<-ctx.Done()
	factory.Shutdown()
	return nil
}

// maxClockSkew is how far a pod's clock may run behind the leader that issued the Secret: a certificate or CA that
// becomes valid within it counts as valid now. An expired one never does.
const maxClockSkew = 5 * time.Minute

// usableSet returns the pair when it is a valid certificate and key for TLS servers, the certificate is valid
// now (or becomes valid within maxClockSkew), and a CA of the bundle that is valid then signed it. Anything else
// would be served to clients that trust only the bundle and refuse it.
func usableSet(certPEM, keyPEM, bundle []byte, now time.Time) (*tls.Certificate, error) {
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, err
	}
	intermediates := x509.NewCertPool()
	for _, c := range pair.Certificate[1:] {
		if ic, err := x509.ParseCertificate(c); err == nil {
			intermediates.AddCert(ic)
		}
	}
	// Checked at now and, for a pod whose clock runs behind the issuer, at now+maxClockSkew. The leaf and the
	// CAs are backdated by at most a minute, so a larger skew would otherwise refuse a fresh set.
	for _, at := range []time.Time{now, now.Add(maxClockSkew)} {
		if !at.Before(pair.Leaf.NotAfter) { // expired then; an expired leaf is never accepted
			continue
		}
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM(validCerts(bundle, at)) {
			err = errors.New("ca.crt holds no CA that is valid now")
			continue
		}
		if _, err = pair.Leaf.Verify(x509.VerifyOptions{
			Roots: roots, Intermediates: intermediates, CurrentTime: at, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		}); err == nil {
			return &pair, nil
		}
	}
	if err == nil {
		err = errors.New("the serving certificate has expired")
	}
	return nil, err
}
