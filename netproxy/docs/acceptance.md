# Acceptance checklist

The behaviour the tests must pin before vibepit switches to `netproxy`. Tick an item when its test lands. "Section N" refers to the [inspection design](../../docs/superpowers/specs/2026-11-17-mitm-inspection-design.md).

## First acceptance test

- [x] A whole-host allow plus one explicit path deny, exercised through every
  supported request form (ordinary `http://` proxy requests, HTTP/1.1 inside
  `CONNECT`, HTTP/2 streams). For each, assert the client gets
  a 403 and the upstream receives zero requests. Repeat with a host admitted
  only by a path allow: a non-matching request gets a 403 with zero upstream
  requests, and a matching request reaches the upstream exactly once, through
  each request form. Repeat once more with the path restriction expressed only
  in a `when` condition on `request.path`.

## netproxy

- [x] Inner `Host`/`:authority` and absolute-form URL host mismatches are
  blocked; cleartext after an inspected `CONNECT` is blocked.
  - `TestInspectedConnectionServesOnlyItsAuthority`, `TestInnerAbsoluteFormTargets`, `TestInspectedConnectionRequiresTLS`.
- [ ] Credentials are never sent upstream over `http`, cleartext inside
  `CONNECT`, or a port other than the binding's.
- [x] Each upstream dial, including a reconnect late in a long-lived inspected
  connection, goes to an address that passed the CIDR check, even if DNS
  changes in between.
  - `TestReconnectRechecksTheWholeAnswer`, `TestCheckedAddressesRemainPinned`.
- [x] Allows require every path reading in scope; `..%2F` traversal
  is blocked; scoped npm names still pass under `/**`.
  - `TestAuthorizationUsesUpstreamPath`.
- [ ] Credential paths require every path reading in scope.
- [ ] Flow records in the ring buffers and on `/events` contain no query values,
  placeholders, or secret values, including for blocked requests.
- [ ] Ordinary `http://` proxy requests get the same host admission as
  `CONNECT` (holds and host-level denies) and the same checks at their dial
  (alias denies and CIDR).
  - Partly: host allows and denies (`TestEveryBlockIsReportedOnce`, `TestPolicyDecisions`), alias denies and CIDR at the dial (`TestAliasRulesAtEachEntryPoint`, `TestStaticAddressSubjectToDefaultCIDRs`). Missing: holds.
- [x] An ordinary proxy request with an absolute `https://` URL gets a 400 and
  the upstream receives nothing.
  - `TestInspectionBoundaries`.
- [x] Alias and CIDR checks run on every upstream dial; the `host.vibepit`
  gateway route works while another name resolving to the same private
  address is blocked.
  - `TestReconnectRechecksTheWholeAnswer`, `TestAliasRulesAtEachEntryPoint`, `TestDialSourcesAndCIDRs`.
- [ ] A placeholder used as a query parameter name doesn't appear in the ring
  buffer entry or the `/events` output.
- [x] No redirect is followed by the proxy.
  - `TestProxyDoesNotFollowRedirects`.
- [ ] Every item in "Edge cases from goproxy's history" (below) has a test:
  early client bytes, `CONNECT` reply version, `100-continue`, WebSockets
  (including an early first frame), HTTP/1.1 and HTTP/2 combinations,
  bodiless responses on kept-alive connections, trailers, SSE streaming,
  connection close, cancellation, hop-by-hop headers, malformed targets,
  certificates, and timeouts. The suite also runs under the race detector.
- [ ] Every item in "Edge cases from Envoy's advisories" (below) has a test:
  paths, headers and conditions, request targets and framing, names and
  addresses, what the proxy adds and records, bodies, and resource limits.
- [x] A coalesced HTTP/2 request for another host gets a 421.
  - `TestInspectedConnectionServesOnlyItsAuthority`.
- [ ] Event stream: a client that applies the snapshot and then every change
  ends with the same state as a fresh snapshot; a policy change from one
  client reaches every other subscriber; every stream starts with a
  snapshot, and a resume replays only the flow records after its point, each
  exactly once; a restarted proxy (new instance ID) and a resume point past
  the ring buffer both produce an explicit gap; a dropped slow subscriber
  that reconnects gets the flow records it missed or a gap, never silently
  fewer; topics and kinds filter what a subscriber receives, including the
  sections of the snapshot.
- [ ] Policy changes and open connections: a deny, or the first request rule
  for a host, added at runtime closes the open tunnels it covers, and the
  reconnect is blocked or inspected; a deny on a name also closes a tunnel
  to an alias of it, from the chain kept at the dial; a tunnel to another
  host stays open; an inspected connection applies a new path deny to its
  next request without being closed; a new allow closes nothing. After a
  deny on a name, a request to an alias of it is blocked even though an
  upstream connection to that server was still pooled.
  - Partly: a replaced policy decides the next request and the next dial, aliases included (`TestReplacedPolicyReachesTheDialer`). Missing: a way to change the policy at runtime, closing open tunnels, and replacing pooled upstream connections.
- [x] A deny on an IP address blocks a dial to any name that resolves to it on
  that port, static names included. A request deny on the address blocks only
  a tunnel.
  - `TestDeniedAddressCoversItsNames`.
- [x] A request is decided by the policy in force once its conditions have read
  the body, so a deny added while the client holds the body back applies. A
  body that does not arrive within 30 seconds cannot be read, which fails an
  allow, and the client gets its answer without sending the rest.
  - `TestPolicyReplacedWhileAConditionReads`, `TestConditionReadTimeout`.
- [x] `when` ambiguity: a repeated query parameter or header whose value a
  condition reads, a query string that doesn't parse cleanly, and a JSON
  body with a duplicate key each make an allow not match and a deny match.
  A presence test with `in` on a repeated name is true.
  - `TestConditionEnvironment`.
- [x] `when` missing values: a missing parameter, header, or JSON key is an
  evaluation error; header lookups ignore case and parameter lookups do
  not; `request.json.count == 1` holds for `"count": 1`. A JSON key that is
  in the body only in another case is an evaluation error for a presence
  test as well.
  - `TestConditionEnvironment`.
- [x] `when` absorbed errors: an error in one operand of `||` or `&&` does
  not reach the result when the other operand decides it, in either order.
  - `TestConditionEnvironment`.
- [x] `when` headers: a condition reads the end-to-end headers the upstream
  receives, as the client sent them; a header the proxy or its transport
  removes, rewrites, or sets is an evaluation error whether or not the
  client sent it, and so is one named in the request's `Connection` header.
  - `TestHeaderConditionsReadWhatTheUpstreamReceives`, `TestConditionEnvironment`.
- [ ] `when` credential headers: a service's credential header on an active
  binding origin is an evaluation error in a condition, also when the
  client sent none.
- [x] `when` case: a condition compares as written; a pattern with `(?i)`
  ignores case, and its cost counts towards the limit. No function beyond
  the CEL standard library is there.
  - `TestAuthorizationUsesUpstreamPath`, `TestConditionEnvironment`, `TestConditionsThatFailToLoad`, `TestPatternMatchCountsTowardsTheCostLimit`.
- [x] Methods: an allow matches the methods it lists exactly and a deny
  without regard to case; a rule with methods makes its host inspected; a
  host restricted by method alone has its paths forwarded unread.
  - `TestMethodRules`, `TestMethodRulesThroughTheProxy`, `TestPathIsReadOnlyWhereARuleDependsOnIt`.
