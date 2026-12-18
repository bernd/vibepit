# Match paths under two interpretations, and block instead of normalizing

When a decision depends on a path pattern, the proxy computes two readings of the request path: one with `%2F` and `%5C` kept inside their segment, one with them decoded as separators. An upstream router may use either. An allow, and a credential's inject paths, match only if **every** reading is in scope. A deny matches if **any** reading matches. A path with `.` or `..` segments, `//`, or NUL in either reading is blocked, not rewritten, and the original bytes are forwarded so signed URLs keep working.

Path parameters add readings the same way. Servlet containers cut each segment at its first `;` before they resolve the path, so the path with every segment cut is read as well, under both readings of the separators. Only a literal `;` cuts; `%3B` is a character of the segment.

Allows match case-sensitively and denies case-insensitively, for the same reason: when unsure how the upstream reads a path, an allow must not widen and a deny must not narrow.

## Considered options

- **Normalize the path, then match.** The proxy would have to guess the upstream's router, and a wrong guess lets `/repos/acme/api/..%2F..%2Fother` match an allow on `/repos/acme/api/**` and reach another repository with a credential.
- **Block every encoded separator.** Breaks scoped npm packages (`/@scope%2fname`) and GitLab-style `group%2Fproject` paths.

## Consequences

- Normalization applies only where a path pattern decides. Other inspected requests are forwarded untouched.
- Patterns are written in decoded form and have no escape, so a path containing `*`, `{`, or `}` can't be written as a literal pattern. Anything that turns an observed path into a rule must not treat such a path as a literal.
- An allow on `/public` does not cover `/public;jsessionid=1`: the path as sent is still a reading, and an allow needs every reading. A rule set for a server that uses path parameters allows them with a pattern such as `/public*`.
- A single trailing slash is ignored on pattern and path, because servers commonly treat the two as one page and a deny has to cover both.
- A condition is evaluated once per reading when it reads `request.path` or `request.git`, and the rule is then a path decision even without path patterns. Whether a request is a push follows the reading too: a `POST` whose path ends in `/git-receive-pack` under one reading only fails an allow on `request.git.push` and matches a deny.
- The case rule covers path patterns only. A condition compares `request.path` as written, so a deny on `request.path == "/admin"` does not match `/ADMIN`. A deny by path belongs in `paths`, or uses a pattern that ignores case: `request.path.matches("(?i)^/admin(/|$)")`.
- Ignoring case, in a deny's path pattern and in `(?i)`, is Unicode simple case folding. An upstream that lowercases paths instead reads a few letters differently, such as the dotted capital I, which lowers to `i` and folds to nothing else. A deny does not match a path spelled with one. This is a known limit: the push test above avoids it because it knows the one name it looks for, and a pattern does not.
- `request.git.push` is a boolean and cannot be compared loosely, so it is an error where upstreams may disagree on whether a request is a push. That is decided by one rule, not by a list of spellings: the method is `POST` in any case, and the last path segment begins with `git-receive-pack`, or an earlier segment is it, once the case of ASCII letters is ignored, any character outside ASCII is taken for the letter in its place, and what stands before the first letter is dropped. How a runtime folds such a character differs (a dotted capital I lowers to `i` in one and not in another), and so does what a server trims after the name. The updates are still read from the body, so `!request.git.push || ...` allows such a request only when its updates pass.
- Methods follow the same rule as case in paths: an allow compares them exactly and a deny without regard to case.
- A host whose rules read no path, such as one restricted by method alone, has its paths forwarded unread.
