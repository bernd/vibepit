# Build on the standard library, not goproxy

The proxy is built from `net/http`, `crypto/tls`, and `httputil.ReverseProxy`, with its own `CONNECT` hijack, tunnel relay, and one-connection listener. goproxy would have been less code, but its inspection path makes choices we would have to correct from outside, and each correction would depend on goproxy's internals staying the same. With the standard library the security rules are properties of the structure: only `tls.Server` ever reads an inspected connection, so cleartext can't be served, and one handler sees every request.

## Considered options

- **goproxy `MitmConnect`, tightly wrapped.** It prefers the inner `Host`, `:authority`, or an absolute-form URL's host over the `CONNECT` target; serves cleartext and h2c after `CONNECT`; defaults its transport to `ProxyFromEnvironment`; and dials tunnels without our checks. A throwaway spike built both versions against the same 11 cases. Both passed. goproxy took 72 lines with 5 corrections, the standard library 183 lines, the difference being plumbing, not security logic. With a guard removed, goproxy forwarded cleartext after `CONNECT` to a plain-HTTP upstream.

## Consequences

- The edge cases goproxy fixed over the years are now ours. Its release history is the checklist, and each item has a test.
- A request for another host on an inspected connection gets a 421. goproxy serves such coalesced HTTP/2 requests; we deliberately do not.
