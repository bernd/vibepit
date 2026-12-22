package netproxy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"time"
)

type upstreamConfig struct {
	resolver               Resolver
	staticHosts            map[string]netip.Addr
	gateway                netip.Addr
	hostPorts              []string // Authorities the embedder sends to the gateway.
	blockCIDRs, allowCIDRs []netip.Prefix
}

// The checked dialer is shared by ordinary requests, inspected requests and
// tunnels. Its configuration is immutable after construction. alias asks the
// policy in force at each dial, since a deny must also cover a reconnect. It
// is asked about the names and the addresses a name leads to.
type upstreamDialer struct {
	config    upstreamConfig
	hostPorts map[authority]bool
	alias     func(authority, outcome) decision // nil when no policy applies
}

// Ranges that lead somewhere other than the public internet. The TEST-NET
// ranges are left out: nothing is reached through them.
var defaultBlocked = []netip.Prefix{
	netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"), netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("0.0.0.0/8"),     // This network.
	netip.MustParsePrefix("100.64.0.0/10"), // Carrier NAT: Tailscale, Alibaba Cloud metadata.
	netip.MustParsePrefix("192.0.0.0/24"),  // Protocol assignments: Oracle Cloud metadata.
	netip.MustParsePrefix("198.18.0.0/15"), // Benchmarking, also used by local proxies.
	netip.MustParsePrefix("224.0.0.0/4"),   // Multicast.
	netip.MustParsePrefix("240.0.0.0/4"),   // Reserved, and limited broadcast.
}

func newUpstreamDialer(cfg upstreamConfig) (*upstreamDialer, error) {
	static := make(map[string]netip.Addr, len(cfg.staticHosts))
	for key, addr := range cfg.staticHosts {
		name, err := canonicalDNSName(key)
		if err != nil {
			return nil, err
		}
		if _, err := netip.ParseAddr(name); err == nil {
			return nil, fmt.Errorf("static host %q must be a name", key)
		}
		addr = addr.Unmap()
		if !addr.Is4() || addr.IsUnspecified() {
			return nil, fmt.Errorf("static host %q requires an IPv4 address", key)
		}
		if _, ok := static[name]; ok {
			return nil, fmt.Errorf("duplicate static host %q", name)
		}
		static[name] = addr
	}
	cfg.staticHosts = static
	cfg.gateway = cfg.gateway.Unmap()
	if cfg.gateway.IsValid() && (!cfg.gateway.Is4() || cfg.gateway.IsUnspecified()) {
		return nil, errors.New("gateway requires an IPv4 address")
	}
	var err error
	cfg.blockCIDRs, err = checkedPrefixes(cfg.blockCIDRs)
	if err != nil {
		return nil, err
	}
	cfg.allowCIDRs, err = checkedPrefixes(cfg.allowCIDRs)
	if err != nil {
		return nil, err
	}
	cfg.blockCIDRs = append(cfg.blockCIDRs, defaultBlocked...)
	hostPorts := make(map[authority]bool, len(cfg.hostPorts))
	for _, s := range cfg.hostPorts {
		a, err := parseAuthority(s, "")
		if err != nil {
			return nil, err
		}
		hostPorts[a] = true
	}
	return &upstreamDialer{config: cfg, hostPorts: hostPorts}, nil
}

func checkedPrefixes(prefixes []netip.Prefix) ([]netip.Prefix, error) {
	out := slices.Clone(prefixes)
	for i, p := range out {
		if !p.IsValid() {
			return nil, errors.New("invalid CIDR prefix")
		}
		if p.Addr().Is4In6() && p.Bits() >= 96 {
			out[i] = netip.PrefixFrom(p.Addr().Unmap(), p.Bits()-96)
		}
	}
	return out, nil
}

type upstreamKind uint8

const (
	dnsName        upstreamKind = iota // Looked up at every dial.
	staticName                         // Its address comes from the embedder's table.
	literalAddress                     // The client named the address itself.
	hostPort                           // Sent to the gateway in place of the named host.
)

// An upstream says how an authority is reached. The dialer works it out
// once per connection, so the dial and the tunnel's server-name check read
// the same answer.
type upstream struct {
	authority authority
	kind      upstreamKind
	addr      netip.Addr // Known without a lookup for every kind but dnsName.
}

// A literal address has no name to check, and the gateway behind a host
// port does not answer to the name it was reached by.
func (u upstream) answersToName() bool { return u.kind == dnsName || u.kind == staticName }

// upstream fails when the embedder did not supply what reaching a needs.
func (d *upstreamDialer) upstream(a authority) (upstream, error) {
	ip, err := netip.ParseAddr(a.host)
	literal := err == nil
	if literal && !ip.Is4() {
		return upstream{}, fmt.Errorf("%s requires an IPv4 address", a)
	}
	// A host port wins over every other reading of the name. A static or
	// DNS name with the gateway's address is not one, and gets CIDR checks.
	if d.hostPorts[a] {
		if !d.config.gateway.IsValid() {
			return upstream{}, fmt.Errorf("missing gateway for %s", a)
		}
		return upstream{authority: a, kind: hostPort, addr: d.config.gateway}, nil
	}
	if literal {
		return upstream{authority: a, kind: literalAddress, addr: ip}, nil
	}
	if ip, ok := d.config.staticHosts[a.host]; ok {
		return upstream{authority: a, kind: staticName, addr: ip}, nil
	}
	if d.config.resolver == nil {
		return upstream{}, fmt.Errorf("missing resolver for %s", a.host)
	}
	return upstream{authority: a, kind: dnsName}, nil
}

