# Keep secret values on the host and in proxy memory only

A secret's value is resolved on the host from an environment variable or a command, pushed to the proxy over the mTLS control API, and held in proxy memory. It is never written to disk, the proxy config, container env, or any API response, and never enters the sandbox, which sees a random per-session placeholder instead. Secrets, their sources, and service definitions are configured in the global config only; a project config may only grant the use of one, after approval (see ADR 0003).

## Considered options

- **Pass values in the proxy container's env or config file.** Both are readable from the host's container metadata and survive the session.
- **Let a project config define secrets or sources.** A cloned repo could then name a command to run on the host.
- **Native keychain integration.** A `command` source already covers it.

## Consequences

- After a proxy restart no values are loaded. In `run` mode the attached CLI sees the new proxy instance and pushes them again; otherwise the user runs `vibepit secret refresh`. Until then, requests that need a secret are blocked with a message that says so.
- Placeholders are not secrets and live in the session's proxy config, so a restarted proxy can strip and redact them before any value arrives.
- The session keeps the source descriptors it was started with. Changing a source in the global config takes effect in the next session.
- A script that reads the variable directly gets the placeholder, not a usable value.
