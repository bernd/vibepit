# Build the sandbox's trust files on the host and mount them over the system bundle

The CLI builds the sandbox's CA files once at session start (a PEM bundle and a Java truststore, each holding the public roots plus the inspection CA) and mounts them read-only at fixed paths, the PEM bundle over the image's system bundle. Nothing is generated inside the sandbox.

Env and mounts are fixed when the container is created, so every way in gets them: the first shell, an exec, a daemon-mode shell, `vibepit exec`. The files always exist, so the Java flags need no "is a JDK installed" condition. Mounting over the system bundle means tools that read the system store trust the inspection CA with no setting at all.

## Considered options

- **Generate in the entrypoint.** Env set there reaches only the shell it starts, the root filesystem is read-only, and a JDK installed mid-session would have no truststore.
- **Only set CA environment variables.** Tools that ignore them would fail on every inspected host.

## Consequences

- The public roots come from the proxy image, copied at session start: the roots the proxy itself verifies upstreams with. A root added to a custom sandbox image, or imported into a JDK's own store, no longer counts.
- The roots are a snapshot; they don't update during a session.
- Tools with bundled roots (certifi, Node, Deno, Homebrew's OpenSSL) still need pointing at the file, so the static env sets their variables too. `NODE_OPTIONS` is left alone because users and projects set it.
- The CA is installed in every session, since rules can arrive at runtime, and never goes into the home volume.
