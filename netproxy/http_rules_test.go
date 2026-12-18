package netproxy

import (
	"crypto/tls"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// received is what the upstream saw of the requests that reached it.
type received struct {
	mu       sync.Mutex
	requests []*http.Request
	bodies   []string
}

func (rc *received) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	rc.mu.Lock()
	rc.requests = append(rc.requests, r)
	rc.bodies = append(rc.bodies, string(body))
	rc.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

// take returns the requests received since the last call.
func (rc *received) take() ([]*http.Request, []string) {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	requests, bodies := rc.requests, rc.bodies
	rc.requests, rc.bodies = nil, nil
	return requests, bodies
}

type requestForm struct {
	name   string
	proto  int
	client *http.Client
	base   string // Scheme and authority of the origin.
	got    *received
}

// eachRequestForm runs a test once for each way a request reaches policy:
// an ordinary proxy request, and HTTP/1.1 and HTTP/2 inside CONNECT.
func eachRequestForm(t *testing.T, rules []rule, test func(t *testing.T, form requestForm)) {
	t.Helper()
	for _, form := range []requestForm{{name: "plain", proto: 1}, {name: "CONNECT HTTP1", proto: 1}, {name: "CONNECT HTTP2", proto: 2}} {
		t.Run(form.name, func(t *testing.T) {
			form.got = &received{}
			up := httptest.NewUnstartedServer(form.got)
			cert, upstreamRoots := testCertificate(t)
			scheme := "https"
			if form.name == "plain" {
				scheme = "http"
				up.Start()
			} else {
				up.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
				up.StartTLS()
			}
			t.Cleanup(up.Close)
			_, port, err := net.SplitHostPort(up.Listener.Addr().String())
			require.NoError(t, err)
			authority := net.JoinHostPort("origin.test", port)
			ca, roots := testInspectionCA(t)
			p, err := newLoopbackProxy([]testOrigin{{authority: authority, rules: rules}}, ca, upstreamRoots)
			require.NoError(t, err)
			t.Cleanup(p.closeIdleConnections)
			server := httptest.NewServer(p)
			t.Cleanup(server.Close)
			proxyURL, err := url.Parse(server.URL)
			require.NoError(t, err)
			var protocols http.Protocols
			protocols.SetHTTP1(true)
			protocols.SetHTTP2(form.proto == 2)
			tr := &http.Transport{
				Proxy: http.ProxyURL(proxyURL), Protocols: &protocols, TLSClientConfig: &tls.Config{RootCAs: roots},
				// The client adds no header of its own, so the test knows
				// every header the proxy received.
				DisableCompression: true,
			}
			t.Cleanup(tr.CloseIdleConnections)
			form.client = &http.Client{Transport: tr, Timeout: 5 * time.Second}
			form.base = scheme + "://" + authority
			test(t, form)
		})
	}
}

func (form requestForm) do(t *testing.T, method, path string, header http.Header, body io.Reader) int {
	t.Helper()
	req, err := http.NewRequest(method, form.base+path, body)
	require.NoError(t, err)
	maps.Copy(req.Header, header)
	if req.Header["User-Agent"] == nil {
		req.Header["User-Agent"] = []string{""} // Tells the client to send none.
	}
	resp, err := form.client.Do(req)
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, form.proto, resp.ProtoMajor)
	return resp.StatusCode
}

