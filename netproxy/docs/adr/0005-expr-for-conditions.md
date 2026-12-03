# Use expr for rule conditions

Rule conditions (`when`) are written in [expr](https://expr-lang.org). Its syntax becomes public config, so this is hard to change later. expr was chosen over CEL on binary size: a stripped, CGO-disabled Linux arm64 HTTP binary built with Go 1.27.4 grew by 3.41 MB with expr v1.18.1 and 8.78 MB with cel-go v0.32.0. The proxy binary is embedded in another binary, so the difference counts twice.

Error behaviour is defined by the proxy, not borrowed from the engine: any evaluation error makes an allow not match and a deny match. That covers a body over the cap, an unparseable body, and an ambiguous request (a repeated parameter or header the condition reads).

## Considered options

- **CEL (cel-go).** Preferred on semantics: its `||` and `&&` are commutative and absorb an error when the other side decides. expr evaluates left to right and short-circuits, so operand order matters.
- **Rego.** A whole-policy language. Its "undefined" result is dangerous for deny rules, it has I/O built-ins, and it is the heaviest dependency.

## Consequences

- A condition that reads a value which only exists for some requests must guard it on the left: `!request.git.push || all(request.git.updates, …)`. The reverse order is an evaluation error on every non-push request. A load-time check rejects a condition that references `request.git.updates` without `request.git.push` before it.
- Making such values empty instead of an error was rejected: `all` over an empty list is true, so an allow would match every request.