- [x] `when` limits: a condition over the length cap fails to load, and one
  over the cost limit makes an allow not match and a deny match.
  - `TestInvalidPolicyFailsToLoad`, `TestConditionOverCostLimitFailsClosed`.
- [x] Only a WebSocket upgrade reaches an upstream. Any other `Upgrade`, such
  as `h2c`, is dropped and the request goes on without it: after a 101 the
  proxy relays bytes unread, so a switch to HTTP would carry requests past
  every request rule.
  - `TestOnlyWebSocketUpgradesReachTheUpstream`.
- [x] The default CIDR rules block every IPv4 range that is not the public
  internet, cloud metadata addresses outside the link-local range included;
  `allow-cidr` opens them.
  - `TestDefaultBlockedRanges`.
- [ ] Every answer that is a block carries its block code in a response
  header, for a blocked `CONNECT` as well. The same header in an upstream's
  response is removed, so an upstream cannot pass its own 403 off as the
  proxy's.
- [ ] Cleartext HTTP after an inspected `CONNECT` is reported with a block
  code of its own and the client gets an answer it can read, not a closed
  connection. Nothing is sent upstream.
- [ ] A client that rejects the inspection CA produces a failed-handshake flow
  record. In audit mode a host on the exclusion list is tunneled and its
  pinned client works; a host that rules terminate stays inspected; the
  exclusion list in a project config is an error.
- [ ] `Close`: with an open tunnel, an inspected connection with a request in
  flight, an upgraded WebSocket, an open hold, and a subscriber, `Close`
  returns, all of them have ended, no goroutine of the instance is left,
  and a new instance can serve on the same address at once.
- [x] Resolver: `netproxy` runs with a resolver the caller supplies; a resolver
  error blocks the dial. A name from `extra-hosts` is reached through the
  static table without a DNS query, and its address still passes the CIDR
  check. `host.vibepit` works with the gateway given as an address.
  - `TestLookupFailureBlocksConnect`, `TestDialSourcesAndCIDRs`, `TestStaticAddressSubjectToDefaultCIDRs`.
- [ ] Generic protocol: every kind's flows, holds, and target rows go through
  the same event types, and decisions on allowable targets through
  `/decisions`; a client built without knowledge of `host-port` can still
  show and allow a held host port.
- [ ] `http-request` flows carry their `http-connect` as `parent`; a forwarded
  request's record appears when the response status arrives, before a long
  body ends; `/decisions` refuses an `http-request` target for allow, deny,
  and reject, and the rules endpoint allows the same request by method and
  path. A tunnel whose dial is blocked has one `http-connect` record, the
  block; later events on a connection name it as `parent` and don't count
  as connections in the target row.
- [ ] Placeholder scope: the service's header with the placeholder is stripped
  on a binding host and blocked on any other host, ordinary `http://`
  requests included; a different credential in that header raises the
  alert on a binding host and nothing elsewhere.
- [ ] Tunnel server name: a tunnel whose ClientHello names another host is
  closed with nothing sent upstream and a flow record naming both hosts; a
  matching name passes, also when the ClientHello arrives in the same write
  as `CONNECT` or split across several records; a ClientHello without a
  server name, with two names, or with the extension twice is blocked; a
  tunnel whose first record is an alert, a ChangeCipherSpec, or application
  data is blocked, including a warning alert followed by a ClientHello that
  names another host, and so is an SSLv2-format hello; after a
  HelloRetryRequest a second ClientHello that names another host is blocked
  and one that keeps the name passes, also with a ChangeCipherSpec or early
  data before it; IP-literal and `host-port` targets are not checked;
  cleartext HTTP in a tunnel passes (Node's `fetch` to an `extra-hosts`
  name works); a tunnel whose first bytes are another protocol (SSH), and
  one where the server speaks first, work as today; a TLS start that can't
  be read within the limits is blocked. These cases run against OpenSSL,
  Go, and Node servers, not only against the proxy's own parser, and the
  reading of the handshake is fuzzed.
  - Partly: every case above is tested on the wire (`tunnel_wire_test.go`, `tunnel_test.go`), the read deadlines on a fake clock, and a mismatch, a missing name, ECH, GREASE, and a changed name after a retry against OpenSSL and Node (`tunnel_interop_test.go`), with a fuzz target. Missing: the flow record, which needs flow records to exist; today the outcome is a `block` with its code, the `CONNECT` authority, and the server name.
- [x] Alias check for request-level denies: a tunnel to an allowed name that
  aliases a name with a path deny is blocked, with a reason that names it;
  the same name with a request rule of its own is inspected and reachable;
  an inspected connection is not blocked for its chain; an ordinary request
  whose `Host` header names another host goes upstream under the URL's
  host.
  - `TestAliasRulesAtEachEntryPoint`, `TestPlainRequestGoesUpstreamUnderItsURLHost`.
- [ ] Dial blocks: a tunnel to a name that resolves into a blocked range gets
  a 403 on `CONNECT` and a blocked `http-connect` record; the same name
  inside an inspected connection, or as an ordinary request, gets a 403 on
  the request and a blocked `http-request` record with its parent; an
  unreachable upstream is a 502, not a block.
  - Partly: a 403 on `CONNECT` and on the request, ordinary and inspected, each reported once with its code and authority (`TestEveryBlockIsReportedOnce`, `TestConnectToBlockedAddressIsBlocked`, `TestReconnectRechecksTheWholeAnswer`); an unreachable upstream and a bad upstream certificate are a 502 and no block (`TestEveryBlockIsReportedOnce`, `TestInspectionBoundaries`). Missing: flow records.
- [ ] A flow record's `rule` resolves to a rule in the snapshot that carries the
  origin the embedder set.
  - Partly: every decision and every block names its rule by an ID that survives recompiling the policy, and the policy lists each rule with its ID and origin (`TestDecisionNamesItsRule`, `TestEveryBlockIsReportedOnce`). Missing: flow records and the snapshot.
- [ ] Every item in "Behaviour carried over from `proxy/`" (below) has a
  ported test.
- [ ] An ordinary `http://` request produces an `http-connect` and an
  `http-request` (`mode: plain`) record; a path block on it is a blocked
  `http-request` the monitor can act on.
- [ ] A subscription with `tail=N` receives a completed request from before it
  opened, and a request arriving while it opens exactly once.
- [ ] Evicting a target row emits `target` with `op: remove`, also while an
  update for that row is pending; the subscriber's table then equals a fresh
  snapshot.
- [ ] Holds are per kind: a watcher for `http-connect` only doesn't make
  `host-port` requests wait; when the last watcher for a kind leaves, that
  kind's holds end as unwatched.
- [ ] The status section in the snapshot matches the proxy's state, and
  `status` events keep it current with telemetry switched off.
- [ ] Telemetry: without providers, telemetry is a no-op; with test providers,
  spans and metrics appear with only bounded attributes; no span attribute or
  log field contains query values, placeholders, or secret values; upstream
  requests carry no trace headers; an incoming `traceparent` is ignored by
  default.
- [ ] Only subscribers of the `holds` topic enable holds; a subscriber to other
  topics alone gets no holds and no "unwatched" endings when it leaves.
