# Use no project config the user hasn't approved

vibepit refuses to start a session with a project config the user has not approved, the way `direnv allow` and `mise trust` work. The approval covers the whole file, not just the parts that involve secrets, and there is no mode that starts without the project config.

A project config is written by whoever wrote the repo, and it decides where the sandbox may connect. The home volume, with the agents' logins in it, is shared by every project. So the allowlist of a freshly cloned repo is already enough to send data out, with or without secrets.

Two things are approved, both bound to the project's root path and stored on the host: a hash of the config's parsed form, and a hash of the effective grants the project contributes to. The second can change without a project edit (a vibepit upgrade that widens a built-in preset, a global config edit), and then asks again.

## Considered options

- **Approve only grants.** Leaves the allowlist of a cloned repo unreviewed.
- **Approve each grant on first use,** like a held connection. Fits the control protocol and may come later, but `up` runs with nobody attached, so batch approval is needed anyway.

## Consequences

- vibepit's own writes (setup, rules saved from the CLI, monitor, or prompt) keep the approval, provided the file they read was the approved one.
- The project root must be found without git. The approval is bound to the root, and the sandbox can write `.git/config`, where `core.worktree` would move it.
- Every existing project asks once after the upgrade.
