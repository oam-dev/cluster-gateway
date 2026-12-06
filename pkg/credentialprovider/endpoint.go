package credentialprovider

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strings"
)

// Seams for specs: the DNS lookup and the deny check DialContext applies.
var (
	lookupIPAddr = net.DefaultResolver.LookupIPAddr
	dialDenied   = isDenied
)

// isDenied reports whether an address is loopback, link-local unicast, unspecified or multicast,
// including the IPv4-mapped forms. Private ranges are allowed: EKS private endpoints live there.
func isDenied(a netip.Addr) bool {
	a = a.Unmap()
	return a.IsLoopback() || a.IsLinkLocalUnicast() || a.IsUnspecified() || a.IsMulticast()
}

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
	host := u.Hostname()
	if host == "" {
		return fmt.Errorf("endpoint %s: no host", u.Redacted())
	}
	if strings.EqualFold(strings.TrimSuffix(host, "."), "localhost") {
		return fmt.Errorf("endpoint %s: host localhost is denied", u.Redacted())
	}
	if a, err := netip.ParseAddr(host); err == nil && isDenied(a) {
		return fmt.Errorf("endpoint %s: address %s is denied (loopback, link-local, unspecified or multicast)", u.Redacted(), a)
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
			return nil, fmt.Errorf("host %s resolves to denied address %s (loopback, link-local, unspecified or multicast)", host, ia.String())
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
