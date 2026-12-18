package netproxy

import (
	"fmt"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"

	"cel.dev/cel-go/cel"
	"cel.dev/cel-go/common/types"
	"cel.dev/cel-go/ext"
)

const (
	// Conditions come from project config, which is untrusted until approved.
	maxConditionLength = 4096
	// Evaluation stops here with an error. A push with a full command list
	// costs a condition over its updates a few thousand.
	conditionCostLimit = 100_000
)

// A rule allows or denies a host. One with paths or a condition is a request
// rule and constrains the requests sent there.
type rule struct {
	host  string // host:port
	deny  bool
	paths []string // nil omits the constraint. An empty expansion matches nothing.
	when  string
}

type conditionRequest struct {
	Path string `cel:"path"`
}

var conditionEnv = sync.OnceValues(func() (*cel.Env, error) {
	return cel.NewEnv(
		ext.NativeTypes(reflect.TypeFor[conditionRequest](), ext.ParseStructTags(true)),
		cel.Variable("request", cel.ObjectType("netproxy.conditionRequest")),
	)
})

type compiledRule struct {
	deny  bool
	paths []*regexp.Regexp
	when  cel.Program
}

// hostRules are the rules for one authority. Allows add up; any deny wins.
type hostRules []compiledRule

type outcome uint8

const (
	blocked outcome = iota // The zero value, so a missing answer fails closed.
	allowed
	tunneled
	inspected
)

type decision struct {
	outcome outcome
	code    blockCode // Why, when the outcome is blocked.
}

func blockedBy(code blockCode) decision { return decision{code: code} }

type listedRule struct {
	authority authority
	rule      rule
}

// A policy is immutable, so one request sees one rule set from start to
// finish. A runtime change compiles a new policy and replaces this one.
type policy struct {
	hosts  map[authority]hostRules
	listed []listedRule
}

func (r compiledRule) isRequestRule() bool { return r.paths != nil || r.when != nil }

func (h hostRules) hostBlock() blockCode {
	admitted := false
	for _, r := range h {
		if r.deny && !r.isRequestRule() {
			return denied
		}
		if !r.deny && (r.paths == nil || len(r.paths) > 0) {
			admitted = true
		}
	}
	if !admitted {
		return notAllowlisted
	}
	return ""
}

func (h hostRules) requiresInspection() bool {
	for _, r := range h {
		if r.isRequestRule() {
			return true
		}
	}
	return false
}

// connection decides a CONNECT, which must choose between a tunneled and an
// inspected connection before any request is visible.
func (p *policy) connection(a authority) decision {
	h := p.hosts[a]
	if code := h.hostBlock(); code != "" {
		return blockedBy(code)
	}
	if h.requiresInspection() {
		return decision{outcome: inspected}
	}
	return decision{outcome: tunneled}
}

// request is complete on its own: it applies the host's allows and denies
// before the request rules, so no caller can ask about a path alone.
func (p *policy) request(a authority, u *url.URL) decision {
	h := p.hosts[a]
	if code := h.hostBlock(); code != "" {
		return blockedBy(code)
	}
	// Paths are normalized only where a decision depends on one. Other
	// requests are forwarded as they came.
	if !h.requiresInspection() {
		return decision{outcome: allowed}
	}
	paths, ok := pathInterpretations(u)
	if !ok {
		return blockedBy(requestInvalidPath)
	}
	matched := false
	for _, rule := range h {
		allMatch := true
		for _, path := range paths {
			if rule.matches(path) {
				if rule.deny {
					return blockedBy(requestDenied)
				}
			} else {
				allMatch = false
			}
		}
		if !rule.deny && allMatch {
			matched = true
		}
	}
	if !matched {
		return blockedBy(requestNotAllowlisted)
	}
	return decision{outcome: allowed}
}

// alias decides a name from the DNS chain of an upstream dial. A request
// deny on the alias blocks only a tunneled connection, where the proxy
// cannot check which site the client asks for; conn says which it is.
func (p *policy) alias(a authority, conn outcome) decision {
	requestDeny := false
	for _, r := range p.hosts[a] {
		if !r.deny {
			continue
		}
		if !r.isRequestRule() {
			return blockedBy(denied)
		}
		requestDeny = true
	}
	if requestDeny && conn == tunneled {
		return blockedBy(requestDenied)
	}
	return decision{outcome: allowed}
}

func (p *policy) rules() []listedRule { return p.listed }

// hostPorts are the authorities sent to the gateway. The gateway is not the
// named host, so a request rule there would bind nothing.
func compilePolicy(rules []rule, hostPorts map[authority]bool) (*policy, error) {
	p := &policy{hosts: make(map[authority]hostRules)}
	for _, rule := range rules {
		a, err := parseAuthority(rule.host, "")
		if err != nil {
			return nil, err
		}
		cr, err := compileRule(rule)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", a, err)
		}
		if hostPorts[a] && cr.isRequestRule() {
			return nil, fmt.Errorf("%s: host ports cannot have request rules", a)
		}
		p.hosts[a] = append(p.hosts[a], cr)
		p.listed = append(p.listed, listedRule{authority: a, rule: rule})
	}
	return p, nil
}

