# netproxy

A filtering egress proxy for an untrusted client. It decides which hosts the client may reach, which requests it may send to them, and which credentials those requests carry.

## Language

### Connections

**Tunneled connection**:
A connection whose bytes the proxy relays without reading the traffic inside it.
_Avoid_: Passthrough, blind connection

**Inspected connection**:
A connection whose TLS the proxy ends itself, so it can read and decide each request inside.
_Avoid_: MITM connection, terminated connection, intercepted connection

**Inspection CA**:
The certificate authority whose certificates the proxy presents to the client on inspected connections.
_Avoid_: MITM CA, session CA, proxy CA

**Server-name check**:
The check that the TLS handshake on a tunneled connection names the host of its `CONNECT`.
_Avoid_: SNI check, SNI filtering

### Upstream

**Static name**:
A name whose address the embedder supplies, so it is never looked up in DNS.
_Avoid_: Extra host, hosts entry

### Decisions

**Policy**:
The rule set that decides whether a connection is blocked, tunneled, or inspected, whether a request may go, and whether a DNS alias or an address a name resolves to is denied.
_Avoid_: Allowlist, filter

**Deny**:
A rule that blocks what it matches and wins over every allow.
_Avoid_: Blocklist entry

**Reject**:
A decision to block a target for the rest of the session without saving a rule.
_Avoid_: Temporary deny, dismiss

**Block**:
The outcome of one flow that the proxy did not let through.
_Avoid_: Refuse, refusal, drop

**Rule origin**:
A label the embedder puts on a rule to say where it came from, which the proxy carries and never interprets.
_Avoid_: Source, provenance

### Secrets

**Secret**:
A named value the user configures that the client must never see.
_Avoid_: Token, key

**Credential**:
A secret formatted as the header value a request carries upstream.
_Avoid_: Token, auth header

**Grant**:
An allow rule that names a secret, letting matching requests carry its credential.
_Avoid_: Credential grant, secret rule

### Requests

**Request rule**:
A rule that constrains the requests sent to a host, which makes connections to that host inspected.
_Avoid_: Path rule, inspection rule

**Condition**:
A boolean expression on a request rule that must hold for the rule to match a request. It narrows its rule and never decides which hosts the rule covers.
_Avoid_: Expression, filter, `when` clause

**Path reading**:
One of the ways an upstream may read a request path, which differ in whether an encoded separator splits a segment and whether a segment ends at its first `;`.
_Avoid_: Normalized path, canonical path

**Ref update**:
One change a git push asks for: a ref with the object it pointed to and the object it should point to.
_Avoid_: Push command, ref change

**Request scanner**:
A check that looks at a request for signs of data leaving and can only alert or block, never allow.
_Avoid_: Inspector, request inspector
