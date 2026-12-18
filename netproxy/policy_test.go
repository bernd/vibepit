package netproxy

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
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
		// A condition compares as written. A deny by path belongs in a
		// path pattern, or in a pattern that ignores case.
		{"condition compares the path as written", "/ADMIN", []rule{{}, {deny: true, when: `request.path == "/admin"`}}, true},
		{"condition with a pattern that ignores case", "/ADMIN", []rule{{}, {deny: true, when: `request.path.matches("(?i)^/admin$")`}}, false},
		{"condition with a pattern on a decoded path", "/%41dmin%2FX", []rule{{}, {deny: true, when: `request.path.matches("(?i)^/admin/")`}}, false},
		{"condition with a pattern, other path", "/administrator", []rule{{}, {deny: true, when: `request.path.matches("(?i)^/admin(/|$)")`}}, true},
		{"deny pattern ignores case", "/ADMIN", []rule{{}, {deny: true, paths: []string{"/admin"}}}, false},
		{"deny sees a star as a character", "/admin/*", []rule{{}, {deny: true, paths: []string{"/admin/**"}}}, false},
		{"deny sees an encoded star", "/admin/%2A", []rule{{}, {deny: true, paths: []string{"/admin/**"}}}, false},
		{"deny sees encoded braces", "/admin/%7Bid%7D", []rule{{}, {deny: true, paths: []string{"/admin/*"}}}, false},
		{"a star in a path is not a pattern", "/files/*", []rule{{paths: []string{"/files/a"}}}, false},
		{"a star in a path matches as a character", "/files/*", []rule{{paths: []string{"/files/*"}}}, true},
		{"encoded semicolon matches its pattern", "/a%3Bb", []rule{{paths: []string{"/a;b"}}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, origin := testPolicy(t, tc.rules...)
			u, err := url.ParseRequestURI(tc.path)
			require.NoError(t, err)
			require.Equal(t, tc.want, verdict(p.request(origin, get(u))).outcome == allowed)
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
			require.Equal(t, tc.want, verdict(p.request(origin, get(u))))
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

// verdict is a decision without the rule that made it.
func verdict(d decision) decision {
	d.rule = ""
	return d
}

func get(u *url.URL) *http.Request {
	return &http.Request{Method: http.MethodGet, URL: u, Header: http.Header{}}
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
			require.Equal(t, tc.conn, verdict(p.connection(origin)), "connection")
			require.Equal(t, tc.request, verdict(p.request(origin, get(u))), "request")
			require.Equal(t, tc.alias, verdict(p.alias(origin, inspected)), "alias on an inspected connection")
			require.Equal(t, tc.tunnelAlias, verdict(p.alias(origin, tunneled)), "alias on a tunneled connection")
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
		require.Equal(t, want, verdict(p.connection(a)), target)
	}
}

// A whole-host allow forwards requests as they came, so a path no pattern
// could match is not a reason to block.
func TestRequestWithoutRequestRulesSkipsPathChecks(t *testing.T) {
	p, origin := testPolicy(t, rule{})
	u, err := url.ParseRequestURI("/a//b/../c")
	require.NoError(t, err)
	require.Equal(t, decision{outcome: allowed}, verdict(p.request(origin, get(u))))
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
		require.Equal(t, want, verdict(p.request(origin, get(u))), path)
	}
	pathAllow, origin := testPolicy(t, rule{paths: []string{"/public"}})
	u, err := url.ParseRequestURI("/other")
	require.NoError(t, err)
	require.Equal(t, blockedBy(requestNotAllowlisted), verdict(pathAllow.request(origin, get(u))))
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

func TestMethodRules(t *testing.T) {
	readOnly := []string{"GET", "HEAD", "OPTIONS"}
	for _, tc := range []struct {
		name, method string
		rules        []rule
		want         decision
	}{
		{"listed method", "GET", []rule{{methods: readOnly}}, decision{outcome: allowed}},
		{"another listed method", "HEAD", []rule{{methods: readOnly}}, decision{outcome: allowed}},
		{"unlisted method", "POST", []rule{{methods: readOnly}}, blockedBy(requestNotAllowlisted)},
		{"allow compares case", "get", []rule{{methods: readOnly}}, blockedBy(requestNotAllowlisted)},
		{"allows add up", "POST", []rule{{methods: readOnly}, {methods: []string{"POST"}}}, decision{outcome: allowed}},
		{"method and path", "POST", []rule{{methods: readOnly, paths: []string{"/**"}}, {methods: []string{"POST"}, paths: []string{"/other"}}}, blockedBy(requestNotAllowlisted)},
		{"method and condition", "POST", []rule{{methods: []string{"POST"}, when: `request.method == "POST"`}}, decision{outcome: allowed}},
		{"deny on a method", "DELETE", []rule{{}, {deny: true, methods: []string{"DELETE"}}}, blockedBy(requestDenied)},
		{"deny ignores case", "delete", []rule{{}, {deny: true, methods: []string{"DELETE"}}}, blockedBy(requestDenied)},
		{"deny on another method", "GET", []rule{{}, {deny: true, methods: []string{"DELETE"}}}, decision{outcome: allowed}},
		{"deny wins over a method allow", "GET", []rule{{methods: readOnly}, {deny: true, methods: []string{"GET"}, paths: []string{"/private"}}}, blockedBy(requestDenied)},
		{"custom method", "PROPFIND", []rule{{methods: []string{"PROPFIND"}}}, decision{outcome: allowed}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, origin := testPolicy(t, tc.rules...)
			require.Equal(t, inspected, p.connection(origin).outcome)
			r := httptest.NewRequest(tc.method, "/private", nil)
			require.Equal(t, tc.want, verdict(p.request(origin, r)))
		})
	}
	for _, methods := range [][]string{{}, {""}, {"GET", "bad method"}, {"CONNECT"}, {"connect"}, {"GE\tT"}} {
		_, err := compilePolicy([]rule{{host: "origin.test:443", methods: methods}}, nil)
		require.Error(t, err, "%q", methods)
	}
}

