// Package dialpolicy refuses connections to addresses a spoke must not make the
// gateway reach, such as the hub's loopback, the cloud metadata service or, with
// the private policy, the hub's own network. The check runs when the gateway
// connects, on the IP address it connects to, so a host name that resolved to an
// allowed address when the cluster was registered and resolves to a refused one
// later (DNS rebinding) is still refused.
package dialpolicy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"syscall"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Policy names the set of addresses the gateway refuses to connect to.
type Policy string

const (
	// None refuses nothing. It is the default for clusters with a Const endpoint, so existing installs see no change.
	None Policy = "none"
	// Metadata refuses loopback, link-local, unspecified and multicast addresses, "this network" (0.0.0.0/8)
	// and the cloud metadata addresses outside link-local (AWS IPv6 fd00:ec2::/32, Alibaba Cloud 100.100.100.200).
	Metadata Policy = "metadata"
	// Private refuses what Metadata refuses, plus RFC 1918 (10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16),
	// CGNAT (100.64.0.0/10) and IPv6 unique local addresses (fc00::/7).
	Private Policy = "private"
)

// CauseDialDenied is the cause type of the API status a proxied caller gets when the policy refuses the connection.
const CauseDialDenied = "DialDenied"

// Parse returns the policy for a flag value.
func Parse(s string) (Policy, error) {
	switch p := Policy(s); p {
	case None, Metadata, Private:
		return p, nil
	}
	return "", fmt.Errorf("unknown spoke dial policy %q: want none, metadata or private", s)
}

// AtLeastMetadata returns p, raised to Metadata when p is None. Provider clusters use it: their endpoints
// always had the metadata checks, and the flag must not weaken that.
func AtLeastMetadata(p Policy) Policy {
	if p == None || p == "" {
		return Metadata
	}
	return p
}

var metadataPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("fd00:ec2::/32"),
	netip.MustParsePrefix("100.100.100.200/32"),
}

var privatePrefixes = []netip.Prefix{
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("fc00::/7"),
}

// MetadataRange names the Metadata range an address is in, including the IPv4-mapped and zoned forms,
// or returns "" when it is in none.
func MetadataRange(a netip.Addr) string {
	a = a.Unmap().WithZone("")
	switch {
	case a.IsLoopback():
		return "loopback"
	case a.IsLinkLocalUnicast():
		return "link-local"
	case a.IsUnspecified():
		return "unspecified"
	case a.IsMulticast():
		return "multicast"
	}
	for _, p := range metadataPrefixes {
		if p.Contains(a) {
			return "cloud metadata or this network " + p.String()
		}
	}
	return ""
}

// Refuses names the range of p that holds the address, or returns "" when p allows it.
func Refuses(p Policy, a netip.Addr) string {
	if p == None || p == "" {
		return ""
	}
	if r := MetadataRange(a); r != "" {
		return r
	}
	if p == Private {
		u := a.Unmap().WithZone("")
		if i := slices.IndexFunc(privatePrefixes, func(pr netip.Prefix) bool { return pr.Contains(u) }); i >= 0 {
			return "private " + privatePrefixes[i].String()
		}
	}
	return ""
}

// DeniedError is returned when the policy refuses a connection.
type DeniedError struct {
	Host    string // the host the caller asked for: a name or an address
	Address string // the IP address the policy refused
	Policy  Policy
	Range   string
}

func (e *DeniedError) Error() string {
	return fmt.Sprintf("address %s of host %s is refused by --spoke-dial-policy=%s (%s)", e.Address, e.Host, e.Policy, e.Range)
}

// Status is the API status a proxied caller gets: 403 Forbidden with the cause type DialDenied. It names the
// cluster and the policy only: the resolved address, the host and the range stay in the gateway's log (Error),
// so a caller does not learn how the hub resolves names or what its network looks like.
func (e *DeniedError) Status(cluster string) *apierrors.StatusError {
	detail := "the gateway refuses the address of this cluster under --spoke-dial-policy=" + string(e.Policy) + "; the gateway log names it"
	return &apierrors.StatusError{ErrStatus: metav1.Status{
		Status:  metav1.StatusFailure,
		Code:    http.StatusForbidden,
		Reason:  metav1.StatusReasonForbidden,
		Message: CauseDialDenied + ": cluster " + cluster + ": " + detail,
		Details: &metav1.StatusDetails{
			Causes: []metav1.StatusCause{{Type: CauseDialDenied, Message: detail}},
		},
	}}
}

