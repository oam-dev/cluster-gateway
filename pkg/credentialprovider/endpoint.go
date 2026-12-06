package credentialprovider

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// Seams for specs: the DNS lookup and the deny check DialContext applies.
var (
	lookupIPAddr = net.DefaultResolver.LookupIPAddr
	dialDenied   = isDenied
)

// deniedPrefixes are refused besides loopback, link-local, unspecified and multicast: "this network", and the
// metadata addresses outside link-local (AWS over IPv6, Alibaba Cloud).
var deniedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("fd00:ec2::254/128"),
	netip.MustParsePrefix("100.100.100.200/32"),
}

// isDenied reports whether an address is loopback, link-local unicast, unspecified, multicast or in
// deniedPrefixes, including the IPv4-mapped and zoned forms. Private ranges are allowed: EKS private endpoints live there.
func isDenied(a netip.Addr) bool {
	a = a.Unmap().WithZone("")
	if a.IsLoopback() || a.IsLinkLocalUnicast() || a.IsUnspecified() || a.IsMulticast() {
		return true
	}
	return slices.ContainsFunc(deniedPrefixes, func(p netip.Prefix) bool { return p.Contains(a) })
}

// numericLabel matches a last label that some resolvers read as part of an IPv4 address (127.1, 2130706433, 0x7f.1).
var numericLabel = regexp.MustCompile(`(?i)^([0-9]+|0x[0-9a-f]*)$`)

// CheckEndpoint validates an endpoint URL and a CA returned by a provider.
func CheckEndpoint(endpoint string, caPEM []byte) error {
	u, err := url.Parse(endpoint)
	if err != nil {
		// The parse error quotes the raw URL, which may carry a password.
		return errors.New("endpoint is not a valid URL")
	}
	if u.Scheme != "https" {
		return fmt.Errorf("endpoint %s: scheme must be https", u.Redacted())
	}
	if u.User != nil {
		return fmt.Errorf("endpoint %s: user info is not allowed", u.Redacted())
	}
	host := strings.ToLower(strings.TrimRight(u.Hostname(), "."))
	if host == "" {
		return fmt.Errorf("endpoint %s: no host", u.Redacted())
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return fmt.Errorf("endpoint %s: host localhost is denied", u.Redacted())
	}
	a, err := netip.ParseAddr(host)
	switch {
	case err == nil && isDenied(a):
		return fmt.Errorf("endpoint %s: address %s is denied (loopback, link-local, unspecified, multicast or cloud metadata)", u.Redacted(), a)
	case err != nil && numericLabel.MatchString(host[strings.LastIndex(host, ".")+1:]):
		return fmt.Errorf("endpoint %s: numeric host is not a valid IP address", u.Redacted())
	}
	if !x509.NewCertPool().AppendCertsFromPEM(caPEM) {
		return fmt.Errorf("endpoint %s: CA holds no PEM certificate", u.Redacted())
	}
	return nil
}

// DialContext is a net dialer that resolves the host, refuses when any resolved
// address is denied, and connects to a checked address. A name that passed
// CheckEndpoint cannot later point the connection at a denied address.
func DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	addrs, err := lookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	if len(addrs) == 0 {
		return nil, fmt.Errorf("host %s resolves to no address", host)
	}
	for _, ia := range addrs {
		if a, ok := netip.AddrFromSlice(ia.IP); !ok || dialDenied(a) {
			return nil, fmt.Errorf("host %s resolves to denied address %s (loopback, link-local, unspecified, multicast or cloud metadata)", host, ia.String())
		}
	}
	var d net.Dialer
	for _, ia := range addrs {
		var conn net.Conn
		if conn, err = d.DialContext(ctx, network, net.JoinHostPort(ia.String(), port)); err == nil {
			return conn, nil
		}
	}
	return nil, err
}
