package netproxy

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

type testRequest struct {
	method, target string
	header         http.Header
	body           string
}

func (tr testRequest) build() *http.Request {
	method, target := tr.method, tr.target
	if method == "" {
		method = http.MethodGet
	}
	if target == "" {
		target = "/"
	}
	r := httptest.NewRequest(method, target, strings.NewReader(tr.body))
	for name, values := range tr.header {
		r.Header[name] = values
	}
	return r
}

const (
	holds      = "true"
	doesNot    = "false"
	evalFailed = "error"
)

// conditionResult evaluates a condition as an allow and as a deny. One that
// holds matches both and one that does not matches neither. An evaluation
// error fails the allow and matches the deny.
func conditionResult(t *testing.T, when string, tr testRequest) string {
	t.Helper()
	allow, origin := testPolicy(t, rule{when: when})
	deny, _ := testPolicy(t, rule{}, rule{deny: true, when: when})
	allowed := allow.request(origin, tr.build()).outcome == allowed
	denied := deny.request(origin, tr.build()).code == requestDenied
	switch {
	case allowed && denied:
		return holds
	case !allowed && !denied:
		return doesNot
	case !allowed && denied:
		return evalFailed
	}
	t.Fatalf("%s: the allow matched and the deny did not", when)
	return ""
}

func gzipped(t *testing.T, data string) string {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, err := zw.Write([]byte(data))
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	return buf.String()
}