// A condition decides on the headers the upstream will receive. Every header
// it can read arrives as the client sent it, and every header the upstream
// receives changed, or not at all, is one a condition cannot read.
func TestHeaderConditionsReadWhatTheUpstreamReceives(t *testing.T) {
	const preserved = `request.headers["x-kind"] == "a" && request.headers["accept-encoding"] == "br" && ` +
		`request.headers["user-agent"] == "agent/1" && request.headers["authorization"] == "Bearer client" && ` +
		`request.headers["cookie"] == "a=b; c=d" && request.headers["x-twice"] == "1" || ` +
		`request.path == "/bare" && !("accept-encoding" in request.headers) && !("user-agent" in request.headers)`
	eachRequestForm(t, []rule{{when: preserved}}, func(t *testing.T, form requestForm) {
		sent := http.Header{
			"X-Kind": {"a"}, "Accept-Encoding": {"br"}, "User-Agent": {"agent/1"}, "Accept": {"*/*"},
			"Authorization": {"Bearer client"}, "Cookie": {"a=b; c=d"}, "Content-Type": {"application/json"},
			"X-Twice": {"1"}, "X-Repeated": {"1", "2"},
			"X-Forwarded-For": {"192.0.2.1"}, "X-Forwarded-Host": {"other.test"}, "X-Forwarded-Proto": {"gopher"},
			"Forwarded": {"for=192.0.2.1"}, "Proxy-Authorization": {"Basic eDp5"}, "Te": {"trailers"},
		}
		named := []string{}
		if form.proto == 1 {
			// An HTTP/2 client cannot send these.
			sent["Connection"] = []string{"X-Hop, x-other-hop"}
			sent["X-Hop"] = []string{"1"}
			sent["Keep-Alive"] = []string{"timeout=5"}
			named = []string{"x-hop", "x-other-hop"}
		}
		require.Equal(t, http.StatusNoContent, form.do(t, "POST", "/", sent, strings.NewReader(`{}`)))
		requests, _ := form.got.take()
		require.Len(t, requests, 1)
		readable := func(header http.Header) http.Header {
			out := http.Header{}
			for name, values := range header {
				if lower := strings.ToLower(name); !unreadableHeaders[lower] && !slices.Contains(named, lower) {
					out[name] = values
				}
			}
			return out
		}
		require.Equal(t, readable(sent), readable(requests[0].Header))
		for _, name := range []string{"X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "Forwarded", "Proxy-Authorization", "X-Hop", "Keep-Alive"} {
			require.Empty(t, requests[0].Header.Values(name), name)
		}

		// The proxy's transport adds no Accept-Encoding and no User-Agent
		// of its own, so their absence is what the upstream sees too.
		require.Equal(t, http.StatusNoContent, form.do(t, "GET", "/bare", nil, nil))
		requests, _ = form.got.take()
		require.Len(t, requests, 1)
		require.Empty(t, requests[0].Header.Values("Accept-Encoding"))
		require.Empty(t, requests[0].Header.Values("User-Agent"))

		// One value changed is enough to fail the allow.
		changed := sent.Clone()
		changed["X-Twice"] = []string{"1", "1"}
		require.Equal(t, http.StatusForbidden, form.do(t, "POST", "/", changed, strings.NewReader(`{}`)))
		requests, _ = form.got.take()
		require.Empty(t, requests)
	})

	for _, name := range []string{"x-forwarded-for", "proxy-authorization", "te", "connection", "host", "content-length", "transfer-encoding"} {
		t.Run(name, func(t *testing.T) {
			// The deny matches whether or not the client sent the header.
			eachRequestForm(t, []rule{{}, {deny: true, when: `!("` + name + `" in request.headers)`}}, func(t *testing.T, form requestForm) {
				require.Equal(t, http.StatusForbidden, form.do(t, "GET", "/", nil, nil))
				requests, _ := form.got.take()
				require.Empty(t, requests)
			})
		})
	}
}

// chunked hides a body's length, so it goes out without a Content-Length.
type chunked struct{ io.Reader }

