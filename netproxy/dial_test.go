package netproxy

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/netip"
	"net/url"
	"strconv"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestStaticAddressSubjectToDefaultCIDRs(t *testing.T) {
	var calls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); w.WriteHeader(http.StatusNoContent) }))
	defer up.Close()
	_, port, err := net.SplitHostPort(up.Listener.Addr().String())
	require.NoError(t, err)
	authority := net.JoinHostPort("service.test", port)
	p, err := newTestProxy([]testOrigin{{
		authority: authority, rules: []rule{{}},
	}}, nil, nil, upstreamConfig{staticHosts: map[string]netip.Addr{"service.test": netip.MustParseAddr("127.0.0.1")}})
	require.NoError(t, err)
	defer p.closeIdleConnections()
	w := httptest.NewRecorder()
	p.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://"+authority+"/", nil))
	require.Equal(t, http.StatusForbidden, w.Code)
	require.Zero(t, calls.Load())
}

type resolveFunc func(context.Context, string) (Resolution, error)

func (f resolveFunc) ResolveIPv4(ctx context.Context, host string) (Resolution, error) {
	return f(ctx, host)
}

func TestReconnectRechecksTheWholeAnswer(t *testing.T) {
	for _, scheme := range []string{"http", "https"} {
		t.Run(scheme, func(t *testing.T) {
			var upstreamCalls, lookups atomic.Int32
			up := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				upstreamCalls.Add(1)
				w.Header().Set("Connection", "close")
				w.WriteHeader(http.StatusNoContent)
			}))
			upCert, upRoots := testCertificate(t)
			if scheme == "https" {
				up.TLS = &tls.Config{Certificates: []tls.Certificate{upCert}}
				up.StartTLS()
			} else {
				up.Start()
			}
			t.Cleanup(up.Close)
			_, port, err := net.SplitHostPort(up.Listener.Addr().String())
			require.NoError(t, err)
			authority := net.JoinHostPort("origin.test", port)
			ca, roots := testInspectionCA(t)
			cfg := upstreamConfig{
				resolver: resolveFunc(func(ctx context.Context, host string) (Resolution, error) {
					if host != "origin.test" {
						return Resolution{}, fmt.Errorf("unexpected host %s", host)
					}
					answer := Resolution{Addresses: []netip.Addr{netip.MustParseAddr("127.0.0.1")}}
					if lookups.Add(1) > 1 {
						answer.Addresses = append(answer.Addresses, netip.MustParseAddr("10.0.0.8"))
					}
					return answer, nil
				}),
				allowCIDRs: []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")},
			}
			p, err := newTestProxy([]testOrigin{{authority: authority, rules: []rule{{paths: []string{"/**"}}}}}, ca, upRoots, cfg)
			require.NoError(t, err)
			defer p.closeIdleConnections()
			server := httptest.NewServer(p)
			defer server.Close()
			proxyURL, err := url.Parse(server.URL)
			require.NoError(t, err)
			tr := &http.Transport{Proxy: http.ProxyURL(proxyURL), TLSClientConfig: &tls.Config{RootCAs: roots}}
			defer tr.CloseIdleConnections()
			client := &http.Client{Transport: tr, Timeout: 3 * time.Second}
			for i, want := range []int{http.StatusNoContent, http.StatusForbidden} {
				var reused bool
				trace := &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) { reused = info.Reused }}
				req, err := http.NewRequestWithContext(httptrace.WithClientTrace(t.Context(), trace), "GET", scheme+"://"+authority+"/", nil)
				require.NoError(t, err)
				resp, err := client.Do(req)
				require.NoError(t, err)
				body, err := io.ReadAll(resp.Body)
				resp.Body.Close()
				require.NoError(t, err)
				require.Equal(t, want, resp.StatusCode)
				if i == 1 {
					require.Contains(t, string(body), "blocked IP address 10.0.0.8")
					if scheme == "https" {
						require.True(t, reused, "same inspected client connection")
					}
				}
			}
			require.EqualValues(t, 2, lookups.Load())
			require.EqualValues(t, 1, upstreamCalls.Load())
		})
	}
}

