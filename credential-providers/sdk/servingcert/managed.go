package servingcert

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math/big"
	"net"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/clock"
)

// Keys of a managed serving certificate Secret. KeyCert, KeyKey and KeyCA have the names
// cert-manager uses, so the Secret can also be mounted like a tls.secretName Secret.
const (
	KeyCert = "tls.crt" // the serving certificate, signed by the signing CA
	KeyKey  = "tls.key"
	// KeyCA is the trust bundle: every CA a client must trust now. It is what the
	// registration Secret publishes.
	KeyCA              = "ca.crt"
	KeySigningCert     = "ca-signing.crt" // the CA that signs KeyCert
	KeySigningKey      = "ca-signing.key"
	KeyNextCert        = "ca-next.crt" // a new CA, trusted but not yet signing
	KeyNextKey         = "ca-next.key"
	KeyPreviousCert    = "ca-previous.crt" // the CA that signed before the last CA change
	AnnotationNext     = "credential-provider.oam.dev/ca-next-since"
	AnnotationPrevious = "credential-provider.oam.dev/ca-previous-until"
)

// Lifetimes are the validity periods of a managed certificate. A certificate or CA is
// replaced once two thirds of its life has passed.
type Lifetimes struct {
	Cert time.Duration // the serving certificate; default 1 year
	CA   time.Duration // the CA; default 10 years
}

// DefaultLifetimes are the lifetimes Manage uses for zero fields.
var DefaultLifetimes = Lifetimes{Cert: 365 * 24 * time.Hour, CA: 10 * 365 * 24 * time.Hour}

func (l Lifetimes) withDefaults() Lifetimes {
	if l.Cert <= 0 {
		l.Cert = DefaultLifetimes.Cert
	}
	if l.CA <= 0 {
		l.CA = DefaultLifetimes.CA
	}
	return l
}

// Stage is how long each step of a CA change lasts: a new CA is trusted for a stage before it
// signs, and the old CA stays trusted for a stage after. It is a twentieth of the CA life, at
// most 10 minutes: enough for the leader to publish the new bundle and for clients to see it.
func (l Lifetimes) Stage() time.Duration {
	return min(10*time.Minute, l.withDefaults().CA/20)
}

// Validate refuses lifetimes that leave no room for a CA change.
func (l Lifetimes) Validate() error {
	// Checked before the defaults, which replace every value <= 0: only 0 means the default.
	if l.Cert < 0 || l.CA < 0 {
		return fmt.Errorf("certificate lifetimes %s and %s must not be negative", l.Cert, l.CA)
	}
	l = l.withDefaults()
	if l.Cert < 3*time.Second || l.CA < 3*time.Second {
		return fmt.Errorf("certificate lifetimes %s and %s must be at least 3s", l.Cert, l.CA)
	}
	if l.Cert > l.CA {
		return fmt.Errorf("serving certificate lifetime %s must not be longer than the CA lifetime %s", l.Cert, l.CA)
	}
	return nil
}

