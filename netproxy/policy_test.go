package netproxy

import (
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAuthorizationUsesUpstreamPath(t *testing.T) {
	for _, tc := range []struct {
		name, path string
		rules      []rule
		want       bool
	}{
		{"encoded separator can leave allow", "/packages/a%2Fb", []rule{{paths: []string{"/packages/*"}}}, false},
		{"encoded separator stays in prefix", "/packages/a%2Fb", []rule{{paths: []string{"/packages/**"}}}, true},
		{"deny sees decoded separator", "/A%2fb", []rule{{}, {deny: true, paths: []string{"/a/b"}}}, false},
		{"when sees both paths", "/packages/a%2Fb", []rule{{when: `request.path == "/packages/a/b"`}}, false},
		{"deny-only when sees both paths", "/packages/a%5Cb", []rule{{}, {deny: true, when: `request.path == "/packages/a/b"`}}, false},
		{"invalid path even with host allow", "/out/%2e%2e/in", []rule{{}, {deny: true, paths: []string{"/private"}}}, false},
		{"deny trailing slash", "/private/", []rule{{}, {deny: true, paths: []string{"/private"}}}, false},
		{"single segment excludes root", "/", []rule{{paths: []string{"/*"}}}, false},
		{"root recursive", "/", []rule{{paths: []string{"/**"}}}, true},
		{"recursive includes parent", "/packages", []rule{{paths: []string{"/packages/**"}}}, true},
		{"empty expansion matches nothing", "/public", []rule{{paths: []string{}}}, false},
		{"allow case", "/PUBLIC", []rule{{paths: []string{"/public"}}}, false},
		{"encoded traversal out of allow", "/repos/acme/api/..%2F..%2Fother", []rule{{paths: []string{"/repos/acme/api/**"}}}, false},
		{"scoped package name", "/@scope%2fname", []rule{{paths: []string{"/**"}}}, true},
		{"empty segment", "/a//b", []rule{{paths: []string{"/**"}}}, false},
		{"encoded empty segment", "/a/%2Fb", []rule{{paths: []string{"/**"}}}, false},
		{"NUL", "/a%00b", []rule{{paths: []string{"/**"}}}, false},
		{"allow trailing slash on path", "/public/", []rule{{paths: []string{"/public"}}}, true},
		{"allow trailing slash on pattern", "/public", []rule{{paths: []string{"/public/"}}}, true},
		{"two trailing slashes", "/public//", []rule{{paths: []string{"/public"}}}, false},
		{"deny sees path without parameters", "/admin;x", []rule{{}, {deny: true, paths: []string{"/admin"}}}, false},
		{"deny sees path with parameters", "/admin;x", []rule{{}, {deny: true, paths: []string{"/admin;x"}}}, false},
		{"deny sees parameters stripped mid-path", "/a;x=1/b", []rule{{}, {deny: true, paths: []string{"/a/b"}}}, false},
		{"deny sees parameters after encoded separator", "/a;x%2Fb", []rule{{}, {deny: true, paths: []string{"/a/b"}}}, false},
		{"deny sees parameters cut at raw segment", "/admin;x%2Fy", []rule{{}, {deny: true, paths: []string{"/admin"}}}, false},
		{"allow needs path with parameters", "/public;x", []rule{{paths: []string{"/public"}}}, false},
		{"allow needs path without parameters", "/public;x", []rule{{paths: []string{"/public;x"}}}, false},
		{"allow covers both parameter readings", "/public;x", []rule{{paths: []string{"/public", "/public;x"}}}, true},
		{"parameters under recursive allow", "/files/a;v=1/b", []rule{{paths: []string{"/files/**"}}}, true},
		{"when sees path without parameters", "/admin;x", []rule{{}, {deny: true, when: `request.path == "/admin"`}}, false},
		{"encoded semicolon is a literal", "/admin%3Bx", []rule{{}, {deny: true, paths: []string{"/admin"}}}, true},
		{"encoded semicolon matches its pattern", "/a%3Bb", []rule{{paths: []string{"/a;b"}}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, origin := testPolicy(t, tc.rules...)
			u, err := url.ParseRequestURI(tc.path)
			require.NoError(t, err)
			require.Equal(t, tc.want, p.request(origin, u).outcome == allowed)
		})
	}
}

// Three nested passes over 100 elements cost far more than the limit, and
// the condition is true for every one of them.
func TestConditionOverCostLimitFailsClosed(t *testing.T) {
	list := "[" + strings.TrimSuffix(strings.Repeat("0,", 100), ",") + "]"
	costly := list + ".all(a, " + list + ".all(b, " + list + ".all(c, a == b && b == c)))"
	u, err := url.ParseRequestURI("/")
	require.NoError(t, err)

	for _, tc := range []struct {
		name  string
		rules []rule
		want  decision
	}{
		{"cheap allow matches", []rule{{when: list + ".all(a, a == 0)"}}, decision{outcome: allowed}},
		{"allow does not match", []rule{{when: costly}}, blockedBy(requestNotAllowlisted)},
		{"deny matches", []rule{{}, {deny: true, when: "!" + costly}}, blockedBy(requestDenied)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, origin := testPolicy(t, tc.rules...)
			require.Equal(t, tc.want, p.request(origin, u))
		})
	}
}