func TestAliasRulesAtEachEntryPoint(t *testing.T) {
	for _, tc := range []struct {
		name                           string
		rule                           rule
		port                           string
		wantPlain, wantTLS, wantTunnel int
	}{
		{"host deny", rule{deny: true}, "same", 403, 403, 403},
		{"path deny", rule{deny: true, paths: []string{"/private"}}, "same", 204, 204, 403},
		{"other port", rule{deny: true}, "other", 204, 204, 200},
		{"unused alias", rule{}, "same", 204, 204, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, form := range []string{"plain", "inspected", "tunnel"} {
				t.Run(form, func(t *testing.T) {
					var calls atomic.Int32
					up := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						calls.Add(1)
						w.WriteHeader(http.StatusNoContent)
					}))
					upCert, upRoots := testCertificate(t)
					if form == "inspected" {
						up.TLS = &tls.Config{Certificates: []tls.Certificate{upCert}}
						up.StartTLS()
					} else {
						up.Start()
					}
					defer up.Close()
					port := netip.MustParseAddrPort(up.Listener.Addr().String()).Port()
					target := net.JoinHostPort("origin.test", strconv.Itoa(int(port)))
					aliasPort := port
					if tc.port == "other" {
						aliasPort = 1
					}
					ca, roots := testInspectionCA(t)
					origin := testOrigin{authority: target, rules: []rule{{}}}
					if form == "inspected" {
						origin.rules = []rule{{paths: []string{"/**"}}}
					}
					cfg := upstreamConfig{resolver: resolveFunc(func(context.Context, string) (Resolution, error) {
						return Resolution{Aliases: []string{"middle.test", "Alias.TEST."}, Addresses: []netip.Addr{netip.MustParseAddr("127.0.0.1")}}, nil
					}), allowCIDRs: []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}}
					p, err := newTestProxy([]testOrigin{origin, {authority: net.JoinHostPort("alias.test", strconv.Itoa(int(aliasPort))), rules: []rule{tc.rule}}}, ca, upRoots, cfg)
					require.NoError(t, err)
					defer p.closeIdleConnections()
					s := httptest.NewServer(p)
					defer s.Close()
					if form == "tunnel" {
						c, err := net.DialTimeout("tcp", s.Listener.Addr().String(), time.Second)
						require.NoError(t, err)
						defer c.Close()
						require.NoError(t, c.SetDeadline(time.Now().Add(time.Second)))
						_, err = fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target)
						require.NoError(t, err)
						resp, err := http.ReadResponse(bufio.NewReader(c), &http.Request{Method: http.MethodConnect})
						require.NoError(t, err)
						require.Equal(t, tc.wantTunnel, resp.StatusCode)
						if resp.StatusCode == 403 {
							body, err := io.ReadAll(resp.Body)
							require.NoError(t, err)
							require.Contains(t, string(body), "alias.test")
							resp.Body.Close()
						}
						return
					}
					scheme, want := "http", tc.wantPlain
					if form == "inspected" {
						scheme, want = "https", tc.wantTLS
					}
					proxyURL, err := url.Parse(s.URL)
					require.NoError(t, err)
					tr := &http.Transport{Proxy: http.ProxyURL(proxyURL), TLSClientConfig: &tls.Config{RootCAs: roots}}
					defer tr.CloseIdleConnections()
					client := http.Client{Transport: tr, Timeout: 3 * time.Second}
					resp, err := client.Get(scheme + "://" + target + "/private")
					require.NoError(t, err)
					resp.Body.Close()
					require.Equal(t, want, resp.StatusCode)
					if want == 403 {
						require.Zero(t, calls.Load())
					} else {
						require.EqualValues(t, 1, calls.Load())
					}
				})
			}
		})
	}
}