func TestBodyConditionsThroughTheProxy(t *testing.T) {
	const receivePack = "/acme/api.git/git-receive-pack"
	pack := strings.Repeat("p", 20*maxConditionBody)
	push := pushBody(idA + " " + idB + " refs/heads/main")
	rules := []rule{
		{methods: []string{"POST"}, paths: []string{"/items"}, when: `request.json.count == 1`},
		{methods: []string{"POST"}, paths: []string{"/graphql"}, when: `request.graphql.queryOnly`},
		{methods: []string{"POST"}, paths: []string{"/acme/*/git-receive-pack"}, when: branchesOnly},
		{methods: []string{"PUT"}, paths: []string{"/upload"}},
		{deny: true, paths: []string{"/items"}, when: `has(request.json.blocked) && request.json.blocked == true`},
	}
	gzipEncoded := http.Header{"Content-Encoding": {"gzip"}}
	eachRequestForm(t, rules, func(t *testing.T, form requestForm) {
		for _, tc := range []struct {
			name, method, path string
			header             http.Header
			body               string
			status             int
		}{
			{"JSON the allow matches", "POST", "/items", nil, `{"count": 1}`, http.StatusNoContent},
			{"JSON the allow matches, at the cap", "POST", "/items", nil, `{"count": 1, "pad": "` + strings.Repeat("a", maxConditionBody-24) + `"}`, http.StatusNoContent},
			{"gzip JSON", "POST", "/items", gzipEncoded, gzipped(t, `{"count": 1}`), http.StatusNoContent},
			{"JSON the allow does not match", "POST", "/items", nil, `{"count": 2}`, http.StatusForbidden},
			{"JSON the deny matches", "POST", "/items", nil, `{"count": 1, "blocked": true}`, http.StatusForbidden},
			{"JSON with a duplicate key", "POST", "/items", nil, `{"count": 2, "count": 1}`, http.StatusForbidden},
			{"JSON over the cap", "POST", "/items", nil, `{"count": 1, "pad": "` + strings.Repeat("a", 4*maxConditionBody) + `"}`, http.StatusForbidden},
			{"gzip JSON that inflates past the cap", "POST", "/items", gzipEncoded, gzipped(t, `{"count": 1, "pad": "`+strings.Repeat("a", 4*maxConditionBody)+`"}`), http.StatusForbidden},
			{"no body", "POST", "/items", nil, ``, http.StatusForbidden},
			{"GraphQL query", "POST", "/graphql", nil, `{"query": "{ viewer { login } }"}`, http.StatusNoContent},
			{"GraphQL mutation", "POST", "/graphql", nil, `{"query": "mutation { addStar(input: {}) { clientMutationId } }"}`, http.StatusForbidden},
			{"push to a branch", "POST", receivePack, nil, strings.TrimSuffix(push, "PACK\x00\x00\x00\x02") + pack, http.StatusNoContent},
			{"gzip push to a branch", "POST", receivePack, gzipEncoded, gzipped(t, push), http.StatusNoContent},
			{"push that deletes a branch", "POST", receivePack, nil, pushBody(idA+" "+idB+" refs/heads/main", idA+" "+zeroID+" refs/heads/old") + pack, http.StatusForbidden},
			{"push of a tag", "POST", receivePack, nil, pushBody(zeroID + " " + idB + " refs/tags/v1"), http.StatusForbidden},
			{"malformed push", "POST", receivePack, nil, "00zz" + pack, http.StatusForbidden},
			{"push with another method", "PUT", receivePack, nil, push, http.StatusForbidden},
			{"body no rule reads", "PUT", "/upload", nil, pack, http.StatusNoContent},
		} {
			for _, framing := range []string{"with a length", "chunked"} {
				t.Run(tc.name+" "+framing, func(t *testing.T) {
					var body io.Reader = strings.NewReader(tc.body)
					if framing == "chunked" {
						body = chunked{body}
					}
					require.Equal(t, tc.status, form.do(t, tc.method, tc.path, tc.header, body))
					requests, bodies := form.got.take()
					if tc.status != http.StatusNoContent {
						require.Empty(t, requests)
						return
					}
					// The upstream receives the bytes the client sent,
					// whatever the proxy read of them.
					require.Equal(t, []string{tc.body}, bodies)
					require.Equal(t, tc.header.Get("Content-Encoding"), requests[0].Header.Get("Content-Encoding"))
				})
			}
		}
	})
}

func TestMethodRulesThroughTheProxy(t *testing.T) {
	rules := []rule{{methods: []string{"GET", "HEAD", "OPTIONS"}}, {methods: []string{"POST"}, paths: []string{"/items"}}, {deny: true, methods: []string{"OPTIONS"}, paths: []string{"/items"}}}
	eachRequestForm(t, rules, func(t *testing.T, form requestForm) {
		for _, tc := range []struct {
			method, path string
			status       int
		}{
			{"GET", "/any/path?q=1", http.StatusNoContent},
			{"HEAD", "/items", http.StatusNoContent},
			{"OPTIONS", "/other", http.StatusNoContent},
			{"OPTIONS", "/items/", http.StatusForbidden},
			{"POST", "/items", http.StatusNoContent},
			{"POST", "/other", http.StatusForbidden},
			{"DELETE", "/items", http.StatusForbidden},
			{"PATCH", "/items", http.StatusForbidden},
		} {
			require.Equal(t, tc.status, form.do(t, tc.method, tc.path, nil, nil), "%s %s", tc.method, tc.path)
			requests, _ := form.got.take()
			if tc.status != http.StatusNoContent {
				require.Empty(t, requests)
				continue
			}
			require.Len(t, requests, 1)
			require.Equal(t, tc.method, requests[0].Method)
			require.Equal(t, tc.path, requests[0].RequestURI)
		}
	})
}