- [ ] `netproxy` works without its HTTP control API through the Go API alone.
- [x] Hosts without request rules or secrets are tunneled, not inspected.
  - `TestWholeHostTLSIsEndToEnd`.
- [x] Deny wins over every allow, whatever the origin and order of the
  rules, for connections, requests, and aliases. A preset's rules reach
  `netproxy` as rules with an origin, so this covers them.
  - `TestPolicyDecisions`, `TestDenyWinsOverEveryAllow`, `TestRequestAuthorization`.
- [ ] Deny wins over a grant: a request a deny matches is blocked and carries
  no credential.
- [x] Path normalization blocks; case rules for allows vs denies; a single
  trailing slash is ignored on pattern and path for allows and denies, and
  `//` is still blocked.
  - `TestAuthorizationUsesUpstreamPath`.
- [x] Body cap and `when` error behavior for allows vs denies.
  - `TestConditionEnvironment`, `TestConditionReadsNoMoreBodyThanItNeeds`, `TestBodyConditionsThroughTheProxy`.
- [ ] Scanners run before secret injection and see the agent's original
  headers; findings never contain the matched value.
- [x] `request.graphql.queryOnly` is false for mutations, subscriptions, mixed
  documents, mutations after comments or fragments, and batched arrays. A
  body with a duplicate `query` key, without a `query`, or with a document
  that doesn't parse is an evaluation error, so an allow on it never matches.
  - `TestGraphQLQueryOnly`, `TestBodyConditionsThroughTheProxy`. A request with any query string is an evaluation error too (`TestGraphQLRequestWithAQueryString`).
- [ ] Secrets never appear in flow records, events, snapshots, API responses, or
  errors.
- [ ] Injection only within the service's host and path binding; placeholder
  stripping and misuse blocking. A stripped placeholder marks the flow
  record as secret withheld, also for a "would block" request in audit mode,
  which goes out without a credential. A credential the client sent itself
  is replaced when a grant matches and forwarded when none does, with an
  alert finding either way that doesn't contain it.
- [ ] Injection sets the header when the agent sent none, and replaces every
  value when it sent one or several; a git clone and push through an
  inspected connection work with no credential helper in the sandbox.
- [ ] A `TRACE` request that a grant matches is blocked with zero upstream
  requests. An upstream that supports it echoes the request, credential
  included.
- [ ] The policy is asked again right before a credential is attached, after
  every wait since the decision. A grant withdrawn meanwhile attaches nothing
  and the request is blocked.
- [ ] An inject entry whose header controls routing, framing, or the
  connection (`Host`, `Content-Length`, `Transfer-Encoding`, `Connection`,
  `TE`, `Trailer`, `Upgrade`, and the proxy's own headers) is a config error.
- [ ] A `*`, an IP address, or a trailing dot in a service's `hosts` is a
  config error, for built-in and inline services; a wildcard rule host with
  `secret` attaches the credential only on the binding's literal hosts.
- [ ] An inject entry bound to a listed public registry is a config error
  without `public-registry: true` and works with it.
- [ ] `placeholder` templates: invalid literals, a missing or repeated
  `{random:N}`, and `N` under 24 are config errors; a templated placeholder
  is stripped, detected outside its binding, and redacted like the default
  form.
- [ ] Two secrets with grants that overlap on origin, header, and path produce
  a startup warning; disjoint path patterns produce none; the overlapping
  request is still blocked at runtime.
- [x] `request.git`: a push that creates or updates `refs/heads/*` matches the
  `github-write` push rule; a deletion, a tag, a `refs/notes/*` update, or a
  mixed push containing any of them gets a 403 with zero upstream requests.
  Parse errors (malformed pkt-line, missing flush within the cap, bad object
  ID, a ref name `check-ref-format` rejects, an unknown
  `Content-Encoding`) make an allow fail and a deny match. A
  gzip-encoded command list is parsed. A receive-pack `POST` with a
  misleading `Content-Type` is still parsed. A pack larger than the cap
  streams upstream without being buffered. Referencing `request.git.updates`
  on a non-push request is an evaluation error.
  - `TestGitPushConditions`, `TestGitRefNames`, `TestGitPushPackIsNotBuffered`, `TestBodyConditionsThroughTheProxy`, `FuzzGitUpdates`. The push rule is tested as the expression the `github-write` preset will carry; the preset itself is vibepit's. A request that only some upstreams take for a push makes `request.git.push` an evaluation error: `POST` in another case, or a last path segment that begins with the service name once ASCII case is ignored and a character outside ASCII stands for any letter.
- [ ] HTTP/2 and WebSocket requests through an inspected connection.
  - Partly: HTTP/2 (`TestRequestAuthorization`). Missing: WebSocket.
- [x] `netproxy` imports no vibepit packages (its own `go.mod` enforces it).
  - `netproxy/go.mod` requires no vibepit module.

## vibepit

Tested in the root module.

- [ ] Project trust: a project whose config is not approved doesn't start (`run`
  asks, `up` refuses), with or without grants; a hand edit of
  the project config asks again, and a change to comments or order doesn't;
  a save made through vibepit (setup, CLI, monitor, prompt) keeps the
  approval when the file was approved before it and doesn't when it wasn't;
  a change to the canonical credential policy without a project edit
  (built-in preset change, global edit to a grant the project contributes
  to) asks again; two checkouts with different project grants each get only
  their own plus the global ones; secret values or sources in a project
  config are startup errors; `audit` in project config is an error.
- [ ] Project root: a `core.worktree` in the project's git config, and a
  removed `.git` inside an outer repository, don't move the root; the trust
  prompt and first-time setup show the root path and name an approved
  project that the root contains or lies inside.
- [ ] Saves: two simultaneous saves (CLI and monitor) both end up in the
  session's proxy config; a failing append reports the partial save; a
  restart enforces a saved rule and drops an unsaved one; a project config
  edited by hand mid-session (for example a new grant) is not
  loaded by a save or by a proxy restart.
- [ ] Every host in `github-read` and `github-write` is inspected; none is
  left as a whole-host entry, also when `default` is active next to them
  (`vcs-github` and `cdn-github` are replaced). The GraphQL presets add
  their one rule and replace nothing. A whole-host entry next to a
  restricted host under the same parent domain produces the startup
  warning. Checked by hand before the presets ship, since it needs the live
  network: Homebrew installs a bottle through the inspected `ghcr.io`.
- [ ] A rule saved during a session is in the session's proxy config file, and a
  restarted proxy container enforces it, with the file renamed into place
  while the container ran; the file survives a reboot.
- [ ] Older-format configs produce identical decisions, apart from the
  announced breaks (section 12).
- [ ] `github-write` REST rules block ref deletion, ref creation outside
  `refs/heads/`, forced ref updates, and tag and release endpoints.
- [ ] Every sandbox CA variable of section 1 points at the bundle, and the
  troubleshooting file is mounted read-only, outside the home volume, in
  every way into the sandbox listed under sandbox trust below.
- [ ] Sandbox trust: the PEM bundle and the Java truststore hold the proxy's
  roots plus the inspection CA; the truststore loads in the oldest supported
  JDK and a current one, with and without an explicit store type, and a
  leaf signed by the inspection CA is accepted; the env and the mounts are
  there in a first shell, an exec'd shell, a daemon-mode shell, and
  `vibepit exec`; with the variables unset, the system's `curl` still
  trusts an inspected host, because the bundle is mounted over the system
  one.

