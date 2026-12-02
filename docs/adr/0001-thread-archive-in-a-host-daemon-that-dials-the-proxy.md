---
status: accepted
---

# The thread archive lives in a host daemon that dials into each proxy

Vibepit archives agent conversations using the `threads` library. The Archive, which holds the encryption key, the store, the search index, and the Relay credentials, runs in a per-user host daemon, not in the proxy container and not in the sandbox. The sandbox reaches it at `threads.vibepit`, a name the proxy answers itself. The daemon connects *into* each proxy over the existing mTLS control API, and the proxy hands sandbox requests back over that connection, stamping each with its session's project so a sandbox cannot act for another project.

## Considered options

- **Archive in the proxy container.** No new process. Rejected: there is one proxy per session, so several would write one store concurrently, and shared SQLite or file locks over macOS bind mounts are unreliable. The proxy also has no persistent storage today.
- **Proxy connects out to a host socket or port.** Rejected: Unix socket bind mounts do not work on macOS, and a host TCP port is reachable by every container and local process, so it would need its own authentication.
- **Collector in the proxy with the home volume mounted.** Would also cover `run` mode. Rejected: `run` mode is going away, so the Collector stays in `vibed`.

## Consequences

- No new listening port on the host and no new credentials: the daemon reuses the client certificates in each session's state directory.
- The proxy serves a request itself for the first time, instead of only forwarding or refusing.
- Thread capture works only in `up` mode, where `vibed` runs.
- While the daemon is down, capture pauses and MCP requests fail fast. Nothing is lost, because harness files persist in the home volume and the Collector keeps no state.
- The daemon is expected to host other features, such as the proposed port-forward watcher.
