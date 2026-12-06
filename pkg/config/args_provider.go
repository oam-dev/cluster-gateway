package config

import (
	"fmt"
	"time"

	"github.com/spf13/pflag"
)

// The hub defaults for Provider clusters; a cluster Secret's annotations override them per cluster.
var (
	TokenRefreshInterval time.Duration
	DescribeInterval     = 5 * time.Minute
	CARetention          = 168 * time.Hour
)

func ValidateProvider() error {
	for flag, d := range map[string]time.Duration{
		"--token-refresh-interval": TokenRefreshInterval,
		"--describe-interval":      DescribeInterval,
		"--ca-retention":           CARetention,
	} {
		if d < 0 {
			return fmt.Errorf("%s must not be negative", flag)
		}
	}
	return nil
}

func AddProviderFlags(set *pflag.FlagSet) {
	set.DurationVar(&TokenRefreshInterval, "token-refresh-interval", TokenRefreshInterval,
		"how often the credential of a Provider cluster is renewed; 0 renews at 80% of its life, a longer value is capped there and a value under 5s is raised to 5s")
	set.DurationVar(&DescribeInterval, "describe-interval", DescribeInterval,
		"how often the provider is asked again for the endpoint, the CA and the cloud status of a Provider cluster; at least 30s")
	set.DurationVar(&CARetention, "ca-retention", CARetention,
		"how long a CA the provider stopped returning is still trusted for a Provider cluster; 0 drops it at once")
}