// Plan returns the Secret contents that keep a valid serving certificate for hosts, and the
// time of the next step. changed is false when data and annotations already are the plan.
//
// The steps of a CA change, each a stage (Lifetimes.Stage) apart:
//  1. the CA is due: a new CA goes to KeyNextCert and into the bundle, and nothing else changes;
//  2. the new CA signs a new serving certificate, and the old CA moves to KeyPreviousCert;
//  3. the old CA leaves the bundle.
//
// So a client that trusts the bundle trusts every certificate a pod may still serve. A serving
// certificate renewal alone keeps its CA and changes no trust.
func Plan(data map[string][]byte, annotations map[string]string, hosts []string, lt Lifetimes, now time.Time) (
	newData map[string][]byte, newAnnotations map[string]string, changed bool, next time.Time, err error) {
	lt = lt.withDefaults()
	stage := lt.Stage()
	d, a := maps.Clone(data), maps.Clone(annotations)
	if d == nil {
		d = map[string][]byte{}
	}
	if a == nil {
		a = map[string]string{}
	}
	var deadlines []time.Time

	signing, signingKey, err := parseCA(d[KeySigningCert], d[KeySigningKey])
	if err != nil || !now.Before(signing.NotAfter) {
		// No usable signing CA: start over. CAs of the old bundle that are still valid stay
		// trusted for a stage, because a pod may still serve a certificate from one of them.
		old := validCerts(d[KeyCA], now)
		ca, err := newCA(lt.CA, now)
		if err != nil {
			return nil, nil, false, time.Time{}, err
		}
		for _, k := range []string{KeyNextCert, KeyNextKey, KeyPreviousCert} {
			delete(d, k)
		}
		delete(a, AnnotationNext)
		delete(a, AnnotationPrevious)
		d[KeySigningCert], d[KeySigningKey] = ca.certPEM, ca.keyPEM
		delete(d, KeyCert) // a certificate from the old CA cannot stay
		if len(old) > 0 {
			d[KeyPreviousCert] = old
			a[AnnotationPrevious] = now.Add(stage).Format(time.RFC3339Nano)
		}
		signing, signingKey = ca.cert, ca.key
	}

	// Step 2: promote the next CA once it has been trusted for a stage.
	if _, _, err := parseCA(d[KeyNextCert], d[KeyNextKey]); err == nil {
		since, perr := time.Parse(time.RFC3339, a[AnnotationNext])
		if perr != nil || !now.Before(since.Add(stage)) {
			d[KeyPreviousCert] = d[KeySigningCert]
			a[AnnotationPrevious] = now.Add(stage).Format(time.RFC3339Nano)
			d[KeySigningCert], d[KeySigningKey] = d[KeyNextCert], d[KeyNextKey]
			delete(d, KeyNextCert)
			delete(d, KeyNextKey)
			delete(a, AnnotationNext)
			delete(d, KeyCert)
			signing, signingKey, _ = parseCA(d[KeySigningCert], d[KeySigningKey])
		} else {
			deadlines = append(deadlines, since.Add(stage))
		}
	} else {
		delete(d, KeyNextCert)
		delete(d, KeyNextKey)
		delete(a, AnnotationNext)
		// Step 1: a CA past two thirds of its life gets a successor.
		if due := renewAt(signing); !now.Before(due) {
			ca, err := newCA(lt.CA, now)
			if err != nil {
				return nil, nil, false, time.Time{}, err
			}
			d[KeyNextCert], d[KeyNextKey] = ca.certPEM, ca.keyPEM
			a[AnnotationNext] = now.Format(time.RFC3339Nano)
			deadlines = append(deadlines, now.Add(stage))
		} else {
			deadlines = append(deadlines, due)
		}
	}

	// Step 3: drop the previous CA after its stage.
	if until, perr := time.Parse(time.RFC3339, a[AnnotationPrevious]); perr == nil && now.Before(until) && len(validCerts(d[KeyPreviousCert], now)) > 0 {
		deadlines = append(deadlines, until)
	} else {
		delete(d, KeyPreviousCert)
		delete(a, AnnotationPrevious)
	}

	// The serving certificate: renewed by the signing CA once two thirds of its life passed,
	// or when it is missing, broken, from another CA or without a host.
	leaf, lerr := parseLeaf(d[KeyCert], d[KeyKey], signing, hosts, now)
	if lerr != nil || !now.Before(renewAt(leaf)) {
		certPEM, keyPEM, err := issue(signing, signingKey, hosts, min(lt.Cert, signing.NotAfter.Sub(now)), now)
		if err != nil {
			return nil, nil, false, time.Time{}, err
		}
		d[KeyCert], d[KeyKey] = certPEM, keyPEM
		if leaf, lerr = parseLeaf(certPEM, keyPEM, signing, hosts, now); lerr != nil {
			return nil, nil, false, time.Time{}, fmt.Errorf("the serving certificate just issued does not verify: %w", lerr)
		}
	}
	deadlines = append(deadlines, renewAt(leaf))

	d[KeyCA] = bundle(d[KeySigningCert], d[KeyNextCert], d[KeyPreviousCert])
	if len(a) == 0 && annotations == nil {
		a = nil
	}
	changed = !maps.EqualFunc(d, data, bytes.Equal) || !maps.Equal(a, annotations)
	return d, a, changed, slices.MinFunc(deadlines, func(x, y time.Time) int { return x.Compare(y) }), nil
}

// renewAt is when two thirds of c's life have passed.
func renewAt(c *x509.Certificate) time.Time {
	return c.NotBefore.Add(c.NotAfter.Sub(c.NotBefore) * 2 / 3)
}

type caPair struct {
	cert            *x509.Certificate
	key             crypto.Signer
	certPEM, keyPEM []byte
}