// Only a rule whose match depends on the path makes the proxy read it. A
// host restricted by method alone forwards paths as they came.
func TestPathIsReadOnlyWhereARuleDependsOnIt(t *testing.T) {
	for _, tc := range []struct {
		name string
		rule rule
		want decision
	}{
		{"methods", rule{methods: []string{"GET"}}, decision{outcome: allowed}},
		{"condition on a header", rule{when: `!("x-kind" in request.headers)`}, decision{outcome: allowed}},
		{"paths", rule{paths: []string{"/**"}}, blockedBy(requestInvalidPath)},
		{"condition on the path", rule{when: `request.path != ""`}, blockedBy(requestInvalidPath)},
		{"condition on a push", rule{when: `!request.git.push`}, blockedBy(requestInvalidPath)},
		{"condition on a push's updates", rule{when: `request.method == "GET" || request.git.updates.size() == 0`}, blockedBy(requestInvalidPath)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, origin := testPolicy(t, tc.rule)
			require.Equal(t, tc.want, verdict(p.request(origin, httptest.NewRequest("GET", "/a//b/../c", nil))))
		})
	}
}

// A decision names the rule that made it, by an ID that does not change
// when the policy is compiled again with rules added around it.
func TestDecisionNamesItsRule(t *testing.T) {
	var ids ruleIDs
	rules := ids.assign([]rule{
		{host: "origin.test:443", origin: "preset:example", paths: []string{"/public/**"}},
		{host: "origin.test:443", origin: "project", methods: []string{"POST"}, paths: []string{"/**"}},
		{host: "origin.test:443", origin: "global", deny: true, paths: []string{"/public/secret"}},
		{host: "tunnel.test:443", origin: "cli"},
		{host: "denied.test:443", origin: "runtime", deny: true},
	})
	require.Equal(t, []string{"r1", "r2", "r3", "r4", "r5"}, []string{rules[0].id, rules[1].id, rules[2].id, rules[3].id, rules[4].id})

	added := ids.assign(append([]rule{{host: "origin.test:443", origin: "runtime", deny: true, paths: []string{"/public/other"}}}, rules...))
	require.Equal(t, "r6", added[0].id)
	require.Equal(t, rules, added[1:])

	_, err := compilePolicy(append(rules, rules[0]), nil)
	require.ErrorContains(t, err, `rule ID "r1" is used twice`)

	for _, set := range []struct {
		rules []rule
		// The first request deny on the restricted host, which blocks a tunnel to
		// an alias of it.
		firstDeny, firstDenyLabel string
	}{{rules, "r3", "global"}, {added, "r6", "runtime"}} {
		p, err := compilePolicy(set.rules, nil)
		require.NoError(t, err)
		labels := make(map[string]string)
		for _, listed := range p.rules() {
			labels[listed.rule.id] = listed.rule.origin
		}
		restricted, _ := parseAuthority("origin.test:443", "")
		tunnel, _ := parseAuthority("tunnel.test:443", "")
		denied, _ := parseAuthority("denied.test:443", "")
		for _, tc := range []struct {
			name        string
			got         decision
			rule, label string
		}{
			{"path allow", p.request(restricted, httptest.NewRequest("GET", "/public/a", nil)), "r1", "preset:example"},
			{"first of two allows", p.request(restricted, httptest.NewRequest("POST", "/public/a", nil)), "r1", "preset:example"},
			{"method allow", p.request(restricted, httptest.NewRequest("POST", "/other", nil)), "r2", "project"},
			{"path deny", p.request(restricted, httptest.NewRequest("POST", "/public/SECRET", nil)), "r3", "global"},
			{"no rule", p.request(restricted, httptest.NewRequest("GET", "/other", nil)), "", ""},
			{"inspected connection", p.connection(restricted), "r1", "preset:example"},
			{"tunneled connection", p.connection(tunnel), "r4", "cli"},
			{"request to a whole-host allow", p.request(tunnel, httptest.NewRequest("GET", "/", nil)), "r4", "cli"},
			{"host deny", p.connection(denied), "r5", "runtime"},
			{"request to a denied host", p.request(denied, httptest.NewRequest("GET", "/", nil)), "r5", "runtime"},
			{"alias of a denied host", p.alias(denied, inspected), "r5", "runtime"},
			{"tunnel to an alias with a path deny", p.alias(restricted, tunneled), set.firstDeny, set.firstDenyLabel},
		} {
			t.Run(set.firstDeny+" first, "+tc.name, func(t *testing.T) {
				require.Equal(t, tc.rule, tc.got.rule)
				require.Equal(t, tc.label, labels[tc.got.rule])
			})
		}
	}
}

