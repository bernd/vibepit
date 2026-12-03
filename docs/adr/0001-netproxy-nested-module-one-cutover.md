# Build the new proxy as a nested module and switch over once

The proxy that inspects TLS is a new nested Go module, `netproxy/`, that imports no vibepit packages. `proxy/` stays untouched while it is built, then vibepit switches in one step and `proxy/` is deleted. There is no runtime opt-in and no period where both run: `netproxy` has a new control API, so the existing CLI, monitor, and prompt couldn't talk to it.

A separate module keeps the proxy reusable by other projects and makes "imports no vibepit packages" something `go.mod` enforces.

## Considered options

- **Extend `proxy/` in place.** Smallest diff, but every step would have to keep goproxy's inspection path safe (see `netproxy/docs/adr/0001`), and the control API would change under running clients.
- **A flag to choose the proxy at runtime.** Two control APIs, two sets of clients, twice the tests, for a 0.x tool.

## Consequences

- Mixed versions are not supported. Users end running sessions before they update.
- The gate for the cutover is the test suites ported from `proxy/` plus the root integration tests, since nobody runs the new proxy before it.
- `go test ./...` at the root skips nested modules, so Make targets and CI name both.
- `go install github.com/bernd/vibepit@latest` stops working because of the `replace` directive.
