package outbound

// Public-only connections: a network a managed account added itself may
// only reach public addresses, never the install's own services or
// anything else on its private networks. The check is on the addresses a
// name resolves to when it connects, so a name that later points
// somewhere private is caught too.

import (
	"context"
	"fmt"
	"net/netip"
	"strings"
)

type publicOnlyKey struct{}

// PublicOnly marks ctx's connections as allowed to public addresses only.
func PublicOnly(ctx context.Context) context.Context {
	return context.WithValue(ctx, publicOnlyKey{}, true)
}

// isPublicOnly reports whether ctx was marked with PublicOnly.
func isPublicOnly(ctx context.Context) bool {
	v, _ := ctx.Value(publicOnlyKey{}).(bool)
	return v
}

// nonPublic are ranges that aren't the public internet, beyond what
// netip's checks cover: shared address space (CGNAT), benchmarking,
// documentation, IPv4 in IPv6 translation and the like.
var nonPublic = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("100::/64"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("fc00::/7"),
}

// IsPublic reports whether a is a public internet address.
func IsPublic(a netip.Addr) bool {
	a = a.Unmap()
	if !a.IsValid() || a.IsUnspecified() || a.IsLoopback() || a.IsPrivate() || a.IsLinkLocalUnicast() ||
		a.IsLinkLocalMulticast() || a.IsInterfaceLocalMulticast() || a.IsMulticast() {
		return false
	}
	for _, p := range nonPublic {
		if p.Contains(a) {
			return false
		}
	}
	return true
}

// PublicHost reports whether host, as typed, may be a public server: an
// address must be public, and a name mustn't be one that only means
// something locally. What a name resolves to is checked when connecting.
func PublicHost(host string) bool {
	host = strings.TrimSuffix(strings.Trim(host, "[]"), ".")
	if a, err := netip.ParseAddr(host); err == nil {
		return IsPublic(a)
	}
	h := strings.ToLower(host)
	if h == "" || !strings.Contains(h, ".") {
		return false // "localhost", a container's name
	}
	for _, s := range []string{".localhost", ".local", ".internal", ".lan", ".home.arpa", ".localdomain"} {
		if strings.HasSuffix(h, s) {
			return false
		}
	}
	return true
}

// keepPublic is addrs without the non-public ones when ctx is
// PublicOnly; an error when none are left.
func keepPublic(ctx context.Context, host string, addrs []netip.Addr) ([]netip.Addr, error) {
	if !isPublicOnly(ctx) {
		return addrs, nil
	}
	var out []netip.Addr
	for _, a := range addrs {
		if IsPublic(a) {
			out = append(out, a)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("outbound: %s isn't a public address", host)
	}
	return out, nil
}
