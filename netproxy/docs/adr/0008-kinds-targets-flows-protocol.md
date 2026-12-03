# One protocol of kinds, targets, and flows over a snapshot-then-changes stream

The control API is not written per protocol. Every network use case is a **kind** with a typed target and typed details; one decision about one flow is a flow record; holds, the target table, and the decision endpoint work on (kind, target). A new kind adds a value and two structs, and the stream, event types, and endpoints stay the same. A client that doesn't know a kind can still show it and decide on it.

Clients get state from one stream: a snapshot at sequence N, then changes on the same sequence, with the proxy instance's ID in every event. The proxy holds the state, so clients neither poll nor merge, and a restart or a lost resume point is an explicit event, not a guess.

The transport is HTTP+JSON with server-sent events over mTLS.

## Considered options

- **Per-protocol endpoints and event types** (`/allow-http`, `/allow-dns`, …). Every new use case would need a new endpoint, a new event type, and a client release.
- **Poll a table and read an event log, merged in the client.** Policy changes from other clients aren't visible until the next poll, and a restart is detected by heuristic.
- **gRPC.** Dependency weight, code generation, and no `curl`.
- **ttrpc.** Meant for local IPC without TLS.

## Consequences

- The set of kinds is part of the module's API. Adding one is a change here, not to the wire protocol.
- Request-level targets are not allowable through the decision endpoint: their target is a host and port, so allowing one could only produce a whole-host rule, removing the restriction that blocked the request.
- Only flow records are replayed on resume. Everything else is current from the snapshot.
