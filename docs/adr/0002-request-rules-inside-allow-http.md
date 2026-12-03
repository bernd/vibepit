# Put request rules inside `allow-http` and `deny-http`

Rules with methods, paths, or conditions are object entries in the existing `allow-http` and `deny-http` lists, next to the plain `host:port` strings. An older vibepit binary fails to parse an object there and refuses to start. That is the point: it fails closed.

## Considered options

- **A separate `http-rules:` key.** A smaller change, but an older binary ignores an unknown key and silently drops every path deny in it.
- **Compact strings** (`"host:443 GET /path"`). Stays a list of strings, but conditions and long path lists don't fit.

## Consequences

- The entry type is decoded from a string or an object everywhere it appears: global and project config, presets, the proxy config, and the control API.
- The protection does not extend to preset names. An older binary silently skips an unknown preset, so a project that uses a narrowing preset falls back to the whole-host default there. That is accepted for 0.x and documented.
