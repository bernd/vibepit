package netproxy

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"
)

// Every flow the proxy does not let through is reported once, with the code
// a flow record will carry. A flow it lets through is not, even if the
// upstream then fails.
func TestEveryBlockIsReportedOnce(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	t.Cleanup(up.Close)
	_, port, err := net.SplitHostPort(up.Listener.Addr().String())
	require.NoError(t, err)
	origin := net.JoinHostPort("origin.test", port)
	loop := netip.MustParseAddr("127.0.0.1")
	ca, _ := testInspectionCA(t)
	p, err := newTestProxy([]testOrigin{
		{authority: origin, rules: []rule{{paths: []string{"/public"}}, {deny: true, paths: []string{"/private"}}}},
		{authority: "denied.test:80", rules: []rule{{deny: true}}},
		{authority: "cidr.test:80", rules: []rule{{}}},
		{authority: "dns.test:80", rules: []rule{{}}},
		{authority: "down.test:1", rules: []rule{{}}},
	}, ca, nil, upstreamConfig{
		staticHosts: map[string]netip.Addr{"origin.test": loop, "down.test": loop, "cidr.test": netip.MustParseAddr("10.0.0.8")},
		allowCIDRs:  []netip.Prefix{netip.PrefixFrom(loop, 32)},
		resolver: resolveFunc(func(context.Context, string) (Resolution, error) {
			return Resolution{}, errors.New("no such name")
		}),
	})
	require.NoError(t, err)
	t.Cleanup(p.closeIdleConnections)
	var reported []block
	p.onBlock = func(b block) { reported = append(reported, b) }

	for _, tc := range []struct {
		name, method, target string
		status               int
		code                 blockCode
		authority            string
		rule                 string // The IDs follow the order of the rules above.
	}{
		{"allowed request", http.MethodGet, "http://" + origin + "/public", http.StatusNoContent, "", "", ""},
		{"upstream down", http.MethodGet, "http://down.test:1/", http.StatusBadGateway, "", "", ""},
		{"no allow for the request", http.MethodGet, "http://" + origin + "/other", http.StatusForbidden, requestNotAllowlisted, origin, ""},
		{"request deny", http.MethodGet, "http://" + origin + "/private", http.StatusForbidden, requestDenied, origin, "r2"},
		{"path no rule can match", http.MethodGet, "http://" + origin + "/public/%2e%2e/public", http.StatusForbidden, requestInvalidPath, origin, ""},
		{"no allow for the host", http.MethodGet, "http://unlisted.test/", http.StatusForbidden, notAllowlisted, "unlisted.test:80", ""},
		{"host deny", http.MethodGet, "http://denied.test/", http.StatusForbidden, denied, "denied.test:80", "r3"},
		{"CONNECT without an allow", http.MethodConnect, "unlisted.test:443", http.StatusForbidden, notAllowlisted, "unlisted.test:443", ""},
		{"CONNECT to a denied host", http.MethodConnect, "denied.test:80", http.StatusForbidden, denied, "denied.test:80", "r3"},
		{"blocked address", http.MethodGet, "http://cidr.test/", http.StatusForbidden, blockedCIDR, "cidr.test:80", ""},
		{"blocked address in a tunnel", http.MethodConnect, "cidr.test:80", http.StatusForbidden, blockedCIDR, "cidr.test:80", ""},
		{"failed lookup", http.MethodGet, "http://dns.test/", http.StatusForbidden, resolutionFailed, "dns.test:80", ""},
		{"https URL outside CONNECT", http.MethodGet, "https://" + origin + "/public", http.StatusBadRequest, invalidTarget, "", ""},
		{"target that does not parse", http.MethodConnect, "origin.test:0", http.StatusBadRequest, invalidTarget, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reported = nil
			w := httptest.NewRecorder()
			p.ServeHTTP(w, httptest.NewRequest(tc.method, tc.target, nil))
			require.Equal(t, tc.status, w.Code)
			if tc.code == "" {
				require.Empty(t, reported)
				return
			}
			require.Len(t, reported, 1)
			require.Equal(t, tc.code, reported[0].code)
			require.Equal(t, tc.rule, reported[0].rule)
			require.Equal(t, w.Body.String(), reported[0].reason+"\n")
			if tc.authority == "" {
				require.Zero(t, reported[0].authority)
			} else {
				require.Equal(t, tc.authority, reported[0].authority.String())
			}
		})
	}

	t.Run("another host inside an inspected connection", func(t *testing.T) {
		reported = nil
		a, err := parseAuthority(origin, "")
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodGet, "/public", nil)
		req.Host = "other.test"
		w := httptest.NewRecorder()
		p.serveInner(w, req, a)
		require.Equal(t, http.StatusMisdirectedRequest, w.Code)
		require.Len(t, reported, 1)
		require.Equal(t, hostMismatch, reported[0].code)
		require.Equal(t, a, reported[0].authority)
	})
}
