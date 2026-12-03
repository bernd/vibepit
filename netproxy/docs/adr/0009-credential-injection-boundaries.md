# Set credentials unconditionally, on literal hosts, inside inspected connections only

When a grant matches, the proxy sets the service's header to the credential whether or not the client sent that header, and replaces every value the client sent. Three boundaries make that safe, and each rules out something a reader might expect to work.

- **Unconditional.** Git and many SDKs send no `Authorization` until a server answers 401. Setting the header on the first request means the server never challenges and the client needs no credential helper. Within a binding the client can't use a credential of its own; that is the binding's purpose.
- **Literal hosts.** A binding's hosts are full DNS names. A wildcard on a domain shared by many tenants (`*.amazonaws.com`, `*.githubusercontent.com`) would send the secret to any tenant's server. A rule may still use a wildcard host: rules can't widen a binding.
- **Inspected connections only.** A credential travels only inside an inspected `CONNECT` connection to an HTTPS origin. To leave one way into HTTPS, an ordinary proxy request with an `https://` URL is blocked with a 400, although common proxies accept it. Common clients (curl, git, npm, pip, Go, Node, Java) use `CONNECT` for HTTPS anyway. Ordinary `http://` proxy requests stay, since apt and some package mirrors need plain HTTP; they never carry a credential.

## Considered options

- **Replace a placeholder the client sends.** The client would have to send it first, which git doesn't, and a restarted proxy without values would forward the placeholder as if it were a credential.
- **Pick one when two secrets want the same header.** A silent choice between credentials is not acceptable; the request is blocked and the overlap reported at load.

## Consequences

- A secret is as safe as the least careful endpoint in its inject paths. The proxy does not read responses, so an endpoint that echoes request headers hands the credential back to the client. Inject paths should be narrow.
- A placeholder sent anywhere outside its binding blocks the request. It is worthless, so this is a detection signal, not a protection.