// conn says whether the dial is for a tunneled or an inspected connection.
func (d *upstreamDialer) candidates(ctx context.Context, up upstream, conn outcome) ([]netip.Addr, error) {
	switch up.kind {
	case hostPort:
		return []netip.Addr{up.addr}, nil
	case literalAddress: // Admission has decided the address itself.
		return d.checked(up, []netip.Addr{up.addr})
	case staticName:
		return d.permitted(up, []netip.Addr{up.addr}, conn)
	}
	host := up.authority.host
	lookup, cancel := context.WithTimeout(ctx, resolutionTimeout)
	answer, err := d.config.resolver.ResolveIPv4(lookup, host)
	cancel()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil || len(answer.Addresses) == 0 {
		return nil, &block{code: resolutionFailed, authority: up.authority, reason: "IPv4 resolution failed for " + host}
	}
	for _, alias := range answer.Aliases {
		name, err := canonicalDNSName(alias)
		if err != nil {
			return nil, &block{code: resolutionFailed, authority: up.authority, reason: "invalid alias in resolution for " + host}
		}
		key, err := parseAuthority(net.JoinHostPort(name, up.authority.port), "")
		if err != nil {
			return nil, &block{code: resolutionFailed, authority: up.authority, reason: "invalid alias in resolution for " + host}
		}
		if d.alias == nil {
			continue
		}
		switch decided := d.alias(key, conn); decided.code {
		case "":
		case requestDenied:
			return nil, &block{code: denied, authority: up.authority, rule: decided.rule, reason: "alias of domain with request deny " + name + "; configure request inspection on " + host}
		default:
			return nil, &block{code: denied, authority: up.authority, rule: decided.rule, reason: "alias of denied domain " + name}
		}
	}
	return d.permitted(up, answer.Addresses, conn)
}

// permitted checks the addresses a name leads to. A deny on an address
// covers every name for it, or another name would be a way around it.
func (d *upstreamDialer) permitted(up upstream, addresses []netip.Addr, conn outcome) ([]netip.Addr, error) {
	checked, err := d.checked(up, addresses)
	if err != nil || d.alias == nil {
		return checked, err
	}
	for _, ip := range checked {
		key, err := parseAuthority(net.JoinHostPort(ip.String(), up.authority.port), "")
		if err != nil {
			return nil, err
		}
		decided := d.alias(key, conn)
		switch decided.code {
		case "":
		case requestDenied:
			return nil, &block{code: denied, authority: up.authority, rule: decided.rule, reason: "resolves to address with request deny " + ip.String() + "; configure request inspection on " + up.authority.host}
		default:
			return nil, &block{code: denied, authority: up.authority, rule: decided.rule, reason: "resolves to denied address " + ip.String()}
		}
	}
	return checked, nil
}

// Keep an owned copy of the values checked, even if a resolver caches its answers.
func (d *upstreamDialer) checked(up upstream, addresses []netip.Addr) ([]netip.Addr, error) {
	checked := make([]netip.Addr, 0, len(addresses))
	for _, address := range addresses {
		ip := address.Unmap()
		if !ip.Is4() {
			return nil, &block{code: resolutionFailed, authority: up.authority, reason: "expected IPv4 address for " + up.authority.host}
		}
		contains := func(p netip.Prefix) bool { return p.Contains(ip) }
		if ip.IsUnspecified() || (!slices.ContainsFunc(d.config.allowCIDRs, contains) && slices.ContainsFunc(d.config.blockCIDRs, contains)) {
			return nil, &block{code: blockedCIDR, authority: up.authority, reason: "blocked IP address " + ip.String()}
		}
		checked = append(checked, ip)
	}
	return checked, nil
}

func (d *upstreamDialer) dial(ctx context.Context, up upstream, conn outcome) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	addresses, err := d.candidates(ctx, up, conn)
	if err != nil {
		return nil, err
	}
	var dialer net.Dialer
	return dialAddresses(ctx, addresses, up.authority.port, dialer.DialContext)
}

// Share the remaining deadline so one stalled address leaves time for the rest.
func dialAddresses(ctx context.Context, addresses []netip.Addr, port string, connect func(context.Context, string, string) (net.Conn, error)) (net.Conn, error) {
	deadline, _ := ctx.Deadline()
	var err error
	for i, ip := range addresses {
		attempt, cancel := context.WithTimeout(ctx, time.Until(deadline)/time.Duration(len(addresses)-i))
		var conn net.Conn
		conn, err = connect(attempt, "tcp4", net.JoinHostPort(ip.String(), port))
		cancel()
		if err == nil {
			return conn, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	return nil, err
}