func TestInvalidPolicyFailsToLoad(t *testing.T) {
	for _, invalid := range []rule{
		{when: "request.path"}, {when: "request.missing == 1"},
		{when: `request.path == "` + strings.Repeat("a", maxConditionLength) + `"`},
		{paths: []string{"relative"}}, {paths: []string{"/a**b"}},
	} {
		invalid.host = "origin.test:443"
		_, err := compilePolicy([]rule{invalid}, nil)
		require.Error(t, err)
	}
	for _, host := range []string{"origin.test", "origin.test:0", "user@origin.test:443", "origin..test:443"} {
		_, err := compilePolicy([]rule{{host: host}}, nil)
		require.Error(t, err, host)
	}
}

// testPolicy puts every rule on one origin.
func testPolicy(t *testing.T, rules ...rule) (*policy, authority) {
	t.Helper()
	origin, err := parseAuthority("origin.test:443", "")
	require.NoError(t, err)
	for i := range rules {
		rules[i].host = origin.String()
	}
	p, err := compilePolicy(rules, nil)
	require.NoError(t, err)
	return p, origin
}

func TestPolicyDecisions(t *testing.T) {
	pathDeny := rule{deny: true, paths: []string{"/private"}}
	for _, tc := range []struct {
		name  string
		rules []rule
		// The connection decision, the request decision for /private, and
		// the alias decisions on an inspected and on a tunneled connection.
		conn, request, alias, tunnelAlias decision
	}{
		{"no rules", nil,
			blockedBy(notAllowlisted), blockedBy(notAllowlisted), decision{outcome: allowed}, decision{outcome: allowed}},
		{"host allow", []rule{{}},
			decision{outcome: tunneled}, decision{outcome: allowed}, decision{outcome: allowed}, decision{outcome: allowed}},
		{"path allow", []rule{{paths: []string{"/public"}}},
			decision{outcome: inspected}, blockedBy(requestNotAllowlisted), decision{outcome: allowed}, decision{outcome: allowed}},
		{"matching path allow", []rule{{paths: []string{"/private"}}},
			decision{outcome: inspected}, decision{outcome: allowed}, decision{outcome: allowed}, decision{outcome: allowed}},
		{"condition alone", []rule{{when: `request.path == "/private"`}},
			decision{outcome: inspected}, decision{outcome: allowed}, decision{outcome: allowed}, decision{outcome: allowed}},
		{"empty expansion admits nothing", []rule{{paths: []string{}}},
			blockedBy(notAllowlisted), blockedBy(notAllowlisted), decision{outcome: allowed}, decision{outcome: allowed}},
		{"host deny alone", []rule{{deny: true}},
			blockedBy(denied), blockedBy(denied), blockedBy(denied), blockedBy(denied)},
		{"host deny wins over allows", []rule{{}, {paths: []string{"/private"}}, {deny: true}},
			blockedBy(denied), blockedBy(denied), blockedBy(denied), blockedBy(denied)},
		{"path deny alone", []rule{pathDeny},
			blockedBy(notAllowlisted), blockedBy(notAllowlisted), decision{outcome: allowed}, blockedBy(requestDenied)},
		{"path deny on host allow", []rule{{}, pathDeny},
			decision{outcome: inspected}, blockedBy(requestDenied), decision{outcome: allowed}, blockedBy(requestDenied)},
		{"path deny wins over path allow", []rule{pathDeny, {paths: []string{"/**"}}},
			decision{outcome: inspected}, blockedBy(requestDenied), decision{outcome: allowed}, blockedBy(requestDenied)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, origin := testPolicy(t, tc.rules...)
			u, err := url.ParseRequestURI("/private")
			require.NoError(t, err)
			require.Equal(t, tc.conn, p.connection(origin), "connection")
			require.Equal(t, tc.request, p.request(origin, u), "request")
			require.Equal(t, tc.alias, p.alias(origin, inspected), "alias on an inspected connection")
			require.Equal(t, tc.tunnelAlias, p.alias(origin, tunneled), "alias on a tunneled connection")
		})
	}
}

