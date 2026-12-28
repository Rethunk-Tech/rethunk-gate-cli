# HUMANS.md

Running and using `gate`. Internals: [AGENTS.md](AGENTS.md). Reference:
[docs/USAGE.md](docs/USAGE.md). Flags: `gate --help`.

## Quick start

```bash
brew install rethunk-tech/tap/gate
```

Windows:

```powershell
scoop bucket add mortar https://github.com/Rethunk-Tech/scoop-bucket
scoop install mortar/gate
```

Without a clone:

```bash
go install github.com/Rethunk-Tech/rethunk-gate-cli/cmd/gate@latest
```

[GitHub Releases](https://github.com/Rethunk-Tech/rethunk-gate-cli/releases)
ship attested binaries for linux, darwin, and windows. Binaries do not need a
local Go toolchain.

From a clone (`make install` is `go install ./cmd/gate` into your GOBIN):

```bash
make install && gate go test ./...
```

Source and `go install` require Go 1.27 or newer.

Completions (bash, zsh, fish, PowerShell) and a man page are
`gate-completions-man.tar.gz`:

```bash
curl -fsSLO https://github.com/Rethunk-Tech/rethunk-gate-cli/releases/latest/download/gate-completions-man.tar.gz
curl -fsSLO https://github.com/Rethunk-Tech/rethunk-gate-cli/releases/latest/download/gate-completions-man.tar.gz.sha256
sha256sum -c gate-completions-man.tar.gz.sha256
mkdir -p /tmp/gate-assets
tar -xzf gate-completions-man.tar.gz -C /tmp/gate-assets
```

```bash
install -Dm644 /tmp/gate-assets/gate.bash ~/.local/share/bash-completion/completions/gate
```

```zsh
install -Dm644 /tmp/gate-assets/_gate ~/.local/share/zsh/site-functions/_gate
```

```fish
install -Dm644 /tmp/gate-assets/gate.fish ~/.config/fish/completions/gate.fish
```

```powershell
Add-Content $PROFILE '. /tmp/gate-assets/gate.ps1'
```

## Using it

Wrap any command — complete output goes to a log, one line on screen:

```console
$ gate bun test
gate: ok  bun test  1.7s  /var/tmp/gate/bun-test-563617115.log
```

With no command, `gate` reads the project and runs detected gates. When every
gate passes, that is one line too (`gate: ok  9 gates  4.2s  logs /var/tmp/gate`);
`--ndjson` or `gate record --json` lists each gate and its log. A failing run
names every gate. A gate turbo, `go test`, or make served from cache is labelled
`(cached)` or `(N/M cached)` on its own line. `--force-cache` re-runs it for real.

Browser e2e suites are skipped unless you pass `--e2e` or `gate run <name>`. A
passing run over 30s prints one line naming the slowest gates.

`gate --list` shows what it picked. `gate run test` runs that gate and any it `needs`.
`gate quick` is format, lint and typecheck after an edit (files changed vs
HEAD; `--all` for the whole project).
`gate --failed` re-runs only the gates that failed last time, including after the edit that fixes them.
`gate doctor` reports what is cheap to fix here; `gate fix` applies the
mechanical ones. `gate record` prints the last result for this tree.

The whole run is capped at 24G (swap 0) via `systemd-run --user --scope` when
that exists; `--mem SIZE` or `.gate.toml` `[limits] memory` changes it,
`--mem 0` turns it off. An OOM is `killed: memory cap <SIZE>`.

## Environment

| Variable | What |
| --- | --- |
| `TMPDIR` | Default logs go under `$TMPDIR/gate/` (`/var/tmp/gate/` if unset; `gate-<uid>` when another user owns `gate`). On Windows, `TMP`/`TEMP`. |
| `GATE_TMPDIR` | Parent of each run's private `TMPDIR`/`GOTMPDIR` (default `/var/tmp`), removed with the run; the path is stable per project, so the Go test cache holds. `GOCACHE` stays shared, so Go builds stay warm. |
| `XDG_CONFIG_HOME` | User config: `$XDG_CONFIG_HOME/gate/config.toml`, else `~/.config/gate/config.toml`. |
| `XDG_STATE_HOME` | Result records: `$XDG_STATE_HOME/gate/results/`, else `~/.local/state/gate/results/`. |
