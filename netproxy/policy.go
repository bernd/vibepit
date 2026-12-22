package netproxy

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"

	"golang.org/x/net/http/httpguts"
)

// A rule allows or denies a host. One with methods, paths, or a condition
// is a request rule and constrains the requests sent there.
type rule struct {
	// id names the rule in a decision. The proxy assigns it when the rule
	// arrives, so it stays the same when the policy is compiled again.
	id string
	// origin says where the embedder got the rule. It is never interpreted.
	origin  string
	host    string // host:port
	deny    bool
	methods []string // nil omits the constraint.
	paths   []string // nil omits the constraint. An empty expansion matches nothing.
	when    string
}

// ruleIDs hands out IDs that are unique for one proxy instance.
type ruleIDs struct{ last atomic.Uint64 }

// assign returns the rules with an ID on each that had none.
func (ids *ruleIDs) assign(rules []rule) []rule {
	rules = slices.Clone(rules)
	for i := range rules {
		if rules[i].id == "" {
			rules[i].id = "r" + strconv.FormatUint(ids.last.Add(1), 10)
		}
	}
	return rules
}

type compiledRule struct {
	id      string
	deny    bool
	methods []string
	paths   []*regexp.Regexp
	when    *condition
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
	// rule is the ID of the rule that decided: the deny that matched or the
	// first allow that did. Empty when no rule matched.
	rule string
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

func (r *compiledRule) isRequestRule() bool {
	return r.methods != nil || r.paths != nil || r.when != nil
}

// readsPath says the rule's match depends on how the path is read.
func (r *compiledRule) readsPath() bool {
	return r.paths != nil || r.when != nil && r.when.readsPath
}

// admission decides what every request to the host shares: a whole-host deny
// blocks it, and without an allow that can match nothing is admitted. The
// decision is not blocked when the host is admitted; its rule is then the
// first allow.
func (h hostRules) admission() decision {
	var admitting *compiledRule
	for i := range h {
		r := &h[i]
		if r.deny && !r.isRequestRule() {
			return decision{code: denied, rule: r.id}
		}
		if !r.deny && admitting == nil && (r.paths == nil || len(r.paths) > 0) {
			admitting = r
		}
	}
	if admitting == nil {
		return blockedBy(notAllowlisted)
	}
	return decision{outcome: allowed, rule: admitting.id}
}

func (h hostRules) requiresInspection() bool {
	return slices.ContainsFunc(h, func(r compiledRule) bool { return r.isRequestRule() })
}

func (h hostRules) readsPath() bool {
	return slices.ContainsFunc(h, func(r compiledRule) bool { return r.readsPath() })
}

// pathUnread stands for the one reading of a path no rule of the host reads.
const pathUnread = ""

// connection decides a CONNECT, which must choose between a tunneled and an
// inspected connection before any request is visible.
func (p *policy) connection(a authority) decision {
	h := p.hosts[a]
	d := h.admission()
	if d.outcome == blocked {
		return d
	}
	d.outcome = tunneled
	if h.requiresInspection() {
		d.outcome = inspected
	}
	return d
}

// request is complete on its own: it applies the host's allows and denies
// before the request rules, so no caller can ask about a path alone.
//
// A condition may read the start of the body. r.Body then replays what was
// read, so the request can still be forwarded whole.
func (p *policy) request(a authority, r *http.Request) decision {
	h := p.hosts[a]
	d := h.admission()
	if d.outcome == blocked || !h.requiresInspection() {
		return d
	}
	// The path is read only where a decision depends on it. Other
	// requests are forwarded as they came.
	paths := []string{pathUnread}
	if h.readsPath() {
		var ok bool
		if paths, ok = pathReadings(r.URL); !ok {
			return blockedBy(requestInvalidPath)
		}
	}
	in := newConditionInput(a, r)
	var allow *compiledRule
	for i := range h {
		rule := &h[i]
		// The upstream may read the path either way, so an allow has to
		// match every reading and a deny matches on any.
		everyReading := true
		for _, path := range paths {
			if !rule.matches(in, path) {
				everyReading = false
			} else if rule.deny {
				return decision{code: requestDenied, rule: rule.id}
			}
		}
		if !rule.deny && everyReading && allow == nil {
			allow = rule
		}
	}
	if allow == nil {
		return blockedBy(requestNotAllowlisted)
	}
	return decision{outcome: allowed, rule: allow.id}
}

// alias decides a name from the DNS chain of an upstream dial, or an address
// the chain ends at. A request deny on the alias blocks only a tunneled connection, where the proxy
// cannot check which site the client asks for; conn says which it is.
func (p *policy) alias(a authority, conn outcome) decision {
	var requestDeny *compiledRule
	h := p.hosts[a]
	for i := range h {
		r := &h[i]
		if !r.deny {
			continue
		}
		if !r.isRequestRule() {
			return decision{code: denied, rule: r.id}
		}
		if requestDeny == nil {
			requestDeny = r
		}
	}
	if requestDeny != nil && conn == tunneled {
		return decision{code: requestDenied, rule: requestDeny.id}
	}
	return decision{outcome: allowed}
}

func (p *policy) rules() []listedRule { return p.listed }

// hostPorts are the authorities sent to the gateway. The gateway is not the
// named host, so a request rule there would bind nothing.
func compilePolicy(rules []rule, hostPorts map[authority]bool) (*policy, error) {
	p := &policy{hosts: make(map[authority]hostRules)}
	ids := make(map[string]bool)
	for _, rule := range rules {
		if rule.id != "" && ids[rule.id] {
			return nil, fmt.Errorf("rule ID %q is used twice", rule.id)
		}
		ids[rule.id] = true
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
	cr := compiledRule{id: rule.id, deny: rule.deny}
	if rule.methods != nil {
		if len(rule.methods) == 0 {
			return compiledRule{}, errors.New("methods: empty list")
		}
		cr.methods = make([]string, 0, len(rule.methods))
	}
	for _, method := range rule.methods {
		// A tunnel has no requests, so no request rule can bind CONNECT.
		if !httpguts.ValidHeaderFieldName(method) || strings.EqualFold(method, http.MethodConnect) {
			return compiledRule{}, fmt.Errorf("invalid method %q", method)
		}
		cr.methods = append(cr.methods, method)
	}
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

// compilePath compiles a path pattern. "*" matches any run of characters
// inside one segment and never a "/": alone it matches a whole segment, and
// "*.git" matches "api.git". "**" matches zero or more whole segments and
// stands alone in its segment. There is no "?", no character class, and no
// escape, and a pattern never matches a query string. A deny ignores case.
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
func pathReadings(u *url.URL) ([]string, bool) {
	raw := u.EscapedPath()
	if raw == "" {
		raw = "/"
	}
	paths, ok := separatorReadings(nil, raw)
	// Only a literal ";" starts parameters, so they are cut before decoding.
	// A router that decodes separators first sees other segments to cut.
	if ok && strings.Contains(raw, ";") {
		for _, stripped := range []string{withoutParameters(raw), withoutParameters(decodeSeparators.Replace(raw))} {
			if paths, ok = separatorReadings(paths, stripped); !ok {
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

// separatorReadings appends the readings of raw that paths lacks.
func separatorReadings(paths []string, raw string) ([]string, bool) {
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

// matches reports whether the rule matches the request under one reading
// of its path. Where the proxy cannot tell how the upstream reads a request,
// an allow must not widen and a deny must not narrow: an allow compares
// methods and paths exactly and a deny without regard to case, and a
// condition that cannot be evaluated fails an allow and matches a deny.
func (r *compiledRule) matches(in *conditionInput, path string) bool {
	if r.methods != nil && !slices.ContainsFunc(r.methods, func(method string) bool {
		if r.deny {
			return strings.EqualFold(method, in.request.Method)
		}
		return method == in.request.Method
	}) {
		return false
	}
	if r.paths != nil && !slices.ContainsFunc(r.paths, func(re *regexp.Regexp) bool { return re.MatchString(path) }) {
		return false
	}
	if r.when == nil {
		return true
	}
	holds, err := r.when.holds(in, path)
	if err != nil {
		return r.deny
	}
	return holds
}
