# Own no durable state; the embedder supplies what must last

netproxy keeps everything in memory and writes no files: open connections and holds, the target table and flow history, runtime rule changes, secret values, the certificate cache, the event sequence. A restart resets it to the config it is started with. Anything that must outlive that belongs to the embedder, which also supplies the proxy listener, the resolver, and the inspection CA's certificate and key.

This is what makes the module disposable, and so embeddable: it can be closed and started again with a new config at any time, and the client's trust in the inspection CA survives because the CA never belonged to the instance.

## Considered options

- **Persist runtime decisions and secrets in the proxy.** It would need a storage location, a file format, and restart logic, and every embedder would inherit them. It would also put secret values at rest.
- **Generate the inspection CA inside the proxy.** A restart would present certificates the client no longer trusts.

## Consequences

- An embedder that wants runtime decisions to last subscribes to policy events and stores them itself.
- After a restart no secret values are loaded until the embedder pushes them again; requests that need one are blocked with a code that says so.
- `Close` is a contract, not a courtesy: it ends every listener, connection, hold, subscription, timer, and goroutine the instance owns. `http.Server` forgets a connection once it is hijacked, so the instance tracks them itself.
- Replacing the config of a running instance is not offered. Reloading means `Close` and a new instance.