func TestConditionEnvironment(t *testing.T) {
	gzipEncoded := http.Header{"Content-Encoding": {"gzip"}}
	for _, tc := range []struct {
		name, when string
		request    testRequest
		want       string
	}{
		{"method, host, and port", `request.method == "POST" && request.host == "origin.test" && request.port == 443`,
			testRequest{method: "POST"}, holds},
		{"method is as sent", `request.method == "POST"`, testRequest{method: "post"}, doesNot},

		{"pattern that ignores case", `request.path.matches("(?i)^/admin/x$") && request.method.matches("(?i)^post$")`, testRequest{method: "post", target: "/Admin/X"}, holds},
		{"pattern that ignores case, other path", `request.path.matches("(?i)^/admin/x$")`, testRequest{target: "/Admin/Y"}, doesNot},
		{"pattern that ignores the case of any letter", `request.path.matches("(?i)^/\u00e4k$")`, testRequest{target: "/%C3%84%E2%84%AA"}, holds},

		{"parameter", `request.params["ref"] == "main"`, testRequest{target: "/?ref=main"}, holds},
		{"parameter is decoded", `request.params["a b"] == "c/d"`, testRequest{target: "/?a%20b=c%2Fd"}, holds},
		{"missing parameter", `request.params["ref"] == "main"`, testRequest{}, evalFailed},
		{"missing parameter is not empty", `request.params["ref"] == ""`, testRequest{}, evalFailed},
		{"absent parameter", `"ref" in request.params`, testRequest{}, doesNot},
		{"present parameter", `"ref" in request.params && request.params["ref"] != ""`, testRequest{target: "/?ref=main"}, holds},
		{"parameter names are exact", `"Ref" in request.params`, testRequest{target: "/?ref=main"}, doesNot},
		{"repeated parameter", `request.params["ref"] == "main"`, testRequest{target: "/?ref=main&ref=other"}, evalFailed},
		{"repeated parameter with equal values", `request.params["ref"] == "main"`, testRequest{target: "/?ref=main&ref=main"}, evalFailed},
		{"repeated parameter is present", `"ref" in request.params`, testRequest{target: "/?ref=main&ref=other"}, holds},
		{"has reads a repeated parameter", `has(request.params.ref)`, testRequest{target: "/?ref=main&ref=other"}, evalFailed},
		{"another parameter is repeated", `request.params["ref"] == "main"`, testRequest{target: "/?ref=main&x=1&x=2"}, holds},
		{"semicolon separator", `request.params["a"] == "1"`, testRequest{target: "/?a=1;b=2"}, evalFailed},
		{"semicolon separator, presence", `"a" in request.params`, testRequest{target: "/?a=1;b=2"}, evalFailed},
		{"invalid escape", `"a" in request.params`, testRequest{target: "/?a=1&b=%zz"}, evalFailed},
		{"parameter that is not UTF-8", `request.params["a"] == "x"`, testRequest{target: "/?a=%ff"}, evalFailed},

		{"header", `request.headers["x-kind"] == "a"`, testRequest{header: http.Header{"X-Kind": {"a"}}}, holds},
		{"header names ignore case", `request.headers["X-KIND"] == "a" && "x-Kind" in request.headers`, testRequest{header: http.Header{"X-Kind": {"a"}}}, holds},
		{"missing header", `request.headers["x-kind"] == "a"`, testRequest{}, evalFailed},
		{"absent header", `"x-kind" in request.headers`, testRequest{}, doesNot},
		{"repeated header", `request.headers["x-kind"] == "a"`, testRequest{header: http.Header{"X-Kind": {"a", "b"}}}, evalFailed},
		{"repeated header is present", `"x-kind" in request.headers`, testRequest{header: http.Header{"X-Kind": {"a", "b"}}}, holds},
		{"header repeated in two spellings", `request.headers["x-kind"] == "a"`, testRequest{header: http.Header{"X-Kind": {"a"}, "x-kind": {"b"}}}, evalFailed},
		{"comma-joined header is one value", `request.headers["x-kind"] == "a"`, testRequest{header: http.Header{"X-Kind": {"a, b"}}}, doesNot},
		{"comma-joined header as sent", `request.headers["x-kind"] == "a, b"`, testRequest{header: http.Header{"X-Kind": {"a, b"}}}, holds},
		{"header that is not UTF-8", `request.headers["x-kind"] == "a"`, testRequest{header: http.Header{"X-Kind": {"a\xff"}}}, evalFailed},
		{"hop-by-hop header", `request.headers["te"] == "trailers"`, testRequest{header: http.Header{"Te": {"trailers"}}}, evalFailed},
		{"hop-by-hop header, absent", `"proxy-authorization" in request.headers`, testRequest{}, evalFailed},
		{"forwarding header", `"X-Forwarded-For" in request.headers`, testRequest{header: http.Header{"X-Forwarded-For": {"10.0.0.1"}}}, evalFailed},
		{"header the transport writes", `"content-length" in request.headers`, testRequest{}, evalFailed},
		{"host header", `request.headers["host"] == "origin.test"`, testRequest{}, evalFailed},
		{"header named in Connection", `"x-hop" in request.headers`, testRequest{header: http.Header{"Connection": {"close, X-Hop"}, "X-Hop": {"1"}}}, evalFailed},
		{"header named in Connection, absent", `"x-hop" in request.headers`, testRequest{header: http.Header{"Connection": {"x-hop"}}}, evalFailed},
		{"removed headers are not listed", `request.headers.exists(name, name == "x-hop" || name == "te")`,
			testRequest{header: http.Header{"Connection": {"x-hop"}, "X-Hop": {"1"}, "Te": {"trailers"}, "X-Kind": {"a"}}}, doesNot},

		{"JSON number", `request.json.count == 1`, testRequest{method: "POST", body: `{"count": 1}`}, holds},
		{"JSON number with a fraction", `request.json.count == 1.5`, testRequest{method: "POST", body: `{"count": 1.5}`}, holds},
		{"JSON nesting", `request.json.a.b[1] == "x"`, testRequest{method: "POST", body: `{"a": {"b": [null, "x"]}}`}, holds},
		{"missing JSON key", `request.json.role == "admin"`, testRequest{method: "POST", body: `{}`}, evalFailed},
		{"absent JSON key", `has(request.json.role)`, testRequest{method: "POST", body: `{}`}, doesNot},
		{"present JSON key", `has(request.json.role) && request.json.role == "admin"`, testRequest{method: "POST", body: `{"role": "admin"}`}, holds},
		{"duplicate JSON key", `request.json.role == "user"`, testRequest{method: "POST", body: `{"role": "admin", "role": "user"}`}, evalFailed},
		{"duplicate JSON key the condition does not read", `request.json.role == "user"`, testRequest{method: "POST", body: `{"role": "user", "a": [{"b": 1, "b": 1}]}`}, evalFailed},
		{"JSON keys that differ in case", `request.json.role == "user"`, testRequest{method: "POST", body: `{"role": "user", "Role": "admin"}`}, evalFailed},
		{"JSON keys that differ in a third case", `request.json.k == 1`, testRequest{method: "POST", body: "{\"k\": 1, \"\u212a\": 2}"}, evalFailed},
		// Go's decoder takes each of these pairs for one key.
		{"JSON keys that differ in Greek case", `request.json["\u0390"] == 1`, testRequest{method: "POST", body: "{\"\u0390\": 1, \"\u1fd3\": 2}"}, evalFailed},
		{"JSON keys that differ in a ligature", `request.json["\ufb05"] == 1`, testRequest{method: "POST", body: "{\"\ufb05\": 1, \"\ufb06\": 2}"}, evalFailed},
		// It does not take these for one, so they are two keys here too.
		{"JSON keys with a dotted and a dotless i", `request.json.i == 1 && request.json["\u0130"] == 2 && request.json["\u0131"] == 3`,
			testRequest{method: "POST", body: "{\"i\": 1, \"\u0130\": 2, \"\u0131\": 3}"}, holds},
		// One decoder matches keys without regard to case and another
		// exactly, so a key present only in another case cannot be asked
		// for, not even whether it is there.
		{"JSON key in another case", `request.json.role == "user"`, testRequest{method: "POST", body: `{"Role": "user"}`}, evalFailed},
		{"JSON key in another case, presence", `has(request.json.role)`, testRequest{method: "POST", body: `{"Role": "user"}`}, evalFailed},
		{"JSON key in another case, absence", `!has(request.json.role)`, testRequest{method: "POST", body: `{"Role": "user"}`}, evalFailed},
		{"JSON key in another case, in", `"role" in request.json`, testRequest{method: "POST", body: `{"ROLE": "user"}`}, evalFailed},
		{"JSON key in another case, indexed", `request.json["role"] == "user"`, testRequest{method: "POST", body: `{"rol\u212a": 1, "Role": "user"}`}, evalFailed},
		{"JSON key in another case, nested", `has(request.json.user.role)`, testRequest{method: "POST", body: `{"user": {"Role": "admin"}}`}, evalFailed},
		{"JSON key in another case, in a list", `request.json.users.all(u, !has(u.admin))`, testRequest{method: "POST", body: `{"users": [{"name": "a"}, {"Admin": true}]}`}, evalFailed},
		{"JSON key in another case behind a presence test", `!has(request.json.role) || request.json.role == "user"`, testRequest{method: "POST", body: `{"Role": "admin"}`}, evalFailed},
		{"JSON key as spelled next to others", `has(request.json.role) && request.json.role == "user" && !has(request.json.admin)`, testRequest{method: "POST", body: `{"role": "user", "Other": 1}`}, holds},
		{"JSON key in another case that no condition asks for", `request.json.role == "user"`, testRequest{method: "POST", body: `{"role": "user", "Admin": true}`}, holds},
		{"JSON object compared whole", `request.json.user == {"Role": "admin"}`, testRequest{method: "POST", body: `{"user": {"Role": "admin"}}`}, holds},
		{"JSON keys listed", `request.json.exists(key, key == "Role")`, testRequest{method: "POST", body: `{"Role": "admin"}`}, holds},
		{"JSON that is not UTF-8", `has(request.json.role)`, testRequest{method: "POST", body: "{\"a\": \"\xff\"}"}, evalFailed},
		{"JSON key that is not UTF-8", `has(request.json.role)`, testRequest{method: "POST", body: "{\"a\xff\": 1}"}, evalFailed},
		{"data after the JSON value", `has(request.json.role)`, testRequest{method: "POST", body: `{} {}`}, evalFailed},
		{"malformed JSON", `has(request.json.role)`, testRequest{method: "POST", body: `{"role": }`}, evalFailed},
		{"no body", `has(request.json.role)`, testRequest{}, evalFailed},
		{"JSON at the cap", `request.json.pad.size() > 0`, testRequest{method: "POST", body: `{"pad": "` + strings.Repeat("a", maxConditionBody-11) + `"}`}, holds},
		{"JSON over the cap", `request.json.pad.size() > 0`, testRequest{method: "POST", body: `{"pad": "` + strings.Repeat("a", maxConditionBody-10) + `"}`}, evalFailed},
		{"JSON nested deep", `request.json.size() >= 0`, testRequest{method: "POST", body: strings.Repeat("[", 30_000) + strings.Repeat("]", 30_000)}, evalFailed},
		{"JSON nested past the cap", `request.json.size() >= 0`, testRequest{method: "POST", body: strings.Repeat("[", 100_000) + strings.Repeat("]", 100_000)}, evalFailed},
		{"gzip JSON", `request.json.count == 1`, testRequest{method: "POST", header: gzipEncoded, body: gzipped(t, `{"count": 1}`)}, holds},
		{"gzip JSON that inflates past the cap", `request.json.pad.size() > 0`,
			testRequest{method: "POST", header: gzipEncoded, body: gzipped(t, `{"pad": "`+strings.Repeat("a", maxConditionBody)+`"}`)}, evalFailed},
		{"data after the gzip stream", `request.json.count == 1`, testRequest{method: "POST", header: gzipEncoded, body: gzipped(t, `{"count": 1}`) + "x"}, evalFailed},
		{"second gzip stream", `request.json.count == 1`, testRequest{method: "POST", header: gzipEncoded, body: gzipped(t, `{"count": 1}`) + gzipped(t, " ")}, evalFailed},
		{"truncated gzip stream", `request.json.count == 1`, testRequest{method: "POST", header: gzipEncoded, body: gzipped(t, `{"count": 1}`)[:12]}, evalFailed},
		{"body that is not gzip", `request.json.count == 1`, testRequest{method: "POST", header: gzipEncoded, body: `{"count": 1}`}, evalFailed},
		{"another encoding", `request.json.count == 1`, testRequest{method: "POST", header: http.Header{"Content-Encoding": {"br"}}, body: `{"count": 1}`}, evalFailed},
		{"two encodings", `request.json.count == 1`, testRequest{method: "POST", header: http.Header{"Content-Encoding": {"gzip", "gzip"}}, body: gzipped(t, gzipped(t, `{"count": 1}`))}, evalFailed},

		{"the other operand of || decides", `request.params["x"] == "a" || request.path.startsWith("/pub/")`, testRequest{target: "/pub/a?x=1&x=2"}, holds},
		{"the other operand of || decides, reversed", `request.path.startsWith("/pub/") || request.params["x"] == "a"`, testRequest{target: "/pub/a?x=1&x=2"}, holds},
		{"the other operand of || does not decide", `request.params["x"] == "a" || request.path.startsWith("/pub/")`, testRequest{target: "/other?x=1&x=2"}, evalFailed},
		{"the other operand of || does not decide, reversed", `request.path.startsWith("/pub/") || request.params["x"] == "a"`, testRequest{target: "/other?x=1&x=2"}, evalFailed},
		{"the other operand of && decides", `request.json.role == "admin" && request.method == "POST"`, testRequest{body: `{`}, doesNot},
		{"the other operand of && decides, reversed", `request.method == "POST" && request.json.role == "admin"`, testRequest{body: `{`}, doesNot},
		{"the other operand of && does not decide", `request.json.role == "admin" && request.method == "GET"`, testRequest{body: `{`}, evalFailed},
		{"the other operand of && does not decide, reversed", `request.method == "GET" && request.json.role == "admin"`, testRequest{body: `{`}, evalFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, conditionResult(t, tc.when, tc.request))
		})
	}
}

