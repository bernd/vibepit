package netproxy

import (
	"net/url"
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
	} {
		t.Run(tc.name, func(t *testing.T) {
			policy, err := compileRules(tc.rules)
			require.NoError(t, err)
			u, err := url.ParseRequestURI(tc.path)
			require.NoError(t, err)
			require.Equal(t, tc.want, policy.allows(u))
		})
	}
}

func TestInvalidPolicyFailsToLoad(t *testing.T) {
	for _, invalid := range []rule{
		{when: "request.path"}, {when: "request.missing == 1"},
		{paths: []string{"relative"}}, {paths: []string{"/a**b"}},
	} {
		_, err := compileRules([]rule{invalid})
		require.Error(t, err)
	}
}