func TestDialSourcesAndCIDRs(t *testing.T) {
	loop := netip.MustParseAddr("127.0.0.1")
	unused := resolveFunc(func(context.Context, string) (Resolution, error) {
		t.Fatal("unexpected DNS lookup")
		return Resolution{}, nil
	})
	cfg := upstreamConfig{resolver: unused, staticHosts: map[string]netip.Addr{"STATIC.test.": loop}, gateway: loop, hostPorts: []string{"gateway.test:443"},
		blockCIDRs: []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")}, allowCIDRs: []netip.Prefix{netip.MustParsePrefix("192.0.2.20/32")}}
	d, err := newUpstreamDialer(cfg)
	require.NoError(t, err)
	for _, tc := range []struct {
		name       string
		kind       upstreamKind
		addr, code string
	}{
		{"static.test", staticName, "", "blocked_cidr"}, {"127.0.0.1", literalAddress, "", "blocked_cidr"},
		{"192.0.2.22", literalAddress, "", "blocked_cidr"}, {"192.0.2.20", literalAddress, "192.0.2.20", ""},
		{"gateway.test", hostPort, loop.String(), ""}, {"203.0.113.1", literalAddress, "203.0.113.1", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := testUpstream(t, d, tc.name+":443")
			require.Equal(t, tc.kind, up.kind)
			got, err := d.candidates(t.Context(), up, inspected)
			if tc.code != "" {
				var blocked *block
				require.ErrorAs(t, err, &blocked)
				require.Equal(t, tc.code, string(blocked.code))
				require.Empty(t, got)
				return
			}
			require.NoError(t, err)
			require.Equal(t, []netip.Addr{netip.MustParseAddr(tc.addr)}, got)
		})
	}
}

func TestDeniedAddressCoversItsNames(t *testing.T) {
	const deniedIP, otherIP = "203.0.113.7", "203.0.113.8"
	cfg := upstreamConfig{
		resolver: resolveFunc(func(context.Context, string) (Resolution, error) {
			return Resolution{Addresses: []netip.Addr{netip.MustParseAddr(otherIP), netip.MustParseAddr(deniedIP)}}, nil
		}),
		staticHosts: map[string]netip.Addr{"static.test": netip.MustParseAddr(deniedIP)},
		gateway:     netip.MustParseAddr(deniedIP),
		hostPorts:   []string{"gateway.test:443"},
		// An allowed range lifts CIDR rules, not denies.
		allowCIDRs: []netip.Prefix{netip.MustParsePrefix("203.0.113.0/24")},
	}
	hostDeny := rule{host: deniedIP + ":443", deny: true}
	pathDeny := rule{host: deniedIP + ":443", deny: true, paths: []string{"/private"}}
	for _, tc := range []struct {
		name, target string
		rule         rule
		conn         outcome
		blocked      bool
	}{
		{"one of several addresses", "origin.test:443", hostDeny, inspected, true},
		{"tunnel", "origin.test:443", hostDeny, tunneled, true},
		{"static name", "static.test:443", hostDeny, inspected, true},
		{"mapped spelling of the address", "origin.test:443", rule{host: "[::ffff:" + deniedIP + "]:443", deny: true}, inspected, true},
		{"another port", "origin.test:8443", hostDeny, inspected, false},
		{"another address", "origin.test:443", rule{host: "203.0.113.9:443", deny: true}, inspected, false},
		{"path deny on a tunnel", "origin.test:443", pathDeny, tunneled, true},
		{"path deny on an inspected connection", "origin.test:443", pathDeny, inspected, false},
		{"gateway behind a host port", "gateway.test:443", hostDeny, tunneled, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ca, _ := testInspectionCA(t)
			p, err := newProxy([]rule{tc.rule}, ca, nil, cfg)
			require.NoError(t, err)
			got, err := p.dialer.candidates(t.Context(), testUpstream(t, p.dialer, tc.target), tc.conn)
			if !tc.blocked {
				require.NoError(t, err)
				require.NotEmpty(t, got)
				return
			}
			var b *block
			require.ErrorAs(t, err, &b)
			require.Equal(t, denied, b.code)
			require.Equal(t, p.policy.Load().rules()[0].rule.id, b.rule)
			require.Contains(t, b.reason, deniedIP)
			require.Empty(t, got)
		})
	}
}

