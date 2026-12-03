# Read config files once, at session start

The session's proxy config is the config resolved and approved at startup, plus the rules saved during the session, appended in order. Nothing reads the global or project config files again while the session runs. A manual edit takes effect in the next session.

A re-read would pick up whatever changed since startup, such as a `git pull` that adds grants, and a proxy restart would then load it without the approval check (see ADR 0003).

## Considered options

- **Re-read on proxy restart.** What a restart loads would depend on when it happens, and it bypasses approval.
- **Watch the files and reload.** The same bypass, continuously.

## Consequences

- Saving a rule is three steps: apply it live, write the project config, append it to the session's proxy config. Each can fail on its own, and the UI reports which.
- The session's proxy config lives in the session directory and is mounted as a directory, so a file renamed into place is the one the proxy reads at its next start. A single-file mount stays tied to the old file.
- Decisions made with `--no-save` are never appended, so a restart drops them.
