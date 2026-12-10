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
	"strings"
	"time"

	"github.com/oam-dev/cluster-gateway/pkg/util/dialpolicy"
)

// dialAttemptTimeout bounds one address attempt of DialContext when the caller's deadline leaves more.
const dialAttemptTimeout = 10 * time.Second

// Seams for specs: the DNS lookup, the deny check and the connect to one address that DialContext applies.
var (
	lookupIPAddr = net.DefaultResolver.LookupIPAddr
	dialDenied   = func(a netip.Addr) string { return dialpolicy.Refuses(dialPolicy, a) }
	dialAddr     = (&net.Dialer{}).DialContext
)

// dialPolicy is the policy DialContext applies: at least dialpolicy.Metadata, raised by --spoke-dial-policy.
var dialPolicy = dialpolicy.Metadata

// SetDialPolicy sets the policy DialContext applies, raised to at least dialpolicy.Metadata. The server binary
// calls it once at startup, before it serves.
func SetDialPolicy(p dialpolicy.Policy) { dialPolicy = dialpolicy.AtLeastMetadata(p) }

// isDenied reports whether an address is loopback, link-local unicast, unspecified, multicast, "this network"
// or a cloud metadata address outside link-local, including the IPv4-mapped and zoned forms. Private ranges are
// allowed here: EKS private endpoints live there.
func isDenied(a netip.Addr) bool { return dialpolicy.MetadataRange(a) != "" }

// numericLabel matches a last label that some resolvers read as part of an IPv4 address (127.1, 2130706433, 0x7f.1).
var numericLabel = regexp.MustCompile(`(?i)^([0-9]+|0x[0-9a-f]*)$`)

// CheckEndpoint validates an endpoint URL and a CA returned by a provider.
func CheckEndpoint(endpoint string, caPEM []byte) error {
	u, err := url.Parse(endpoint)
	if err != nil {
		// The parse error quotes the raw URL, which may carry a password.
		return errors.New("endpoint is not a valid URL")
	}
	shown := truncate(u.Redacted())
	if u.Scheme != "https" {
		return fmt.Errorf("endpoint %s: scheme must be https", shown)
	}
	if u.User != nil {
		return fmt.Errorf("endpoint %s: user info is not allowed", shown)
	}
	host := strings.ToLower(strings.TrimRight(u.Hostname(), "."))
	if host == "" {
		return fmt.Errorf("endpoint %s: no host", shown)
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return fmt.Errorf("endpoint %s: host localhost is denied", shown)
	}
	a, err := netip.ParseAddr(host)
	switch {
	case err == nil && isDenied(a):
		return fmt.Errorf("endpoint %s: address %s is denied (loopback, link-local, unspecified, multicast or cloud metadata)", shown, a)
	case err != nil && numericLabel.MatchString(host[strings.LastIndex(host, ".")+1:]):
		return fmt.Errorf("endpoint %s: numeric host is not a valid IP address", shown)
	}
	if !x509.NewCertPool().AppendCertsFromPEM(caPEM) {
		return fmt.Errorf("endpoint %s: CA holds no PEM certificate", shown)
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
		a, ok := netip.AddrFromSlice(ia.IP)
		if !ok {
			return nil, fmt.Errorf("host %s resolves to an invalid address %s", host, ia.String())
		}
		if r := dialDenied(a); r != "" {
			return nil, &dialpolicy.DeniedError{Host: host, Address: ia.String(), Policy: dialPolicy, Range: r}
		}
	}
	for i, ia := range addrs {
		var conn net.Conn
		if conn, err = dialAttempt(ctx, network, net.JoinHostPort(ia.String(), port), len(addrs)-i); err == nil {
			return conn, nil
		}
	}
	return nil, err
}

// dialAttempt connects to one address with an equal share of the time left among the addresses not yet tried.
func dialAttempt(ctx context.Context, network, address string, left int) (net.Conn, error) {
	timeout := dialAttemptTimeout
	if deadline, ok := ctx.Deadline(); ok {
		timeout = min(timeout, time.Until(deadline)/time.Duration(left))
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return dialAddr(ctx, network, address)
}
