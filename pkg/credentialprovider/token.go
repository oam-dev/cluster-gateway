package credentialprovider

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
	authnv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"

	"github.com/oam-dev/cluster-gateway/credential-providers/sdk/auth"
)

// tokenLifeSeconds is the life the gateway asks for on each TokenRequest.
const tokenLifeSeconds = 600

// tokenPath is the pod's mounted ServiceAccount token. A variable so specs can point it at a file of their own.
var tokenPath = "/var/run/secrets/kubernetes.io/serviceaccount/token"

// Identity returns the namespace and name of the gateway's own ServiceAccount.
type Identity func() (namespace, name string, err error)

// MountedIdentity reads them from the subject of the pod's mounted token. The signature is not
// verified: the token is the pod's own, read from its own filesystem. Errors never quote the token.
func MountedIdentity() (namespace, name string, err error) {
	raw, err := os.ReadFile(tokenPath)
	if err != nil {
		return "", "", fmt.Errorf("read the mounted ServiceAccount token: %w", err)
	}
	parts := strings.Split(strings.TrimSpace(string(raw)), ".")
	if len(parts) != 3 {
		return "", "", errors.New("the mounted ServiceAccount token is not a JWT")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", "", errors.New("the mounted ServiceAccount token has a payload that is not base64url")
	}
	var claims struct {
		Sub string `json:"sub"`
	}
	if json.Unmarshal(payload, &claims) != nil {
		return "", "", errors.New("the mounted ServiceAccount token has a payload that is not JSON")
	}
	sub := strings.Split(claims.Sub, ":")
	if len(sub) != 4 || sub[0] != "system" || sub[1] != "serviceaccount" || sub[2] == "" || sub[3] == "" {
		return "", "", fmt.Errorf("the mounted ServiceAccount token has subject %q, want system:serviceaccount:<namespace>:<name>", claims.Sub)
	}
	return sub[2], sub[3], nil
}

// tokenSource issues the gateway's own tokens for provider calls, one per provider, each reused
// until 80% of its life has passed.
type tokenSource struct {
	client   kubernetes.Interface
	identity Identity
	now      func() time.Time
	group    singleflight.Group
	mu       sync.Mutex
	tokens   map[string]issuedToken
}

type issuedToken struct {
	value     string
	refreshAt time.Time
}

func newTokenSource(client kubernetes.Interface, identity Identity, now func() time.Time) *tokenSource {
	return &tokenSource{client: client, identity: identity, now: now, tokens: map[string]issuedToken{}}
}

func (t *tokenSource) token(ctx context.Context, provider string) (string, error) {
	if tok, ok := t.cached(provider); ok {
		return tok, nil
	}
	v, err := shared(ctx, &t.group, provider, func(ctx context.Context) (any, error) {
		// A round that ended between the check above and this one may have stored a token.
		if tok, ok := t.cached(provider); ok {
			return tok, nil
		}
		return t.request(ctx, provider)
	})
	if err != nil {
		return "", err
	}
	return v.(string), nil
}

func (t *tokenSource) cached(provider string) (string, bool) {
	t.mu.Lock()
	cached, ok := t.tokens[provider]
	t.mu.Unlock()
	return cached.value, ok && t.now().Before(cached.refreshAt)
}

func (t *tokenSource) request(ctx context.Context, provider string) (string, error) {
	namespace, name, err := t.identity()
	if err != nil {
		return "", err
	}
	issued := t.now()
	tr, err := t.client.CoreV1().ServiceAccounts(namespace).CreateToken(ctx, name, &authnv1.TokenRequest{
		Spec: authnv1.TokenRequestSpec{
			Audiences:         []string{auth.Audience(provider)},
			ExpirationSeconds: ptr.To[int64](tokenLifeSeconds),
		},
	}, metav1.CreateOptions{})
	if err != nil {
		return "", fmt.Errorf("token request for ServiceAccount %s/%s: %w", namespace, name, err)
	}
	if tr.Status.Token == "" {
		return "", fmt.Errorf("token request for ServiceAccount %s/%s: the API server returned no token", namespace, name)
	}
	// The API server may grant more than asked for; the provider may still hold the gateway to the request.
	life := min(tr.Status.ExpirationTimestamp.Sub(issued), tokenLifeSeconds*time.Second)
	if life <= 0 {
		return "", fmt.Errorf("token request for ServiceAccount %s/%s: the token expires at %s, not after it was issued",
			namespace, name, tr.Status.ExpirationTimestamp.UTC().Format(time.RFC3339))
	}
	t.mu.Lock()
	t.tokens[provider] = issuedToken{value: tr.Status.Token, refreshAt: issued.Add(life * 8 / 10)}
	t.mu.Unlock()
	return tr.Status.Token, nil
}

// forget drops the provider's token, for example after the provider refused it.
func (t *tokenSource) forget(provider string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.tokens, provider)
}