// Deny wins whatever the origin of the rules on either side and whatever
// their order.
func TestDenyWinsOverEveryAllow(t *testing.T) {
	allows := []rule{
		{origin: "preset:example"},
		{origin: "global", paths: []string{"/**"}},
		{origin: "project", methods: []string{"POST"}},
		{origin: "cli", when: `request.method == "POST"`},
		{origin: "runtime", methods: []string{"POST"}, paths: []string{"/repos/**"}, when: `request.json.ok == true`},
	}
	for _, tc := range []struct {
		name string
		deny rule
	}{
		{"method", rule{deny: true, methods: []string{"POST"}}},
		{"path", rule{deny: true, paths: []string{"/repos/*/hooks"}}},
		{"condition", rule{deny: true, when: `request.json.ok == true`}},
		{"condition that fails", rule{deny: true, when: `request.json.missing == true`}},
		{"method, path, and condition", rule{deny: true, methods: []string{"post"}, paths: []string{"/REPOS/**"}, when: `"ok" in request.json`}},
	} {
		for order, rules := range map[string][]rule{
			"deny first": append([]rule{tc.deny}, allows...),
			"deny last":  append(slices.Clone(allows), tc.deny),
		} {
			t.Run(tc.name+", "+order, func(t *testing.T) {
				p, host := testPolicy(t, slices.Clone(rules)...)
				r := httptest.NewRequest("POST", "/repos/acme/hooks", strings.NewReader(`{"ok": true}`))
				require.Equal(t, blockedBy(requestDenied), verdict(p.request(host, r)))
				// A deny on a body matches a request without one, so the
				// request that passes carries a body the denies can read.
				r = httptest.NewRequest("GET", "/other", strings.NewReader(`{"ok": false, "missing": false}`))
				require.Equal(t, decision{outcome: allowed}, verdict(p.request(host, r)))
			})
		}
	}
	p, host := testPolicy(t, append(slices.Clone(allows), rule{deny: true, origin: "project"})...)
	require.Equal(t, blockedBy(denied), verdict(p.connection(host)))
	require.Equal(t, blockedBy(denied), verdict(p.request(host, httptest.NewRequest("GET", "/other", nil))))
}