func TestDefaultBlockedRanges(t *testing.T) {
	blockedBy := func(t *testing.T, cfg upstreamConfig, addr string) bool {
		t.Helper()
		d, err := newUpstreamDialer(cfg)
		require.NoError(t, err)
		_, err = d.candidates(t.Context(), testUpstream(t, d, addr+":443"), inspected)
		if err == nil {
			return false
		}
		var b *block
		require.ErrorAs(t, err, &b)
		require.Equal(t, blockedCIDR, b.code)
		return true
	}
	for _, r := range []struct {
		first, last   string
		before, after string // Public neighbours, where there are any.
	}{
		{"0.0.0.0", "0.255.255.255", "", "1.0.0.0"},
		{"10.0.0.0", "10.255.255.255", "9.255.255.255", "11.0.0.0"},
		{"100.64.0.0", "100.127.255.255", "100.63.255.255", "100.128.0.0"},
		{"127.0.0.0", "127.255.255.255", "126.255.255.255", "128.0.0.0"},
		{"169.254.0.0", "169.254.255.255", "169.253.255.255", "169.255.0.0"},
		{"172.16.0.0", "172.31.255.255", "172.15.255.255", "172.32.0.0"},
		{"192.0.0.0", "192.0.0.255", "191.255.255.255", "192.0.1.0"},
		{"192.168.0.0", "192.168.255.255", "192.167.255.255", "192.169.0.0"},
		{"198.18.0.0", "198.19.255.255", "198.17.255.255", "198.20.0.0"},
		{"224.0.0.0", "255.255.255.255", "223.255.255.255", ""},
	} {
		t.Run(r.first, func(t *testing.T) {
			for _, addr := range []string{r.first, r.last} {
				require.True(t, blockedBy(t, upstreamConfig{}, addr), addr)
			}
			for _, addr := range []string{r.before, r.after} {
				if addr != "" {
					require.False(t, blockedBy(t, upstreamConfig{}, addr), addr)
				}
			}
		})
	}
	tailnet := upstreamConfig{allowCIDRs: []netip.Prefix{netip.MustParsePrefix("100.64.0.0/10")}}
	require.False(t, blockedBy(t, tailnet, "100.64.0.1"))
}

func testUpstream(t *testing.T, d *upstreamDialer, target string) upstream {
	t.Helper()
	a, err := parseAuthority(target, "")
	require.NoError(t, err)
	up, err := d.upstream(a)
	require.NoError(t, err)
	return up
}

// The dialer says at construction what it cannot reach, and tells apart the
// kinds that skip the tunnel's server-name check.
func TestUpstreamOfAnAuthority(t *testing.T) {
	loop := netip.MustParseAddr("127.0.0.1")
	resolver := resolveFunc(func(context.Context, string) (Resolution, error) { return Resolution{}, nil })
	hostPorts := []string{"host.test:3000", "192.0.2.9:3000"}
	for _, tc := range []struct {
		name, target string
		cfg          upstreamConfig
		kind         upstreamKind
		named        bool
		err          string
	}{
		{"DNS name", "origin.test:443", upstreamConfig{resolver: resolver}, dnsName, true, ""},
		{"DNS name without a resolver", "origin.test:443", upstreamConfig{}, 0, false, "missing resolver for origin.test"},
		{"static name needs no resolver", "static.test:443", upstreamConfig{staticHosts: map[string]netip.Addr{"static.test": loop}}, staticName, true, ""},
		{"literal address", "192.0.2.1:443", upstreamConfig{}, literalAddress, false, ""},
		{"IPv6 literal", "[2001:db8::1]:443", upstreamConfig{resolver: resolver}, 0, false, "requires an IPv4 address"},
		{"host port", "host.test:3000", upstreamConfig{gateway: loop, hostPorts: hostPorts}, hostPort, false, ""},
		{"host port on a literal", "192.0.2.9:3000", upstreamConfig{gateway: loop, hostPorts: hostPorts}, hostPort, false, ""},
		{"host port without a gateway", "host.test:3000", upstreamConfig{hostPorts: hostPorts}, 0, false, "missing gateway for host.test:3000"},
		{"another port of a host port's name", "host.test:3001", upstreamConfig{gateway: loop, hostPorts: hostPorts, resolver: resolver}, dnsName, true, ""},
		{"host port wins over a static name", "host.test:3000", upstreamConfig{gateway: loop, hostPorts: hostPorts, staticHosts: map[string]netip.Addr{"host.test": netip.MustParseAddr("192.0.2.5")}}, hostPort, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, err := newUpstreamDialer(tc.cfg)
			require.NoError(t, err)
			a, err := parseAuthority(tc.target, "")
			require.NoError(t, err)
			up, err := d.upstream(a)
			if tc.err != "" {
				require.ErrorContains(t, err, tc.err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.kind, up.kind)
			require.Equal(t, tc.named, up.answersToName())
		})
	}
}