func newCA(life time.Duration, now time.Time) (*caPair, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate CA key: %w", err)
	}
	tmpl, err := template(now, life)
	if err != nil {
		return nil, err
	}
	tmpl.Subject = pkix.Name{CommonName: fmt.Sprintf("cluster-credential-provider-ca-%d", now.Unix())}
	tmpl.IsCA = true
	tmpl.BasicConstraintsValid = true
	tmpl.KeyUsage = x509.KeyUsageCertSign
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, fmt.Errorf("create CA certificate: %w", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, err
	}
	return &caPair{
		cert: cert, key: key,
		certPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		keyPEM:  pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}),
	}, nil
}

func issue(ca *x509.Certificate, caKey crypto.Signer, hosts []string, life time.Duration, now time.Time) (certPEM, keyPEM []byte, _ error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, fmt.Errorf("generate serving key: %w", err)
	}
	tmpl, err := template(now, life)
	if err != nil {
		return nil, nil, err
	}
	tmpl.KeyUsage = x509.KeyUsageDigitalSignature
	tmpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
	for _, h := range hosts {
		if ip := net.ParseIP(h); ip != nil {
			tmpl.IPAddresses = append(tmpl.IPAddresses, ip)
		} else {
			tmpl.DNSNames = append(tmpl.DNSNames, h)
		}
	}
	if len(hosts) > 0 {
		tmpl.Subject = pkix.Name{CommonName: hosts[0]}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caKey)
	if err != nil {
		return nil, nil, fmt.Errorf("create serving certificate: %w", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), nil
}

func template(now time.Time, life time.Duration) (*x509.Certificate, error) {
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, fmt.Errorf("generate serial number: %w", err)
	}
	// NotBefore is a little in the past for clock skew, inside the life so renewAt stays put.
	return &x509.Certificate{SerialNumber: serial, NotBefore: now.Add(-min(time.Minute, life/10)), NotAfter: now.Add(life)}, nil
}

func parseCA(certPEM, keyPEM []byte) (*x509.Certificate, crypto.Signer, error) {
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, nil, err
	}
	cert, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return nil, nil, err
	}
	if !cert.IsCA {
		return nil, nil, errors.New("not a CA certificate")
	}
	signer, ok := pair.PrivateKey.(crypto.Signer)
	if !ok {
		return nil, nil, errors.New("CA key cannot sign")
	}
	return cert, signer, nil
}

// parseLeaf returns the serving certificate if it pairs with its key, chains to ca, is valid now
// and covers every host.
func parseLeaf(certPEM, keyPEM []byte, ca *x509.Certificate, hosts []string, now time.Time) (*x509.Certificate, error) {
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, err
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	for _, h := range hosts {
		if _, err := leaf.Verify(x509.VerifyOptions{DNSName: h, Roots: roots, CurrentTime: now}); err != nil {
			return nil, err
		}
	}
	return leaf, nil
}

// validCerts returns the certificates of a PEM bundle that are valid at now, as PEM.
func validCerts(bundlePEM []byte, now time.Time) []byte {
	var out []byte
	for rest := bundlePEM; ; {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			return out
		}
		if c, err := x509.ParseCertificate(block.Bytes); err == nil && !now.Before(c.NotBefore) && now.Before(c.NotAfter) {
			out = append(out, pem.EncodeToMemory(block)...)
		}
	}
}

// bundle joins the PEM certificates of parts, oldest first (by NotBefore, then by bytes), so the
// bundle of a CA change does not change when the new CA moves from next to signing: the
// registration, and with it cluster-gateway's connection, changes only when a CA joins or leaves.
func bundle(parts ...[]byte) []byte {
	type entry struct {
		notBefore time.Time
		pem       []byte
	}
	var entries []entry
	for _, p := range parts {
		for rest := p; ; {
			var block *pem.Block
			block, rest = pem.Decode(rest)
			if block == nil {
				break
			}
			if c, err := x509.ParseCertificate(block.Bytes); err == nil {
				entries = append(entries, entry{c.NotBefore, pem.EncodeToMemory(block)})
			}
		}
	}
	slices.SortFunc(entries, func(a, b entry) int {
		if c := a.notBefore.Compare(b.notBefore); c != 0 {
			return c
		}
		return bytes.Compare(a.pem, b.pem)
	})
	var out []byte
	for _, e := range entries {
		out = append(out, e.pem...)
	}
	return out
}

