# Roadmap

The order in which the [inspection design](../../docs/superpowers/specs/2026-11-17-mitm-inspection-design.md) gets built. vibepit stays on `proxy/` until the cutover. A milestone is done when the items it names in the [acceptance checklist](./acceptance.md) are ticked.

Built so far: request rules on methods, paths, and conditions through every request form, the full condition environment (parameters, headers, JSON bodies, GraphQL, git pushes), rule IDs and origins on every decision, the tunnel server-name check, the per-dial alias and CIDR checks, leaf issuance from an inspection CA the embedder supplies, one policy that decides connections, requests, and DNS aliases, and one block type whose codes are reported in one place.

## How this work is documented

The design is a build document, not a reference, and it shrinks as the work lands. When a milestone is built:

1. Tick its items in the [acceptance checklist](./acceptance.md), naming the tests that pin them.
2. Delete the design sections it built, in the same change. By then the behaviour is in tests and the reasoning in an ADR or a code comment.
3. Record a decision as an ADR only if it is hard to reverse, surprising without context, and the result of a real trade-off: in [`adr/`](./adr/) for the module, in the root `docs/adr/` for vibepit.
4. Add terms that got settled to [`CONTEXT.md`](../CONTEXT.md).

At the cutover, write the user docs under `docs/content/` from what is left of the design (rule model, secrets, audit mode, threat model, upgrade notes), then delete the design. Git history keeps it.

## netproxy

1. **Holds, event stream, and control API.** Kinds, targets, flow records, the snapshot-then-changes stream with `replay-end`, `/decisions`, the rules endpoint, the Go API under the HTTP handler. Every ported suite needs these. Checklist items: event stream, generic protocol, holds per kind, `tail`, target eviction, status section, parent flows, policy changes and open connections, `Close`, the block code in a response header.
2. **DNS and `host-port`.** The DNS server, the static name table, host rewrites. Checklist items: resolver, `host-port`, dial blocks, and the suites ported from `proxy/`.
3. **Secrets and request scanners.** Service definitions, placeholders, injection, the placeholder scanner, redaction. Checklist items: active secrets, placeholder scope, injection, public registries, placeholder templates, overlap warnings, restart without values, credential paths, `TRACE`, policy asked again before attaching, inject headers, deny wins over a grant, and `when` credential headers.
4. **Audit mode and telemetry.** Checklist items: audit exclusions, failed client handshakes, cleartext after an inspected `CONNECT`, telemetry.
5. **Edge cases from other proxies.** Every item of "Edge cases from goproxy's history" has a test, under the race detector. So does every Envoy security advisory that applies to a forward proxy built on the standard library: request smuggling, header and path normalization, `CONNECT` handling, HTTP/2 resets and floods. The checklist's "Edge cases from Envoy's advisories" sorts them into those that apply and those that don't, with the reason.

Later, once these are done. Each needs a design first, and [open questions](./open-questions.md) says what is known:

- **Approving one request.** A hold on a blocked request that is released for that request alone and leaves no rule behind.
- **AWS request signing.** Signing a request again in the proxy, for services where header injection cannot work.
- **Credentials in files.** Placeholders for tools that read a credential from a file and not from the environment.
- **Request rules for cleartext HTTP inside `CONNECT`.** Serving such a request instead of blocking it.

## vibepit

In the root module, in parallel, independent of `netproxy`.

1. **Project trust.** `vibepit trust`, built on `fix/project-root-lookup`. Ships ahead of everything else: a cloned repo's allowlist plus the shared home volume is a hole today.
2. **Sandbox trust files.** The PEM bundle and Java truststore, built on the host.
3. **Secret sources and delivery.** Global config, the session manifest, `vibepit secret refresh`, re-delivery in `run` mode.
4. **Session proxy config.** The session directory mount and the save order with live confirmation.

## Cutover

When both tracks are done: `cmd/proxy.go`, config, CLI, monitor, and prompt move to `netproxy`; the built-in presets and the troubleshooting file ship; `proxy/` is deleted. The gate is the ported suites plus the root `integration_test.go`.
