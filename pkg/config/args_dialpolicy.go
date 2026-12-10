package config

import (
	"github.com/spf13/pflag"

	"github.com/oam-dev/cluster-gateway/pkg/util/dialpolicy"
)

// SpokeDialPolicy is the --spoke-dial-policy value.
var SpokeDialPolicy = string(dialpolicy.None)

// ValidateSpokeDialPolicy checks --spoke-dial-policy and returns the policy.
func ValidateSpokeDialPolicy() (dialpolicy.Policy, error) {
	return dialpolicy.Parse(SpokeDialPolicy)
}

// AddSpokeDialPolicyFlags registers --spoke-dial-policy.
func AddSpokeDialPolicyFlags(set *pflag.FlagSet) {
	set.StringVar(&SpokeDialPolicy, "spoke-dial-policy", SpokeDialPolicy,
		"Addresses the gateway refuses to connect to when it proxies a request, checked on the IP address it "+
			"connects to, so a host name that resolves to another address later is still checked. "+
			"none: refuse nothing for clusters with a Const endpoint (default; Provider clusters always use at least metadata). "+
			"metadata: refuse loopback, link-local (including 169.254.169.254), unspecified, multicast, 0.0.0.0/8 and "+
			"the cloud metadata addresses fd00:ec2::/32 and 100.100.100.200. "+
			"private: metadata plus 10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16, 100.64.0.0/10 and fc00::/7. "+
			"With a proxy-url, the proxy's address is checked; the proxy resolves the spoke's name itself.")
}
