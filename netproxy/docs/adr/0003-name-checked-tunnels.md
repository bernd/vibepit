# Check the TLS server name on tunneled connections

A tunneled connection is relayed unread, with one exception: the proxy follows the start of a TLS handshake and blocks the tunnel unless the ClientHello's server name is the `CONNECT` host. Without this, one allowed host on a shared frontend opens every site on that frontend, because CDNs pick the site by server name. The strictness below looks excessive and is deliberate; each rule closes a bypass that was confirmed by experiment.

- **The first TLS record must be a ClientHello.** A Go TLS server drops a warning alert and then accepts the ClientHello after it, with whatever name it carries.
- **The check follows a HelloRetryRequest.** OpenSSL's server takes the name from the second ClientHello, so a client could name the allowed host first and another site second. Records a client may send before that second hello (a compatibility ChangeCipherSpec, early data) are held and sent with it once it passes, so the rule does not depend on servers skipping them.
- **A missing name, two names, or a repeated extension is blocked.** A proxy and a server that read such a hello differently would disagree about the site.
- **Encrypted ClientHello is blocked, GREASE included.** The outer name can match while the inner name stays hidden. Blocking the dummy extension too means some ordinary clients are turned away, and they get their own block code so the cause is visible.

## Considered options

- **Trust the `CONNECT` host.** This is what most filtering proxies do, and it lets the client reach any site on the same frontend.
- **Block cleartext HTTP inside a tunnel as well.** Rejected: Node's `fetch` sends `CONNECT` for `http://` URLs, and telling HTTP from other protocols by its first bytes can be dodged.

## Consequences

- IP-literal targets are not checked: allowing an address allows whatever it serves.
- Non-TLS protocols and server-speaks-first protocols pass unchanged.
- A hello flight, with the records held before a second hello, has a 64 KiB budget and a ten-second deadline. A client that sent more early data than that before a retry is blocked.
- The check reads a protocol the proxy doesn't end, and servers differ in what they accept. Every known case runs against OpenSSL, Go, and Node servers, and a new case goes into that harness first.
