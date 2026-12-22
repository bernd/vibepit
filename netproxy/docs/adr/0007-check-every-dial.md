# Resolve once per dial and check every dial; IPv4 only

Every upstream dial resolves the hostname once, getting the CNAME chain and the addresses together, checks the chain and every address against deny rules and every address against the CIDR rules, and connects to one of those addresses. Checking at admission is not enough: the address dialed could differ from the one checked, and an inspected connection opens several upstream connections over its life, so a check made once would not hold on a reconnect.

Addresses are IPv4 only. IPv6 would add a second lookup whose chain has to be checked as well, and that work is deferred, not forgotten.

## Considered options

- **Check at admission, then dial by name.** Two lookups that can disagree, which is a DNS-rebinding hole.
- **`net.Resolver`.** It never reports the CNAME chain, so the alias check would need a second query that can also disagree with the first. Hence the module's own resolver interface: a name in, the chain and the addresses out, or an error. Never an empty chain for a failed lookup.

## Consequences

- A deny on an IP address covers every name that resolves to it on that port, in the same way as a deny on a name covers its aliases. An answer with one denied address blocks the dial, as one address in a blocked range does. The gateway behind a host port is exempt from both.
- A deny replaces the upstream transport. Pooled connections are reused without a dial, so they would not see the new rule.
- A tunneled connection's dial is also blocked when a name in its chain has a request-level deny, because the tunnel can't see which site the client asks for. Inspected connections need no such check: their authority is pinned.
- Names with static addresses come from a table the embedder supplies and skip the resolver, but not the CIDR check.
- Hosts reachable only over IPv6 can't be reached.
