package watcher

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"time"
)

// ErrSSRFBlocked is returned when a dial-time SSRF guard refuses a destination
// whose resolved IP address falls in a forbidden range.
var ErrSSRFBlocked = errors.New("watcher: destination address blocked by SSRF guard")

var (
	cgnatPrefix        = netip.MustParsePrefix("100.64.0.0/10")
	thisNetworkPrefix  = netip.MustParsePrefix("0.0.0.0/8")
	benchmarkPrefix    = netip.MustParsePrefix("198.18.0.0/15")
	ietfProtocolPrefix = netip.MustParsePrefix("192.0.0.0/24")
	reservedV4Prefix   = netip.MustParsePrefix("240.0.0.0/4")
	ipv4Broadcast      = netip.MustParseAddr("255.255.255.255")

	siteLocalV6Prefix = netip.MustParsePrefix("fec0::/10")
	nat64Prefix       = netip.MustParsePrefix("64:ff9b::/96")
	sixToFourPrefix   = netip.MustParsePrefix("2002::/16")
	ipv4CompatPrefix  = netip.MustParsePrefix("::/96")
)

// IsBlockedIP reports whether ip (after unmapping any IPv4-in-IPv6 address)
// belongs to a forbidden SSRF target range: invalid, unspecified, loopback,
// RFC1918/ULA private, link-local (169.254.0.0/16, fe80::/10), site-local
// (fec0::/10), CGNAT (100.64.0.0/10), benchmarking (198.18.0.0/15), IETF
// protocol assignments (192.0.0.0/24), reserved (240.0.0.0/4), multicast,
// broadcast, 0.0.0.0/8, or NAT64/6to4/IPv4-compatible addresses embedding a
// blocked IPv4 address.
func IsBlockedIP(ip netip.Addr) bool {
	if !ip.IsValid() {
		return true
	}
	ip = ip.Unmap()
	if ip.IsUnspecified() ||
		ip.IsLoopback() ||
		ip.IsPrivate() ||
		ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() {
		return true
	}
	if ip.Is4() {
		if cgnatPrefix.Contains(ip) ||
			thisNetworkPrefix.Contains(ip) ||
			benchmarkPrefix.Contains(ip) ||
			ietfProtocolPrefix.Contains(ip) ||
			reservedV4Prefix.Contains(ip) ||
			ip == ipv4Broadcast {
			return true
		}
		return false
	}
	if siteLocalV6Prefix.Contains(ip) {
		return true
	}
	if nat64Prefix.Contains(ip) || ipv4CompatPrefix.Contains(ip) {
		b := ip.As16()
		return IsBlockedIP(netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]}))
	}
	if sixToFourPrefix.Contains(ip) {
		b := ip.As16()
		return IsBlockedIP(netip.AddrFrom4([4]byte{b[2], b[3], b[4], b[5]}))
	}
	return false
}

// HostResolver is the subset of *net.Resolver used by SSRFGuardDialContext so
// unit tests can inject deterministic DNS answers without network I/O.
type HostResolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

// SSRFGuardDialContext returns a DialContext function that resolves the target
// host, validates every resolved IP with IsBlockedIP (unmapping IPv4-in-IPv6),
// and dials the validated IP directly so DNS rebinding cannot bypass the check.
func SSRFGuardDialContext(resolver HostResolver, dialer *net.Dialer) func(ctx context.Context, network, addr string) (net.Conn, error) {
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	if dialer == nil {
		dialer = &net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}
	}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid address", ErrSSRFBlocked)
		}

		var addrs []netip.Addr
		if ip, parseErr := netip.ParseAddr(host); parseErr == nil {
			addrs = []netip.Addr{ip}
		} else {
			ips, lookupErr := resolver.LookupNetIP(ctx, "ip", host)
			if lookupErr != nil {
				return nil, fmt.Errorf("watcher: resolve host: %w", lookupErr)
			}
			addrs = ips
		}

		if len(addrs) == 0 {
			return nil, fmt.Errorf("%w: host resolved to no addresses", ErrSSRFBlocked)
		}
		for _, ip := range addrs {
			if IsBlockedIP(ip) {
				return nil, fmt.Errorf("%w: resolved address is in a forbidden range", ErrSSRFBlocked)
			}
		}

		var lastErr error
		for _, ip := range addrs {
			conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(ip.Unmap().String(), port))
			if dialErr == nil {
				return conn, nil
			}
			lastErr = dialErr
		}
		return nil, lastErr
	}
}

// NewSSRFGuardedHTTPClient builds an *http.Client that enforces
// SSRFGuardDialContext at dial time and refuses HTTP redirects fail-closed.
func NewSSRFGuardedHTTPClient(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	tr.DialContext = SSRFGuardDialContext(nil, &net.Dialer{
		Timeout:   timeout,
		KeepAlive: 30 * time.Second,
	})
	return &http.Client{
		Timeout:   timeout,
		Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("watcher: redirects are disabled on SSRF-guarded client")
		},
	}
}