// ManageConfig configures Manage.
type ManageConfig struct {
	Client    kubernetes.Interface
	Namespace string
	Name      string
	Hosts     []string
	Lifetimes Lifetimes
	Clock     clock.Clock
	Logger    *slog.Logger
	// RetryPeriod is the wait after a failed write.
	RetryPeriod time.Duration
}

// Manage keeps the Secret's certificate valid (see Plan) until ctx ends. Only one process may
// run it at a time: the SDK runs it on the leader. It creates the Secret when it is missing,
// which needs create on Secrets; give the Secret in advance to need only get and update on it.
func Manage(ctx context.Context, c ManageConfig) error {
	secrets := c.Client.CoreV1().Secrets(c.Namespace)
	for {
		next, err := manageOnce(ctx, c, secrets)
		wait := next.Sub(c.Clock.Now())
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			c.Logger.Error("could not keep the serving certificate Secret", "secret", c.Namespace+"/"+c.Name, "error", err)
			wait = c.RetryPeriod
		}
		// Look again at least every minute: someone may have changed or emptied the Secret.
		wait = max(min(wait, time.Minute), 100*time.Millisecond)
		select {
		case <-ctx.Done():
			return nil
		case <-c.Clock.After(wait):
		}
	}
}

// Bootstrap fills the Secret once if it holds no usable serving certificate yet (none, a broken one,
// or one that the bundle does not sign or that is expired), then returns. Every pod
// may run it: a pod that starts while the leader does not keep the Secret (an older leader during
// an upgrade) still gets a certificate. Two pods that fill the Secret at once conflict on its
// resourceVersion, and the loser finds the winner's certificate on its next look. Renewals stay
// with Manage.
func Bootstrap(ctx context.Context, c ManageConfig) {
	secrets := c.Client.CoreV1().Secrets(c.Namespace)
	for {
		s, err := secrets.Get(ctx, c.Name, metav1.GetOptions{})
		if err == nil {
			if _, uerr := usableSet(s.Data[KeyCert], s.Data[KeyKey], s.Data[KeyCA], c.Clock.Now()); uerr == nil {
				return
			}
		}
		if err == nil || apierrors.IsNotFound(err) {
			_, err = manageOnce(ctx, c, secrets)
		}
		if err == nil {
			return
		}
		if ctx.Err() != nil {
			return
		}
		if !apierrors.IsConflict(err) && !apierrors.IsAlreadyExists(err) {
			c.Logger.Warn("could not fill the empty serving certificate Secret, retrying", "secret", c.Namespace+"/"+c.Name, "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-c.Clock.After(c.RetryPeriod):
		}
	}
}

func manageOnce(ctx context.Context, c ManageConfig, secrets interface {
	Get(context.Context, string, metav1.GetOptions) (*corev1.Secret, error)
	Create(context.Context, *corev1.Secret, metav1.CreateOptions) (*corev1.Secret, error)
	Update(context.Context, *corev1.Secret, metav1.UpdateOptions) (*corev1.Secret, error)
}) (time.Time, error) {
	s, err := secrets.Get(ctx, c.Name, metav1.GetOptions{})
	found := err == nil
	if err != nil && !apierrors.IsNotFound(err) {
		return time.Time{}, fmt.Errorf("get Secret: %w", err)
	}
	if !found {
		s = &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: c.Name, Namespace: c.Namespace}, Type: corev1.SecretTypeOpaque}
	}
	data, annotations, changed, next, err := Plan(s.Data, s.Annotations, c.Hosts, c.Lifetimes, c.Clock.Now())
	if err != nil || !changed {
		return next, err
	}
	s = s.DeepCopy()
	s.Data, s.Annotations = data, annotations
	if found {
		_, err = secrets.Update(ctx, s, metav1.UpdateOptions{})
	} else {
		_, err = secrets.Create(ctx, s, metav1.CreateOptions{})
		if apierrors.IsForbidden(err) {
			err = fmt.Errorf("the Secret does not exist and the provider may not create it: create it empty in advance (the provider charts do): %w", err)
		}
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("write Secret: %w", err)
	}
	c.Logger.Info("wrote the serving certificate Secret", "secret", c.Namespace+"/"+c.Name, "created", !found, "next_step", next.UTC().Format(time.RFC3339))
	return next, nil
}