## Both

These need `netproxy` and vibepit's side together.

- [ ] After a proxy restart, before any values are pushed: a request that needs
  a secret gets the "not loaded" 403; a public request that carries the
  placeholder in the service's header goes upstream without it; a
  placeholder sent anywhere else is still blocked; no flow record contains
  a placeholder. In `run` mode the attached CLI pushes the values again
  after the restart, and injection works without `secret refresh`.
- [ ] Paths with pattern syntax: a blocked request whose decoded path contains
  `*`, `{`, or `}` (sent literally or as `%2A`, `%7B`, `%7D`), or an encoded
  separator, offers no path action in the monitor and is left out of
  drafted rules; "allow exact path" on `/a%20b` saves `/a b` and that rule
  matches the same request.
- [ ] Active secrets: a configured secret without a grant sets no env variable
  and terminates nothing; with a grant on one binding host, the env has the
  placeholder and every allowed binding host is inspected, so a
  placeholder sent to another binding host is stripped, not tunneled; audit
  mode activates a secret that has no grant, except when one of its binding
  hosts is on the exclusion list; the client-credential alert fires for
  active secrets only.
- [ ] `host-port`: traffic to `host.vibepit:<port>` produces `host-port` flows,
  is held when not allowed, and allowing it writes `allow-host-ports`; HTTP
  rules never decide it: a broad allow such as `*.*:*` loads and doesn't
  open a host port; an entry whose host pattern ends in `vibepit`, and a
  `deny-http` entry that matches an allowed host port (such as `*.*:3000`
  next to `allow-host-ports: [3000]`), fail at startup with the lines to
  write instead.

## Edge cases from goproxy's history

goproxy's fixes over the years are the checklist for what the new code owns. Each item names the goproxy fix (release and PR, from its release notes and tests in v1.9.4) and how the new proxy handles it, and needs a test. Where the standard library handles it, the test pins that our glue doesn't break it.

- [x] **Early client bytes after `CONNECT`** (v1.9.3 #814, MITM and tunnel;
  `TestConnectEarlyClientBytes`): a client may send its TLS ClientHello in
  the same write as `CONNECT`; those bytes sit in the server's read buffer and
  are lost if the tunnel or handshake reads the raw socket. The hijacked
  `bufio.Reader` is drained first by both the copy loop and `tls.Server`.
  Test both paths with `CONNECT` and ClientHello in one write.
  - `TestPrefetchedTunnelHello`, `TestPrefetchedInspectedHello`.
- [ ] **`CONNECT` reply line** (v1.9.1 #804, issue #802; v1.8.2 #749 wrote
  `HTTP/0.0`): reply with the client's HTTP version and
  "200 Connection established".
- [ ] **`Expect: 100-continue`** (v1.9.3 #810; `TestMitmSendsContinueBeforeReadingBody`,
  `TestMitmDoesNotSendContinueAfterFinalResponse`): without a `net/http`
  server on the inspected connection nobody sends `100 Continue` and the
  client waits forever; after a final response it must not be sent, and the
  connection must be closed rather than left waiting for a body that never
  comes. `http.Server` does all three; a request blocked before its body is
  read gets its 403 without `100 Continue`. Test an allowed upload, a blocked
  one, and a body-dependent `when` rule.