func compileRule(rule rule) (compiledRule, error) {
	cr := compiledRule{deny: rule.deny}
	if rule.paths != nil {
		cr.paths = make([]*regexp.Regexp, 0, len(rule.paths))
	}
	for _, pattern := range rule.paths {
		re, err := compilePath(pattern, rule.deny)
		if err != nil {
			return compiledRule{}, err
		}
		cr.paths = append(cr.paths, re)
	}
	if rule.when != "" {
		prog, err := compileCondition(rule.when)
		if err != nil {
			return compiledRule{}, fmt.Errorf("when: %w", err)
		}
		cr.when = prog
	}
	return cr, nil
}

func compileCondition(source string) (cel.Program, error) {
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
	return env.Program(ast, cel.CostLimit(conditionCostLimit))
}

func compilePath(pattern string, deny bool) (*regexp.Regexp, error) {
	if !strings.HasPrefix(pattern, "/") || strings.Contains(pattern, "//") || strings.ContainsAny(pattern, "{}\x00") {
		return nil, fmt.Errorf("invalid expanded path pattern %q", pattern)
	}
	var re strings.Builder
	if deny {
		re.WriteString("(?i)")
	}
	re.WriteByte('^')
	for _, segment := range strings.Split(strings.Trim(pattern, "/"), "/") {
		switch {
		case segment == "*":
			re.WriteString("/[^/]+")
		case segment == "**":
			re.WriteString("(/[^/]+)*")
		case strings.Contains(segment, "**") || segment == "." || segment == "..":
			return nil, fmt.Errorf("invalid segment in path pattern %q", pattern)
		case segment != "":
			re.WriteByte('/')
			re.WriteString(strings.Join(quotePathFragments(segment), "[^/]*"))
		}
	}
	re.WriteString("/?$")
	return regexp.Compile(re.String())
}

func quotePathFragments(segment string) []string {
	parts := strings.Split(segment, "*")
	for i := range parts {
		parts[i] = regexp.QuoteMeta(parts[i])
	}
	return parts
}

var protectSeparators = strings.NewReplacer("%2f", "%252f", "%2F", "%252F", "%5c", "%255c", "%5C", "%255C")

var decodeSeparators = strings.NewReplacer("%2f", "/", "%2F", "/", "%5c", "/", "%5C", "/")

// Routers differ on whether an encoded separator splits a segment, and on
// whether a segment ends at its first ";". Construct every reading as a
// policy input without changing the URL that will be forwarded.
func pathInterpretations(u *url.URL) ([]string, bool) {
	raw := u.EscapedPath()
	if raw == "" {
		raw = "/"
	}
	paths, ok := separatorInterpretations(nil, raw)
	// Only a literal ";" starts parameters, so they are cut before decoding.
	// A router that decodes separators first sees other segments to cut.
	if ok && strings.Contains(raw, ";") {
		for _, stripped := range []string{withoutParameters(raw), withoutParameters(decodeSeparators.Replace(raw))} {
			if paths, ok = separatorInterpretations(paths, stripped); !ok {
				break
			}
		}
	}
	return paths, ok
}

func withoutParameters(raw string) string {
	segments := strings.Split(raw, "/")
	for i, segment := range segments {
		segments[i], _, _ = strings.Cut(segment, ";")
	}
	return strings.Join(segments, "/")
}

// separatorInterpretations appends the readings of raw that paths lacks.
func separatorInterpretations(paths []string, raw string) ([]string, bool) {
	protected, err := url.PathUnescape(protectSeparators.Replace(raw))
	if err != nil {
		return nil, false
	}
	decoded, err := url.PathUnescape(raw)
	if err != nil {
		return nil, false
	}
	for _, path := range []string{protected, strings.ReplaceAll(decoded, "\\", "/")} {
		if !strings.HasPrefix(path, "/") || strings.Contains(path, "//") || strings.ContainsRune(path, 0) {
			return nil, false
		}
		for part := range strings.SplitSeq(path, "/") {
			if part == "." || part == ".." {
				return nil, false
			}
		}
		if path != "/" {
			path = strings.TrimSuffix(path, "/")
		}
		if !slices.Contains(paths, path) {
			paths = append(paths, path)
		}
	}
	return paths, true
}

func (r compiledRule) matches(path string) bool {
	matched := r.paths == nil
	for _, re := range r.paths {
		if re.MatchString(path) {
			matched = true
			break
		}
	}
	if !matched || r.when == nil {
		return matched
	}
	// An error that reaches the result fails closed: an allow does not match
	// and a deny does.
	value, _, err := r.when.Eval(map[string]any{"request": conditionRequest{Path: path}})
	if err != nil {
		return r.deny
	}
	return value == types.True
}
