# First netproxy acceptance milestone

Implement section 13 of the [inspection design](../specs/2026-11-17-mitm-inspection-design.md#13-behavior-the-tests-must-pin) in the nested Go module. Keep the CLI on the existing proxy until the cutover suite passes. The first handler is package-private and serves explicitly configured inspection origins. The embedder supplies each origin's checked address and leaf certificate. Blind tunnels, session CA issuance and runtime policy belong to later milestones.

1. Drive ordinary HTTP, HTTP/1.1 over CONNECT and HTTP/2 over CONNECT through real loopback listeners. For each, check the response status, negotiated protocol and upstream call count for a whole-host allow with a path deny, a path-only allow and a condition on `request.path`.
2. Implement shared request authorization in `netproxy/policy.go`. Compile path conditions at construction, preserve the outbound escaped path and test both path interpretations. Verify malformed policies fail to load.
3. Implement the proxy entry point in `netproxy/http.go`. Route by canonical authority, require TLS inside CONNECT, bind requests to the admitted origin and verify the upstream certificate. Test authority mismatch, refused request forms and upstream verification.
4. Include the nested module in the Make test targets. Run the module race tests and the root unit and integration suites.

## Milestones after the first acceptance test

Each milestone is done when the section 13 bullets it names pass. Built so far: request path rules, the tunnel server-name check, the per-dial alias and CIDR checks, and leaf issuance.

`netproxy` track:

1. **Policy and rule model.** Host admission next to request authorization in one policy type, methods, the full `when` environment, sets as concrete patterns, rule IDs and origins. The inspection CA comes from the config, not from `netproxy`. Bullets: path normalization, `when` ambiguity, body cap, header conditions on outbound headers, `request.git`, `request.graphql.queryOnly`, deny wins.
2. **Holds, event stream, and control API.** Kinds, targets, flow records, the snapshot-then-changes stream with `replay-end`, `/decisions`, the rules endpoint, the Go API under the HTTP handler. Every ported suite needs these. Bullets: event stream, generic protocol, holds per kind, `tail`, target eviction, status section, parent flows, policy changes and open connections, `Close`.
3. **DNS and `host-port`.** The DNS server, the static name table, host rewrites. Bullets: resolver, `host-port`, dial refusals, and the suites ported from `proxy/`.
4. **Secrets and request scanners.** Service definitions, placeholders, injection, the placeholder scanner, redaction. Bullets: active secrets, placeholder scope, injection, public registries, placeholder templates, overlap warnings, restart without values.
5. **Audit mode and telemetry.** Bullets: audit exclusions, failed client handshakes, telemetry.
6. **goproxy edge cases.** Every item of "Edge cases from goproxy's history" has a test, under the race detector.

Root module track, in parallel, independent of `netproxy`:

1. **Project trust.** `vibepit trust`, built on `fix/project-root-lookup`. Ships ahead of everything else: a cloned repo's allowlist plus the shared home volume is a hole today.
2. **Sandbox trust files.** The PEM bundle and Java truststore, built on the host.
3. **Secret sources and delivery.** Global config, the session manifest, `vibepit secret refresh`, re-delivery in `run` mode.
4. **Session proxy config.** The session directory mount and the save order with live confirmation.

**Cutover**, when both tracks are done: `cmd/proxy.go`, config, CLI, monitor, and prompt move to `netproxy`; the built-in presets and the troubleshooting file ship; `proxy/` is deleted. The gate is the ported suites plus the root `integration_test.go`.
