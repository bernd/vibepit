# Open questions and later work

Not built in the current project. Recorded so the design leaves room for them. "Section N" refers to the [inspection design](../../docs/superpowers/specs/2026-11-17-mitm-inspection-design.md).

## Later: OAuth with the host daemon

Not built in this project. Recorded so the service format leaves room for it.

**Model (from Docker Sandboxes' "sentinel masking").** The agent logs in as
usual, inside the sandbox. The proxy intercepts the provider's token
endpoint, keeps the real access and refresh tokens, and returns sentinels,
which the agent stores in its credential file. API calls carrying the
sentinel get the real token swapped in. A refresh carrying the sentinel
refresh token is performed with the real one, and the agent again receives
sentinels. This is the only place the proxy would rewrite bodies (the
`refresh_token` request field and the token response), defined per service.

A service definition would gain an optional block along these lines:

```yaml
- name: claude
  oauth:
    token-endpoint: {host: platform.claude.com, path: /v1/oauth/token}
    resource-hosts: [api.anthropic.com]
    response-fields: {access-token: access_token, refresh-token: refresh_token, expires-in: expires_in}
```

**Why it needs the daemon.**
- Real tokens must outlive a session and a proxy restart; otherwise every new
  session means logging in again, since the sentinels persist in the home
  volume.
- Many providers rotate refresh tokens on every refresh, so the newest one
  must be written back to a store on the host (OpenShell's gateway stages the
  replacement before committing it).
- The home volume is shared across sessions, so several proxies may share
  one login. One owner must serialize refreshes, or they invalidate each
  other's tokens.

The daemon would own the token store (for example the OS keychain), refresh
on the host, and hand current tokens to each session's proxy through the same
control-API path that `vibepit secret refresh` uses. The same daemon would
also replace manual refresh for `command` sources. OpenShell-style refresh
strategies (`oauth2-refresh-token`, `oauth2-client-credentials`) for tokens
the user configures could follow the same path.

**What a refresh has to get right** (from Codex's `network-proxy`):
- Concurrent requests share one refresh.
- A refresh outlives the request that started it. A client that disconnects
  must not cancel it: the provider may already have rotated the token.
- A refresh with an unclear outcome, such as a timeout, is not retried. The
  refresh token may be spent, so the login is withdrawn and the user logs in
  again.
- A refreshed token must be for the same account as the one it replaces.
- Some clients decode their access token to read an account ID or the expiry.
  Their sentinel has to be a JWT with those claims, chosen per service, and a
  signature that is worthless.

## Later: credentials in files

Not built in this project; placeholders reach the sandbox through the
environment only. A tool that reads a credential from a file, such as
`~/.netrc` or a registry entry in `~/.npmrc` without a variable, gets none.

- **Idea, from Codex's `network-proxy`.** The tool sees a file in which the
  credential is replaced by the placeholder. Injection does not change.
- **To decide then.**
  - Whether vibepit copies the user's file with the values replaced, as Codex
    does with a pattern per file, or writes a new one from a template in the
    service definition. A template never reads a secret from the user's file
    and cannot miss one in it.
  - Where the file goes. The home volume persists and is shared between
    sessions, while a placeholder lasts for one session. A read-only mount
    over the path stops the tool from writing its other settings there.

## Later: approving grants on first use

Not built in this project; `vibepit trust` covers project grants for now.
Recorded because the protocol already fits it.

- **Idea.** Instead of approving a project's whole credential policy at
  startup, the proxy holds the first request that needs an unapproved
  project grant, and the prompt shows it in context: "~/code/acme wants to
  send secret `github` to api.github.com for `GET /repos/acme/api/**` (rule
  from github-read)", with allow for this project, allow for this session,
  or reject. Only grants that are actually used get asked about, and a
  config change asks again only when the changed grant is used.
- **Protocol fit.** A holdable kind such as `credential-grant` with target
  `{project, secret, grant}`. Holds, `/decisions`, the event stream, and the
  per-kind watcher rule carry it without anything new. The number of grants
  is small and fixed by config, so unlike general request-level holds there
  is no grouping problem.
- **Shared with `vibepit trust`.** The same per-grant identity (canonical
  grant including the denies on its origin) and the same store on the host;
  `vibepit trust` becomes batch approval of open grants, still needed for
  `up` with nobody attached. Storing approvals stays vibepit's job;
  `netproxy` only learns that a grant is approved.
- **To decide then.** Whether a request after a rejected grant gets a 403 or
  goes out without the credential (placeholder stripped, so public reads keep
  working).

## Later: approving one request

Not built in this project; a request blocked by a request rule is an
immediate 403. Prior art is the request review in Codex's `network-proxy`.

- **Idea.** A request that no allow matches is held, and the user allows that
  one request. The decision ends with the request and leaves no rule, which
  avoids the problem of a decision on an `http-request` target: its target is
  a host and port, so allowing it could only produce a whole-host rule
  ([ADR 0008](./adr/0008-kinds-targets-flows-protocol.md)). It fits rare
  writes, such as a push outside the refs a preset allows.
- **What stays blocked.** A deny still wins, and an invalid path is never
  held. An upgrade is not either, since what follows it cannot be reviewed.
  The dial checks run after the approval.
- **Identity.** The decision names one held flow, not a target. A retry is a
  new request and asks again, so the approval must reach the client before
  its own timeout.
- **To decide then.**
  - What the prompt shows of the request. Query values and bodies are never
    logged, but the user has to know what they approve.
  - Grouping. A client can send any number of requests, so a cap and an
    option to reject the host for the session are needed.
  - Whether the body is read before the user is asked, and up to what size.
    Codex buffers up to 16 MiB with eight requests at a time; a push pack is
    often larger.
  - Whether only hosts that already have request rules take part. Holding
    requests to any other host would mean inspecting a host no rule names
    ([ADR 0002](./adr/0002-inspect-only-where-needed.md)).

## Later: AWS request signing

Not built in this project. A secret is sent as a header value, and SigV4
never sends the secret: the client signs each request with it. An AWS secret
key therefore cannot be a credential in today's sense. Amazon Bedrock also
takes API keys as bearer tokens, which header injection covers.

- **Idea, from Codex's `network-proxy`.** The client gets a placeholder key
  pair and signs with it as usual. The proxy finds the placeholder access key
  ID in the signature's credential scope, removes the signature, and signs
  the request again with the real key.
- **Binding.** The service definition binds host, port, region, and AWS
  service. A placeholder in any other scope blocks the request, as a
  placeholder outside its binding does today.
- **Protocol fit.** A new kind of service definition. Sources, delivery,
  placeholders, and redaction stay as they are.
- **To decide then.**
  - Bodies. The signature covers the body's hash. A literal hash needs the
    body buffered, with a cap; `UNSIGNED-PAYLOAD` does not.
  - Presigned URLs, SigV4a, and chunked streaming signatures. Codex blocks
    all three, which is a sound start.
  - Whether to depend on the AWS SDK's signer or to write the signing here.

## Later: request rules for cleartext HTTP inside `CONNECT`

Node's `fetch` sends `CONNECT` for `http://` URLs. If the host and port have a
request rule, the connection is inspected, the proxy expects a TLS handshake,
and the request fails. The checklist has the first step, a block the client
and the user can see.

- **Idea.** Look at the first bytes, and serve HTTP/1.1 under the same
  policy, with the authority pinned to the `CONNECT` target as for TLS.
- **Against it.** That only `tls.Server` reads an inspected connection is
  what makes cleartext impossible to serve by accident
  ([ADR 0001](./adr/0001-standard-library-not-goproxy.md)), so this needs a
  new decision there. Such a request must never carry a credential
  ([ADR 0009](./adr/0009-credential-injection-boundaries.md)).

## Later: replacing the config at runtime

Not built in this project: nothing in vibepit would call it. Recorded with
its open questions, because an embedder that reloads its config will want
it.

- **Idea.** `ApplyConfig(cfg)` replaces the whole policy of a running
  instance atomically and publishes the change on the event stream, so an
  embedder can reload from any source without dropping connections. vibepit
  could later watch the session's proxy config and call it.
- **Until then** an embedder reloads by calling `Close` and starting a new
  instance with the new config. That drops connections, holds, history, and
  loaded secret values, which the no-durable-state principle already allows
  for.
- **Open questions.**
  - Runtime decisions that are not in the new config (unsaved allows and
    denies, session rejections): kept on top of it, or dropped?
  - Loaded secret values: kept when a secret's name and service binding are
    unchanged, dropped when the binding changed?
  - Open holds: evaluated again, released when the new policy allows the
    target and ended when it denies it?
  - Open connections: presumably the rule from section 1 (close those whose
    outcome became stricter).
  - Scope: policy only, or also host rewrites, CIDR ranges, the resolver,
    the hold timeout, audit mode, and scanners?
  - Events: one `policy` event per rule that differs, or one event that
    carries the new policy?
  - A request that is being authorized during the swap must see the old
    policy or the new one, never a mix.
  - For vibepit's file watching: the config directory is already mounted
    as a directory (section 11), so a watcher in the proxy would see a file
    renamed into place.

## Left to the builder

- Verify the remaining preset expressions with the condition engine before
  its syntax becomes public config (section 2). The evaluation-error
  semantics and the `github-write` push expression are pinned by tests; the
  LFS and REST ref conditions are not written yet.
- A method override. A server that honours `X-HTTP-Method-Override` or a
  `_method` parameter treats a `POST` as the method it names, which a rule
  on `methods` does not see. A rule set for such a server needs a deny on
  the header or the parameter.
- The name of the response header that carries a block code.
- Exact names of new config keys for user-defined presets, the audit
  setting, and its exclusion list, the new control API endpoint, and new
  block codes.
- The exact GitHub preset rule lists (verify paths against GitHub's git smart
  HTTP, REST, and LFS docs), including the REST ref, tag, and release
  endpoints `github-write` blocks.
- How a blocked push reads in git's output: a `403` with a `text/plain`
  body, or a `200` carrying a `report-status` `ng <ref> <reason>` line per
  blocked ref, which git prints next to the ref. The decision stays
  per request either way.
- The exact public-registry list, and which built-in services need a
  `placeholder` template (check each client for local token checks).
- Confirm each sandbox CA variable against current tool versions and drop
  any that a tool no longer reads.
- The troubleshooting file's mount path (next to the trust files) and its
  final wording.
- Mount paths of the sandbox's trust files, and which JDK versions the
  truststore test covers.
- Where the trust record is stored (per `config/paths.go`) and the exact
  canonical form that is hashed.
- The draft-rules output mechanism (view plus copy, or write to a file).
- Monitor key bindings for the new actions, consistent with `a`/`A`/`N`.