func TestGraphQLQueryOnly(t *testing.T) {
	graphql := func(query string) string { return fmt.Sprintf(`{"query": %q}`, query) }
	for _, tc := range []struct {
		name, body, want string
	}{
		{"query", graphql(`query { viewer { login } }`), holds},
		{"shorthand query", graphql(`{ viewer { login } }`), holds},
		{"queries and a fragment", graphql(`fragment f on User { login } query A { viewer { ...f } } query B { viewer { id } }`), holds},
		{"variables and an operation name", `{"query": "query A { viewer { login } }", "operationName": "A", "variables": {"mutation": true}}`, holds},
		{"the word in a string", graphql(`{ search(query: "mutation { x }") { id } }`), holds},
		{"mutation", graphql(`mutation { addStar(input: {}) { clientMutationId } }`), doesNot},
		{"subscription", graphql(`subscription { issues { id } }`), doesNot},
		{"query and mutation", graphql(`query A { viewer { login } } mutation B { addStar(input: {}) { clientMutationId } }`), doesNot},
		{"mutation after a comment", graphql("# query { viewer { login } }\nmutation { addStar(input: {}) { clientMutationId } }"), doesNot},
		{"mutation after a fragment", graphql(`fragment f on User { login } mutation { addStar(input: {}) { clientMutationId } }`), doesNot},
		// The parser bounds nesting itself, so a hostile document is an error.
		{"deeply nested query", graphql(strings.Repeat("{ a ", 10_000) + strings.Repeat("}", 10_000)), evalFailed},
		{"batched array", `[` + graphql(`{ viewer { login } }`) + `]`, doesNot},
		{"empty batch", `[]`, doesNot},
		{"only a fragment", graphql(`fragment f on User { login }`), doesNot},
		{"query key in another case", `{"Query": "{ viewer { login } }"}`, evalFailed},
		{"duplicate query key", `{"query": "{ viewer { login } }", "query": "mutation { addStar(input: {}) { clientMutationId } }"}`, evalFailed},
		{"document that does not parse", graphql(`query {`), evalFailed},
		{"no query", `{"extensions": {"persistedQuery": {"sha256Hash": "abc"}}}`, evalFailed},
		{"query that is not a string", `{"query": ["{ viewer { login } }"]}`, evalFailed},
		{"no body", ``, evalFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := testRequest{method: "POST", target: "/graphql", body: tc.body}
			require.Equal(t, tc.want, conditionResult(t, `request.graphql.queryOnly`, request))
			// What matters is that a mutation is never allowed as a query.
			allow, origin := testPolicy(t, rule{methods: []string{"POST"}, paths: []string{"/graphql"}, when: `request.graphql.queryOnly`})
			require.Equal(t, tc.want == holds, allow.request(origin, request.build()).outcome == allowed)
		})
	}
}

