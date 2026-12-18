# Use CEL for rule conditions

Rule conditions (`when`) are written in [CEL](https://cel.dev), evaluated with cel-go. The syntax becomes public config, so this is hard to change later. Conditions are written by users and by project config from repositories the user did not write, so the engine was chosen for having the fewest ways to write a condition that looks right and is not.

Error behaviour is defined by the proxy: an evaluation error that reaches the condition's result makes an allow not match and a deny match. That covers a body over the cap, an unparseable body, a missing key, a repeated parameter or header the condition reads, and a condition that exceeds the cost limit.

## Considered options

- **expr.** Chosen first, on binary size, then dropped while only `request.path` was built. Three things counted against it:
  - `||` and `&&` evaluate left to right, so a condition that reads a value which exists only for some requests errors in one operand order and works in the other. Each such value would need its own load-time check.
  - A missing map key is `nil`, not an error: a deny on `request.json.role == "admin"` does not match a body without `role`.
  - The language is whatever the one implementation parses; a release can change it under the config format.
- **Rego.** A whole-policy language. Its "undefined" result is dangerous for deny rules, it has I/O built-ins, and it is the heaviest dependency.

## Consequences

- **Size.** The stripped linux/arm64 vibepit binary (32.18 MB, Go 1.27.4) grows by 3.87 MB with cel-go v0.32.0 and would grow by 0.92 MB with expr v1.18.1. vibepit already links protobuf, which is why the gap is smaller than in a bare binary (5.77 MB against 2.62 MB). The proxy binary is embedded in the macOS binary, so the cost counts twice there. This was accepted for the semantics above.
- **Errors can be absorbed.** CEL's `||` and `&&` are commutative: when one operand decides the result, an error in the other does not reach it. An allow on `request.params["x"] == "a" || request.path.startsWith("/pub/")` matches a `/pub/` request even when `x` is repeated. The other operand decides whatever the upstream makes of `x`, so the ambiguity cannot change what the request does.
- **Missing is an error everywhere.** A missing JSON key, parameter, or header is an evaluation error, not an empty value. Conditions test presence first: `"ref" in request.params`, `has(request.json.role)`. A presence test with `in` on a repeated name is true; only reading its value is an error. `has(request.params.ref)` reads the value, so parameters and headers are tested with `in`.
- **A deny that reads a value matches every request without it.** A deny on `request.json.blocked == true` matches a request with no body, since the error matches a deny. A deny meant for some requests tests presence first, or sits behind `methods` and `paths` that select them.
- **A JSON body whose keys differ only in case is unparseable**, like one with a duplicate key: a parser that matches keys without regard to case, as Go's does, reads one value where the condition read the other.
- **`request.graphql.queryOnly` is an error when the URL has a `query` parameter** or a query string that does not parse cleanly. Some servers take the document from the URL whatever the body says.
- **The result must be a boolean.** `request.json.force` alone has no static type and fails to load; the condition is `request.json.force == true`.
- **Each value is a variable, not a field of one request object.** `request.params` and `request.git.updates` are declared as names with dots in them. A request then computes only what its conditions read, and a value that cannot be read is an error only for the conditions that read it. `request` alone is not a value.
- **Parameters, headers, and the JSON body are maps**, as CEL users expect. Header lookups ignore case; parameter lookups do not.
- **Public functions are the CEL standard library and `lowerAscii`.** Each function exposed is kept forever, and extensions can be added later without breaking a condition. `lowerAscii` is the one exception, taken from CEL's strings extension with its name and meaning: without it a deny had no way to compare a path without regard to case, which path patterns do for a deny on their own.
- **A push gets one decision.** The condition sees every ref update of the push, so an allow is written with `all` and a deny with `exists`. Whether an update is a force push cannot be told: that depends on history the proxy does not have, and `old` is only what the client says. Branch protection on the server stays the control for it. A push whose command list passes the body cap, such as a large mirror push, matches no allow that reads its updates. A signed push is not parsed and fails the same way.
- **A header the upstream does not receive as sent cannot be read**, whether or not the client sent it: the hop-by-hop headers and those the request's `Connection` names, `Forwarded` and `X-Forwarded-*`, `Host`, and `Content-Length`. The upstream transport adds no `Accept-Encoding` of its own for the same reason.
- **Cost is bounded at run time, not at load.** A condition has a length cap at load and a cost limit when evaluated; exceeding the limit is an evaluation error. A static cost estimate was rejected: it needs size bounds for every list and string in the environment and produces load errors that are hard to explain.