// AsDenied returns the DeniedError in err's chain, or nil.
func AsDenied(err error) *DeniedError {
	var d *DeniedError
	if errors.As(err, &d) {
		return d
	}
	return nil
}

// Seams for specs: the DNS lookup and the connect to one checked address.
var (
	lookupIPAddr = net.DefaultResolver.LookupIPAddr
	dialAddr     = func(ctx context.Context, d *net.Dialer, network, address string) (net.Conn, error) {
		return d.DialContext(ctx, network, address)
	}
)

// SetTestHooks replaces the DNS lookup and, when connect is not nil, the connect to one checked address, for
// specs of other packages. The connect hook receives the checked "ip:port". It returns a func that restores both.
func SetTestHooks(lookup func(context.Context, string) ([]net.IPAddr, error),
	connect func(ctx context.Context, network, address string) (net.Conn, error)) (restore func()) {
	prevLookup, prevDial := lookupIPAddr, dialAddr
	lookupIPAddr = lookup
	if connect != nil {
		dialAddr = func(ctx context.Context, _ *net.Dialer, network, address string) (net.Conn, error) {
			return connect(ctx, network, address)
		}
	}
	return func() { lookupIPAddr, dialAddr = prevLookup, prevDial }
}

// dialAttemptTimeout bounds one address attempt when the caller's deadline leaves more.
const dialAttemptTimeout = 10 * time.Second

// Dialer connects under a policy.
type Dialer struct{ Policy Policy }

// DialContext resolves the host once, refuses when the policy refuses any of its addresses, and connects to
// the checked addresses only, so a second lookup cannot pick another one. A Control hook checks the address
// again right before each connect. With policy None it is a plain dialer.
func (d Dialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	nd := &net.Dialer{Control: d.control(host)}
	if d.Policy == None || d.Policy == "" {
		return nd.DialContext(ctx, network, address)
	}
	var addrs []netip.Addr
	if a, err := netip.ParseAddr(host); err == nil {
		addrs = []netip.Addr{a}
	} else {
		ips, err := lookupIPAddr(ctx, host)
		if err != nil {
			return nil, err
		}
		for _, ip := range ips {
			if a, ok := netip.AddrFromSlice(ip.IP); ok {
				// A 16-byte IPv4 address would be dialed as [::ffff:a.b.c.d]; keep an IPv6 zone.
				addrs = append(addrs, a.Unmap().WithZone(ip.Zone))
			}
		}
	}
	if len(addrs) == 0 {
		return nil, fmt.Errorf("host %s resolves to no address", host)
	}
	for _, a := range addrs {
		if r := Refuses(d.Policy, a); r != "" {
			return nil, &DeniedError{Host: host, Address: a.String(), Policy: d.Policy, Range: r}
		}
	}
	for i, a := range addrs {
		var conn net.Conn
		if conn, err = d.attempt(ctx, nd, network, net.JoinHostPort(a.String(), port), len(addrs)-i); err == nil {
			return conn, nil
		}
	}
	return nil, err
}

// attempt connects to one address with an equal share of the time left among the addresses not yet tried.
func (d Dialer) attempt(ctx context.Context, nd *net.Dialer, network, address string, left int) (net.Conn, error) {
	timeout := dialAttemptTimeout
	if deadline, ok := ctx.Deadline(); ok {
		timeout = min(timeout, time.Until(deadline)/time.Duration(left))
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return dialAddr(ctx, nd, network, address)
}

// control checks the address the socket is about to connect to.
func (d Dialer) control(host string) func(network, address string, _ syscall.RawConn) error {
	return func(_, address string, _ syscall.RawConn) error {
		ap, err := netip.ParseAddrPort(address)
		if err != nil {
			return fmt.Errorf("spoke dial policy: cannot check address %q: %w", address, err)
		}
		if r := Refuses(d.Policy, ap.Addr()); r != "" {
			return &DeniedError{Host: host, Address: ap.Addr().String(), Policy: d.Policy, Range: r}
		}
		return nil
	}
}
