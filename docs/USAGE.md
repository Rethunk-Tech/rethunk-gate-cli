# Usage

`gate --help` lists every flag. This file is what help cannot carry: where
gates come from, `.gate.toml`, layering, and exit codes.

## `-C <path>`

Git's own semantics: leading only, repeats accumulating and read relative to
the last, an absolute path resetting, `-C ""` a no-op, glued `-C<path>`
refused.

```bash
for d in ~/src/*/; do gate -C "$d" --quiet || echo "FAIL $d"; done
```

`-q` is `--quiet`: a pass prints nothing, a failure still narrates. There is
no `-v` / `--verbose`; `--profile` and the failure log are the extra detail.

Missing directory argument: 129. Unenterable: 128. A relative `--log` resolves
against it. Detected gates run at the project root; a command you name runs in
the `-C` directory.

## Bare `gate`

A stored result that is still fresh skips the run: same HEAD and working-tree
status hash as now, not partial, exit 0, same root, younger than 10 minutes,
and the stored run was not `--e2e`. It prints
`gate: ok (unchanged since <HH:MM:SS>)` and exits 0 without starting anything.
`--force` always runs, and gives each gate `GATE_FORCE=1` so a gate with its own skip runs too. It also sets `TURBO_FORCE=true` ([turbo](https://turborepo.dev/docs/reference/system-environment-variables)) and `NX_SKIP_NX_CACHE=true` ([Nx](https://nx.dev/docs/reference/environment-variables)) so a turbo or Nx task re-runs instead of replaying, and appends `-count=1` to `GOFLAGS` even under `go-test-cache = true`. `gate run <names>` skips the same way when the stored
pass covers it: a record of exactly those gates, or a full pass that holds
each of them as `ok`. Any other flag or gate selection that differs from the
stored run also runs. Isolation is part of that: a pre-push hook turns `--isolate` on
by itself, so it reuses only a pass that was isolated too. `rgit land` gates
with `--isolate` in a repo that has a pre-push hook, which is what lets the
push's hook run return at once instead of running everything a second time.

The stored run also keys on what it ran with. A change to any of these runs
the gates:

- the version of each toolchain a detected gate invokes (`go`, `bun`/`bunx`,
  `node`/`npm`/`npx`/`pnpm`/`yarn`, `cargo`/`rustc`, `uv`, `python`) and of
  the toolchain each manifest in the root names, so a gate behind `make` or
  `sh -c` is covered
- the path, size and modification time of the file each gate's program
  resolves to, or its path and content when it is inside the root
- the content of the `.env*` files, `go.work` and `go.work.sum` in the root,
  in each gate's directory, and anywhere beneath the root that git ignores
  (the tree hash misses those)
- these environment variables: `GOFLAGS`, `GOWORK`, `GOENV`, `MAKEFLAGS`,
  `CGO_ENABLED`, `GOOS`, `GOARCH`, `GOEXPERIMENT`, `GOTOOLCHAIN`, `NODE_ENV`,
  `NODE_OPTIONS`, `RUSTFLAGS`, `CC`, `CXX`, `CARGO_*`, plus any `env` a gate
  declares in `.gate.toml`
- the limit each gate runs under (`--timeout`, a `.gate.toml` `timeout`, or
  `off`)

A clean tree also takes the pass of another worktree of the same repository:
a full, clean, exit-0 run of this HEAD younger than 10 minutes, of the same
gates, whose keys above match this root's once the root's own path is taken
out of them. That pass becomes this root's record (so `gate record` is fresh)
and the run prints `gate: reused the pass from <other root> for <short sha>`.

Each repository keeps its newest such pass per project under
`$XDG_STATE_HOME/gate/repos/`, keyed by the common git dir and the project's
path in the worktree, so it outlives a removed worktree. This is what lets
`rgit land --branch`, which gates the branch worktree and then fast-forwards
main to that commit, skip gating main again.

`--list` shows the decision (a gate's `requires` probe included) and runs nothing. `--json` is the same listing for
a program: `"schema": 1`, then each gate's `name`, resolved `argv`, `display`,
`source`, `shadows`, `group`; plus `root`, `config`, `notes`, `warnings`. Gates
sharing a `group` run serially; groups run concurrently (`--jobs`,
`--fail-fast`: [serial](#serial)). `--json` is global:
`gate doctor --json` is the same document as `gate --json doctor`.

A bare `--list` or `--json` also says when a bare run would answer from a
stored pass instead of running: `--list` prints `a bare run would reuse the
pass from <root>`, and `--json` adds a top-level
`"reuse": {"head": "<sha>", "from": "<root whose pass it reuses>"}`, absent
otherwise. It is the decision the run makes, read without writing anything.

`--json` also reports the [memory cap](#memory-cap) a run started now would sit
under: `"memory": {"cap": N, "used": N, "headroom": N}`, in bytes. `cap` is the
scope gate would open, with `used` 0, or else the tightest enclosing
`memory.max`, with `used` its `memory.current`. Absent when no cap would apply.

A scalar with nothing to say is omitted (a wrapped command has no `root` /
`name` / `source`; `workspace` only when it differs from `root`). Collections
are always `[]`, never `null`.

### Browser e2e is opt-in

A bare `gate` leaves e2e gates out and says so. `gate --e2e` runs them;
`gate run <name>` runs one. CI still runs them.

E2e when the name has an `e2e` segment, the command runs `playwright test`, or
it runs a package script / turbo task that is e2e by either test.
`gates.<name>.e2e` overrules. `--list` still names them (`e2e, skipped by
default`); `--json` marks `"e2e": true, "skipped": true` and drops `skipped`
under `--e2e`. A project whose every gate is e2e refuses a bare run.

The convention `fuzz` gate is opt-in the same way: a bare local `gate` skips it
(`fuzz, skipped by default`, `"fuzz": true, "skipped": true`), `gate --fuzz` or `GATE_FUZZ=1`
runs it under the fuzz budget, and a git pre-push hook and CI run it without
asking. `gate run fuzz` runs it too. A pass with fuzz and one without are
different gate sets, so neither stands in for the other.

`--json` with `doctor`, `fix`, `record`, or `limits` names that report instead.

### `--failed`

`gate --failed` still detects, then runs (printing `gate: also running <needs>` for the needs it pulls in) only the gates whose last result
record for this root had status `fail`, `timeout`, `error`, `cancelled`, `interrupted`, or
`not-found`, plus those
skipped because a `needs` gate did not pass or an earlier gate failed (a serial
group or fail-fast). A record of another tree (an edit since the failed run)
still names them, and they all run; stderr says so. A missing record,
no such gates, or none of them in this run (`quick`): the reason on stderr, exit 129. The re-run is a subset, so
the record it writes is `partial`. Not combined with `gate run` or a named
command.

### `--skip NAME`

`gate --skip vuln --skip workflows` runs the bare set minus those gates, so
the list does not go stale when detection adds a gate. A name no gate has, or
a kept gate that `needs` a skipped one, exits 129. The pass is `partial`, so
it never stands in for a full one; `--list` and `--json` show each as a skipped row (`skipped_by` is `--skip`, `group` -1) and a note says what was
skipped. Not combined with `gate run`, `quick`, `--failed` or a named command.

A gate command that exits **77** (automake / TAP SKIP) is the same kind of
hole: that gate is recorded `skipped`, the pass is `partial`, and the run
exits 0. A later bare `gate` does not reuse it.

### Usage errors

Flag errors use the two-dash spelling and name what was meant (`--lst`: did
you mean `--list`; `--dry-run`, `--only`). `-C` must lead the arguments, and a
flag after a verb gets the move-it-before remedy only when gate defines it.
`--isolate` with `--no-isolate`, and `--stream` with `--no-stream`, are
refused. `gate help`, `gate version` and `gate list` alone exit 129 naming
the flag (`gate -- help` runs the program). An empty command exits 129.
`gate --json --version` prints `schema`, `version`, `go`, `os_arch` and the
`defaults` the text form's second line names.

### `--trust`

A bare `gate` or `gate run` installs dependencies, which runs their lifecycle
scripts. So when the repo has no `.gate.toml` and its `origin` is outside the
trusted orgs, gate runs nothing and exits 129 with a one-line message naming
`--trust`; `--trust` restores the normal run for that invocation. A repo with
no `origin` is trusted. The origin host must be exactly `github.com`,
`dev.azure.com` or `ssh.dev.azure.com`; the org is the first path segment
(Azure DevOps: the namespace). Default orgs: Rethunk-Tech, Rethunk-AI,
Albino-Geek-Services, Citadel-Inc, PeleOs-LLC, AlbinoGeek, LethalModding,
Totative. Replace the list in `~/.config/gate/config.toml`:
`trusted-orgs = ["my-org"]`. A wrapped command, `--list` and `--json` are not
gated.

### Frozen install

A bare `gate` or `gate run` first runs the workspace lockfile's frozen install
once (and one per [CI subdirectory package](#packages-ci-runs-in-a-subdirectory)):
`bun install --frozen-lockfile`, `yarn install --frozen-lockfile` (`--immutable` on Yarn berry), `npm ci`, or
`pnpm install --frozen-lockfile`. A `uv.lock` (walked separately so it cannot
hide a Node lockfile) runs `uv sync --locked` in its directory; both run when
both exist. Prints `gate: install: <command> (in <workspace>)` on stderr. A
failed install is the run's verdict; no gate runs. A wrapped command, `--list`
and `--json` never install.

An install is bounded like a gate: it runs under `--timeout` in its own
process group, so a stop reaches the postinstall scripts it started, and a
stalled install is killed at the limit and reports 124 rather than hanging.

`GATE_NO_INSTALL=1` skips it (every on/off `GATE_*` switch reads empty, `0` and
`false` as unset, and anything else as on), printing
`gate: installs skipped (GATE_NO_INSTALL)` once, so a caller that installed
this checkout earlier in the same session does not pay for the sync on every
later pass. It is the caller's statement, never gate's: gate does not set it
for its children, and a skipped install is not in the fingerprint, so a pass
run with it can stand in for one without.

### `--ndjson`

`--json` is what *would* run. `--ndjson` writes one JSON line per gate as it
finishes, **arrival order**. Text on stderr stays declaration order. Each line
has no `schema` of its own. Its fields match a result record's `gates`
entries except for the current-run `summary`.

`status` is a word, never a code: `ok`, `fail`, `timeout`, `interrupted`,
`cancelled`, `not-found`, `error`, `skipped`. A command exiting 124 is not a timeout.
`code` and `ms` are absent for a gate that was skipped; a `not-found` gate
carries code 127 and `ms` 0. `reason` is skip/timeout
detail; `error` is gate's own failure beside the command's verdict. `cache` is
`"cached"` or `"N/M cached"`, absent when unrecognised. `dir` and `timeout`
are the listing's configured values (`off` for `0`), omitted where the listing
omits them.
On a non-passing line `summary` is the captured tail, omitted when empty:
at most `--tail` lines (default 40), each capped at 8192 bytes. `log` names
the complete log. For failure attribution ignore `allowed: true`, `cancelled`
and `skipped`; if no relevant line was emitted, use the current stderr (an
install may fail before any gate runs).

stdout is the stream alone (`--quiet`). Cannot combine with `--json` or
`--list`. Exit status is unchanged.

```bash
for d in ~/src/*/; do gate -C "$d" --ndjson; done | jq -r 'select(.status != "ok") | "\(.name) \(.status) \(.log)"'
```

### Live output: `--stream` / `--no-stream`

Each line a gate writes is printed to stdout as it arrives, prefixed
`[<gate name>]`, so concurrent gates interleave line by line. Logs are
unchanged and the end-of-run summary still prints, without re-quoting the
failure tail. A line over 8 KiB is emitted in prefixed chunks.

On by default when `CI` is set and not `false`/`0`, or `GITHUB_ACTIONS=true`.
`--stream` forces it on; `--no-stream` forces it off. Off under `--json` and
`--ndjson`, whatever else is set.

### GitHub Actions annotations

When `GITHUB_ACTIONS=true`, each gate that does not pass prints one
workflow command, built only from that gate's metadata -- never by reading
the child's output:

```text
::error title=gate <name>::<status> <exit/timeout> log: <path>
```

`<status>` is `fail`, `timeout`, `error`, `not-found` or `interrupted` (a gate
fail-fast cancelled prints none); the next field is the exit status, or
`124` for a timeout. Off outside GitHub Actions and under `--json` /
`--ndjson`.

When `GITHUB_STEP_SUMMARY` names a file (any shape of run, `--ndjson`
included), gate appends a markdown table of every gate (name, status, time,
cache label) and a `Slowest:` line, built from the same metadata. A write
that fails is noted on stderr and never changes the exit status.

### Load wait

Before the first gate, while more than half the CPUs are busy (not idle or in
I/O wait, sampled from `/proc/stat` over 100ms), gate waits (polled each second,
at most 2m per run). It prints
`gate: waiting for load (L > MAX, up to BOUND)` once as the wait starts (not
under `--quiet`), and afterwards one
`gate: waited T for load (L > MAX)` line to stderr, `L` the busy CPUs when it began.
When the bound runs out the run goes ahead and the line ends `, running anyway`.
Top-level `max-load = 32` and `max-load-wait = "30m"` (in
`~/.config/gate/config.toml`, or `.gate.toml`) set the ceiling (in busy
CPUs) and the bound; `GATE_MAX_LOAD=<load>` and `GATE_MAX_LOAD_WAIT=<duration>` beat
both. `--no-load-wait` or `GATE_NO_LOAD_WAIT=1` skips it. Linux only: no `/proc/stat`, no wait.

### Isolation: `--isolate`

A push that passes locally and fails in CI is usually the machine, not the
code: tests that read the global git identity, a signing file, `~/.cache`, or
an `XDG` directory see a developer's setup here and a bare runner there.
`--isolate` runs every gate with a throwaway `HOME` (a fresh temp directory,
removed after the gate), `GIT_CONFIG_GLOBAL=/dev/null`, `GIT_CONFIG_NOSYSTEM=1`,
and the `XDG_CONFIG_HOME` / `XDG_CACHE_HOME` / `XDG_DATA_HOME` /
`XDG_STATE_HOME` variables unset.

It is on by itself inside a git pre-push hook. There is no hook-name variable
to read: git exports the same `GIT_*` variables to every hook, and lefthook
exports none, so gate walks its process ancestry and recognises the hook by the
`git push` or `lefthook run pre-push` above it. `--no-isolate` overrides that,
and `--isolate` asks for it anywhere else. Ordinary runs are untouched, which is
the point: an always-isolated gate is always cold.

The toolchain caches stay, resolved from the real `HOME` before it is swapped
and passed explicitly: `GOPATH`, `GOMODCACHE`, `GOCACHE`, `npm_config_cache`,
`PNPM_CONFIG_STORE_DIR`, `BUN_INSTALL_CACHE_DIR`, `UV_CACHE_DIR`, `GOLANGCI_LINT_CACHE`, `PLAYWRIGHT_BROWSERS_PATH`,
`COREPACK_HOME`. `PATH` is passed through. So an isolated run is what CI would see, at local speed.

```toml
[gates.sign]
run = "codesign ..."
isolate = false
```

`isolate = false` is a gate's own opt-out, for one that genuinely needs this
machine. Absent, the run's answer stands; `--isolate` does not override it.

### Budget and `--profile`

`--profile` prints wall vs summed gate time, then slowest first. Output only.
Gates that never ran are omitted. Refused beside `--list`, `--json`, `doctor`,
`fix`, or `record`.

A pass over budget still exits 0 and names the three slowest. Default 30s, or
2m when an e2e gate ran. `--budget D` or top-level `budget = "15s"` replaces
it (flag wins); `0` silences it. A named command has no budget. Time spent waiting for load before the first gate is not counted; the line says `(waited Ns for load)` and the record keeps `load_wait_ms`.

Top-level `budget-fail = true` makes a pass over budget fail (exit 1, recorded
as failed), unless other work used the machine: the busy time in `/proc/stat`
over the run, less the processor time of gate and the children it waited for,
divided by the wall time after the load wait. An eighth of the CPUs or more, at
least one core (4 of 32), excuses it: the run warns as usual, says why, and
exits 0. So does a run where those numbers cannot be read, as off Linux. Work a
check hands to a daemon or container that outlives it counts as other work. A `--force` run is never failed for the budget: it warns as usual, exits 0 and reads no processor time.

### Cache awareness

A 0 can mean ran or cached. `gate` labels from the log; it never changes the
exit status.

| Tool | Marker |
| --- | --- |
| turbo | `Cached:  N cached, M total` (every run) |
| `go test` | `(cached)` on a package `ok`/`FAIL` line |
| GNU make | `'<target>' is up to date.` on **every** line the gate printed |

`(cached)` is all units cached; `(N/M cached)` is some. Unrecognised output is
silent — this cannot tell "fresh" from "unknown marker".

`--force-cache`: `TURBO_FORCE=1`, `GOFLAGS=-count=1`, `MAKEFLAGS` including
`-B`; `-count=1` on `go test`; `-B` on a Makefile target. A `run` string is
not parsed; the env vars reach a nested tool.

Without the flag every gate still gets `-count=1` appended to `GOFLAGS` (the value `go env GOFLAGS` reports when the environment has none),
unless that value already names a `-count`: gate's pass record skips an
unchanged tree, and Go's test-result cache costs more on a miss (hashing every
file a test opened) than it saves. Top-level `go-test-cache = true` in
`.gate.toml` turns that off for the repo: `GOFLAGS` is left as found.

### What it looks at, in order

1. **Makefile** targets
2. **turbo.json** (or `turbo.jsonc`; comments and trailing commas allowed) tasks (inside a workspace member, only that package's tasks)
3. **package.json** scripts
4. **Conventions** for remaining roles: `go build` (dropped when `go test`
   compiles every package: each has tests or is a dependency of a tested one,
   read from the module's own import clauses; kept wherever that reading
   could differ from the toolchain's: a `go.work`, vendored dependencies, a
   local `replace`, `-tags` or `-mod` in `GOFLAGS`) / `go test` /
   `golangci-lint run --allow-parallel-runners` / `govulncheck` (each as
   `go tool <name>` where go.mod has a `tool` directive for it, behind a
   `tools` gate that builds them once, in preference to a copy on PATH); `cargo build`
   / `test` / `clippy` / `audit`, plus `cargo fmt --check` as `format`; `dotnet build <sln-or-proj> -c Release`,
   `dotnet format <sln-or-proj> --verify-no-changes`, and, with a test
   project, `dotnet test … -c Release --no-build` (`--solution` or
   `--project` when `global.json` selects Microsoft.Testing.Platform) where a
   `*.sln`/`*.slnx` is at the root or exactly one `*.csproj`/`*.fsproj` is at
   the root or one directory down (absent `dotnet` is a note); `uv run pytest`
   / `ruff` (with `ruff format --check` as `format` where ruff is declared) / `pyrefly` plus `uv audit` where `uv.lock` exists and `uv run deptry .` as `deptry` where `pyproject.toml` names deptry (pytest only if
   a manifest names it or `tests/`, `test/`, `conftest.py`, or `pytest.ini`
   exists); `biome` / `tsc --noEmit` where `tsconfig.json` exists
   (`tsc -b --noEmit` when it names project references — without `-b` a
   solution-style file exits 0 having checked nothing); `actionlint` (an executable `scripts/actionlint` before PATH's), then every `uses:` against the repo's allowed-actions settings and
   verified-creator rule (the `workflows` gate; needs `gh` auth, and warns and
   skips when offline; answers are cached per UTC day, also under `--isolate` and the pre-push
   hook, and `GATE_ACTIONS_REFRESH=1` discards this repository's; a repo that requires SHA pins fails any ref that is not a full
   commit SHA); a bun workspace's `vuln` gate (`audit-bun`, else
   `bun audit`); a Go module's `fuzz` gate (each `Fuzz*` target in the module for
   `GATE_FUZZTIME`, default `2s`, with `-fuzzminimizetime=0`; a package's targets run
   one after another in one worker so they share its build, four packages at a time, each with a `-parallel` that keeps
   the workers at half the CPUs, or at `--jobs` where that is lower; a local run skips
   the gate, listed as skipped like e2e, unless `gate --fuzz` or `GATE_FUZZ=1` asks,
   and a pre-push hook and CI always run it; locally only the targets that fit
   `GATE_FUZZ_BUDGET` / `fuzz-budget` (default `5s`, `0` = all) run, least recently
   fuzzed first, judged by the projected finish of the busiest of the four lanes,
   and CI runs all; the record fingerprint takes the whole target list, not the
   rotating subset, so a fresh pass still stands in on an unchanged tree; none declared: no gate; a crasher
   fails the gate and `go test` prints its `testdata/fuzz/<Target>/<hash>` path; with no `--timeout` or `timeout` key the gate's limit is the busiest of four lanes, each package costing 60s + its targets x fuzztime, at least 1m, counting the targets that run);
   `markdownlint-cli2` where a `.markdownlint-cli2.*` config exists and no
   package script already runs it (bare when the config sets `globs`, else over
   `**/*.md`); `shellcheck` over the project's `.sh` files; `canon verify .`
   when `canon` is on PATH (absent: see [The canon gate](#the-canon-gate)); `gitleaks git --redact --no-banner
   --log-level warn` where `.gitleaks.toml` exists and `gitleaks` is on PATH
   (absent: silent; scans only the commits since the head of the last record
   that passed it; when there is none, that head is no longer an ancestor of
   HEAD, or `.gitleaks.toml` or the gitleaks version changed, only the commits
   beyond the upstream (else the origin default branch), and the whole history
   when there is no such base or `CI` is set (a new gate build or `--force` keeps the range)). Absent actionlint / shellcheck
   / clippy / cargo-audit is a note naming the install, never a lesser gate.

No Rust typecheck gate: `cargo build` already type-checks.

Roles: `build`, `format`, `typecheck`, `lint`, `deptry`, `knip`, `workflows`, `markdown`, `shell`,
`canon`, `gitleaks`, `test`, `fuzz`, `vuln`. Aggregates `ci`, `check`, `verify`, `validate` (that
precedence) are not roles. `all` is a build target, never an aggregate.

- **Declined** if any aggregated role was claimed (`build`, `typecheck`,
  `lint`, `test`, `vuln`).
- **Run**, appended, if none were.

A note says which. `deptry`, `knip`, `workflows`, `markdown`, `shell`, `canon`, `gitleaks`, `fuzz` are not aggregated.

### Leaving a directory out

```toml
[detect]
exclude = ["python-app-broken", ".github/test-fixtures/*-unformatted"]
```

`path.Match` against the gate's directory name and its last segment. User +
project entries join. Directory-named gates, and the `canon`, `gitleaks` and
`deptry` convention gates; turn other roles off by configuring them. `--list`
notes each, naming the file the matching entry came from (`.gate.toml`, or the
user file's path); its frozen install is skipped. Empty or unreadable patterns
are refused. `exclude = ["canon"]` turns the `canon` gate off.

### CI coverage warnings

`--list`, `--json`, and the start of a run warn, never fail, when a workflow
`run:` step (or an `.azuredevops/pipelines` `script:` / `bash:` step), or a
`run-*` input of the shared `Rethunk-Tech/gh-actions`
`setup-go`, `setup-python`, `setup-rust` or `setup-bun` action (one set to
anything but `"false"`, or left at a default that is on), runs a known tool no
gate runs: go test, vet, build, mod tidy and
verify; golangci-lint; govulncheck; gorelease; pytest; ruff; pyrefly; mypy; bun test;
vitest; knip; biome; tsc; cargo test, clippy and audit; dotnet build and test;
vsce; osv-scanner; actionlint; shellcheck; uv audit. Unknown commands, project
scripts and expressions never raise one. A tool counts if it appears in any
gate's command, a make recipe that gate names, or a workspace package script
behind turbo; golangci-lint covers go vet; CI `go test -race` needs a gate
that also passes `-race`. Once per tool, first line. `gate run <name>` omits
them.

### Nested projects

A Go module, Python project or Rust crate one or two levels down is its own
one-gate project. Discovery asks git (so `.gitignore` is honoured); skips
`node_modules`, `vendor`, `testdata`, `.venv`, hidden dirs. Nested Python
under Python, or crate under crate, is a workspace member. JavaScript still
needs CI to name it.

Sharing a directory with a `package.json` that declares build, lint or test:
package scripts win those roles; the other toolchain runs as one gate named
for it (`go`) when CI runs that toolchain. `//go:embed` makes that gate follow
the build, serially. A Makefile wrapper wins without a second gate.

A root gate that `cd`s into a Go module does not hide the roles it never
runs there (lint, vuln become a directory-named gate).

`typescript`, `@biomejs/biome`, `knip` in `package.json` are detected before
`node_modules` exists. `tsconfig.<name>.json` beside a reference-free
`tsconfig.json` is typechecked too (`tsconfig.build.json` excepted). `knip` is
its own gate unless a script already runs it. Bun projects with `.test.` files
and no `test` script run `bun test`.

### Packages CI runs in a subdirectory

Detection stops at the nearest manifest. A workflow `working-directory` (or
an `.azuredevops/pipelines` step's `workingDirectory`) that
is a JS package with its own lockfile, or a Go module with its own `go.mod`,
becomes one gate named for that directory, run there: roles only (a
turbo-only package is `turbo run <roles...>`; else `sh -c`, stop on first
failure). Its frozen install runs beside the workspace's.

Not added: no own lockfile (workspace member); a package a root gate already
enters (`cd` / `-C` / `--cwd` in a make recipe or script). A configured gate
that enters it by `run` or `dir` drops only the parts whose tool its command
names, and the whole gate when none is left.
A note names the covering gate. `shell` and `workflows` stay on
the repository. A configured gate of that name overrides it and runs from the
root.

### Scripts CI runs

A push/PR step whose whole command is `<runner> run <script>` at the root,
naming a script no role covers, becomes a gate; so does each extra task a
declined aggregate runs. Multi-line `run`, raw commands, `working-directory`,
and manual/schedule workflows are not read. Neither is a tag-only release workflow (`push` with `tags` and no `branches`, no pull request event).

Serial, CI order, build first. Exception: `go build -o /dev/null ./...` stays concurrent
(it writes nothing a later step can read). Step and job `env` reach the gate
under `.gate.toml`, plus `CI=true`. `${{ }}` values, or a job that starts
services (`services:`, `supabase start`, `docker compose up`, `docker run`),
become a note. Same-name config overrides.

### Nothing runs twice

Each gate is broken into steps (`<runner> run <script>`, root turbo tasks
including `//#name`, through `&&`) and each step runs once:

- **Merged** — same steps, same directory: one gate, more specific name. Gates with another `requires`, another `needs`, or another value for a shared `env` key are different work and stay apart.
- **Instrumented wins** — coverage flags or `-race` drop the plain run.
- **Script file wins** — a one-file script cannot be split; it keeps steps
  its lines run (`detect.ScriptLines`, read never run). Comments do not count;
  a command under a condition does.
- **Split** — a shared step stays in the smaller gate; an empty aggregate
  drops; leftovers run as `sh -c` with tools resolved into
  `node_modules/.bin`. They need every gate that took a step before them
  in the chain, so a reader after `build` waits for the dist `build` writes.

Any shell control but `&&` (`|`, `;`, `||`, redirect, `cd`, `$`) is one step.
Each action is a `note:`. `gate run` names are checked first.

### The shell gate

The `.sh` files `git ls-files --cached --others --exclude-standard` lists,
outside `node_modules`, `.venv` and `vendor`. No repo / no git: walk, also
skipping `target`, `dist`, `build`, `.next`, `.turbo`, and stopping after 5s
with what it found. Relative, sorted. Detection internals:
[AGENTS.md](../AGENTS.md#detection).

Display is `shellcheck (N scripts)`; `--list` `runs` and `--json` `argv` hold
the full command. A declared shellcheck suppresses the convention gate;
`gate run shell` still reaches it. Absent binary: a note, never a lesser
check.

`.shellcheckrc` at the repo root is read. `severity=` is **not** a directive
(shellcheck 0.11 ignores it silently). `disable=` works.

`node_modules/.bin` and `.venv/bin` before `PATH`; resolved path is argv.
Lockfile picks the runner: `bun.lock`/`bun.lockb` → `bun` even beside
`pnpm-lock.yaml`, then yarn, npm, pnpm, else bun.

Two declarations for one role: higher precedence runs, and says so. A
convention losing to a declaration is silent.

### The canon gate

`canon verify .` wherever `canon` is on PATH, in every repository. Absent: a
skip note naming the install (`bun add -g @rethunk/canon`) where the root has a
tracked `canon.toml`, else silent. A declared command that already runs `canon verify`
(Makefile, package script, or `.gate.toml`) suppresses the convention, so
Rethunk-Tech/canon does not run the check twice. `[detect] exclude =
["canon"]` turns it off. `canon verify` exits non-zero on ERROR only; WARN
lines print but pass.

### `gate run`

`gate run lint test` runs those two. One unknown name fails the whole run
without running anything (`gate -- nosuch` for a program by that name); the
refusal names the closest gate (edit distance 2 or less) or lists the names,
and says names are space-separated when the argument held a comma.
Unmet `needs` of the named gates are pulled in too, transitively, in
dependency order, and printed (`gate: also running tools`).

### `gate quick`

The fast check after an edit: format (write mode where the formatter has
one), then lint, typecheck, shell, workflows and markdown. Test, build, knip,
vuln and e2e stay out. Same one-line verdict and log as a normal run. They run
in that order; a derived format gate sits directly before lint.

Changed files vs HEAD (staged, unstaged, untracked) are passed to tools that
take paths: biome, ruff, gofmt, and golangci-lint (`--new-from-rev=HEAD`).
Shellcheck gets the changed scripts, markdownlint the changed `.md` files, and
`dotnet format` `--include` with the changed sources. tsc and go vet stay
whole-project, and actionlint runs whole. `gate quick --all` drops the scoping.
No changed files matching a tool skips that gate: tsc needs a TS, JS or JSON
file, workflows a file under `.github/workflows`, dotnet format a .NET source,
project or `.editorconfig` file. A gate that runs a tool through a package
script, a turbo task, or a single-command Makefile target is scoped as that tool. When git cannot list
the changes (not a repository, a `safe.directory` refusal), quick prints why on
stderr and runs the gates over the whole project. Changes inside initialised
submodules count too, named from the project root.

Like a bare run, it takes the [repository lock](#concurrent-runs) first, so it
waits for a bare or role gate running in any worktree of the same repo (one
`waited Ns for another gate` line). `--no-lock` skips the wait; `[lock] scope
= "worktree"` limits it to this worktree.

Detection is the project's usual set. `.gate.toml` may name a different list:

```toml
[quick]
gates = ["format", "lint", "typecheck"]
```

A program named like one of gate's own words (`doctor`, `run`, `fix`, `record`,
`limits`, `quick`, `completion`, `man`, the hidden `actions-allowed` and the hidden `isolate-env`) is run as
`gate -- <word>`, for example `gate -- quick`.

`gate completion bash|zsh|fish|pwsh` prints a completion script. After `run`,
`record` and `--skip` it offers the project's gate names (one `gate --json` per
TAB); after any other first word it completes the wrapped command; `-C`
completes directories, and the value flags (`--timeout`, `--mem`, `--budget`,
`--tail`, `-j`) offer nothing.

`gate actions-allowed --help` prints its usage. `gate actions-allowed --json` takes no linter: it prints a JSON array with one
object per `uses:` the repository's allowed-actions settings refuse or cannot
judge (`ref`, `file`, `line`, `level` `fail` or `warn`, `reason`), and exits 1
when any is `fail`. An unreadable setting prints `[]` and a note on stderr.

`gate isolate-env` prints one JSON object, variable to path: the toolchain
caches `--isolate` keeps visible under its fresh HOME, resolved from the
caller's environment. A sandbox that runs gate binds these paths writable
instead of keeping its own list.

## Configuration

Needed only for a check detection cannot infer, or an order it cannot see.

```toml
[gates.e2e]
run = "bun run e2e"

[gates.build]
serial = true
timeout = "5m"

[gates.test]
serial = true

[gates.docs]
run = "mdbook build"
dir = "docs"
allow-failure = true

[gates.docs.env]
MDBOOK_VERSION = "0.4"
```

Gate keys: `run`, `serial`, `needs`, `timeout`, `dir`, `env`, `allow-failure`, `e2e`, `ci`, `isolate`, `requires`.
Outside: `budget`, `budget-fail` ([Budget](#budget-and---profile)), `fuzz-budget`, `jobs`, `fail-fast`, `go-test-cache` (bool, default false; true leaves `GOFLAGS` alone so Go's test cache stays on, see [`--force-cache`](#cache-awareness)), `trusted-orgs` ([`--trust`](#--trust)), `max-load`, `max-load-wait` ([Load wait](#load-wait)), `[detect] exclude`, `[lock] scope` ([`Concurrent runs`](#concurrent-runs)), `[limits] memory` ([Memory cap](#memory-cap)), `[quick] gates` ([`gate quick`](#gate-quick)), `[install] pre` (a shell command run in the project root before the frozen install, as an install step: a failure is `FAIL install: sh -c ...`; skipped with the install by `GATE_NO_INSTALL`; a checkout that needs setup its install reads, such as sibling `link:` dependencies).

`run` is a shell string (`sh` / `cmd`). It runs under `sh -c` without `-e`, so in a multi-line `run` only the last command's status counts: guard earlier lines with `|| exit 1`, or start the string with `set -e`.
`timeout` is the same grammar as `--timeout` (`5m`, `90s`, `1m30s`, `0`).
`jobs` is an integer >= 1 (no cap when absent, unless the 1-minute loadavg
exceeds nproc, then nproc/2). `fail-fast` is a bool
(default off). Unknown keys, bad durations,
and a bad `jobs` refuse the file.

`ci = false` marks a gate that runs only outside CI. A bare run in CI (`CI`
set and not `false`/`0`, or `GITHUB_ACTIONS=true`) leaves it out of the gate
set and prints `gate: N gate(s) skipped in CI (ci = false in .gate.toml)`;
`gate run <name>` still runs it there. `--list` marks it
`ci = false, skipped in CI`, and `--json` `"local_only": true` (with
`"skipped": true` in CI). A project whose every gate is `ci = false` refuses a
bare run in CI; one left with only opt-in e2e or fuzz gates and `ci = false`
gates refuses it too, naming `ci = false` beside e2e and fuzz.

`dir` is relative to the project root; missing directory refuses the run.
`env` merges per variable, literal, no `$VAR` expansion, after the inherited
environment. `GATE_ACTIVE_ROOTS` is reserved.

`allow-failure`: aggregate ignores that gate (first non-allowed failure wins;
all-allowed exits 0); text still prints `FAIL (allowed)`; NDJSON keeps the
real `status` plus `"allowed": true`; log trailer unchanged; serial groups
continue; interrupted/skipped and log-write failures are not excusable.

`requires` is a probe: a shell string like `run`, run before the gate in the
gate's `dir`, `env` and `timeout`. When it exits non-zero the gate's command
does not run: the gate is `skipped`, stderr says
``gate: SKIP  <gate>  <command>  (not run: requires `<probe>` exited N)``, the run does
not fail, a serial group runs on past it, and the record is partial, so it
never stands in for a full pass. A gate that `needs` it is skipped too. The
probe's output is dropped and the skipped gate writes no log. The probe is
part of the gate's fingerprint. An empty `requires` refuses the file.

```toml
[gates.db]
run = "supabase test db"
requires = "supabase status"
```

Adds and overrides, never replaces. A config `run` filling a role left empty
for want of a tool clears that missing-tool note.

### `inert`

```toml
inert = ["docs/**", "**/*.md"]     # every gate

[gates.lint]
inert = ["docs/**"]                # replaces the top-level list for this gate

[gates.test]
inert = []                         # never reused
```

A bare run answers a gate from a stored pass of an ancestor commit when every
path changed since is inert for that gate. Each full pass is kept under its
tree id; the base is the nearest first-parent ancestor of `HEAD` (within 200
commits) that has one. Changed paths are the base tree against `HEAD`'s, the
uncommitted tracked changes, and untracked files git does not ignore, so a
rename lists both paths. Globs are repo-relative, `/`-separated; `**` stands
for any number of directories.

A gate is reused only when it passed at the base, its own run there was under 24
hours ago (the time of the run that executed it, never refreshed by reuse), and
nothing changed is outside its list. Nothing is reused when `.gate.toml` changed
or the fingerprint (environment, tool versions, gate commands) differs from the
base pass's. Every other gate runs, and `needs` is satisfied by a reused gate.
There is no default list. A table without `run` sets `inert` on a detected gate.

The convention gates (`gitleaks`, `markdown`, `canon`, `workflows`) ignore the
top-level list and take only their own: gitleaks scans from the head of its last
pass, so reusing it over a newer head would leave commits unscanned.

A run whose only uncommitted changes (tracked edits and untracked files, the
set above) are inert for every non-convention gate is recorded `dirty: false`
with the status of the clean tree, so the record stands for `HEAD` as committed
and matches again once those files are removed or committed. One path outside
any such gate's list keeps `dirty: true`, and a borrowed or reused pass is
still refused from a dirty one. Convention gates take no part in this decision:
they have no top-level list and a pass of theirs says nothing about which
files the others read.

A reused gate prints `gate: reused  NAME  (inert since SHA)`, is `ok` in the
record with `reused: true` and its original `ran_at`, and the record's `base`
is the tree it was reused from. `gate --list` shows `inert reuse since SHA` or
`inert not-inert:PATH` under each gate that has a list, and `gate --json record`
has the same in `reuse.gates`. Reasons: `no-base`, `expired`,
`not-inert:PATH`, `config-changed`, `fingerprint`, `failed-at-base`, `no-inert` (the gate has no list).

### `inputs`

```toml
inputs = ["../nomad-hud/packages", "../shell-parse/src"]
```

Folders or files a pass also depends on, relative to the project root; a
top-level key, so it goes above the first table. An entry counts by the path,
mode (file, executable, symlink) and content of its files, never by commit
history, so a checkout and a plain copy of it count the same. In a checkout
those are the tracked and untracked, not ignored files; in a plain folder, the
files its `.gitignore` files do not ignore. `node_modules` and `.git` never
count. A file named directly always counts. Name subfolders where copies and
checkouts differ at the top (a marker file, say).

When an entry changes, no stored pass answers: not a bare or named run's skip,
a pass from another worktree, an inert reuse, `gate record` or `gate doctor`.
Changing the content back counts as unchanged. A missing entry counts as
absent, equal only to absent, so `[install] pre` may create it: a run reads the
entries after its installs and before its first gate. An empty or absolute
entry is an error. Without the key, nothing changes.

### Which file wins

1. Flags
2. `<project root>/.gate.toml`
3. `$XDG_CONFIG_HOME/gate/config.toml` or `~/.config/gate/config.toml`

Merge **per key** (`env` per variable) from the *detected* project root.
`--list` / `--json` name configured `dir`, stable-order `env` keys (not values),
`allow-failure`, `serial`, and `timeout` (`off` for `0`) only where they
differ from the default. Unreadable files are refused; every unknown key
in one report.

## `serial`

Concurrent by default; nothing infers order. `--serial` for the run, or
`serial = true` on gates that need another's *result* (`build` before `test`;
Next `build` and `typecheck` both write `.next`). Cache contention is not a
reason. `--serial` beats the file; `serial = false` turns off a user default
(absent ≠ false). `-j N`, `--jobs N`, `GATE_JOBS`, or top-level `jobs = N` caps how many gates
run at once across groups that would otherwise overlap; serial groups and turbo
edges keep their order. Flag wins, then `GATE_JOBS`, then the file. N>=1; a
bad value is exit 129. With none of those, there is no cap unless the
1-minute loadavg exceeds nproc, in which case the cap is nproc/2.

## `needs`

`needs = ["tools"]` makes a gate wait until the named gates have passed. Use it
for an order that is about one gate's *work* feeding another, such as building
a tool binary once so the gates that run it do not each build it at the same
time (measured on a cold cache: 9.8s built first, 20.3s when four start together).
Everything else still runs concurrently.

```toml
[gates.tools]
run = "go tool -n golangci-lint >/dev/null && go tool -n govulncheck >/dev/null"

[gates.lint]
run = "go tool golangci-lint run ./..."
needs = ["tools"]
```

- A needed gate that fails, times out or is skipped skips this gate too, named
  `needs <gate>, which did not pass`; an `allow-failure` gate that fails counts as passed.
- A name must be a configured or detected gate: an unknown name refuses the
  file (exit 129), as does a cycle among configured gates. A nearer file's list
  replaces the further one's.
- A named subset (`gate run lint`) also runs every unmet need, transitively,
  in dependency order, and prints the extra names (`gate: also running tools`).
  An e2e gate a default run skips is still left out; a need this run does not
  carry is ignored.
- Waiting that could never end, because a needed gate sits behind this one in a
  `serial` chain or under `--serial`, refuses the run (exit 129).
- `--list` shows `needs` per gate; `--json` has a `needs` array.

A failure stops its group only. `--fail-fast` or top-level `fail-fast = true`
(flag wins; default off) cancels every still-running gate in every group
on the first non-allowed failure (SIGINT to the group, SIGKILL after the
grace; those gates are `cancelled` and still get a log trailer). The
aggregate is that failure, not Interrupted. `allow-failure` does not trigger
it. Gates that never started are skipped, have no verdict, and do not change
the exit status.

A bare run also cancels the rest, the same way, when a gate that failed in this
root's last record fails again (`gate: NAME failed again; cancelled the rest`).
A gate that passed last time failing cancels nothing.

## `gate doctor`

Read-only; exits 0 either way. `--json` is `"schema": 1` then findings:
`check`, `warn`, `what`, `why`, `fix`, `where` (relative), `path` (absolute),
plus `warnings` (`[]` if none). Text omits `warnings`. `--ndjson` refused.

| Check | Fires when |
| --- | --- |
| `no-ci` | Gates to run and no `.github/workflows` |
| `go-no-govulncheck` | Go module, no vulnerability gate |
| `python-no-audit` | `pyproject.toml`, no gate named `vuln` |
| `rust-no-clippy` | `Cargo.toml`, no `cargo clippy` gate |
| `bun-no-audit` | bun lockfile, no `vuln` gate and no `audit-bun` argv |
| `go-test-no-race` | Go module, no `go test -race` |
| `ci-govulncheck-off` | `setup-go` used, no `run-govulncheck` |
| `ci-python-audit-off` | `setup-python` used, no `run-audit` on that step |
| `ci-clippy-off` | `setup-rust` used, no `run-clippy` |
| `ci-bun-audit-off` | `setup-bun` used, no `run-audit` on that step |
| `ci-no-final-gate` | Matrix checks, no aggregating job |
| `corepack-with-setup-bun` | `corepack enable` beside `setup-bun` |
| `npx-in-bun-workspace` | `npx` with a `bun.lock` |
| `dependabot-npm-in-bun` | Dependabot `npm` entry over a directory whose only lockfile is bun's |
| `actions-floating-ref` | Shared action pinned to `main` |
| `actions-stale-ref` | Shared action behind the known tag |
| `superseded-tooling` | eslint, mypy or black |
| `missing-gate-*` | No test or typecheck gate |
| `next-build-typecheck-race` | Next build and typecheck concurrent |
| `result-not-fresh` | A stored result exists and is not fresh. Missing stays quiet |

Judgements are repository-wide (a release workflow omitting `run-govulncheck`
while CI enables it is not a gap). `gate --fix` as a flag is refused.

The two `actions-*-ref` checks read every `uses:` the workflows gate reads:
block steps, one-line flow mappings (`- {uses: …}`), and the local composite
actions a workflow calls, each reported against its own file. Text inside a
block scalar is not a step.

## `gate fix`

Doctor stays read-only. `fix` applies findings that can prove a post-state
from `path` + `fix`. `--dry-run` writes nothing. `--json` is `"schema": 1`
then findings, each with `outcome` (`applied`, `skipped`, `dry-run`) and
`reason` when skipped. `--ndjson` refused. Exit 0 if nothing to apply or every
finding was applied/skipped; a failed write is a failure.

| Check | Apply |
| --- | --- |
| `next-build-typecheck-race` | `serial = true` on `gates.build` and `gates.typecheck` |
| `ci-govulncheck-off` | `run-govulncheck: "true"` on the named setup-go step |
| `ci-python-audit-off` | `run-audit: "true"` on the named setup-python step |
| `ci-clippy-off` | `run-clippy: "true"` on the named setup-rust step |
| `ci-bun-audit-off` | `run-audit: "true"` on the named setup-bun step |
| `corepack-with-setup-bun` | drop the `corepack enable` step |
| `npx-in-bun-workspace` | `npx` → `bunx` in the named workflow or `package.json` |
| `dependabot-npm-in-bun` | `package-ecosystem: bun` on each flagged entry in `.github/dependabot.yml` |
| `actions-floating-ref` / `actions-stale-ref` | pin named shared-action refs to doctor's tag |
| `go-no-govulncheck` | skip — `go install` is machine-wide |
| `bun-no-audit` | append `[gates.vuln]` running the audit-bun script to `.gate.toml`; skip when a `vuln` gate there runs a different command |
| `python-no-audit` / `rust-no-clippy` | skip — the remedy is not a one-line repo edit |
| `go-test-no-race` | skip — Fix names a test target or a workflow step |
| `no-ci` | skip — a workflow needs a template choice |
| `missing-gate-*` | skip — adding a script is ambiguous |
| `ci-no-final-gate` | skip — an aggregating job is a design |
| `superseded-tooling` | skip — Fix and Path do not uniquely name a file move |
| `result-not-fresh` | skip — running gate is not a repo edit |

The setup-step inputs are added only to block-form steps. A flow-mapping step (`- {uses: ...}`) is read by the checks but left untouched by `fix`, which reports it as not a mechanical edit.

A program named `fix` is `gate -- fix`.

## Failure output

A `FAIL` line ends with the gate's log path. Above the quoted tail, `gate` shows up to 3 earlier lines that head a failure (`(fail)`, `panicked`, `E `, `FAIL`, `--- FAIL`, `error`, `×`), each with its log line number. They are extracts and never change the verdict. A timeout also says how long the command had been quiet and its last line, or that it printed nothing.

## Timeouts

Default one minute per gate. Overrun is **killed, not failed** — exit 124.
Trailer records the timeout. Process group: SIGINT, then SIGKILL after 5 s.
Windows: killed outright. Why SIGINT: [AGENTS.md](../AGENTS.md#interrupts).

```console
gate: TIMEOUT after 1m0s  test  make test  (killed, not failed)
gate: last output 41.2s before the kill: === RUN   TestSlow
gate: raise it for that gate alone: .gate.toml [gates.test] timeout = "2m"
```

With no `timeout` key and no `--timeout`, the limit is the gate's p95 passing duration (last 20 uncached runs, kept beside the result record) times 2, never under 60s, multiplied by 1-minute loadavg/nproc (max 4) when above 1. An `ok` line shows it when it is not 60s.

Gates run with `GORACE=atexit_sleep_ms=0` unless `GORACE` is already set, so a race-built test binary skips its default 1 s sleep at exit.

`--timeout` is every gate; `.gate.toml` `timeout` is one. Absent inherits;
`timeout = "0"` removes the limit. `--timeout 0` disables for the run.

## Memory cap

The whole run sits under one memory ceiling so callers do not wrap `gate` in
`systemd-run --user --scope -p MemoryMax=24G`. Default 24G, swap 0.
`.gate.toml` `[limits] memory = "16G"` is the repo; `--mem SIZE` is the run
(flag wins); a wrapped `gate -- CMD` takes the `[limits] memory` of the project root above the directory too. `--mem 0` and `memory = "0"` disable it.

On Linux with a user systemd, gate re-execs itself once, before the lock and
any install, as

`systemd-run --user --scope -q --collect -p MemoryMax=<SIZE> -p MemorySwapMax=0 -p OOMPolicy=continue -p CPUWeight=20 --unit=gate-<pid>-<rand> [-p CPUQuota=<N>%] [-p TasksMax=<N>] --`
followed by its own argv (`CPUQuota` and `TasksMax` restate the tightest enclosing
`cpu.max` and `pids.max`, the quota rounded down to two decimals, and appear only
under such a limit), so every parallel gate shares one cgroup. Display,
logs and exit codes are the command's.

`<SIZE>` is bytes or a number with an
uppercase `K`, `M`, `G`, `T`, `P` or `E` (`24G`); systemd takes no `g` or
`GiB`, so gate refuses them.

Where `systemd-run --user` is missing (CI, macOS,
containers) the run is not capped and prints one `gate: memory cap <SIZE>
unused: systemd-run --user is unavailable` line; that is not a failure. A gate
started directly in a systemd service's cgroup is not re-exec'd, so
`systemctl stop` still reaches it, and says so.

Under an existing memory cap on
the process's cgroup or an ancestor, a size below that cap gets its own scope, carrying the enclosing CPU quota and
task limit, so a run that fills its cap does not take the session around it down.
A size at or above it is not applied. The default size also adds no scope inside
another gate's scope. gate prints a note when an explicit `--mem` (on a wrapped
command too) or `[limits] memory` is not the cap in force; the default stays silent. Where no cgroup memory controller is
visible (no cgroup v2, or a container that hides it) it prints `gate: memory
cap <SIZE> unused: no cgroup memory controller visible`.

The scope also carries `CPUWeight=20` (default 100): under contention the run
yields to the desktop, and idle CPU is still used at full speed. Only scoped
runs get it: with no user systemd, or under an existing cap that gate does not
scope below, the run keeps its normal CPU priority.

A command the cap kills (exit 137 and the cgroup's `oom_kill` count rose during
the run) is reported `killed: memory cap <SIZE>`, not `FAIL exit 137`.

## `gate limits`

`gate -C DIR limits` (or `gate -C DIR --json limits`) prints the limits a run
there would sit under, read from the code the run itself uses, and runs
nothing. It is for a caller that schedules work around gate: it asks gate
instead of re-deriving the layering.

The memory setting is user `~/.config/gate/config.toml` `[limits] memory` with
the detected project's `.gate.toml` over it and `--mem` over both. The enclosures
are this process's cgroup and every ancestor: the tightest `memory.max` becomes
`memory_max` when no scope is created, and the tightest `cpu.max` / `pids.max`
are reported as `cpu_quota` and `tasks_max`.

```json
{"schema": 1, "root": "/usr/local/src/example", "memory_max": "24G",
 "cpu_quota": "150%", "tasks_max": "512", "scope": "create",
 "reason": "a systemd scope caps this run at 24G", "state_dir": "/home/me/.local/state"}
```

| Field | Meaning |
| --- | --- |
| `memory_max` | The cap in force, spelled the way systemd wants it. `"0"` when nothing caps the run |
| `cpu_quota`, `tasks_max` | The tightest enclosing `cpu.max` (as a CPUQuota percentage) and `pids.max`; absent when the cgroup sets neither |
| `scope` | `create` (gate opens a `systemd-run --user --scope`), `inherit` (the enclosing cgroup is the cap that applies), or `none` (nothing caps the run) |
| `reason` | Why, in the same voice the run's stderr note uses |
| `state_dir` | Where records, duration history and repository passes are read from: `$GATE_STATE_DIR` when absolute, else `$XDG_STATE_HOME`, else `~/.local/state` |

`scope` is `create` exactly when `shouldScopeRun` would re-exec; a cap disabled
with `--mem 0`, a process started by a systemd unit, a missing user systemd
and an enclosing cap below the configured one all read `inherit` or `none` with
the reason. Text form prints the same facts one per line (`root`, `memory`,
`cpu`, `tasks`, `scope`, `reason`, `state`). Read-only: it detects, opens no
scope, runs no gate and writes nothing.

## Concurrent runs

One run at a time per repository: the lock is keyed on its common git dir, so
every worktree of one repo shares it (outside git, the directory). A bare run,
`gate run <role>` and `gate quick` take an exclusive flock under the user cache
dir (`gate/locks/`, keyed by a hash of the path). A second run waits, then
prints a line to stderr when the wait starts and another once it has the lock:

```text
gate: waiting for another gate in /src/repo (pid 4242)
gate: waited 41s for another gate in /src/repo (pid 4242)
```

The lock comes before the [load wait](#load-wait), so gates queued behind it
do not all start at once when the load drops. A wrapped command (`gate --
CMD`) takes no lock unless `.gate.toml` sets `[lock] scope`: a focused test
must not queue behind a full gate. `--no-lock` or `GATE_NO_LOCK=1` skips it.

It then takes the normal path: if the tree and gate set are unchanged it
returns the first run's result (`gate: ok (unchanged since ...)`), otherwise it
runs. `--force` still waits, then runs without the skip. Ctrl-C while waiting
exits 130. `--list`, `--json`, `doctor`, `fix`, `record`, `limits` and `--version` take no
lock. The pid in the message is informational; the kernel releases the lock when
its holder dies, so a stale file never blocks. A run started by another gate
(`GATE_ACTIVE_ROOTS` set) takes no lock, since its parent holds one. Off unix
the lock is a no-op.

`[lock] scope = "worktree"` in `.gate.toml` keys the lock on the git worktree
root instead, so separate worktrees run at once. `"repo"` is the default, and
setting it also locks wrapped commands; use it when the tests share one
resource such as a local database.

## Interrupting a run

Ctrl-C stops each command's process group (SIGINT then SIGKILL). A second
signal ends `gate`. Interrupted, not failed; exit 128+the signal that reached
`gate` (130 for Ctrl-C).

## Logs

`$TMPDIR/gate/`, or `/var/tmp/gate/` if unset (`gate-<uid>` when another user owns `gate`); Windows `TMP`/`TEMP`. Not
`/tmp` (tmpfs).

Filename is command plus a random suffix. **0600 in a 0700 directory**.
`--log PATH` is one file; several gates refuse it. That parent is the
caller's (0755 if created, never 0700, never swept).

When any step failed, the report ends with one line per failure,
`gate: failed: <name> (gate run <role>) -> <full log path>` (`gate: failed (allowed): ...` for an allowed failure, which does not set the exit status), after the summary, so
`tail -3` names what failed and where.

`--version` prints a `flags and defaults:` line (built-in values and any flags given, not `.gate.toml`) naming timeout, budget, memory cap, the load wait's `max-load` and `max-load-wait` (or `load wait off`), the lock scope (or `lock off`), log directory, retention. The load wait and lock values also take the environment and `~/.config/gate/config.toml`.

## Temporary files

One directory per run, `/var/tmp/gs-<project>-<slot>` (`GATE_TMPDIR`
moves the parent; the path repeats from run to run so the Go test cache holds,
and a concurrent run takes the next slot; `gr-<pid>-<random>` on Windows), and every gate runs with `TMPDIR` and `GOTMPDIR` pointing
at it. Whatever a step leaves there — a `go-build` work tree, a test's fixture
directory — goes with it when the run ends, however it ends: pass, fail,
Ctrl-C, or a step's own timeout. `GOCACHE` is untouched, so the Go build cache
stays shared and warm.

On Linux, before that deletion, gate kills each of your processes that has a
`--user-data-dir=` argument inside the directory: a headless browser Playwright
or Puppeteer started and no check stopped, which may have left gate's process
group, environment and cgroup. A run that reuses a killed run's directory does
the same first. It does not put such a browser under the run's memory cap or
CPU weight while it runs.

On Linux and other unix systems the exit does not wait for the deletion: the
directory, and an isolated gate's throwaway HOME, is renamed to
`<name>.trash-<id>` beside itself and removed by a detached process. If that
process dies, the next run's sweep removes what is left, whatever its age.

A run killed outright (`SIGKILL`) cannot remove its own directory, so each run
sweeps first, and prints one line:

```text
gate: removed 2 dead run dir(s), 1 go-build dir(s), 0 isolated home(s), 3 log(s) older than 1 days or beyond the newest 20000, 0 idle lock(s)
```

A `gs-*` slot no run holds, or a `gr-*` whose pid is gone, goes once over an hour old; a
`go-build<digits>` left loose in that parent goes after a day; logs in gate's own
directory go after **1 day**, and the oldest beyond 20000 (never one written within the hour). `--quiet` silences the line, not the sweep. The pass that kills a dead run's leftover processes reads every process's environment, so it runs at most once a minute (a stamp beside the log directory's `.pruned`); each gate still kills its own leftovers when its command ends.
`--log` paths are never swept.

## Result record

After bare `gate` or `gate run <names>`:

```text
$XDG_STATE_HOME/gate/results/<sha256 of the root>.json
```

`~/.local/state` if `XDG_STATE_HOME` is unset or not absolute. Name is
lowercase hex SHA-256 of the resolved project-root path. Write temp + rename.
No record for a named command, a non-git tree, or a repo with no commit.

```json
{
  "schema": 3,
  "root": "/usr/local/src/example",
  "head": "35f23ab5255d6ac9e2804b7bc8ecea389a70aea6",
  "dirty": false,
  "status": "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
  "partial": false,
  "started": "2026-09-23T10:00:00.123456789-07:00",
  "finished": "2026-09-23T10:00:04.5-07:00",
  "exit": 0,
  "gates": [
    { "name": "test", "argv": ["make", "test"], "display": "make test",
      "status": "ok", "code": 0, "ms": 4200, "log": "/var/tmp/gate/make-test-123.log" }
  ]
}
```

| Field | Meaning |
| --- | --- |
| `schema` | Bumped on any change a reader has to know about |
| `head` | `git rev-parse HEAD` at the start of the run |
| `dirty` | a raw `git diff-index --cached HEAD`, `git diff-files`, or `git ls-files --others` was non-empty (untracked counts) |
| `status` | SHA-256 of raw `diff-index --cached HEAD`, raw `diff-files`, raw `ls-files --others`, then `git hash-object --no-filters` (never `-w`) of every changed and untracked regular file (FIFOs, sockets, and devices are skipped), of each skip-worktree or assume-unchanged path whose worktree bytes differ from the index, then the head and status of each changed submodule (never ignored), over the whole worktree even for a project below the top |
| `partial` | A role left out for want of a tool (`govulncheck not installed`; the run prints `gate: partial pass, vuln skipped for a missing tool`, exit stays 0). A role skipped inside a nested project `detect.exclude` leaves out is not one: its gate never runs, so the run stays a full pass and only the note remains. `gate run <names>` (or `--failed`) on the tree of the stored record merges into it: the union of gates, a rerun gate replacing its entry, partial false once every role a bare run would run is present; a named command other than the project's whole CI (`<npm\|pnpm\|bun> run`, `yarn` or `make` plus `ci`, `check`, `verify` or `validate`, defined by its package.json or Makefile): those write a full record |
| `holes` | Present when a gate skipped a check or a role lacked a tool; a merged record stays partial while it is set |
| `tree` | Git tree id of the work tree (untracked, non-ignored files included) at the start of the run. When head or status moved but HEAD's tree equals it and the tree is clean, as after committing the gated tree, the skip check of a run moves the record to the new head (`gate record` reports it as moved but writes nothing) |
| `exit` | gate's exit for the run |
| `gates` | Declaration order; each object is an `--ndjson` line |

Every read is plumbing, and the attributes source is the empty tree, so no
`filter.<driver>.clean` or `diff.<driver>.textconv` a repository names can run.
Clean tree: SHA-256 of no bytes.

Trust only when current HEAD equals `head` and a fresh hash equals `status`.
Two dirty trees at one HEAD do not share a pass.

`gate record` exits 0 iff schema 3, `head` matches, `status` matches, `partial`
is false, and `exit` is 0. Missing → 1 "missing". Tree/schema mismatch → 1
"stale". Match with non-zero `exit` → that status "failed". Match with
`partial` true → 1 "partial". `--json` adds `fresh`, `reason`
(`missing`/`stale`/`partial`/`failed`/`null`), and `current`
`{head, status, dirty}` (not stored; schema stays 3). Order: stale even if
the run failed; failed even if partial; else partial. Missing `--json` is
`schema` 3, `fresh`, and `reason`. A leftover schema-2 file is stale.

`--json` also carries `reuse`, the same question a run asks before it starts:
would a run of the gates named here (every gate a bare run would judge when
none are named) answer from the stored pass instead of running?
`{"reusable": true, "reason": null}`, or `reusable` false with the one check
that refused: `missing`, `unreadable`, `stale`, `partial`, `failed`, `forced`, `no project`, `expired` (older than
10 minutes), `gates` (a different gate set), `fingerprint` (toolchain, env,
`.env*` or a limit differs), `dirty`, `no gates`, `detection`, or
`not a bare run` for a flag that changes what runs. A named set is answered
from a record holding exactly that set, or from a full pass that holds every
gate named; its exit is 0 and every named gate's status is `ok`. The decision
is `findReuse`, the same check a bare run's skip takes, and `gate record`
never runs or writes to answer it.

Text:

```console
$ gate record
schema   3
root     /usr/local/src/example
head     35f23ab5255d6ac9e2804b7bc8ecea389a70aea6
dirty    false
status   e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855
partial  false
exit     0
started  2026-09-23T10:00:00.123456789-07:00
finished 2026-09-23T10:00:04.5-07:00
test     ok
```

A gate that did not pass adds its reason, duration and log path to its row. `gate record GATE...` adds one `reuse` row (`yes`, or `no: <reason>`) for those gates, and a name that is not a gate here exits 129.

Missing/stale/partial/failed on stderr. [`--failed`](#--failed) reads this file.

## Exit codes

The wrapped command's status passes through **including values that collide
with the codes below**. These apply only when `gate` could not run it.

| Code | Meaning |
| --- | --- |
| 0 | The command succeeded; also a command that exited 77 (skip), recorded as skipped |
| 77 | The command reported skip (automake/TAP). Gate records that gate skipped and the pass partial; the run still exits 0 |
| 124 | Timed out and was killed |
| 127 | Could not be executed |
| 128 | `gate` could not proceed (log, unresolved command line) |
| 129 | Wrong invocation; an untrusted origin without `--trust`; also `--failed` when the record is missing or has no fail/timeout/error/skipped-by-a-need gates |
| 130 | Interrupted; generally 128+the signal that reached `gate` |

Any other value is the command's own status.

## `--result FILE`

Writes one JSON object about this invocation only, atomically, to FILE (a
relative path resolves against `-C`). Unlike the result record, it is never an
older run's. Written on every exit path once the flag is parsed: a usage or
config error, a refused origin, an interrupted lock wait, a failed install, a
reused pass, a failed run and a passing one. A write failure is a stderr line
and never changes the exit status.

```json
{"schema":1,"code":1,"root":"/path","head":"<sha>","tree":"<tree id>",
 "error":"<message>","gates":[{"name":"lint","status":"failed","code":2,"log":"/var/tmp/gate/lint-1.log"}]}
```

| Field | Meaning |
| --- | --- |
| `code` | gate's exit status for this invocation (always present) |
| `root`, `head`, `tree` | project root and the commit and git tree id the run stood on; absent when none was known (a bad `-C`, a non-git tree) |
| `error` | gate's own message, only when it stopped before any gate ran |
| `gates` | always a list, in declaration order; empty when no gate ran |

Each gate has `name` (absent for a named command), `status` (`passed`,
`failed`, `skipped`, `cancelled` or `reused`), `code` (absent for a skipped
gate) and `log`. `failed` covers a failing command, a timeout, a missing
program and an interrupt. A reused pass lists the stored pass's gates, each
`reused`, with the reused commit's `head` and `tree`. A signal that ends gate
makes the process exit 128+signal while `code` stays gate's own 130.
