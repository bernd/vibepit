package netproxy

import (
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
)

// An authority is a canonical host and port. Policy matches on it, so one
// that skipped parseAuthority could slip past a deny; build it nowhere else.
type authority struct{ host, port string }

func (a authority) String() string { return net.JoinHostPort(a.host, a.port) }

func parseAuthority(s, defaultPort string) (authority, error) {
	u, err := url.Parse("//" + s)
	if err != nil || u.Host == "" || u.User != nil || u.Host != s || strings.HasSuffix(s, ":") {
		return authority{}, fmt.Errorf("invalid authority %q", s)
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if ip, err := netip.ParseAddr(host); err == nil {
		host = ip.Unmap().String()
	} else if _, err := canonicalDNSName(u.Hostname()); err != nil || strings.HasPrefix(s, "[") {
		return authority{}, fmt.Errorf("invalid host in authority %q", s)
	}
	port := u.Port()
	if port == "" {
		port = defaultPort
	}
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil || n == 0 {
		return authority{}, fmt.Errorf("invalid port in authority %q", s)
	}
	return authority{host: host, port: strconv.FormatUint(n, 10)}, nil
}