// A server may take the document from the URL, whatever the body says, and
// which parameters it reads there is not known. A request with any query
// string is never known to be a query.
func TestGraphQLRequestWithAQueryString(t *testing.T) {
	for target, want := range map[string]string{
		"/graphql":                         holds,
		"/graphql?":                        evalFailed,
		"/graphql?query=mutation%7Bx%7D":   evalFailed,
		"/graphql?Query=mutation%7Bx%7D":   evalFailed,
		"/graphql?query[]=mutation%7Bx%7D": evalFailed,
		"/graphql?%20query=mutation":       evalFailed,
		"/graphql?queryId=abc":             evalFailed,
		"/graphql?extensions=%7B%7D":       evalFailed,
		"/graphql?other=1":                 evalFailed,
		"/graphql?a=1;b=2":                 evalFailed,
		"/graphql?a=%zz":                   evalFailed,
	} {
		t.Run(target, func(t *testing.T) {
			request := testRequest{method: "POST", target: target, body: `{"query": "{ a }"}`}
			require.Equal(t, want, conditionResult(t, `request.graphql.queryOnly`, request))
		})
	}
}

// foldCase has to agree with the decoder whose key matching it stands for.
func TestFoldCase(t *testing.T) {
	for _, tc := range []struct {
		name string
		a, b string
		same bool
	}{
		{"ASCII", "Role", "rOLE", true},
		{"Kelvin sign", "k", "\u212a", true},
		{"long s", "s", "\u017f", true},
		{"Greek iota with dialytika and tonos", "\u0390", "\u1fd3", true},
		{"Greek upsilon with dialytika and tonos", "\u03b0", "\u1fe3", true},
		{"st ligatures", "\ufb05", "\ufb06", true},
		{"a with diaeresis", "\u00e4", "\u00c4", true},
		{"dotted capital I", "i", "\u0130", false},
		{"dotless i", "i", "\u0131", false},
		{"sharp s", "ss", "\u00df", false},
		{"other letters", "a", "b", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.same, foldCase(tc.a) == foldCase(tc.b))
			require.Equal(t, tc.same, strings.EqualFold(tc.a, tc.b), "strings.EqualFold")
			key, _ := json.Marshal(tc.a)
			field := reflect.StructOf([]reflect.StructField{{Name: "Value", Type: reflect.TypeFor[int](), Tag: reflect.StructTag(`json:` + strconv.Quote(tc.b))}})
			target := reflect.New(field)
			require.NoError(t, json.Unmarshal([]byte(`{`+string(key)+`: 1}`), target.Interface()))
			require.Equal(t, tc.same, target.Elem().Field(0).Int() == 1, "encoding/json")
		})
	}
}

