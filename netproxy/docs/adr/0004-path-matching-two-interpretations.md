# Match paths under two interpretations, and reject instead of normalizing

When a decision depends on a path pattern, the proxy computes two readings of the request path: one with `%2F` and `%5C` kept inside their segment, one with them decoded as separators. An upstream router may use either. An allow, and a credential's inject paths, match only if **every** reading is in scope. A deny matches if **any** reading matches. A path with `.` or `..` segments, `//`, or NUL in either reading is rejected, not rewritten, and the original bytes are forwarded so signed URLs keep working.

Allows match case-sensitively and denies case-insensitively, for the same reason: when unsure how the upstream reads a path, an allow must not widen and a deny must not narrow.

## Considered options

- **Normalize the path, then match.** The proxy would have to guess the upstream's router, and a wrong guess lets `/repos/acme/api/..%2F..%2Fother` match an allow on `/repos/acme/api/**` and reach another repository with a credential.
- **Reject every encoded separator.** Breaks scoped npm packages (`/@scope%2fname`) and GitLab-style `group%2Fproject` paths.

## Consequences

- Normalization applies only where a path pattern decides. Other inspected requests are forwarded untouched.
- Patterns are written in decoded form and have no escape, so a path containing `*`, `{`, or `}` can't be written as a literal pattern. Anything that turns an observed path into a rule must not treat such a path as a literal.
- A single trailing slash is ignored on pattern and path, because servers commonly treat the two as one page and a deny has to cover both.
