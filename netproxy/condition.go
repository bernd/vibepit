package netproxy

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"cel.dev/cel-go/cel"
	"cel.dev/cel-go/common/types"
	"cel.dev/cel-go/common/types/ref"
	"cel.dev/cel-go/common/types/traits"
	"cel.dev/cel-go/ext"
)

const (
	// Conditions come from project config, which is untrusted until approved.
	maxConditionLength = 4096
	// Evaluation stops here with an error. A push with a full command list
	// costs a condition over its updates a few thousand.
	conditionCostLimit = 100_000
)

// Each value is a variable of its own, not a field of one request object,
// so a request computes only what its conditions read: a body is buffered
// and parsed when a condition reaches for it, and a value that cannot be
// read is an error only for the conditions that read it.
var conditionEnv = sync.OnceValues(func() (*cel.Env, error) {
	valuesByName := cel.MapType(cel.StringType, cel.StringType)
	return cel.NewEnv(
		ext.NativeTypes(reflect.TypeFor[gitUpdate](), ext.ParseStructTags(true)),
		cel.Variable(varMethod, cel.StringType),
		cel.Variable(varHost, cel.StringType),
		cel.Variable(varPort, cel.IntType),
		cel.Variable(varPath, cel.StringType),
		cel.Variable(varParams, valuesByName),
		cel.Variable(varHeaders, valuesByName),
		cel.Variable(varJSON, cel.DynType),
		cel.Variable(varQueryOnly, cel.BoolType),
		cel.Variable(varPush, cel.BoolType),
		cel.Variable(varUpdates, cel.ListType(cel.ObjectType("netproxy.gitUpdate"))),
		// The one function beyond the standard library, with the name and
		// meaning it has in CEL's strings extension. Without it a
		// condition has no way to compare a path without regard to case,
		// which a deny has to do.
		cel.Function("lowerAscii", cel.MemberOverload("string_lower_ascii",
			[]*cel.Type{cel.StringType}, cel.StringType,
			cel.UnaryBinding(func(value ref.Val) ref.Val {
				return types.String(lowerASCII(string(value.(types.String))))
			}))),
	)
})

// The names a condition reads a request by.
const (
	varMethod    = "request.method"
	varHost      = "request.host"
	varPort      = "request.port"
	varPath      = "request.path"
	varParams    = "request.params"
	varHeaders   = "request.headers"
	varJSON      = "request.json"
	varQueryOnly = "request.graphql.queryOnly"
	varPush      = "request.git.push"
	varUpdates   = "request.git.updates"
)

// lowerASCII leaves every character outside A-Z as it is. A server that
// ignores case in a path does so for these letters; what it does with
// others is not something a rule can count on.
func lowerASCII(s string) string {
	return strings.Map(func(r rune) rune {
		if 'A' <= r && r <= 'Z' {
			return r + 'a' - 'A'
		}
		return r
	}, s)
}

type condition struct {
	program cel.Program
	// readsPath says the result depends on how the path is read, which
	// makes the rule a path decision even without path patterns.
	readsPath bool
}

func compileCondition(source string) (*condition, error) {
	if len(source) > maxConditionLength {
		return nil, fmt.Errorf("longer than %d bytes", maxConditionLength)
	}
	env, err := conditionEnv()
	if err != nil {
		return nil, err
	}
	ast, issues := env.Compile(source)
	if err := issues.Err(); err != nil {
		return nil, err
	}
	if !ast.OutputType().IsExactType(cel.BoolType) {
		return nil, fmt.Errorf("result is %s, not bool", ast.OutputType())
	}
	// Optimizing compiles a constant pattern once, here, so a bad one fails
	// the load and no request pays for compiling it.
	program, err := env.Program(ast, cel.CostLimit(conditionCostLimit), cel.EvalOptions(cel.OptOptimize))
	if err != nil {
		return nil, err
	}
	c := &condition{program: program}
	for _, reference := range ast.NativeRep().ReferenceMap() {
		// Whether a request is a push depends on its path.
		if reference.Name == varPath || reference.Name == varPush || reference.Name == varUpdates {
			c.readsPath = true
		}
	}
	return c, nil
}

// conditionInput is what conditions read of one request. Each value is
// computed at most once, however many rules and path readings ask for it.
type conditionInput struct {
	authority authority
	request   *http.Request
	params    func() any
	headers   func() any
	json      func() any
	queryOnly func() any
	updates   func() any
}

// newConditionInput leaves r.Body replaying whatever a condition reads of it.
func newConditionInput(a authority, r *http.Request) *conditionInput {
	in := &conditionInput{authority: a, request: r}
	body := sync.OnceValue(func() *peekedBody {
		b := newPeekedBody(r.Body, r.Header)
		r.Body = b
		return b
	})
	in.params = sync.OnceValue(func() any { return conditionParams(r.URL.RawQuery) })
	in.headers = sync.OnceValue(func() any { return conditionHeaders(r.Header) })
	in.json = sync.OnceValue(func() any {
		data, err := body().all()
		if err != nil {
			return types.WrapErr(err)
		}
		return orError(parseStrictJSON(data))
	})
	in.queryOnly = sync.OnceValue(func() any {
		// Some servers take the document from the URL when it has one,
		// whatever the body says.
		if params, err := url.ParseQuery(r.URL.RawQuery); err != nil || params.Has("query") {
			return types.NewErr("the URL may carry a GraphQL document")
		}
		value := in.json()
		if err, failed := value.(*types.Err); failed {
			return err
		}
		return orError(graphqlQueryOnly(value))
	})
	in.updates = sync.OnceValue(func() any {
		// Only the command list is read, so the pack after it streams
		// upstream unbuffered.
		commands, _, err := body().decoded()
		if err != nil {
			return types.WrapErr(err)
		}
		return orError(parseGitUpdates(commands))
	})
	return in
}