// Matching a pattern is charged by the length of the string, so a condition
// that matches a large body in a loop reaches the cost limit at once.
func TestPatternMatchCountsTowardsTheCostLimit(t *testing.T) {
	body := `{"list": [` + strings.TrimSuffix(strings.Repeat("0,", 3000), ",") + `], "text": "` + strings.Repeat("A", 50_000) + `"}`
	request := testRequest{method: "POST", body: body}
	for _, tc := range []struct{ name, when, want string }{
		{"once", `request.json.text.matches("(?i)^aaa")`, holds},
		{"in a loop", `request.json.list.all(i, request.json.text.matches("(?i)^aaa"))`, evalFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, conditionResult(t, tc.when, request))
		})
	}
}

// A condition reads the start of a body that is then forwarded whole.
func TestConditionLeavesBodyToForward(t *testing.T) {
	for _, tc := range []struct {
		name, when, body string
	}{
		{"JSON", `request.json.count == 1`, `{"count": 1}`},
		{"JSON over the cap", `request.json.count == 1`, `{"count": 1, "pad": "` + strings.Repeat("a", 2*maxConditionBody) + `"}`},
		{"malformed JSON", `request.json.count == 1`, `{"count": `},
		{"body no condition reads", `request.method == "POST"`, `{"count": 1}`},
		{"empty", `has(request.json.count)`, ``},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, origin := testPolicy(t, rule{when: tc.when}, rule{deny: true, when: `has(request.json.blocked) && request.json.blocked == true`})
			r := testRequest{method: "POST", body: tc.body}.build()
			p.request(origin, r)
			got, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			require.Equal(t, tc.body, string(got))
		})
	}
}