- [ ] **WebSocket upgrades** (v1.7.0 #637 rewrite; v1.9.2 #805 early first frame;
  v1.2.2 #606 default port; v1.2 #505 scheme): `ReverseProxy` handles HTTP/1.1
  `Upgrade` by switching to a bidirectional copy. Test a WebSocket through an
  inspected connection and through a tunnel, including a first frame sent in
  the same write as the upgrade request (bytes buffered at hijack must not be
  dropped; wrap if `ReverseProxy` loses them). WebSockets over HTTP/2
  (extended `CONNECT`, RFC 8441) are not supported in the first version.
  - Partly: a WebSocket through an ordinary request and an inspected connection (`TestOnlyWebSocketUpgradesReachTheUpstream`). Missing: an early first frame, and a tunnel.
- [ ] **HTTP/2** (v1.9.0 #785 MITM; v1.8.1 #742 missing `Content-Length` from an
  HTTP/2 upstream to an HTTP/1.1 client; v1.8.3 #755 upstream protocol version
  leaking into the response; v1.7.1 #651 ALPN; tests for concurrent streams,
  h2c, coalescing): test HTTP/1.1 client with HTTP/2 upstream and the
  reverse, concurrent streams on one connection, and that the client sees its
  own protocol version. h2c and coalescing are blocked (above). `CONNECT` sent
  to the proxy over HTTP/2 is out of scope: the sandbox talks HTTP/1.1 to the
  proxy.
  - Partly: an HTTP/2 client with an HTTP/1.1 upstream sees its own protocol version (`TestRequestAuthorization`). Missing: an HTTP/2 upstream, concurrent streams.
- [ ] **Bodiless responses** (v1.9.1 #797; v1.8.4 #770 304, #776 `NoBody`; v1.2
  #473 HEAD `Content-Length`): HEAD, 204, and 304 must never be framed as
  chunked, or the stray framing corrupts the next response on a kept-alive
  connection. Test each, over HTTP/1.1 and HTTP/2 upstreams, followed by a
  second request on the same connection.
- [ ] **Response head and headers** (v1.8.5 #787 head in one write, since many
  tiny TLS records broke strict WebSocket clients; v1.8.5 #791 and v1.8.4
  #771 headers overwritten; v1.8.4 #773 trailers): `http.Server` buffers the
  head; `ReverseProxy` forwards trailers. Test trailers end to end (gRPC
  relies on them) and multi-value headers.
- [ ] **Body lifecycle and streaming** (v1.9.3 #812 body closed twice; v1.8.1
  #744 request body not closed on a custom response; v1.8.6 #794 streaming;
  v1.2 #523 flushing; `TestMitmResponseStreamsSSE`): stream bodies both ways
  without buffering (except the capped buffering for `when` rules that read
  the body), close every body once, and flush server-sent events as they
  arrive (`ReverseProxy` flushes `text/event-stream` immediately). Test an SSE
  stream that delivers events before the upstream finishes.
- [ ] **Connection close and keep-alive** (v1.9.3 #815 `Connection: close`;
  v1.8.0 #734 keep-alive; v1.8.4 #779 close when the upstream errors; v1.2.1
  #587/#588 non-persistent connections; v1.2 #541 close on failed handshake):
  `http.Server` handles `Connection: close` and keep-alive; the
  one-connection listener and the hijacked socket are closed when the server
  is done or the handshake fails. Test each, with a raw client that can tell
  whether the proxy closed.
- [x] **Request cancellation** (v1.6.0 #634; v1.2 #483/#462 contexts): a client
  that goes away cancels the upstream request through the request context.
  Test that a disconnect mid-request ends the upstream request.
  - `TestClientDisconnectEndsUpstreamRequest`, `TestCancelServingContextEndsInspectedRequest`, `TestAbandonedRequestStopsResolution`.
- [ ] **Proxy and hop-by-hop headers** (v1.2 #460 `KeepHeader`): `ReverseProxy`
  removes hop-by-hop headers, including `Proxy-Connection` and
  `Proxy-Authorization`. The proxy adds no `X-Forwarded-*` headers.
- [ ] **Header canonicalization** (v1.2.4 #607, v1.2 #553): goproxy offers to keep
  header-name case. `net/http` canonicalizes HTTP/1.1 header names and HTTP/2
  lowercases them anyway; accepted and documented.
- [ ] **Malformed requests** (v1.9.2 #809 panic on a malformed URL; v1.8.6 #793
  unexpected scheme): the `net/http` parser rejects malformed requests before
  the handler; the handler validates scheme and authority. Fuzz the handler's
  target parsing.
- [x] **Certificates and upstream TLS** (v1.2 #432 validity too long, #466
  invalid certificates, #355 random serials; v1.8.4 #774 `InsecureSkipVerify`
  on the origin transport; v1.9.4 #822 leaf key derivation): short-lived
  leaves with random serials and fresh random keys; upstream verification
  always on.
  - `TestInspectionLeafValidity`, `TestInspectedOriginsPresentSingleHostCertificates`, `TestInspectionBoundaries`.
- [x] **Concurrency** (v1.2 #509 data race in MITM handling): run the proxy tests
  under the race detector.
  - `make test-race` runs the module under the race detector, and CI runs it.
- [x] **Timeouts** (no goproxy fix, but its inner MITM loop sets none): the
  one-connection servers set read-header and idle timeouts so an idle
  inspected connection doesn't hold resources forever.
  - `TestInspectedConnectionTimeouts`.

## Edge cases from Envoy's advisories

Envoy's security advisories are a second checklist: mistakes a widely used proxy made between reading a request and deciding about it. The list is every CVE that NVD records for Envoy (127 on 2026-12-18) plus the advisories named in Envoy's changelogs up to 1.40.2. Each item names the advisories, what went wrong, and how the new proxy handles it, and needs a test. Advisories that don't apply are listed at the end with the reason. When Envoy publishes a new advisory, it goes into one of the two lists.

Most of these are denial of service in Envoy. Here the client is the sandbox, and a proxy that stops fails closed, so an item about resources is in scope only where the proxy would otherwise hold memory or a connection without bound.

### Paths

- [x] **Dot segments and encoded separators** (CVE-2019-9901
  GHSA-xcx5-93pw-jw2w; CVE-2021-29492 GHSA-4987-27fx-x6cf): Envoy matched
  `/public/../admin` and `/public%2F..%2Fadmin` as written while the backend
  resolved them. A path with a `.` or `..` segment, `//`, or a NUL is blocked
  under both readings of `%2F` and `%5C`, never rewritten.
  - `TestAuthorizationUsesUpstreamPath`, `TestUncheckablePathHasItsOwnCode`, and through every request form in `TestRequestAuthorization`.
- [x] **Path parameters** (CVE-2026-73551 GHSA-2w8w-rfw7-8gg4; CVE-2026-73511
  GHSA-m745-gh6x-349x; CVE-2026-73553 GHSA-77x5-xqjg-hprq): servlet
  containers strip `;name=value` from every segment before they resolve the
  path, so `/public/..;x=1/admin` is `/admin` to them and `/admin;x` gets past
  a deny on `/admin`. The path with the parameters cut from every segment is
  a further reading: an allow must match it and the path as sent, a deny
  matches on either, and a segment that is `.`, `..`, or empty once cut is
  blocked. `%3B` is a literal and cuts nothing.
  - `TestAuthorizationUsesUpstreamPath`, `TestUncheckablePathHasItsOwnCode`.
- [ ] **A `#` in the request target** (CVE-2021-32779 GHSA-r222-74fw-jqr9):
  Envoy kept `#fragment` as part of the path, so `/admin#x` missed a rule
  on `/admin` while the backend dropped the fragment. `net/http` keeps the
  `#` in the path too and `ReverseProxy` sends it as `%23`, so the upstream
  sees the path the policy saw. Test that `/admin#x` reaches the upstream as
  `/admin%23x` or not at all, over HTTP/1.1 and HTTP/2.
- [x] **Pattern characters in a request path** (CVE-2025-46821
  GHSA-c7cm-838g-6g67): a path containing `*` matched no URI template in
  Envoy, so it skipped the rule. A `*`, `{`, or `}` in a request path, literal
  or encoded, is an ordinary character: a deny on `/admin/**` matches
  `/admin/*` and `/admin/%2A`.
  - `TestAuthorizationUsesUpstreamPath`.

### Headers and conditions

- [ ] **Bytes a matcher and a server read differently** (CVE-2019-9900
  GHSA-x74r-f4mw-c32h, NUL in a header value; CVE-2019-18802
  GHSA-356m-vhw2-wcm4, whitespace after `Host`; CVE-2026-73552
  GHSA-23xh-2qxr-3xv8, a non-UTF-8 byte that made a regex not match;
  CVE-2024-23324 GHSA-gq3v-vvhj-96j6, a header that made the authorization
  call itself invalid): `net/http` rejects NUL and trims whitespace. A
  header value that is not valid UTF-8 is an evaluation error in a condition
  that reads it, so an allow does not match and a deny does. Test each byte
  in `Host`, `:authority`, and a header a condition reads.
  - Partly: a header and a parameter that are not valid UTF-8 (`TestConditionEnvironment`). Missing: the bytes in `Host` and `:authority`, and on the wire.
- [x] **Repeated headers** (CVE-2020-25017 GHSA-2v25-cjjq-5f4w, only the first
  value matched; CVE-2021-32777 GHSA-6g4j-5vrw-2m8h, only the last value
  sent to the authorizer; CVE-2026-26308 GHSA-ghc4-35x6-crw5, values joined
  before matching): this is the `when` ambiguity item above. Test a header
  sent twice, and once with a comma-joined value, against an allow and a
  deny.
  - `TestConditionEnvironment`, `TestHeaderConditionsReadWhatTheUpstreamReceives`.
- [x] **A failed check is a block** (CVE-2023-27488 GHSA-9g5w-hqr3-w2ph,
  `failure_mode_allow`): Envoy let a request through when the authorizer
  could not be asked. Nothing here has such a mode: an evaluation error, a
  body over the cap, or a parse error fails an allow and matches a deny.
  - `TestConditionOverCostLimitFailsClosed`, `TestConditionEnvironment`, `TestGitPushConditions`, `TestGraphQLQueryOnly`.
- [ ] **Pattern cost** (CVE-2019-15225, memory from a long URI against a regex;
  CVE-2024-23323 GHSA-x278-4w4x-r7ch, a regex compiled per request): path
  patterns become Go regular expressions, which run in linear time, compiled
  once when the policy loads; conditions have a cost limit. Test a URI at
  the header limit against a rule with many `*`, and benchmark that a request
  compiles nothing.
  - Partly: a constant pattern in a condition is compiled when the policy loads, so a bad one fails the load (`TestConditionsThatFailToLoad`). Missing: the long URI and the benchmark.

### Request targets and framing

- [ ] **Scheme case** (CVE-2023-35944 GHSA-pvgm-7jpg-pw5g): Envoy accepted
  `htTp` in some places and compared case-sensitively in others. `net/url`
  lowercases the scheme before the handler compares it. Test `HTTP://` and
  `hTTps://` in a proxy request, and `:scheme: HTTPS` inside an inspected
  connection.
- [ ] **Requests without a path** (CVE-2021-43824 GHSA-vj5m-rch8-5r2p;
  CVE-2026-73547 GHSA-87ph-jqwm-pg6r; GHSA-47vj-9r25-wv5j;
  GHSA-8vc2-jrm4-835w): four Envoy filters crashed on a `CONNECT`, which has
  no `:path`. A `CONNECT` inside an inspected connection, an `OPTIONS *`, and
  an HTTP/2 extended `CONNECT` are blocked before any rule is evaluated. Test
  that each gets its block code, the proxy keeps serving, and no rule ran.
- [ ] **Missing or oversized host** (CVE-2019-18838 GHSA-f2rv-4w6x-rwhc, a
  crash on a request without `Host`; CVE-2024-32475 GHSA-3mh5-6q8v-25wj, a
  crash setting a server name longer than 255 bytes): the authority parser
  rejects a name over 253 bytes or a label over 63 before anything dials.
  Test an HTTP/1.0 request without `Host`, an empty `Host`, and a 300-byte
  host in `CONNECT`, in `Host`, and in `:authority`.
- [ ] **Malformed request lines** (CVE-2023-27491 GHSA-5jmv-cw9p-f9rp): Envoy
  passed request lines a strict server rejects. `net/http` rejects them
  before the handler. Test an HTTP/2 request whose `:method` contains a
  space and an HTTP/1.1 request line with extra fields: neither reaches the
  upstream.
- [ ] **A body the headers announce but the stream never carries**
  (CVE-2026-48743 GHSA-8phg-2h2q-jgxf, found in HTTP/3): Envoy turned a
  finished headers-only request with a nonzero `Content-Length` into an
  HTTP/1.1 upstream request still owed a body, and the next request on that
  connection paid it. The same translation exists from HTTP/2. Test an
  HTTP/2 request that ends its stream on `HEADERS` with `Content-Length: 5`
  against an HTTP/1.1 upstream: the upstream receives nothing.
- [ ] **Upgrades the upstream did not accept** (CVE-2024-23326
  GHSA-vcf8-7238-v74c, a 200 with an `Upgrade` header treated as a switch;
  CVE-2026-73548 GHSA-3vhp-c83q-jqc2, bytes sent with the upgrade request
  written upstream unframed before the answer): `ReverseProxy` switches to
  copying bytes only on a 101. Test an upgrade answered with 200 and with
  403 while the client has already sent bytes after its request: those
  bytes are never written upstream raw; they are read as the next request
  and decided by policy, or the connection is closed.
- [ ] **Client bytes before the `CONNECT` reply** (CVE-2025-64763
  GHSA-rj35-4m94-77jh): Envoy forwarded early tunnel data before it had a
  2xx to return. The tunnel is dialed before the 200 is written and nothing
  is relayed until then. Test a `CONNECT` with a ClientHello in the same
  write to a target whose dial is blocked: the client gets the block and
  the bytes go nowhere.
  - Partly: `TestPrefetchedTunnelHello` covers the dial that succeeds.
- [ ] **Informational responses** (CVE-2024-53271 GHSA-rmm5-h2wv-mg4f): Envoy
  mishandled 1xx responses other than 101. Test that a `103 Early Hints`
  followed by a 200 reaches an HTTP/1.1 and an HTTP/2 client in that order.

### Names and addresses

- [ ] **A handshake the server-name check cannot read** (CVE-2020-8660
  GHSA-c4g8-7grc-5wvx): Envoy's TLS inspector did not recognise a
  TLS 1.3-only ClientHello, so the connection was matched without a server
  name. The check here blocks what it cannot read.
  - `TestTunnelTLSInteroperability`, `TestTunnelChecksHelloAfterRetry`, `TestClientHelloRequiresOneDNSName` cover TLS 1.3, a retry, and a missing name. Tick once a hello that offers only TLS 1.3 in `supported_versions` is one of the wire cases.
- [ ] **One connection, several names** (CVE-2020-11767): a connection opened
  for one name carried requests for another name the certificate also
  covered. An inspected connection serves only its authority, and each
  authority has its own upstream transport, so no upstream connection is
  reused for another name.
  - Partly: `TestInspectedConnectionServesOnlyItsAuthority` for the client side. Missing: two authorities on one upstream address and certificate use two upstream connections.
- [ ] **Upstream certificate names** (CVE-2020-15104 GHSA-w5f5-6qhq-hhrg, a
  wildcard matching nested subdomains; CVE-2022-21656 GHSA-c9g7-xwcv-pjx2,
  an email or URI name accepted as a DNS name; CVE-2022-21657
  GHSA-837m-wjrv-vm5g, extended key usage not checked; CVE-2026-47778
  GHSA-f8x4-rw5x-f3r7 and CVE-2025-66220 GHSA-rwjg-c3h2-f57p, a NUL inside
  a name): `crypto/x509` gets all five right, and the proxy sets no
  verification callback. Test that an inspected request fails against an
  upstream whose certificate is `*.example.test` for `a.b.example.test`,
  names the host only as a URI, or allows only client authentication.
- [ ] **Scoped IPv6 literals** (CVE-2026-26310 GHSA-3cw6-2j68-868p;
  CVE-2026-73549 GHSA-jp5f-qr64-c9vw): Envoy crashed turning
  `fe80::1%eth0` back into an address. `netip` parses a zone, and a zoned
  address is in no prefix, so a CIDR rule would not see it. Test
  `CONNECT [fe80::1%25eth0]:443` and `[::ffff:10.0.0.1%25x]:443`: an invalid
  target, no dial.
- [ ] **Longest DNS name** (CVE-2026-48497 GHSA-j6g2-wf95-q66q): Envoy's DNS
  filter ended the process on a 255-octet query name. With milestone 3, test
  that the DNS server answers or refuses a query at the maximum name length
  and one with a 63-byte label, and keeps serving.

### What the proxy adds and what it records

- [ ] **Headers only the proxy may set** (CVE-2023-27487 GHSA-5375-pq35-hf2g,
  a client sent `x-envoy-original-path`; CVE-2024-45806
  GHSA-ffhv-fvxq-r6mf, internal headers trusted from any private address):
  the only header the proxy owns is the one a grant fills. With milestone 4,
  test that a client's own value for that header never reaches the upstream
  next to or instead of the credential, including a second header of the
  same name and a differently cased one over HTTP/1.1.
- [ ] **Values written into headers** (CVE-2023-27493 GHSA-w5w5-487h-qv8q):
  Envoy built header values from request properties without checking them,
  which put a line break into the upstream request. A credential is the one
  value the proxy writes. With milestone 4, test that a secret containing
  CR, LF, or NUL is refused when it is delivered, not at the first request.
- [ ] **Client-chosen text in records** (CVE-2024-45808 GHSA-p222-xhp9-39rc, a
  server name written into the access log unchecked; CVE-2026-73546
  GHSA-pv9h-4fxf-7vrg, names rendered into the admin page unescaped): a
  block carries the server name from the ClientHello, the host, and the
  path, all chosen by the sandbox, and the monitor draws them in a terminal.
  With milestone 2, test that a name or path with an escape sequence, a
  line break, or invalid UTF-8 appears in a flow record and on `/events`
  escaped, and that the server name in a block is at most 253 bytes.

### Bodies

- [x] **Decoded size** (CVE-2022-29225 GHSA-75hv-2jjj-89hh and CVE-2026-48044
  GHSA-m3p9-47wh-88wg, a small compressed body inflating without limit;
  CVE-2024-32976 GHSA-7wp5-c2vq-4f8m, a decoder looping on trailing input):
  the body cap counts decoded bytes and is checked while decoding. Test a
  gzip-encoded push command list and a gzip-encoded JSON body that inflate
  past the cap, and a JSON body with bytes after the end of the stream: each
  is a parse error, with memory bounded by the cap. A push is read only to
  the end of its command list, so nothing after it is decoded at all.
  - `TestConditionEnvironment`, `TestGitPushConditions`, `TestBodyConditionsThroughTheProxy`.
- [x] **Hostile JSON** (CVE-2026-48042 GHSA-f24p-rxw2-g6pv, a stack overflow
  on deep nesting; CVE-2024-34363 GHSA-g979-ph9j-5gg4, a crash on truncated
  UTF-8): test a body nested 100,000 deep and one with invalid UTF-8 in a
  key and in a value a condition reads: an evaluation error, no panic.
  - `TestConditionEnvironment`: 100,000 levels are over the body cap, and 30,000, which fit, are over the parser's nesting limit. A GraphQL document nested 10,000 deep is an error too (`TestGraphQLQueryOnly`).
- [x] **Nothing follows a block** (CVE-2021-32781 GHSA-5vhv-gp9v-42qv;
  CVE-2021-43825 GHSA-h69p-g6xg-mhhh; CVE-2023-27492 GHSA-wpc2-2jp6-ppg2;
  CVE-2024-34364 GHSA-xcj3-h7vf-fw26): Envoy kept processing a request after
  it had answered it because a buffer overflowed, and buffered some bodies
  without a limit. Test that a request blocked for a body over the cap sends
  zero bytes upstream, that the client's remaining body is not read into
  memory, and that a body no rule reads is streamed, not buffered.
  - `TestBodyConditionsThroughTheProxy`, `TestConditionReadsNoMoreBodyThanItNeeds`, `TestGitPushPackIsNotBuffered`.

### Resource limits

- [ ] **HTTP/2 floods** (CVE-2023-44487 GHSA-qppj-fm5r-hxr3, rapid reset;
  CVE-2024-27919 GHSA-gghf-vfxp-799r and CVE-2024-30255
  GHSA-j654-3ccm-vfmm, `CONTINUATION` frames; CVE-2021-32778
  GHSA-3xh3-33v5-chcc, reset cost; CVE-2020-12603 GHSA-pc38-4q6c-85p6,
  one-byte `DATA` frames; CVE-2026-47774 GHSA-22m2-hvr2-xqc8 and
  CVE-2026-73550 GHSA-qgf6-qvhw-4hvh, header bytes that were not counted):
  the standard library's HTTP/2 server has its own fixes for these, and the
  inspected server sets no limits of its own yet. Set the header limit and
  the concurrent stream limit explicitly. Test that a header block over the
  limit, split across `CONTINUATION` frames, and 10,000 streams opened and
  reset each end the connection with bounded memory, and that other
  connections keep working.
- [ ] **A client that does not read** (CVE-2020-12604 GHSA-8hf8-8gvw-ggvx): an
  HTTP/2 client that asks for a large response and never opens its window
  kept the response buffered in Envoy. Test that such a stream holds at most
  the flow-control window in the proxy, and that the upstream request ends
  when the client goes away.
- [ ] **HTTP/1 header and chunk sizes** (CVE-2020-12605 GHSA-fjxc-jj43-f777,
  long URLs and header names; CVE-2019-15226, quadratic header size check;
  CVE-2020-8659 GHSA-jwcm-4pwp-c2qv, one-byte chunks; CVE-2020-8661
  GHSA-36cq-ww7h-p4j7, responses queued for pipelined requests): the outer
  and the inner server both get an explicit header limit. Test a request line
  and a header over the limit (431, closed), a body in one-byte chunks, and
  1,000 pipelined requests that are each blocked.
- [ ] **Connections** (CVE-2020-8663 GHSA-v8q7-fq78-4997, no limit on accepted
  connections; CVE-2019-18836 GHSA-3xvf-4396-cj46, an idle connection
  spinning a worker): the "Timeouts" item above covers an idle inspected
  connection. Test that an idle connection that sent nothing, and one that
  stopped after `CONNECT`, are closed at the deadline, and decide whether
  the listener needs a connection limit.
  - Partly: `TestInspectedConnectionTimeouts`, `TestTunnelHandshakeDeadlines`.

### Advisories that do not apply

- **Memory safety with no rule behind it.** Crashes and overflows in Envoy's
  C++ codecs and stream lifecycle that have no counterpart in Go:
  CVE-2019-18801, CVE-2020-25018, CVE-2021-28683, CVE-2021-29258,
  CVE-2021-32780, CVE-2021-43826, CVE-2023-35945, CVE-2024-39305,
  CVE-2024-45807, CVE-2024-45810, CVE-2024-53270, CVE-2025-62409,
  CVE-2026-26309, CVE-2026-26311, CVE-2026-47220, CVE-2026-73513. The race
  detector and `FuzzTunnelHello` are the checks for this class here.
- **Filters the proxy has no counterpart for.** OAuth2 (CVE-2022-29226,
  CVE-2022-29228, CVE-2023-27496, CVE-2023-35941, CVE-2025-55162,
  CVE-2026-47775, CVE-2026-48090), JWT (CVE-2021-21378, CVE-2024-45809,
  CVE-2025-64527), external authorization and processing (CVE-2025-30157,
  CVE-2026-47205, CVE-2026-47207, CVE-2026-50572), Lua (CVE-2025-62504),
  CORS (CVE-2023-35943), rate limiting (CVE-2026-26330), and gRPC
  (CVE-2021-28682, CVE-2022-29224, CVE-2023-35942, CVE-2026-47204).
- **Routing features.** Internal redirects, hedged retries, and direct
  responses (CVE-2022-21655, CVE-2022-29227, CVE-2024-23322,
  CVE-2026-47221). The proxy follows no redirect and retries nothing.
- **Dynamic configuration.** Secrets and clusters replaced over xDS
  (CVE-2020-8664, CVE-2022-21654, CVE-2022-23606). The policy is replaced as
  a whole, and "Policy changes and open connections" above covers that.
- **HTTP/3 and QUIC.** CVE-2024-32974, CVE-2024-32975, CVE-2024-34362,
  CVE-2026-48521, CVE-2026-73512, GHSA-p7c7-7c47-pwch. The proxy speaks
  neither; a client that wants HTTP/3 falls back.
- **PROXY protocol, UDP, and stats.** CVE-2020-35470, CVE-2020-35471,
  CVE-2024-23325, CVE-2024-23327, CVE-2026-47692, CVE-2026-48706.
- **Address selection and the DNS cache.** CVE-2024-53269, CVE-2025-54588.
  The proxy resolves once per dial, IPv4 only, and caches nothing.
- **Dependencies.** nghttp2 (CVE-2020-11080, CVE-2026-27135), BoringSSL
  (CVE-2023-0286, CVE-2026-35189), Brotli (CVE-2026-111497), and the c-ares,
  curl, gRPC, Kafka, LuaJIT, and Wasmtime updates in Envoy's changelogs.
  None of them is a dependency of this module.
- **Reissued for Pomerium.** CVE-2021-39162, CVE-2021-39204, and
  CVE-2021-39206 repeat CVE-2021-32780, CVE-2021-32778, and CVE-2021-32777
  with CVE-2021-32779.

## Behaviour carried over from `proxy/`

vibepit's own proxy is the checklist for policy, holds, and DNS. Its fixes are easy to lose in a rewrite because many of them are orderings and spellings, not features. Each item names the tests that pin it today. Those tests are ported to `netproxy` on a small harness (start a proxy from a config; get its proxy address, DNS address, and a control client), with the control API calls translated to `/decisions` and the rules endpoint.

- [ ] **One spelling per target** (`TestCanonicalTarget`,
  `TestConnectChecksDialedPort`, `TestPlainHTTPChecksDialedPort`,
  `TestPlainHTTPForwardsToCanonicalTarget`, `TestPaddedAllowPortForwards`,
  `TestEnforcedDenyZeroPaddedPortCannotReachUpstream`,
  `TestEnforcedDenyTrailingDot`, `TestPlainHTTPUnknownSchemeBlocked`): hosts
  are lowercased and lose trailing dots, ports are decimal without padding
  and default to the scheme's, and IPv4-mapped IPv6 literals are unmapped.
  Every check, hold, flow record, and the dial use that one form, so no
  spelling gets around a deny. A target no dial could use (bad port, empty
  host, stray colon) is blocked before any check or hold.
  - Partly: policy matches one canonical authority, whatever case, trailing dot, or port spelling a rule or a client used (`TestPolicyMatchesHostAndPort`, `TestUpstreamOfAnAuthority`). Missing: the ported tests, and holds and flow records using the same form.
- [ ] **Deny wins, also in a race** (`TestEnforcedDenyFiltering`,
  `TestAllowAndDenySerialize`, `TestDeniedBetweenFilterAndHoldAdmission`,
  `TestDeniedConcurrentAllowRelease`,
  `TestHoldDeniedStaysBlockedDespiteRacingAllow`): rule changes are
  serialized, and a request the user denied never passes because an allow
  raced the deny.
- [ ] **An allow of a denied target is refused whole**
  (`TestAllowOfEnforcedDeniedTargetRejected`,
  `TestAllowRejectionNamesEveryDeniedEntry`,
  `TestAllowValidatesBeforeDenyCheckAndErrorsAreJSON`): nothing is applied,
  so the caller never saves an allow that can't take effect. The error is
  JSON and names every denied entry, quoted, because the names are the
  sandbox's choice and end up in a terminal.
- [ ] **A decision is recorded before its holds end, and a new hold checks again
  under its lock** (`TestHolds_AllowedBeforeRegistration`,
  `TestHolds_AllowRaceNeverStrands`, `TestHolds_DeniedBeforeRegistration`,
  `TestControlAPI_AllowHTTPEndsMatchingHolds`,
  `TestControlAPI_DenyEndsHold`): no request is left waiting on a target
  that was just decided.
- [ ] **A released hold is checked again** (`TestHTTPProxy_HeldThenAllowed`,
  `TestHTTPProxy_HeldThenCIDRBlocked`, `TestHTTPProxy_HeldCONNECTDenied`):
  the deny rules and the dial checks still apply after an allow.
- [ ] **Hold outcomes** (`TestHolds_ConcurrentRequestsShareOneHold`,
  `TestHolds_CancelledRequestLeavesOthers`,
  `TestHTTPProxy_AbandonedHoldNotLogged`,
  `TestHTTPProxy_RejectedResponseSaysSo`, `TestHolds_Limits`,
  `TestHTTPProxy_NoWatcherBlocksImmediately`, `TestHolds_NewHoldAfterEnd`):
  requests for one target share a hold; a client that left is not logged as
  a block; a target rejected for the session is never held again and the
  response says so; past the limits, or with nobody watching, requests are
  blocked at once.
- [ ] **Watchers leaving** (`TestHolds_LastWatcherLeaving`,
  `TestHolds_UnwatchedHookRechecksWatchers`,
  `TestHolds_DroppedWatcherKeepsHolds`,
  `TestEventHub_DropDoesNotFireOnEmpty`,
  `TestControlAPI_ClosingStreamEndsHolds`): holds end as unwatched when the
  last watcher leaves, but not when it was dropped for falling behind, since
  it reconnects.
- [ ] **Aliases and CIDR fail closed** (`TestHTTPRefusesAliasOfDeniedName`,
  `TestDNSRefusesAliasOfDeniedName`, `TestHTTPSkipsAliasLookupWhenUseless`,
  `TestAliasLookupAbandonedNotLogged`, `TestCheckRequestBlockCode`): a chain
  or an address that can't be looked up blocks, with its own code; a lookup
  that failed only because the client left is not logged as a DNS failure.
  Today the alias lookup is a second query, skipped when there are no deny
  rules and for IP literals. In `netproxy` the chain comes with the dial's
  own lookup (section 1), so there is nothing left to skip, and that test
  becomes "an IP literal needs no lookup".
  - Partly: `TestLookupFailureBlocksConnect`, `TestLookupTimeoutIsABlock`, `TestDNSResolutionFailures`, `TestAliasRulesAtEachEntryPoint`; an IP literal needs no lookup (`TestDialSourcesAndCIDRs`). Missing: the DNS server side, and "not logged" for an abandoned lookup, which needs flow records.
- [ ] **DNS** (`TestDNSRefusesMultipleQuestions`, `TestDNSHostVibepit`,
  `TestDNSServerBlockedIPCode`): a message with more than one question is
  refused, since only the first would be checked; `host.vibepit` answers an
  A query with the proxy IP and other types with an empty answer.
- [ ] **Stream order under load** (`TestControlAPI_EventsNoGapUnderLoad`,
  `TestLogBuffer_OnAddInIDOrder`, `TestControlAPI_EventsReplayHoldOutcome`,
  `TestControlAPI_EventsOutlivesServerTimeouts`,
  `TestEventHoldDeadlineUsesReaderClock`): events leave in sequence order
  with none lost between history and live; a hold's outcome is on its record
  before the event goes out; the stream outlives the server's read and write
  timeouts.
- [ ] **Control API survives a handler panic** (`TestControlAPIPanicRecovery`):
  the caller gets a 500 and the proxy keeps running.
- [ ] **A host the sandbox named with a `*` is never allowable**
  (`TestLogEntryAllowable`): the sandbox chooses the host, and allowing
  `**.*:443` as it stands would open every host on that port. The same
  holds for paths with pattern syntax (section 9).
- [ ] **Saved denies survive a restart**
  (`TestPersistentDenyReloadIntegration`): a deny saved during a session
  still blocks after the proxy starts again from its config. This one stays
  in the root module: it goes through vibepit's config loading and saving,
  which `netproxy` doesn't have.
