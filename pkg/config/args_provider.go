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

// minProviderInterval is the smallest token refresh and describe interval, as the vela-core webhook enforces for
// the annotations. It matches credentialprovider.MinTokenRefreshInterval and MinDescribeInterval.
const minProviderInterval = time.Minute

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
	// 0 means the built-in default for both intervals.
	for flag, d := range map[string]time.Duration{
		"--token-refresh-interval": TokenRefreshInterval,
		"--describe-interval":      DescribeInterval,
	} {
		if d > 0 && d < minProviderInterval {
			return fmt.Errorf("%s must be 0 or at least %s, got %s", flag, minProviderInterval, d)
		}
	}
	return nil
}

func AddProviderFlags(set *pflag.FlagSet) {
	set.DurationVar(&TokenRefreshInterval, "token-refresh-interval", TokenRefreshInterval,
		"how often the credential of a Provider cluster is renewed; 0 renews at 80% of its life, a longer value is capped there; otherwise at least 1m")
	set.DurationVar(&DescribeInterval, "describe-interval", DescribeInterval,
		"how often the provider is asked again for the endpoint, the CA and the cloud status of a Provider cluster; at least 1m")
	set.DurationVar(&CARetention, "ca-retention", CARetention,
		"how long a CA the provider stopped returning is still trusted for a Provider cluster; 0 drops it at once")
}