func TestPolicyMatchesHostAndPort(t *testing.T) {
	p, err := compilePolicy([]rule{{host: "Origin.TEST.:443"}, {host: "origin.test:8443", deny: true}}, nil)
	require.NoError(t, err)
	for target, want := range map[string]decision{
		"origin.test:443":  {outcome: tunneled},
		"ORIGIN.test:443":  {outcome: tunneled},
		"origin.test:8443": blockedBy(denied),
		"origin.test:80":   blockedBy(notAllowlisted),
		"other.test:443":   blockedBy(notAllowlisted),
	} {
		a, err := parseAuthority(target, "")
		require.NoError(t, err)
		require.Equal(t, want, p.connection(a), target)
	}
}

// A whole-host allow forwards requests as they came, so a path no pattern
// could match is not a reason to block.
func TestRequestWithoutRequestRulesSkipsPathChecks(t *testing.T) {
	p, origin := testPolicy(t, rule{})
	u, err := url.ParseRequestURI("/a//b/../c")
	require.NoError(t, err)
	require.Equal(t, decision{outcome: allowed}, p.request(origin, u))
}

// A missing allow can be fixed by adding a rule. A path no pattern can match
// cannot, so the two must not share a code.
func TestUncheckablePathHasItsOwnCode(t *testing.T) {
	p, origin := testPolicy(t, rule{paths: []string{"/**"}})
	for path, want := range map[string]decision{
		"/a/b":       {outcome: allowed},
		"/a/../b":    blockedBy(requestInvalidPath),
		"/a/%2e%2e":  blockedBy(requestInvalidPath),
		"/a//b":      blockedBy(requestInvalidPath),
		"/a/%2Fb":    blockedBy(requestInvalidPath),
		"/a%00b":     blockedBy(requestInvalidPath),
		"/a/./b":     blockedBy(requestInvalidPath),
		"/a/..%2Fb":  blockedBy(requestInvalidPath),
		"/a/..%5Cb":  blockedBy(requestInvalidPath),
		"/a%2F..%2F": blockedBy(requestInvalidPath),
		"/a/..;/b":   blockedBy(requestInvalidPath),
		"/a/..;x=1/": blockedBy(requestInvalidPath),
		"/a/.;x/b":   blockedBy(requestInvalidPath),
		"/a/;x/b":    blockedBy(requestInvalidPath),
		"/a%2F..;x":  blockedBy(requestInvalidPath),
		"/a/..%3Bx":  {outcome: allowed},
		"/a;x/b;y":   {outcome: allowed},
	} {
		u, err := url.ParseRequestURI(path)
		require.NoError(t, err)
		require.Equal(t, want, p.request(origin, u), path)
	}
	pathAllow, origin := testPolicy(t, rule{paths: []string{"/public"}})
	u, err := url.ParseRequestURI("/other")
	require.NoError(t, err)
	require.Equal(t, blockedBy(requestNotAllowlisted), pathAllow.request(origin, u))
}

func TestHostPortsCannotHaveRequestRules(t *testing.T) {
	origin, err := parseAuthority("origin.test:443", "")
	require.NoError(t, err)
	hostPorts := map[authority]bool{origin: true}
	_, err = compilePolicy([]rule{{host: "origin.test:443"}, {host: "origin.test:443", deny: true}}, hostPorts)
	require.NoError(t, err)
	for _, requestRule := range []rule{{paths: []string{"/public"}}, {when: `request.path == "/"`}, {deny: true, paths: []string{"/private"}}} {
		requestRule.host = "origin.test:443"
		_, err := compilePolicy([]rule{requestRule}, hostPorts)
		require.ErrorContains(t, err, "host ports cannot have request rules")
	}
}

func TestPolicyListsItsRules(t *testing.T) {
	p, err := compilePolicy([]rule{{host: "B.test:443"}, {host: "a.test:443", deny: true}, {host: "b.test:443", paths: []string{"/x"}}}, nil)
	require.NoError(t, err)
	var got []string
	for _, listed := range p.rules() {
		got = append(got, listed.authority.String())
	}
	require.Equal(t, []string{"b.test:443", "a.test:443", "b.test:443"}, got)
}