func orError[T any](value T, err error) any {
	if err != nil {
		return types.WrapErr(err)
	}
	return value
}

var errNotAPush = errors.New("request is not a git push")

const receivePackSuffix = "/git-receive-pack"

// isPush says whether a request is a git push under one reading of its
// path. A git server takes a POST to this path for a push whatever else the
// request says, so nothing else decides it here. Where only the case of the
// method or the path differs, an upstream that folds case takes the request
// for a push and one that does not takes it for something else: the answer
// is then an error, and the updates are still read from the body.
func isPush(method, path string) (push any, mayBePush bool) {
	if method == http.MethodPost && strings.HasSuffix(path, receivePackSuffix) {
		return true, true
	}
	if strings.EqualFold(method, http.MethodPost) && len(path) >= len(receivePackSuffix) &&
		strings.EqualFold(path[len(path)-len(receivePackSuffix):], receivePackSuffix) {
		return types.NewErr("request is a git push only if the upstream ignores case"), true
	}
	return false, false
}

// holds evaluates a condition under one reading of the path. An error that
// reaches the result is reported as one: the caller decides what it means
// for an allow and for a deny.
func (c *condition) holds(in *conditionInput, path string) (bool, error) {
	port, err := strconv.Atoi(in.authority.port)
	if err != nil {
		return false, err
	}
	push, mayBePush := isPush(in.request.Method, path)
	updates := in.updates
	if !mayBePush {
		updates = func() any { return types.WrapErr(errNotAPush) }
	}
	value, _, err := c.program.Eval(map[string]any{
		varMethod:    in.request.Method,
		varHost:      in.authority.host,
		varPort:      port,
		varPath:      path,
		varParams:    in.params,
		varHeaders:   in.headers,
		varJSON:      in.json,
		varQueryOnly: in.queryOnly,
		varPush:      push,
		varUpdates:   updates,
	})
	if err != nil {
		return false, err
	}
	return value == types.True, nil
}

// Upstreams disagree on which value they use when a name is repeated: the
// first, the last, or all joined. They agree that the name is there, so a
// presence test with "in" is true and only reading the value is an error.
func conditionValues(values map[string][]string) map[string]ref.Val {
	out := make(map[string]ref.Val, len(values))
	for name, list := range values {
		switch {
		case len(list) != 1:
			out[name] = types.NewErr("%q is repeated", name)
		case !utf8.ValidString(list[0]):
			out[name] = types.NewErr("%q is not valid UTF-8", name)
		default:
			out[name] = types.String(list[0])
		}
	}
	return out
}

// A query string that does not parse cleanly has no reading every upstream
// shares, so none of its parameters can be read.
func conditionParams(rawQuery string) any {
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return types.NewErr("query string does not parse cleanly: %v", err)
	}
	return types.DefaultTypeAdapter.NativeToValue(conditionValues(values))
}

// Headers the proxy or its transport removes, rewrites, or sets on the way
// upstream. A condition would decide on a value the upstream never sees, so
// a reference to one is an error whether or not the client sent it.
var unreadableHeaders = map[string]bool{
	"connection": true, "proxy-connection": true, "keep-alive": true,
	"proxy-authenticate": true, "proxy-authorization": true,
	"te": true, "trailer": true, "transfer-encoding": true, "upgrade": true,
	"forwarded": true, "x-forwarded-for": true, "x-forwarded-host": true, "x-forwarded-proto": true,
	"host": true, "content-length": true,
}

func conditionHeaders(header http.Header) any {
	m := &headerMap{hopByHop: make(map[string]bool)}
	for _, value := range header["Connection"] {
		for name := range strings.SplitSeq(value, ",") {
			m.hopByHop[strings.ToLower(strings.TrimSpace(name))] = true
		}
	}
	values := make(map[string][]string, len(header))
	for name, list := range header {
		name = strings.ToLower(name)
		if !m.unreadable(name) {
			values[name] = append(values[name], list...)
		}
	}
	m.Mapper = types.DefaultTypeAdapter.NativeToValue(conditionValues(values)).(traits.Mapper)
	return m
}

// headerMap looks names up without regard to case.
type headerMap struct {
	traits.Mapper
	hopByHop map[string]bool // Named in this request's Connection header.
}

// unreadable takes a name in lower case.
func (m *headerMap) unreadable(name string) bool {
	return unreadableHeaders[name] || m.hopByHop[name]
}

func (m *headerMap) name(key ref.Val) (ref.Val, *types.Err) {
	s, ok := key.(types.String)
	if !ok {
		return key, nil
	}
	name := strings.ToLower(string(s))
	if m.unreadable(name) {
		return nil, types.NewErr("header %q is not sent upstream as the client sent it", name).(*types.Err)
	}
	return types.String(name), nil
}

func (m *headerMap) Find(key ref.Val) (ref.Val, bool) {
	name, err := m.name(key)
	if err != nil {
		return err, false
	}
	return m.Mapper.Find(name)
}

func (m *headerMap) Get(key ref.Val) ref.Val {
	name, err := m.name(key)
	if err != nil {
		return err
	}
	return m.Mapper.Get(name)
}

func (m *headerMap) Contains(key ref.Val) ref.Val {
	name, err := m.name(key)
	if err != nil {
		return err
	}
	return m.Mapper.Contains(name)
}