func TestInvalidUpstreamConfiguration(t *testing.T) {
	ip := netip.MustParseAddr("192.0.2.2")
	for _, cfg := range []upstreamConfig{
		{staticHosts: map[string]netip.Addr{"v6.test": netip.IPv6Loopback()}},
		{staticHosts: map[string]netip.Addr{"api.test": ip, "API.TEST.": ip}},
		{gateway: netip.IPv6Loopback()}, {blockCIDRs: []netip.Prefix{{}}},
	} {
		_, err := newUpstreamDialer(cfg)
		require.Error(t, err)
	}
}

func TestCheckedAddressesRemainPinned(t *testing.T) {
	answer := []netip.Addr{netip.MustParseAddr("192.0.2.10")}
	d, err := newUpstreamDialer(upstreamConfig{resolver: resolveFunc(func(context.Context, string) (Resolution, error) {
		return Resolution{Addresses: answer}, nil
	})})
	require.NoError(t, err)
	got, err := d.candidates(t.Context(), testUpstream(t, d, "origin.test:443"), inspected)
	require.NoError(t, err)
	answer[0] = netip.MustParseAddr("10.0.0.1")
	require.Equal(t, netip.MustParseAddr("192.0.2.10"), got[0])
}

func TestLookupFailureBlocksConnect(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer Resolution
		err    error
	}{
		{"resolver error", Resolution{}, errors.New("DNS unavailable")},
		{"empty answer", Resolution{}, nil},
		{"IPv6 answer", Resolution{Addresses: []netip.Addr{netip.IPv6Loopback()}}, nil},
		{"invalid alias", Resolution{Aliases: []string{"bad..name"}, Addresses: []netip.Addr{netip.MustParseAddr("192.0.2.2")}}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := upstreamConfig{resolver: resolveFunc(func(context.Context, string) (Resolution, error) { return tc.answer, tc.err })}
			p, err := newTestProxy([]testOrigin{{authority: "origin.test:443", rules: []rule{{}}}}, nil, nil, cfg)
			require.NoError(t, err)
			w := httptest.NewRecorder()
			p.ServeHTTP(w, httptest.NewRequest(http.MethodConnect, "origin.test:443", nil))
			require.Equal(t, http.StatusForbidden, w.Code)
		})
	}
}

func TestAbandonedRequestStopsResolution(t *testing.T) {
	started, stopped := make(chan struct{}), make(chan struct{})
	resolver := resolveFunc(func(ctx context.Context, _ string) (Resolution, error) {
		close(started)
		<-ctx.Done()
		close(stopped)
		return Resolution{}, ctx.Err()
	})
	p, err := newTestProxy([]testOrigin{{authority: "origin.test:80", rules: []rule{{}}}}, nil, nil, upstreamConfig{resolver: resolver})
	require.NoError(t, err)
	defer p.closeIdleConnections()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r := httptest.NewRequestWithContext(ctx, http.MethodGet, "http://origin.test/", nil)
	done := make(chan struct{})
	go func() {
		p.ServeHTTP(httptest.NewRecorder(), r)
		close(done)
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("resolver did not start")
	}
	cancel()
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("resolver outlived the abandoned request")
	}
	<-done
}

func TestLookupTimeoutIsABlock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d, err := newUpstreamDialer(upstreamConfig{resolver: resolveFunc(func(ctx context.Context, _ string) (Resolution, error) {
			<-ctx.Done()
			return Resolution{}, ctx.Err()
		})})
		require.NoError(t, err)
		_, err = d.dial(t.Context(), testUpstream(t, d, "origin.test:443"), inspected)
		var blocked *block
		require.ErrorAs(t, err, &blocked)
		require.Equal(t, resolutionFailed, blocked.code)
	})
}

func TestDialTriesSecondAddressAfterFirstTimesOut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ips := []netip.Addr{netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("192.0.2.2")}
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		var attempts []string
		client, server := net.Pipe()
		defer client.Close()
		defer server.Close()
		got, err := dialAddresses(ctx, ips, "443", func(attempt context.Context, network, endpoint string) (net.Conn, error) {
			require.Equal(t, "tcp4", network)
			attempts = append(attempts, endpoint)
			if len(attempts) == 1 {
				<-attempt.Done()
				return nil, attempt.Err()
			}
			require.NoError(t, attempt.Err())
			return client, nil
		})
		require.NoError(t, err)
		require.Same(t, client, got)
		require.Equal(t, []string{"192.0.2.1:443", "192.0.2.2:443"}, attempts)
	})
}
