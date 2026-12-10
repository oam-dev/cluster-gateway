package fake

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/oam-dev/cluster-gateway/credential-providers/sdk"
)

// Schema is the provider-config the fake provider accepts. clusterName becomes part of the
// endpoint host, so the schema limits it to a DNS label.
const Schema = `{"type":"object","additionalProperties":false,"required":["clusterName"],"properties":{"clusterName":{"type":"string","minLength":1,"maxLength":63,"pattern":"^[a-z0-9]([-a-z0-9]*[a-z0-9])?$"}}}`

var (
	_ sdk.Provider      = (*Provider)(nil)
	_ sdk.Describer     = (*Provider)(nil)
	_ sdk.Authorizer    = (*Provider)(nil)
	_ sdk.HealthChecker = (*Provider)(nil)
)

type config struct {
	ClusterName string `json:"clusterName"`
}

// Provider issues tokens from a fake Cloud. A token carries the config's clusterName, while
// Cloud.Deny keys on the request's Cluster.
type Provider struct {
	Cloud     *Cloud
	TokenLife time.Duration // zero or less: 14m
}

const defaultTokenLife = 14 * time.Minute

// NewProvider returns a Provider on cloud whose tokens live 14 minutes.
func NewProvider(cloud *Cloud) *Provider {
	return &Provider{Cloud: cloud, TokenLife: defaultTokenLife}
}

// Schema returns the Schema constant.
func (p *Provider) Schema() []byte { return []byte(Schema) }

// GetCredential mints a token for the config's clusterName.
func (p *Provider) GetCredential(_ context.Context, req sdk.CredentialRequest) (sdk.Credential, error) {
	cfg, err := parse(req.ConfigJSON)
	if err != nil {
		return sdk.Credential{}, err
	}
	life := p.TokenLife
	if life <= 0 {
		life = defaultTokenLife
	}
	token, expiry, err := p.Cloud.mint(cfg.ClusterName, life)
	if err != nil {
		return sdk.Credential{}, classify(err)
	}
	return sdk.Credential{Token: token, Expiration: expiry}, nil
}

// DescribeCluster describes the config's cluster with the cloud's CA.
func (p *Provider) DescribeCluster(_ context.Context, req sdk.DescribeRequest) (sdk.ClusterDescription, error) {
	cfg, err := parse(req.ConfigJSON)
	if err != nil {
		return sdk.ClusterDescription{}, err
	}
	ca, err := p.Cloud.describe()
	if err != nil {
		return sdk.ClusterDescription{}, classify(err)
	}
	return sdk.ClusterDescription{
		Endpoint: "https://" + cfg.ClusterName + ".fake.invalid",
		CAPEM:    ca,
		Phase:    sdk.PhaseReady,
	}, nil
}

// Authorize refuses a cluster passed to Cloud.Deny.
func (p *Provider) Authorize(_ context.Context, req sdk.AuthorizeRequest) error {
	if p.Cloud.isDenied(req.Cluster) {
		return sdk.PermissionDenied(fmt.Errorf("cluster %q is denied", req.Cluster))
	}
	return nil
}

// Check fails while the cloud's identity is broken (Cloud.SetIdentityBroken).
func (p *Provider) Check(context.Context) error { return p.Cloud.checkIdentity() }

func parse(configJSON []byte) (config, error) {
	var cfg config
	if err := json.Unmarshal(configJSON, &cfg); err != nil {
		return config{}, sdk.InvalidConfig(err)
	}
	return cfg, nil
}

// classify marks a cloud error for the SDK: a refusal is final, anything else is transient.
func classify(err error) error {
	if errors.Is(err, errRefused) {
		return sdk.PermissionDenied(err)
	}
	return sdk.Unavailable(err)
}