type countingReader struct {
	reader io.Reader
	read   int
}

func (r *countingReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	r.read += n
	return n, err
}

// A body over the cap is not read into memory to find that out.
func TestConditionReadsNoMoreBodyThanItNeeds(t *testing.T) {
	for _, tc := range []struct {
		name     string
		rule     rule
		want     decision
		wantRead int
	}{
		{"body over the cap", rule{when: `request.json.count == 1`}, blockedBy(requestNotAllowlisted), maxConditionBody + 1},
		// It streams from the client to the upstream untouched.
		{"body no condition reads", rule{methods: []string{"POST"}, when: `request.path == "/"`}, decision{outcome: allowed}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, origin := testPolicy(t, tc.rule)
			body := &countingReader{reader: strings.NewReader(strings.Repeat(" ", 10*maxConditionBody))}
			require.Equal(t, tc.want, verdict(p.request(origin, httptest.NewRequest("POST", "/", body))))
			require.Equal(t, tc.wantRead, body.read)
		})
	}
}

func TestConditionsThatFailToLoad(t *testing.T) {
	for _, when := range []string{
		`request.params`, `request.params["a"] == 1`, `request.headers.host`, `request.port == "443"`,
		`request.git.updates.all(u, u.missing)`, `request.git.updates.all(u, u.delete == "yes")`,
		`request.graphql == true`, `request.graphql.mutation`, `request.git`, `request`, `request.body == ""`,
		`request.path.matches("[")`, `request.json.force`,
		// CEL's extensions are not there. Each function exposed is kept
		// forever, and a pattern with (?i) already ignores case.
		`request.path.lowerAscii() == "/"`, `request.path.upperAscii() == "/"`, `request.path.trim() == "/"`,
		`request.path.split("/").size() > 0`, `math.greatest(1, 2) == 2`, `request.path.matches("(?i")`,
	} {
		t.Run(when, func(t *testing.T) {
			_, err := compileCondition(when)
			require.Error(t, err)
		})
	}
}
