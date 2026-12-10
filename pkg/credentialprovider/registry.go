package credentialprovider

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	sdkreg "github.com/oam-dev/cluster-gateway/credential-providers/sdk/registration"
	"github.com/oam-dev/cluster-gateway/credential-providers/sdk/schema"
)

// protocolVersion is the only protocol version the gateway speaks.
const protocolVersion = "v1alpha1"

// SecretLister returns the registration Secrets labelled for the provider name.
type SecretLister func(ctx context.Context, provider string) ([]*corev1.Secret, error)

type registration struct {
	endpoint        string
	ca              []byte
	describe        bool
	validator       *schema.Validator
	resourceVersion string
	secretName      string
	secretUID       types.UID
	err             error  // set when the Secret did not parse; kept so a bad Secret version is parsed once
	seq             uint64 // order in which its lookup started: a higher seq started listing later, so its listing is not older
}

// registry parses registration Secrets, reusing a parse while the Secret's name, UID and resourceVersion stay the same.
type registry struct {
	list   SecretLister
	mu     sync.Mutex
	seq    uint64
	parsed map[string]*registration
}

func newRegistry(list SecretLister) *registry {
	return &registry{list: list, parsed: map[string]*registration{}}
}

func (r *registry) lookup(ctx context.Context, provider string) (*registration, error) {
	r.mu.Lock()
	r.seq++
	seq := r.seq
	r.mu.Unlock()
	secrets, err := r.list(ctx, provider)
	if err != nil {
		return nil, &Error{Reason: ReasonProviderUnavailable, Provider: provider, Message: fmt.Sprintf("list registrations: %v", err)}
	}
	switch len(secrets) {
	case 0:
		return nil, &Error{Reason: ReasonProviderNotRegistered, Provider: provider, Message: "no registration Secret"}
	case 1:
	default:
		names := make([]string, 0, len(secrets))
		for _, s := range secrets {
			names = append(names, s.Name)
		}
		slices.Sort(names)
		return nil, &Error{Reason: ReasonProviderNotRegistered, Provider: provider, Message: "conflicting registration Secrets: " + strings.Join(names, ", ")}
	}

	s := secrets[0]
	r.mu.Lock()
	cached := r.parsed[provider]
	r.mu.Unlock()
	if cached != nil && cached.secretName == s.Name && cached.secretUID == s.UID && cached.resourceVersion == s.ResourceVersion {
		if cached.err != nil {
			return nil, cached.err
		}
		return cached, nil
	}

	reg, err := parseRegistration(provider, s)
	if err != nil {
		reg = &registration{resourceVersion: s.ResourceVersion, secretName: s.Name, secretUID: s.UID, err: err}
	}
	reg.seq = seq
	r.mu.Lock()
	defer r.mu.Unlock()
	// A lookup that started earlier and finishes later must not replace what a later lookup stored.
	if cur := r.parsed[provider]; cur == nil || cur.seq < seq {
		r.parsed[provider] = reg
	}
	if reg.err != nil {
		return nil, reg.err
	}
	return reg, nil
}

func parseRegistration(provider string, s *corev1.Secret) (*registration, error) {
	notRegistered := func(format string, args ...any) error {
		return &Error{Reason: ReasonProviderNotRegistered, Provider: provider, Message: "registration Secret " + s.Name + ": " + fmt.Sprintf(format, args...)}
	}
	for _, key := range []string{sdkreg.KeyEndpoint, sdkreg.KeyCA, sdkreg.KeySchema} {
		if strings.TrimSpace(string(s.Data[key])) == "" {
			return nil, notRegistered("key %s is missing", key)
		}
	}

	versions := splitList(s.Data[sdkreg.KeyProtocolVersions])
	if !slices.Contains(versions, protocolVersion) {
		return nil, &Error{Reason: ReasonProviderIncompatible, Provider: provider,
			Message: fmt.Sprintf("registration Secret %s offers protocol versions %v, the gateway speaks %s", s.Name, versions, protocolVersion)}
	}

	validator, err := schema.Compile(s.Data[sdkreg.KeySchema])
	if err != nil {
		return nil, notRegistered("compile %s: %v", sdkreg.KeySchema, err)
	}
	return &registration{
		endpoint:        strings.TrimSpace(string(s.Data[sdkreg.KeyEndpoint])),
		ca:              bytes.Clone(s.Data[sdkreg.KeyCA]),
		describe:        slices.Contains(splitList(s.Data[sdkreg.KeyCapabilities]), "describe"),
		validator:       validator,
		resourceVersion: s.ResourceVersion,
		secretName:      s.Name,
		secretUID:       s.UID,
	}, nil
}

// splitList splits a comma-separated registration value and trims the spaces around each item.
func splitList(v []byte) []string {
	var out []string
	for _, item := range strings.Split(string(v), ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	return out
}

func (r *registry) forget(provider string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.parsed, provider)
}
