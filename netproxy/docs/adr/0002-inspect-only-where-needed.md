# Inspect only where a rule, secret, or audit mode needs it

A host and port gets an inspected connection only when a request rule or a secret applies to it, or audit mode is on. Every other allowed host stays tunneled. Clients with pinned certificates or bundled roots keep working on hosts nobody asked to look inside, so turning the feature on doesn't break a working setup. Whether a host is inspected depends on the config alone, never on what DNS returned.

## Considered options

- **Inspect everything, with a passthrough list.** Full visibility, but every pinned or bundled-roots tool breaks until someone lists its hosts.
- **An explicit `inspect:` list.** Clear, but every rule needs two edits, and forgetting the second one leaves a rule that silently never runs.

## Consequences

- Tunneled traffic is invisible to request rules and request scanners. Broad scanning later needs broad inspection, which is the scope audit mode already uses.
- A request rule binds a name, not a server. A tunneled host that shares a certificate with an inspected one can be asked for the inspected host's pages inside the tunnel. Rule sets that restrict one host of a provider should give every host of that provider a request rule.
