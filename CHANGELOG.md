# Changelog

Notable changes to `gate`. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and versions follow
[Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added

- Gate key `ci = false`: the gate runs locally and by name, and a bare run in CI leaves it out and says `gate: N gate(s) skipped in CI (ci = false in .gate.toml)`, where a `[ -n "$CI" ] ||` guard reported a pass for a command that never ran.
- A run held back by load says so as the wait starts, `gate: waiting for load (L > MAX, up to BOUND)`, instead of staying silent until it ends; `--quiet` drops the line.
- `gate --json record [GATE...]` gains `reuse`: whether a run of those gates here (every gate a bare run would judge when none are named) would answer from the stored pass instead of running, and the one check that refused it (`missing`, `stale`, `partial`, `failed`, `expired`, `gates`, `fingerprint`, `dirty`, `no gates`, `detection`, `not a bare run`). It is the same `findReuse` check a bare run's skip takes, and it still writes nothing.
- `gate [-C DIR] [--json] limits` prints the limits a run there would sit under: the memory cap user config and `.gate.toml` resolve to, the tightest enclosing `memory.max` / `cpu.max` / `pids.max`, whether a systemd scope will be created (`create`, `inherit`, `none`) with a reason, and the resolved `state_dir` (`GATE_STATE_DIR` honoured).
- `GATE_NO_INSTALL=1` skips the frozen install, printing `gate: installs skipped (GATE_NO_INSTALL)` once, so a caller that installed a checkout earlier in a session does not pay for the sync on every later pass.
- `--result FILE` writes one JSON object about that invocation (exit code, root, head, tree, an error when no gate ran, each gate's status) on every exit path. A bare `--list` or `--json` says when a bare run would reuse a stored pass (`reuse`).
- `gate --json` reports the memory cap a run would sit under and the headroom left under it (`memory`).
- A `gitleaks` convention gate (`gitleaks git --redact --no-banner --log-level warn`) where `.gitleaks.toml` exists and `gitleaks` is on PATH, and the `workflows` gate runs an executable `scripts/actionlint` in preference to PATH's.
- Detection reads `.azuredevops/pipelines`: a step's `workingDirectory` names a package to gate, and `script:` / `bash:` steps count for the CI coverage warnings.
- A `deptry` convention gate (`uv run deptry .`) where `pyproject.toml` names deptry.
- JSON listings identify fuzz gates, and NDJSON failure lines include the bounded current-run output tail.
- CI coverage warnings and the check that CI runs a toolchain read the `run-*` inputs of the shared `Rethunk-Tech/gh-actions` `setup-go`, `setup-python`, `setup-rust` and `setup-bun` actions, including the ones that are on by default (govulncheck and the Windows compile), and know gorelease. A project whose CI runs Go only through `setup-go` keeps its Go gates beside a `package.json`.
- A Go module whose go.mod has `tool` directives for golangci-lint or govulncheck gets `go tool golangci-lint run --allow-parallel-runners ./...` and `go tool govulncheck ./...` as its lint and vuln gates, behind a `tools` gate that builds them once. The pinned tool wins over a copy on PATH, and lint no longer falls back to `go vet` there.

### Changed

- `gate run NAME...` answers from a stored pass that covers it (a record of exactly those gates, or a full pass holding each of them) instead of running again, under the same rules as a bare `gate`: same tree, same fingerprint, younger than 10 minutes, and `--force` always runs. `gate --json record NAME...` reports `expired` for an older pass, as the bare verdict does.
- `gate --failed` after an edit runs the gates the last run recorded as failed, saying so on stderr, instead of exiting 129 on the stale record. A stale record with no failed gate still exits 129.
- `gate record`'s stderr line names the next step (``run `gate` ``, ``run `gate --failed` ``), and a partial record says which gates it holds or that a check or tool was skipped.
- `gate record` no longer writes: carrying a record to a commit of the same tree happens only during a run.

### Fixed

- Detecting a Go module no longer runs `go list -test ./...` to decide whether the convention build gate is needed: the module's import clauses are read in-process, which takes most of a second off every verb in a large module. Where that reading could differ from the toolchain's (a `go.work`, vendored dependencies, a local `replace`, `-tags` or `-mod` in `GOFLAGS`), the build gate stays.
- A time limit or interrupt that lands just after the command exited, before gate has its status, no longer replaces that status with a timeout.
- A process a frozen install detached with `setsid` no longer outlives the install: it is killed when the install ends, as a gate's is.
- `--list` notes a nested project `detect.exclude` leaves out, as it does a CI-run one, and `gate --help` names the `fuzz` gate among the roles.
- A configured gate whose `dir` or `run` enters a nested project no longer drops that project's whole detected gate: only the parts whose tool the configured command names are left out, and the note says `nested project` where no workflow names the directory.
- On GitHub Actions a gate whose command was not found, could not start or was interrupted prints its `::error` annotation too, as a failed or timed-out one does.
- A CI step or script named `fuzz` in a repo with no Go fuzz targets no longer panics `gate`: only the convention fuzz gate is rotated.
- `GATE_NO_LOCK`, `GATE_NO_LOAD_WAIT` and `GATE_ACTIONS_REFRESH` set to `0` or `false` no longer switch the feature off: every on/off switch reads empty, `0` and `false` as unset, as `GATE_NO_INSTALL` and `GATE_FUZZ` already did.
- A named run (`gate run NAME...`) after committing the gated tree merges into the full pass on record instead of replacing it with a partial one, and a merged record lists its gates in a bare run's order, so the next bare `gate` still answers from it.
- `gate --json record NAME...` after committing the gated tree no longer answers `reuse` with `stale` beside `fresh: true`.
- An edit made while a run waits for load is part of the tree its record names, so the pass is not stale the moment it is written.
- `gate --json record` judges `reuse` for the run its own `--timeout` and `--force-cache` describe, not for the default flags, so `gate --timeout 0 --json record` after a `--timeout 0` pass is reusable.
- Workspace globs (`packages/**`, `!` exclusions) match nested packages and honour exclusions when a turbo gate is credited with the CI tools its packages run.
- A bare `gate` after committing a tree whose named passes merged into a full record reuses that pass; the merged record is fingerprinted over the full gate set.
- `gate doctor` reads workflow triggers, quoted `on` keys, job indentation, quoted and commented action refs, and `run-*: "false"` inputs the way detection does, and no longer warns `go-test-no-race` for a workflow that only runs `gate` or flags `blacklist` as `black`. `gate fix` writes through a temp file and acts only on the jobs and steps doctor judged. The allowed-actions check skips `uses:` text in block scalars, reads `{uses: X}` flow mappings, and survives a line over 64 KiB.
- Logs in gate's log directory are kept one day (was seven) and at most 20000, the oldest beyond that going unless written to within the hour (the sweep line names both causes), so the directory no longer grows to tens of thousands of files.
- Named passes (`gate run NAME...`, `--failed`) over one tree merge into one result record, which turns full once every gate a bare run would run is in it, and a record of a tree carries to a clean commit of that same tree. The record gains optional `tree` and `holes` fields; schema stays 3.
- A nested project's vulnerability scan is its own `<dir>-vuln` gate beside the chained build, lint and test, so a caller can run it with network access and the rest without.
- `detect.exclude` of a directory also drops its `<dir>-vuln` gate, and the "CI runs X/" note appears only for a directory a workflow names.
- A gate waiting on another gate's workspace lock says so on stderr instead of sitting silent.
- `--force-cache` extends `go env GOFLAGS` with `-count=1` instead of replacing it, and the default time budget is 45s.
- The temp sweep removes only gate's own `gr-<pid>-<digits>` directories; stamp and log files are never opened through a symlink; a relative `TMPDIR` or `GATE_TMPDIR` becomes absolute; scratch falls back to `/var/tmp`, never `/tmp`. Logs stay in `/var/tmp/gate`, or `gate-<uid>` when another user owns that directory.
- `max-load` rejects NaN and Inf. Result records of deleted roots are capped at 20000 per directory, so the 30-day age is what removes them.
- A log that gate opened is finished (trailer written, file closed) even when the output pipe cannot be made.
- The status hash covers a changed file's executable bit and a `.env` symlinked from above its directory; a record carry never overwrites one a newer run saved; a tree's ID is computed without writing to the repository's object store.
- Detection bounds the size of project files it reads, skips vendored scripts, survives unreadable directories, runs yarn scripts as `yarn run`, treats `npm-shrinkwrap.json` as npm, roots .NET at its solution, judges `hashFiles` guards against the files CI checks out, and credits turbo and `-race` CI coverage only for workspace packages and the `go test` command itself.
- A .NET project whose root holds only an `*.fsproj` is found from its subdirectories.
- A `turbo.json` with comments or trailing commas still delegates to turbo, and `turbo.jsonc` is read where there is no `turbo.json`.
- A workspace package named `build`, `dist`, `target` or `.next` counts toward the CI tools a turbo gate is credited with.
- The shell gate keeps scripts git lists under `build/`, `dist/`, `target/`, `.next/` and `.turbo/`. Where git cannot answer, one walk per run serves the shell gate, nested discovery and `hashFiles` guards, and it stops after 5s with what it found.

## [0.11.0] - 2026-12-05

### Changed

- The run lock is the repository's by default (its common git dir), so gates in two worktrees of one repo take turns; `[lock] scope = "worktree"` keeps the old per-worktree lock. A wrapped command (`gate -- CMD`) takes no lock unless `[lock] scope` is set. A waiting run prints one `waited Ns for another gate in <repo> (pid P)` line once it has the lock. `--no-lock` / `GATE_NO_LOCK=1` skips it. `gate quick` takes the same lock, so it waits for a full gate in another worktree.
- `--version`'s `flags and defaults:` line names `max-load`, `max-load-wait` and the lock scope in force (or `load wait off` / `lock off`).

### Added

- `gate doctor` and `gate fix` pin to the newest tag repo-ops has proven (else the newest published `vX.Y`), resolved once a day with its commit SHA; offline they measure against the newest tag the repository's own workflows pin, so no constant goes stale and the weekly shared-actions-tag check is gone.
- `gate --failed` on a stale record prints the failing gate names as a `gate run ...` command.
- A `--mem` or `[limits] memory` larger than an enclosing cap says the enclosing cap is lower.
- A bare run in a clean tree reuses a fresh full pass of the same HEAD from another worktree of the repository, when everything the pass was keyed on matches apart from the root's path, writes it as this root's record, and prints `gate: reused the pass from <other root> for <short sha>`. A removed worktree's pass still counts.
- `max-load` and `max-load-wait` in `~/.config/gate/config.toml` (or `GATE_MAX_LOAD_WAIT`) set the load wait's ceiling and bound; defaults are unchanged. The wait line names the load and ceiling, `(L > MAX)`, and ends `, running anyway` when the bound ran out.

### Fixed

- `--list` notes a nested project `detect.exclude` leaves out, as it does a CI-run one, and `gate --help` names the `fuzz` gate among the roles.
- A configured gate whose `dir` or `run` enters a nested project no longer drops that project's whole detected gate: only the parts whose tool the configured command names are left out, and the note says `nested project` where no workflow names the directory.
- On GitHub Actions a gate whose command was not found, could not start or was interrupted prints its `::error` annotation too, as a failed or timed-out one does.
- A split aggregate's leftover steps wait for every gate that took an earlier step in the chain, so a post-build check does not race the build.
- The CI-parity warning skips a step whose `if:` is a `hashFiles(...)` comparison with `''` that no file in the repository satisfies, so a guarded `dotnet test` no longer warns where no tests exist.
- A nested project `detect.exclude` leaves out no longer makes the run partial for a tool it could not find: its gate never runs, so its skipped roles are not gaps.
- A run sweeps isolated HOMEs a killed run left behind.
- `gate quick` and a named-role run report a missing tool only for the roles they select.
- The memory re-exec passes `--expand-environment=no` on systemd 254 and later and no longer doubles `$`; older systemd gets argv unchanged.
- `gate quick` passes `--force-exclude` to ruff and `--no-errors-on-unmatched` to biome, so excluded or ignored files no longer fail or get rewritten; its derived format step runs `golangci-lint fmt` on v2, so configured formatters apply.
- `gate quick` reaches gates that run in a subdirectory (config `dir`, CI working-directory packages), passing paths relative to it.
- `gate fix` pins shared actions as `@<sha> # <tag>` instead of a bare tag, and skips when the SHA cannot be resolved.
- `gate doctor` reports one stale or floating shared-action finding per file and ref, with a use count.
- `corepack-with-setup-bun` is judged per job and skipped for yarn and pnpm projects.
- `ci-clippy-off` and its siblings count a direct `cargo clippy`, `govulncheck`, `uv audit` or `bun audit` step, and point at the workflow that gates pushes and pull requests.
- The fallback `test` gate leaves out browser, integration, watch and update scripts and targets (they form a `test:e2e` gate skipped by default) and matches `test` as a word, not a substring.
- A Python project that declares pyrefly or mypy runs it by bare name under `uv run`, so a fresh clone uses the locked version.
- `gate --list` shows the first line of a multi-line `run` plus `(+N lines)`; `--json` keeps all of it.

## [0.10.6] - 2026-11-21

### Fixed

- `--list` notes a nested project `detect.exclude` leaves out, as it does a CI-run one, and `gate --help` names the `fuzz` gate among the roles.
- A configured gate whose `dir` or `run` enters a nested project no longer drops that project's whole detected gate: only the parts whose tool the configured command names are left out, and the note says `nested project` where no workflow names the directory.
- On GitHub Actions a gate whose command was not found, could not start or was interrupted prints its `::error` annotation too, as a failed or timed-out one does.
- A data race between the start-of-run fingerprint read and the end-of-run partial-pass note, which the race detector flagged in CI.

## [0.10.5] - 2026-11-21

### Fixed

- `--list` notes a nested project `detect.exclude` leaves out, as it does a CI-run one, and `gate --help` names the `fuzz` gate among the roles.
- A configured gate whose `dir` or `run` enters a nested project no longer drops that project's whole detected gate: only the parts whose tool the configured command names are left out, and the note says `nested project` where no workflow names the directory.
- On GitHub Actions a gate whose command was not found, could not start or was interrupted prints its `::error` annotation too, as a failed or timed-out one does.
- When the `workflows` gate skips the allowed-actions lookup because `gh` is unauthenticated or offline, the run still exits 0 but is recorded as partial, and says why.
- With no plain `test` script or Makefile target, the `test` role runs the test-like ones (`test:unit`, `tests`) instead of only listing them as not run.
- A crate the root `Cargo.toml` `[workspace]` lists in `exclude` is gated as a nested project; `--workspace` never reached it.

## [0.10.4] - 2026-11-21

### Fixed

- `--list` notes a nested project `detect.exclude` leaves out, as it does a CI-run one, and `gate --help` names the `fuzz` gate among the roles.
- A configured gate whose `dir` or `run` enters a nested project no longer drops that project's whole detected gate: only the parts whose tool the configured command names are left out, and the note says `nested project` where no workflow names the directory.
- On GitHub Actions a gate whose command was not found, could not start or was interrupted prints its `::error` annotation too, as a failed or timed-out one does.
- `gate --failed` also reruns gates whose last status was `interrupted` or `not-found`.
- `--isolate` no longer passes `GIT_CONFIG_COUNT`, `GIT_CONFIG_KEY_*`, `GIT_CONFIG_VALUE_*` or `GIT_CONFIG_PARAMETERS` through, which carried the caller's git identity into the isolated run.
- A nested project found by its manifest is labelled "nested project", not "CI", when no workflow names its directory.
- An untracked nested git repository or a symlink (dangling, or to a directory) no longer makes the working tree unreadable, which had silently dropped the result record; and when the tree cannot be read gate now says no record was saved.
- A run says which test-like package scripts and Makefile targets (`test:unit`, `tests`) no gate reaches, instead of passing without mentioning them. It is a note, not a new gate: which gates run is unchanged.
- A stored pass no longer outlives a change gate could not see: a gitignored `go.work`, an ignored `.env*` anywhere under the root (a gate that `cd`s into a package), `GOWORK`, `GOENV`, `MAKEFLAGS`, or the toolchain version behind `make`/`sh -c`/`bun run`. `PATH` itself is still not hashed.
- Nested projects are gated more completely: Go modules a `go.work` `use`s are found at any depth, a nested directory named like a role (`test/`) runs as `test-dir` instead of being dropped, nested crates and Python projects keep their `format` gate, and a nested project's skipped role (a missing `cargo-audit`) makes the run partial.
- Cargo workspaces are built, tested, linted and format-checked in full: the convention gates add `--workspace` (`--all` for `cargo fmt`) when the root `Cargo.toml` has a `[workspace]`, instead of only its default-members.
- `gate make ci` and `gate npm run ci` write a full pass only when a bare `gate` would run no gate beside that aggregate; otherwise the run is partial and keeps the earlier full record.
- Test suite is about twice as fast: shorter fuzz time, a 1s stop grace, and the crasher test plants only the crasher.

## [0.10.3] - 2026-11-21

### Changed

- A bare local `gate` skips the convention `fuzz` gate and says so, as it does for e2e. `gate --fuzz` or `GATE_FUZZ=1` runs it under the budget; a git pre-push hook and CI run it without asking, and `gate run fuzz` still works. A pass made with fuzz and one made without are different runs, so a land (`--fuzz --isolate`) and the hook after it still share one.

### Fixed

- `--list` notes a nested project `detect.exclude` leaves out, as it does a CI-run one, and `gate --help` names the `fuzz` gate among the roles.
- A configured gate whose `dir` or `run` enters a nested project no longer drops that project's whole detected gate: only the parts whose tool the configured command names are left out, and the note says `nested project` where no workflow names the directory.
- On GitHub Actions a gate whose command was not found, could not start or was interrupted prints its `::error` annotation too, as a failed or timed-out one does.
- A fresh pass is reused on an unchanged tree again for modules with a rotating fuzz subset. The record fingerprint hashed the subset's argv, which changed every run; it now takes the whole target list.
- The fuzz budget no longer overshoots. It assumed perfect packing across the four lanes and a 5s guess for an unmeasured target; it now places each target on the least loaded lane and stops before the busiest lane would pass the budget (one target always runs).
- The allowed-actions cache hits under `--isolate` and the pre-push hook. The isolated HOME hid the caller's state directory, so every run made two `gh api` calls; the caller's directory now reaches the children as `GATE_STATE_DIR`. `GATE_ACTIONS_REFRESH=1` drops only the current repository's cached answers.
- Fuzz workers no longer take every core: the targets' `-parallel` is sized so the four lanes together use half the CPUs, or `--jobs` where that is lower. `test` and `lint` beside it slowed by half under the old load.

## [0.10.2] - 2026-11-21

### Fixed

- `--list` notes a nested project `detect.exclude` leaves out, as it does a CI-run one, and `gate --help` names the `fuzz` gate among the roles.
- A configured gate whose `dir` or `run` enters a nested project no longer drops that project's whole detected gate: only the parts whose tool the configured command names are left out, and the note says `nested project` where no workflow names the directory.
- On GitHub Actions a gate whose command was not found, could not start or was interrupted prints its `::error` annotation too, as a failed or timed-out one does.
- The `fuzz` gate no longer dies at the 1m default on a small CI runner. With no `--timeout` and no `timeout` in `.gate.toml`, it gets one wave per four targets of `GATE_FUZZTIME` plus 60s for the build, never under 1m. Locally the figure covers only the targets the fuzz budget lets run.

## [0.10.1] - 2026-11-21

### Added

- The `fuzz` gate has a local wall budget: `GATE_FUZZ_BUDGET` or `fuzz-budget = "8s"` in `.gate.toml` (default 8s, `0` fuzzes every target). Each run fuzzes the targets that fit, least recently fuzzed first, and the line says so, as in `fuzz (6/27 targets, rotating)`. A subset is still a plain pass. Last-fuzzed times and costs sit beside the result record in the state directory. CI fuzzes every target.

### Fixed

- `--list` notes a nested project `detect.exclude` leaves out, as it does a CI-run one, and `gate --help` names the `fuzz` gate among the roles.
- A configured gate whose `dir` or `run` enters a nested project no longer drops that project's whole detected gate: only the parts whose tool the configured command names are left out, and the note says `nested project` where no workflow names the directory.
- On GitHub Actions a gate whose command was not found, could not start or was interrupted prints its `::error` annotation too, as a failed or timed-out one does.
- The `fuzz` gate passes `-parallel` of a quarter of the CPUs to each target. `go test -fuzz` started one worker per CPU per target, 128 on a 32 core machine; peak memory on go-contentpatcher fell from 5.5 GiB to 2.8 GiB.
- The Go build gate runs `go build -o /dev/null ./...`, so a module whose only package is `main` no longer gets a binary written into the tree.
- A Yarn berry project (a `packageManager` pin of yarn 2 or newer, `.yarnrc.yml`, or `.yarn/releases`) installs with `yarn install --immutable`. `--frozen-lockfile` made Yarn 4 migrate the project and write `.yarnrc.yml`.
- A sparse checkout no longer leaves `gate record` with "result record missing". Its excluded paths are skip-worktree and absent from disk, and hashing the first of them failed the whole tree read.

## [0.10.0] - 2026-11-21

### Added

- A `fuzz` gate by convention for a Go module that declares `Fuzz*` targets: each runs for `GATE_FUZZTIME` (default `2s`), four at a time, and a crasher fails the gate with its `testdata/fuzz` path in the log. No targets, no gate. About 9s warm on go-smapi (9 targets) and go-safefs (10).
- A `windows` gate (`GOOS=windows go build` and `go vet`) in `.gate.toml`, matching the CI Windows job.
- The `workflows` gate also checks every `uses:` in the workflows, and in the local composite actions they call, against the repo's allowed-actions settings (`gh api repos/O/R/actions/permissions`). A refused action fails the gate. Under `verified_allowed`, an action that is not GitHub-owned and matches no `patterns_allowed` entry is a warning naming the owner, since the verified-creator status cannot be checked; it never fails. Actions outside the allowlist under `selected` or `local_only` still fail. Answers are cached per repo per day; offline or without gh auth the check is skipped with a note.

### Fixed

- `--list` notes a nested project `detect.exclude` leaves out, as it does a CI-run one, and `gate --help` names the `fuzz` gate among the roles.
- A configured gate whose `dir` or `run` enters a nested project no longer drops that project's whole detected gate: only the parts whose tool the configured command names are left out, and the note says `nested project` where no workflow names the directory.
- On GitHub Actions a gate whose command was not found, could not start or was interrupted prints its `::error` annotation too, as a failed or timed-out one does.
- A run that leaves a role out for want of a tool (govulncheck, clippy, rustfmt, cargo-audit, dotnet) writes a partial record, so it is not mistaken for the whole gate passing, and prints one line naming the skipped roles. The exit stays 0.
- A second isolated run on an unchanged tree reuses the first's pass. `rgit land` gates isolated in a repo with a pre-push hook, so the hook's gate on the push returns at once; a non-isolated pass still does not stand in for the hook's isolated run.
- A gated command no longer outlives its gate: after each gate, anything still carrying that run's `GATE_ACTIVE_RUN` entry is killed, including a `setsid` child outside the process group (Linux).
- Children no longer start with SIGPIPE ignored; gate catches it instead.
- `gate make check` (or `yarn check`) where the project defines no such target is a partial pass, not a full-pass record.
- `gate quick` no longer skips changed files with non-ASCII names.
- `doctor` no longer warns `go-no-govulncheck` when `.gate.toml` declares a `vuln` gate, or `go-test-no-race` when `.gate.toml` declares only other roles, and flags a bare `@v1` pin as a moving ref.
- The workflows gate fails any action not pinned to a full commit SHA when the repo sets `sha_pinning_required`, prunes cached settings from earlier days, and `GATE_ACTIONS_REFRESH=1` skips the cache.
- When `gate` splits an aggregate script such as `test:all` down to what no other gate runs, the browser step moves to its own `<name>:e2e` gate, so the unit steps beside it stay in the default run instead of being skipped with it.
- `doctor`'s `KnownGoodActionsTag` is `v1.32`, and this repo's workflows pin the same tag.
- The interrupted-gate test could fail under load: it raced a 0.2s sleep against the cancel. It now checks the background child by pid.

## [0.9.0] - 2026-11-21

### Removed

- `gate push`: `rgit land` is the ship command and runs the gate itself.

### Added

- A format gate by convention: `uv run ruff format --check .` for a Python project that declares ruff, `cargo fmt --check` for a Cargo project with rustfmt installed. `gate quick` runs them in write mode (`ruff format <files>`, `cargo fmt`). A project that declares its own `format` or `fmt` gate keeps only that one.
- A bun workspace gets a `vuln` gate from its lockfile: `bun <gh-actions>/audit-bun/audit.ts` where audit-bun is checked out (it fails only on advisories whose fix has shipped and reads `.bun-audit-ignore`), plain `bun audit` otherwise. `gate doctor`'s `bun-no-audit` now names the `[gates.vuln]` line and `gate fix` writes it into `.gate.toml`. A package's own bun audit is not added to a CI-run package gate.
- A named command that is the project's whole CI (`bun run ci`, `npm run check`, `make check`, ...) writes a full (not partial) result record; any other named command still writes none.

- `gate quick`: format (write mode), lint and typecheck after an edit, scoped to files changed vs HEAD; `--all` for the whole project. `.gate.toml` `[quick] gates` names the set. See USAGE.md, `gate quick`.
- `--mem SIZE` / `.gate.toml` `[limits] memory`: the whole run sits under one memory ceiling (default 24G, swap 0): gate re-execs itself under `systemd-run --user --scope` when a user systemd is there; `--mem 0` disables. Unavailable platforms run unwrapped and say so once. An OOM is `killed: memory cap <SIZE>`, not `FAIL exit 137`. See USAGE.md, Memory cap.
- `--isolate`: every gate runs with a throwaway `HOME`, `GIT_CONFIG_GLOBAL=/dev/null`, `GIT_CONFIG_NOSYSTEM=1`, and the `XDG_*_HOME` variables unset, so a push catches what CI rejects instead of passing on what this machine provides. Toolchain caches (`GOPATH`, `GOMODCACHE`, `GOCACHE`, npm/pnpm/bun/uv) are resolved from the real `HOME` first and passed through. On by itself inside a git pre-push hook, recognised from the process ancestry -- git and lefthook export no hook name. `--no-isolate` overrides it; `isolate = false` opts one gate out. See USAGE.md, Isolation.
- One temp directory per run, `/var/tmp/gr-<pid>-<random>`, named as `TMPDIR`/`GOTMPDIR` for every child and removed when the run ends -- so what a killed or timed-out step left (`go-build*` trees, fixture temp dirs) no longer accumulates in `/var/tmp`. `GOCACHE` stays shared. Each run also sweeps first: `gr-*` whose pid is gone and that is over an hour old, loose `go-build*` over a day, and its own logs over 7 days, reported as one stderr line with the counts. See USAGE.md, Temporary files.

### Changed

- A run where every gate passes prints one line (`gate: ok  N gates  <longest>  logs <dir>`) instead of a line per gate; a failing run still lists every gate. Per-gate logs come from `--ndjson` or `gate record --json`.
- A passing gate's `ok` line and the slowest-gates list name a configured shell gate by its role (`build`, `test`) when its command runs past 60 characters, instead of repeating the whole shell string. Shorter commands keep their name.
- Logs in gate's own directory are kept **7 days** rather than 14, and the sweep runs once per run instead of once per day.

### Fixed

- `--list` notes a nested project `detect.exclude` leaves out, as it does a CI-run one, and `gate --help` names the `fuzz` gate among the roles.
- A configured gate whose `dir` or `run` enters a nested project no longer drops that project's whole detected gate: only the parts whose tool the configured command names are left out, and the note says `nested project` where no workflow names the directory.
- On GitHub Actions a gate whose command was not found, could not start or was interrupted prints its `::error` annotation too, as a failed or timed-out one does.
- `gate doctor`'s `result-not-fresh` is information, not a warning.

- `gate` as the direct command of `systemd-run --user --scope` no longer fails with "already loaded": its own scope gets a unit name of its own.
- A passing partial run (`gate quick`, `gate run <name>`) no longer replaces a fresh full-pass record for the same tree, so the next bare `gate` is not forced to rerun everything.
- `gate doctor -C <path>`, `gate record -C x`, `gate list` and `gate quick --list` exit 129 and say where the flag goes, instead of running a program named `doctor` and exiting 127.
- A `check`, `ci`, `verify` or `validate` package script that runs commands of its own (`astro check`) is a gate. Only a script that just calls other scripts is declined as an aggregate, and the parts of a mixed chain that are not script calls run as a gate.
- `gate quick` reads a package script or `run = "..."` string that is one plain `biome`, `ruff`, `gofmt`, `golangci-lint` or `cargo fmt` command, so path scoping and write mode apply to it, leading `VAR=value` words (`GOGC=400 go tool golangci-lint run`) included; before, only a gate whose argv named the tool was scoped. A gate named `fmt` counts as format (37 fleet repos use that name), and `golangci-lint fmt --diff` and `cargo fmt --check` get write modes.
- A run during which the memory cap killed anything ends with `gate: N OOM kill(s) under the X cap during this run`, whatever the exit code; a kill under `sh -c`, `make` or `go test` used to look like a plain failure.
- Where no cgroup memory controller is visible, gate says `memory cap <SIZE> unused: no cgroup memory controller visible` instead of staying silent about a cap that is not in force.
- Quieter and clearer output: the sweep line prints only when it removed something; `gate record` pads its column to the longest gate name; `gate doctor` keeps an absolute path where the relative one would climb out with `..`; a serial run's `ok` line shows the total time rather than the longest gate; the failure footer names the role (`gate: failed: b (gate run b) -> <log>`) and the duplicate `full log` line is gone; `gate quick` in a project with no format, lint or typecheck gate says so and exits 0 like `--list quick`; `--version` shows the memory cap.

## [0.8.0] - 2026-11-13

### Added

- A per-workspace lock: concurrent runs on one git worktree wait for each other (`gate: waiting for the gate already running here`), then take the unchanged-tree skip or run. `[lock] scope = "repo"` serialises all worktrees of a repo. See USAGE.md, Concurrent runs.
- `needs = ["gate", ...]` per gate: the gate starts after the named gates pass and is skipped if one does not. An unknown name or a cycle refuses the file.

### Changed

- A named subset (`gate run lint`) also runs the named gates' unmet `needs`, transitively, in dependency order, and prints the extra names.
- The default gate timeout is derived per gate: its recent p95 passing duration times 2 (floor 60s), stretched by loadavg/nproc when the machine is oversubscribed. An explicit `timeout` or `--timeout` still wins; a derived limit shows in the `ok` line.
- `doctor`'s `KnownGoodActionsTag` is `v1.24`, and `gate fix`'s tests read it rather than a literal tag.

### Fixed

- `--list` notes a nested project `detect.exclude` leaves out, as it does a CI-run one, and `gate --help` names the `fuzz` gate among the roles.
- A configured gate whose `dir` or `run` enters a nested project no longer drops that project's whole detected gate: only the parts whose tool the configured command names are left out, and the note says `nested project` where no workflow names the directory.
- On GitHub Actions a gate whose command was not found, could not start or was interrupted prints its `::error` annotation too, as a failed or timed-out one does.
- The unchanged-tree status hash includes skip-worktree and assume-unchanged files `git diff-files` is silent about, so a local edit there is not a stale pass.
- The workspace lock still keys on the worktree when git is older than 2.31 (no `--path-format=absolute`).

## [0.6.10] - 2026-11-08

### Added

- `dependabot-npm-in-bun`: doctor flags a Dependabot `npm` entry over a directory whose only lockfile is bun's (Dependabot fails every scheduled run there while CI stays green), and `gate fix` switches it to `bun`.

### Changed

- Gates run with `PWD` set to their own directory, so Go's test cache still hits when `gate` starts from another one.
- Gates run with `GORACE=atexit_sleep_ms=0` unless `GORACE` is set, so a race-built test binary no longer sleeps a second at exit.

### Fixed

- `--list` notes a nested project `detect.exclude` leaves out, as it does a CI-run one, and `gate --help` names the `fuzz` gate among the roles.
- A configured gate whose `dir` or `run` enters a nested project no longer drops that project's whole detected gate: only the parts whose tool the configured command names are left out, and the note says `nested project` where no workflow names the directory.
- On GitHub Actions a gate whose command was not found, could not start or was interrupted prints its `::error` annotation too, as a failed or timed-out one does.
- `ci-python-audit-off`, `ci-bun-audit-off`, `ci-govulncheck-off` and `ci-clippy-off` are reported (and applied by `gate fix`) only when the setup step's working directory or the repository holds a project of that language; a setup action that only provides `uvx` or `bunx` no longer gains `run-audit`.
- `ci-no-final-gate` is asked only of workflows that run on pull requests or the merge queue; a tag-triggered release matrix is not a branch-protection check.
- `no-ci` counts Azure Pipelines (`.azuredevops/pipelines/` or `azure-pipelines.yml`) as CI.

## [0.6.9] - 2026-10-18

### Added

- `--fail-fast` interrupts every still-running gate when the first non-allowed failure lands (SIGINT to the group, SIGKILL after the grace; those gates are `interrupted` and still get a log trailer). Top-level `fail-fast = true` in `.gate.toml` is the same statement (flag wins; default off). The aggregate is that first failure. `allow-failure` does not trigger it. Docs: docs/USAGE.md, `serial`.

### Fixed

- `--list` notes a nested project `detect.exclude` leaves out, as it does a CI-run one, and `gate --help` names the `fuzz` gate among the roles.
- A configured gate whose `dir` or `run` enters a nested project no longer drops that project's whole detected gate: only the parts whose tool the configured command names are left out, and the note says `nested project` where no workflow names the directory.
- On GitHub Actions a gate whose command was not found, could not start or was interrupted prints its `::error` annotation too, as a failed or timed-out one does.
- A `--log` path that is an existing symlink is refused instead of followed, and the log directory is opened without following a symlink.
- The result record hashes only untracked paths inside the worktree, so a nested checkout no longer changes the hash.

## [0.6.8] - 2026-10-18

### Added

- `--jobs N` caps how many gates run at once (default: no cap, today's overlap; N>=1). Top-level `jobs = N` in `.gate.toml` is the same statement (flag wins). Serial groups and turbo/serial edges keep their order. A bad value is exit 129. Docs: docs/USAGE.md, `serial`.

- `gate --failed` re-runs only the gates whose last result record status was `fail`, `timeout`, or `error`. Detection still runs. A missing or stale record, or a last run with none of those statuses, exits 129. Docs: docs/USAGE.md, `--failed`.

- Hidden `gate completion <bash|zsh|fish|pwsh>` and `gate man` print shell completions and a man page generated from the same `--help` text. Releases attach `gate-completions-man.tar.gz`.

- `--list` and `--json` name a gate's configured `serial` where the file set it. A lone serial gate still lists under `-- all concurrent`; `--serial` does not print the key on gates the file left concurrent. Docs: docs/USAGE.md, configuration listing.

- `gate doctor` warns for a missing Python audit, Rust clippy, or Bun audit the same way it already warns for Go: local `python-no-audit`, `rust-no-clippy`, `bun-no-audit`, and CI `ci-python-audit-off`, `ci-clippy-off`, `ci-bun-audit-off`. `run-audit` is attributed to the step that uses that action. `gate fix` skips the local checks and splices the CI inputs. Docs: docs/USAGE.md, `gate doctor`.

### Changed

- The result record is schema 3. `--ndjson` and stored `gates` include configured `dir` and `timeout` (`off` for `0`), omitted when unset. A leftover schema-2 file is not fresh. Docs: docs/USAGE.md, Result record.

## [0.6.7] - 2026-10-18

### Added

- `--list` and `--json` name a gate's configured `timeout` where the file set one, including `off` for `timeout = "0"`. A gate that never set the key stays quiet. Docs: docs/USAGE.md, configuration listing.

- `gate --json record` adds `current` (`head`, `status`, `dirty`) from the tree just read, beside the stored record, plus `fresh` and `reason` (`missing`, `stale`, `partial`, `failed`, or null when the record is fresh). The stored record stays schema 2. `gate record` without `--json` stays text. Docs: docs/USAGE.md, Result record.

- `gate doctor` flags a schema-2 result that is not fresh (`stale`, `partial`, or `failed`). A missing record stays quiet. The fix is `run gate`. `gate --json doctor` includes the finding. Docs: docs/USAGE.md, `gate doctor`.

- `gate --json doctor` includes `warnings`, the same CI tool warning strings a no-run `gate --json` listing reports. The text report is unchanged. Docs: docs/USAGE.md, `gate doctor`.

- `gate doctor` flags a Go test gate that does not run `-race`. A convention `go test` does not satisfy it. Docs: docs/USAGE.md, `gate doctor`.

- `gate record` prints the last result record for this project and exits 0 only when it is schema 2, `head` is the current HEAD, `status` matches this tree, `partial` is false, and the run exited 0. A missing record exits 1. A stale tree exits 1 and says stale. A fresh record whose run failed exits with that status and says failed. A matching record with `partial` true exits 1 and says partial. `gate --json record` prints the record as JSON. Docs: docs/USAGE.md, Result record.

- A `uv.lock` runs `uv sync --locked` before any gate, in the directory that holds it. A failed sync is the run's verdict and no gate starts. A Node lockfile still chooses the Node install; both run when both lockfiles exist.

### Changed

- `doctor`'s `knownGoodActionsTag` is `v1.16`.

- The result record is schema 2. `status` is the SHA-256 of `git status --porcelain=v1 -z`, then `git diff HEAD`, then `git hash-object` (no `-w`) of each untracked path, so two dirty trees at one HEAD do not share a pass. A clean tree hashes empty status and an empty diff. `head` and `dirty` stay. A direct `gate <cmd>` still writes no record. Docs: docs/USAGE.md, Result record.

- Install documents Homebrew (`rethunk-tech/tap/gate`) and Scoop (`rethunk` bucket), beside `go install` and GitHub Releases.

### Fixed

- `--list` notes a nested project `detect.exclude` leaves out, as it does a CI-run one, and `gate --help` names the `fuzz` gate among the roles.
- A configured gate whose `dir` or `run` enters a nested project no longer drops that project's whole detected gate: only the parts whose tool the configured command names are left out, and the note says `nested project` where no workflow names the directory.
- On GitHub Actions a gate whose command was not found, could not start or was interrupted prints its `::error` annotation too, as a failed or timed-out one does.
- `--version` names the budget in force (`budget 15s`, `budget off`), next to timeout. Docs: docs/USAGE.md, Logs.

- Reserved commands accept `--json` after the verb. Listing, doctor, and fix documents open with `schema`. Usage errors are `gate:`-prefixed. `-q` is the quiet short flag.

- `gate fix` replaces `npx` only in `package.json` `scripts` values, so a description that mentions npx is left alone.

- `gate doctor` and `gate --json doctor` refuse a `.gate.toml` they cannot parse, the same way a run does, instead of advising as if the file were absent.

- `--budget` and a top-level `budget` in `.gate.toml` apply when e2e gates run, including `0` to silence the warning. The 2m default is only the fallback when neither was set. Docs: docs/USAGE.md, What a run cost.

- `gate record` treats a schema-2 result with `partial: true` as not fresh. The exit is non-zero and stderr says partial, even when `exit` is 0 and head and status match. A full pass with `partial: false` still exits 0. Docs: docs/USAGE.md, Result record.

- `--force-cache` sets `MAKEFLAGS` with `-B`, so a `.gate.toml` `run` string such as `make test` rebuilds. The string is still not parsed; `GOFLAGS=-count=1` covers a `go test` nested inside it.

## [0.6.6] - 2026-10-09

### Added

- `[detect] exclude = [...]` in `.gate.toml` leaves a directory detection would gate (named by CI, or holding a
  manifest) out of the run, matched against the gate's directory name or its last segment. Docs: docs/USAGE.md,
  Leaving a directory out.

## [0.6.5] - 2026-10-09

### Added

- A warning, in `gate --list`, `--json` (`warnings`) and at the start of a run, for each known tool a workflow `run:`
  step invokes that no gate runs, naming the workflow file and line. Unknown commands are ignored, so a project's own
  scripts never raise one. Docs: docs/USAGE.md, CI coverage warnings.

## [0.6.4] - 2026-10-09

### Fixed

- `--list` notes a nested project `detect.exclude` leaves out, as it does a CI-run one, and `gate --help` names the `fuzz` gate among the roles.
- A configured gate whose `dir` or `run` enters a nested project no longer drops that project's whole detected gate: only the parts whose tool the configured command names are left out, and the note says `nested project` where no workflow names the directory.
- On GitHub Actions a gate whose command was not found, could not start or was interrupted prints its `::error` annotation too, as a failed or timed-out one does.
- `knip` is detected only where `package.json` declares it. A knip found on `PATH` alone, as on a CI runner with a global
  install, added a gate to projects that never configured the tool.

## [0.6.3] - 2026-10-09

### Changed

- `gate doctor` and the workflows track gh-actions v1.15: the known-good tag is `v1.15` and the shared `setup-go`
  pins are the v1.15 commit.
- The detected Go test runs `go test -race ./...`, as the fleet's CI does, so a data race fails the gate and not only CI.

### Fixed

- `--list` notes a nested project `detect.exclude` leaves out, as it does a CI-run one, and `gate --help` names the `fuzz` gate among the roles.
- A configured gate whose `dir` or `run` enters a nested project no longer drops that project's whole detected gate: only the parts whose tool the configured command names are left out, and the note says `nested project` where no workflow names the directory.
- On GitHub Actions a gate whose command was not found, could not start or was interrupted prints its `::error` annotation too, as a failed or timed-out one does.
- Detection no longer misses nested or shadowed projects. A Go module, Python project or Rust crate one or two levels
  down, or a directory CI names, gets its own gate; a Go module beside a `package.json` that declared every role
  runs as a `go` gate; a Go module a root gate enters still gets the lint and vulnerability scan that gate never ran;
  and a declared `tsc`, `biome` or `knip` is detected on a fresh clone, with a second `tsconfig.<name>.json`
  typechecked and `bun test` run when no script is. Docs: docs/USAGE.md, Nested projects.

## [0.6.2] - 2026-10-09

### Fixed

- `--list` notes a nested project `detect.exclude` leaves out, as it does a CI-run one, and `gate --help` names the `fuzz` gate among the roles.
- A configured gate whose `dir` or `run` enters a nested project no longer drops that project's whole detected gate: only the parts whose tool the configured command names are left out, and the note says `nested project` where no workflow names the directory.
- On GitHub Actions a gate whose command was not found, could not start or was interrupted prints its `::error` annotation too, as a failed or timed-out one does.
- `gate doctor` advises pinning a shared action to a commit SHA with the tag in a
  trailing comment, the shape the fleet's workflows use.

## [0.6.1] - 2026-10-09

### Added

- Nothing a run schedules runs twice. Gates running the same steps in one
  directory merge under the more specific name; a coverage or `-race` run drops the plain
  run of the same suite; an aggregate script whose steps other gates run is
  split to what nothing else covers, or dropped. `--list` notes each one.
  Docs: docs/USAGE.md, Nothing runs twice.

- Browser e2e gates (an `e2e` name segment, `playwright test`, or a script or
  turbo task that runs either) are left out of a bare run, which says how many
  it skipped; `--e2e` adds them and `gate run <name>` runs one. `--list` and
  `--json` mark them skipped. `e2e = true|false` in `.gate.toml` overrides the
  reading. A passing run over 10s, or 2m with e2e, prints one line naming the
  slowest gates; `--budget D` or a top-level `budget` key sets it.

- Each run over a detected project writes its outcome, with the HEAD and
  dirty state it ran against, to `$XDG_STATE_HOME/gate/results/`, one file per
  project root, so a tool that did not start the run can tell whether the tree
  in front of it passed. Format: docs/USAGE.md, Result record.

- A package script a push or pull-request workflow runs that no role covers
  (`bun run knip`, `bun run test:e2e`), and each task a declined `ci`
  aggregate runs beyond the roles, is a gate named for it, serial behind the
  build as CI runs it, with the step's `env` and `CI=true`. A step needing CI's `${{ }}`
  values or services is named in a note. Configured `env` now layers over a
  detected gate's per variable.

- A Go module with its own `go.mod` that CI runs in a subdirectory is a gate
  the same way: build, lint, test and vuln as gate detects them inside it.
- A JavaScript package with its own lockfile that CI runs in a subdirectory
  (a `working-directory` in `.github/workflows`) is a gate, named for the
  directory, running what gate detects inside it, after its own frozen
  install. A Python repository's `frontend/` was checked by CI and never by
  gate. A configured gate of the same name overrides it, and a package a root
  gate already enters (a make recipe's `cd frontend`, a configured `run`) is
  not gated a second time.

- The dotnet convention runs `dotnet test --solution <sln>` (or `--project`) when `global.json` selects the
  Microsoft.Testing.Platform runner, which `dotnet test` on SDK 10 requires; the VSTest runner keeps the positional
  target.

### Fixed

- `--list` notes a nested project `detect.exclude` leaves out, as it does a CI-run one, and `gate --help` names the `fuzz` gate among the roles.
- A configured gate whose `dir` or `run` enters a nested project no longer drops that project's whole detected gate: only the parts whose tool the configured command names are left out, and the note says `nested project` where no workflow names the directory.
- On GitHub Actions a gate whose command was not found, could not start or was interrupted prints its `::error` annotation too, as a failed or timed-out one does.
- A Go module that is also a script-less workspace member (majordomo's
  `apps/cli`) runs its Go gates, `go test` included. Detected inside a
  workspace member, a turbo task counts only where the member has the script,
  since turbo scoped to that package runs nothing for the rest; and the `tsc`
  convention needs a `tsconfig.json`.

- A timed-out or interrupted gate is stopped gracefully: SIGINT to its process
  group, as Ctrl-C would send, then SIGKILL 5 s later to anything still alive.
  A first SIGKILL left Playwright's `webServer`, which sits in a group of its
  own, holding its port; Playwright stops it on SIGINT but not on SIGTERM.
- The shell gate runs `shellcheck -x`, so a script that sources a sibling
  library no longer fails the gate with an SC1091 info finding.
- The Go convention lint gate passes `--allow-parallel-runners`. golangci-lint
  takes a global file lock and a second instance exits rather than waiting, so
  a concurrent fleet sweep of repositories without a Makefile lint wrapper
  failed lint for holding the lock, not for findings. Every Makefile in this
  fleet that wraps golangci already passed the flag; the inferred command was
  the one path that did not.
- The Node convention typecheck gate runs `tsc -b --noEmit` when
  `tsconfig.json` names project references. A solution-style tsconfig
  typechecked without `-b` exits 0 having checked nothing — a pass covering
  work that never ran. Projects without references keep `tsc --noEmit`.

## [0.6.0] - 2026-09-19

### Added

- Cache awareness. A gate served fully or partly from turbo's, `go test`'s,
  or make's own cache is now labelled on the ok line — `(cached)` or
  `(N/M cached)` — and in the NDJSON record's new `cache` field, so a green
  gate that never touched the work no longer reads the same as one that did.
  Detection is display-only: it never changes a gate's exit status or the
  aggregate. `--force-cache` re-runs a gate for real (`TURBO_FORCE=1` on
  every gate, `go test -count=1`, `make -B`).

### Changed

### Fixed

- `--list` notes a nested project `detect.exclude` leaves out, as it does a CI-run one, and `gate --help` names the `fuzz` gate among the roles.
- A configured gate whose `dir` or `run` enters a nested project no longer drops that project's whole detected gate: only the parts whose tool the configured command names are left out, and the note says `nested project` where no workflow names the directory.
- On GitHub Actions a gate whose command was not found, could not start or was interrupted prints its `::error` annotation too, as a failed or timed-out one does.
- The Python `test` convention gate is detected only where pytest is declared
  (a manifest names it, or a `tests/`, `test/`, `conftest.py`, or `pytest.ini`
  exists). A project with no tests got `uv run pytest`, which exits 5 on
  collecting nothing; it now gets a note instead.

## [0.5.0] — 2026-09-18

### Added

- Per-gate `env`, `dir`, and `allow-failure` in `.gate.toml`, layered per key
  over the user config like every other setting. `env` merges per variable
  with literal values (no expansion) and reserves `GATE_ACTIVE_ROOTS`, which
  is how a gate knows its project is already running. `dir` moves one gate
  off the project root — relative paths resolve against it, a missing
  directory refuses the run — and `--list`/`--json` name the resolved move.
  `allow-failure` keeps a failing gate out of the aggregate status and lets
  its serial group run on, while the gate's own verdict still passes through
  everywhere a verdict goes: the `FAIL (allowed)` line, the unchanged NDJSON
  status word plus `"allowed": true`, and the log trailer.

  `dir` and `allow-failure` are the only spellings: `workdir` and
  `continue-on-error` are refused as unknown keys, the same as any typo.
  A deliberate `allow-failure = false` opts back out of a user-level
  default, the way `serial = false` does.

- `--profile`, two lines on stderr after a run: wall time against summed gate
  time with the overlap, and the slowest gates first. Output only — the
  per-gate `ms` was already in every NDJSON line, and the stream's
  arrival-order contract and machine-only stdout are unchanged. Refused beside
  `--list`, `--json`, `doctor` and `fix`, which have no run to measure.

- Wider `gate fix` coverage, two extensions where a closed mechanical remedy
  exists. `npx-in-bun-workspace` now fires on `package.json` scripts too —
  `bun run <script>` executes the string, so an `npx` inside it strands the
  same lockfile a workflow `npx` would, and the fix is the same splice under
  the same check name. Only scripts are read: prose mentioning `npx` is not
  an invocation. `ci-govulncheck-off` now splices a single-line flow mapping
  (`with: { cache: true }`) in place; quoted braces, multi-line values, and
  trailing content past the mapping stay skipped rather than guessed at.

  Surveyed and left skipping, with reasons: `superseded-tooling` (a move
  needs a version and config choice), `missing-gate-*` (adding a script is
  ambiguous), `no-ci` (a workflow needs a template choice), `ci-no-final-gate`
  (an aggregating job is a design), `go-no-govulncheck` (`go install` is
  machine-wide).

- `gate fix`, a verb that applies doctor findings whose check already names a
  closed mechanical remedy. Doctor stays read-only: `gate --fix` as a flag is
  refused with a pointer at `gate fix`, and `gate -- doctor` / `gate -- fix`
  still mean programs of those names. `--dry-run` prints what would change and
  writes nothing; `gate --json fix` reports each finding as `applied`,
  `skipped`, or `dry-run`. Exit 0 when every finding was applied or skipped as
  unappliable; a failed write is a failure.

  Appliable: `next-build-typecheck-race`, `ci-govulncheck-off`,
  `corepack-with-setup-bun`, `npx-in-bun-workspace`, `actions-floating-ref`,
  `actions-stale-ref`. The rest skip with a reason — `go install` is not a repo
  edit, a missing workflow needs a template, an aggregating job is a design.

- `--ndjson`, one JSON line per gate written the moment that gate finishes.
  `--json` describes what would run; this reports what a run did — `name`,
  resolved `argv`, `display`, a `status` word, the `code` that gate contributes,
  `ms`, the `log` path, and `reason`/`error` where there is more to say. The
  shape is a stream rather than one document at the end because that is the
  shape a concurrent run has: a ten-minute gate must not hold back the verdict
  on a two-second one. Order is arrival order, which is the only order a stream
  can honestly claim; the text report on stderr stays in declaration order.

  `status` is a word and never a code, because gate's codes collide with the
  command's by design — a command exiting 124 is not a timeout. `code` and `ms`
  are absent for a gate that never ran, so a skipped gate cannot be read as a
  pass. `--ndjson` implies `--quiet` so stdout carries the stream alone, and is
  refused beside `--json` or `--list`, which run nothing.

  What this closes: the fleet sweep already in the usage guide could report only
  that *something* failed in a directory — not which gate, its status, or where
  its log is.

- `next-build-typecheck-race` in `doctor`: a Next project whose build and
  typecheck gates would run at the same time, when both write `.next`. Advice
  rather than inference — detection still schedules them concurrently until the
  project states an order, because an order is a property of the project and
  not of the commands. `serial` is by a wide margin the most-used key in the
  fleet's `.gate.toml` files, and every use of it is a project that found this
  out the hard way first.

- A `shell` gate: `shellcheck` over the project's own `.sh` files, as a seventh
  role beside `workflows`. Shell scripts belong to no toolchain, so nothing
  else ever claimed them — 23 of 55 repositories in this fleet carry scripts
  outside their vendored directories, and two had to declare a shellcheck gate
  by hand to get them read at all.

  `shellcheck` takes files rather than a directory, so this is the one place
  detection walks the tree instead of reading manifests: 4.6ms on the largest
  repository measured (76 scripts), under 1ms on most, and only a bare `gate`
  pays it. Vendored and generated trees are skipped — a gate failing on a
  dependency's installer would report on code the project cannot change — and
  paths are relative and sorted so two runs produce the same command.

  Running it across the fleet: of the 23 repositories that gain the gate, 19
  passed unchanged and 4 reported real shellcheck findings. Without
  `shellcheck` installed it is a note naming the install, never a lesser check.

- `gate --json doctor`, the findings in the shape a program reads: `check`,
  `warn`, `what`, `why`, `fix`, and the file as both `where` (repository-
  relative, the string the text report shows) and `path` (absolute) — the same
  split the gate listing makes between a display and a resolved argv. No
  findings is `[]`, never `null`.

  This reverses the refusal shipped in 0.4.0, which read `--json` as naming the
  gate listing alone. The evidence is a sweep of doctor across 55 repositories
  that had to grep `^[warn] <slug>` out of prose written for a person — the
  exact column-parsing failure the machine shape exists to prevent. `--ndjson`
  stays refused for doctor: it streams what a run did, and doctor runs nothing.

### Changed

- Missing `actionlint` is a skip note naming `brew install actionlint`, the same
  shape as clippy, shellcheck, and govulncheck. A `.github/workflows` directory
  with no binary is explained rather than left looking like it had no convention.

- A `pnpm-lock.yaml` at the workspace selects `pnpm run` for package.json
  scripts. bun remains the default when no lockfile names another manager.

- `doctor`'s `knownGoodActionsTag` is `v1.11`, the newest shared-actions tag,
  so a repository still pinned at v1.10 is reported as behind.
- `gate --version` names log retention: `logs /var/tmp/gate (kept 14 days)`.
  Every other value on that line can be moved by a flag; this one cannot, and
  it is the only default that deletes something, so a line whose job is to
  state the defaults in force was saying less than it claimed to.

- `--list` no longer restates a shell gate's argv. The `runs` line added for
  the shell gate's summary display fired for every `.gate.toml` gate too, where
  the argv is just the display with `sh -c` in front — noise on every project
  that configures a gate.

- The `shell` gate asks git which scripts are the project's own — `git ls-files
  --cached --others --exclude-standard` — instead of walking whatever is on
  disk. `Rethunk-Tech/engined` was failing its shell gate on
  `docs/four-doors/build.sh`, a file inside a directory its `.gitignore`
  excludes wholesale with nothing in it tracked, while both of its real scripts
  passed clean. Untracked-but-not-ignored still counts: a script written a
  minute ago is the project's, and waiting for a commit to check it is the
  wrong moment to start.

  This is the one program detection runs, and it is bounded: a fixed argv no
  project can influence, `core.fsmonitor` emptied so a repository cannot name a
  program for git to run on gate's behalf, and a 5s deadline. Not a repository,
  no git, or any error falls back to the walk. Detection costs 7-8ms including
  the spawn and is now flat across repository size.

- An aggregate target is recognised as `ci`, `check`, `verify` or `validate`,
  not `ci` alone, and a project writing several gets one — the first in that
  order. The fleet does not agree on the word: `verify` and `check` are as
  common as `ci` across 55 repositories, and one repository's only aggregate
  was `check: lint`, so `gate` ran that lint and silently skipped the rest of
  what `check` does — a pass covering something nothing ran.

  Measured across the fleet, this changed what runs in **no** repository and
  added the decline note to five, which is the intended shape: the aggregate
  was already redundant everywhere it was found, and now says so instead of
  being invisible. `all` is deliberately excluded — by convention it is the
  default build target, and running it as a pipeline would check nothing.

- The `shell` gate shows `shellcheck (76 scripts)` rather than its command.
  Every script is an argument, which measured 3,263 characters on the largest
  repository in this fleet and 1,705 on the next — twenty terminal rows for a
  tool whose premise is one line on screen. What runs is unchanged: `--list`
  prints the full command on its own `runs` line, and `--json` still carries it
  in `argv`. `display` is now explicitly the string written for a person, and a
  consumer reproducing a gate reads `argv`.

- A project declaring its own shellcheck no longer gets the convention gate as
  well. The rule that a declaration outranks a convention was decided by role
  name, which is enough while a project uses the role's name — two
  repositories in this fleet declare theirs as `[gates.shellcheck]` and were
  running the same tool twice, concurrently, over different file lists. Silent,
  like every other convention that loses to a declaration. `gate run shell`
  still reaches the convention gate: a name asked for outright is not a tie to
  break.

- `doctor`'s `no-ci` now counts gates declared in `.gate.toml`, not only the
  ones detection infers. Three repositories in this fleet declare their only
  gate there — a doc-audit, a `dotnet restore` — and reading detection alone
  called each of them an asset repository with nothing to run, which is exactly
  the absence-read-as-health this check exists to condemn. A config entry with
  no `run` still counts for nothing: on its own it produces no gate.

- A killed gate now names its remedy: the `timeout` key for that gate in
  `.gate.toml`, or `--timeout` for the run. The default kills roughly one
  working gate in ninety — 141 of 12,569 invocations measured over a week — so
  "killed, not failed" is a line real users reach regularly, and one that says
  what happened without saying what to do about it is how output starts being
  skipped. Printed once per run however many gates overran. A command the
  caller named is pointed at the flag alone, having no config entry to set.

- Logs older than 14 days are removed from gate's own directory, which nothing
  previously did: one operator's directory measured 811 logs in two days, and
  only Linux clears `/var/tmp` on its own. The sweep runs once per process and
  at most once a day, with a stamp file keeping the cost one stat per run rather
  than one per log. A directory `--log` names is never swept — gate does not
  delete files it did not place there. This reverses "nothing in `gate` removes
  them" in `AGENTS.md`, which is corrected in the same commit.

### Fixed

- `--list` notes a nested project `detect.exclude` leaves out, as it does a CI-run one, and `gate --help` names the `fuzz` gate among the roles.
- A configured gate whose `dir` or `run` enters a nested project no longer drops that project's whole detected gate: only the parts whose tool the configured command names are left out, and the note says `nested project` where no workflow names the directory.
- On GitHub Actions a gate whose command was not found, could not start or was interrupted prints its `::error` annotation too, as a failed or timed-out one does.
- A role filled by a `.gate.toml` `run` no longer carries the note that its
  tool is missing. `[gates.vuln] run = "cargo deny --locked check advisories"`
  listed and ran that gate while still printing `cargo-audit not installed;
  skipping the vuln gate`. Every tool-missing note follows the same rule:
  govulncheck, clippy, shellcheck and the absent `uv.lock`.

## [0.4.0] — 2026-09-07

### Added

- `gates.<name>.timeout` in `.gate.toml`, bounding one gate rather than the
  whole run: `timeout = "5m"` on the gate that is genuinely slow, `"0"` to run
  it with no limit, and every other gate left on the one-minute default. This
  reverses its removal in 0.3.0, which was made on zero fleet usage of the
  key -- the shape it is coming back in is different in two ways: the value is
  read by the same parser `--timeout` uses, so the two spellings cannot
  diverge, and an absent key is distinguishable from `"0"`, which the removed
  version did not need to express. `[defaults]` and `toolchain`, removed
  alongside it, stay removed.

  An unusable duration refuses the file the way an unknown key does, and every
  one in the file is reported at once.

- `--json`, the `--list` document written for a program instead of a person.
  It carries the same facts -- the project `root` and workspace, each gate's
  `name`, resolved `argv`, `display`, `source`, `shadows` and scheduling
  `group`, plus the `config` files in force and the `notes` -- so nothing has
  to column-parse a layout that is free to change. Output only: detection,
  scheduling and the exit status are untouched, and it is a flag rather than a
  third word `gate` claims.

- A `Cargo.toml` convention tier: `cargo build`, `cargo test`, `cargo clippy`
  and `cargo audit`. `Cargo.toml` was not a manifest, so a Rust repository was
  detected as having whatever its workflows directory implied and nothing
  else -- measured in `heft`, one inferred `actionlint` and no build, test or
  lint at all.

  There is deliberately no typecheck gate: `cargo build` type-checks as it
  compiles, and the only candidate, `cargo check`, compiles the crate again for
  an answer `build` already gave. clippy and cargo-audit are probed by binary
  and run through `cargo`, since a cargo subcommand off `PATH` cannot be run at
  all; an absent one is a note naming its install (`rustup component add
  clippy`, `cargo install cargo-audit`) rather than a lesser gate, because Rust
  ships no `go vet` equivalent to fall back to.

### Changed

- A declared `ci` target is run when `gate` claimed none of the gates it
  aggregates. It was reported as a note and never claimed, on the grounds that
  running it beside those gates would run each of them twice -- true only when
  `gate` actually scheduled them. Reproduced in `bastion-ai-helpers`, whose
  Makefile declares twelve check targets under none of the role names: `gate`
  claimed one inferred `actionlint`, refused `make ci` as duplicated work, and
  left the repository ungated. The refusal stands where the duplication is
  real, and the note now names which of the two cases applied, since a note
  that appeared in only one would read as a bug in the other. `ci` is still
  never a role, and where it runs it is appended after the ordered gates.

  `turbo.json` tasks report the aggregate too. `Makefile` targets and
  `package.json` scripts did; turbo did not, so the shape most likely to
  declare a `ci` task was the one where the decision looked like an oversight.

- `doctor`'s `knownGoodActionsTag` is `v1.8`. The shared actions repository
  publishes v1.8, so a repository correctly pinned at v1.7 was not reported as
  behind. It stays a constant rather than a network lookup: doctor works
  offline.

### Removed

- The `lockfile-collision` doctor check. It reported a `package-lock.json`
  beside a `bun.lock`, which has zero instances in the fleet, and
  `npx-in-bun-workspace` already reports the thing that produces one.

### Fixed

- `--list` notes a nested project `detect.exclude` leaves out, as it does a CI-run one, and `gate --help` names the `fuzz` gate among the roles.
- A configured gate whose `dir` or `run` enters a nested project no longer drops that project's whole detected gate: only the parts whose tool the configured command names are left out, and the note says `nested project` where no workflow names the directory.
- On GitHub Actions a gate whose command was not found, could not start or was interrupted prints its `::error` annotation too, as a failed or timed-out one does.
- A gate that timed out while its log could not be written reports the timeout.
  That run exited 128 with no timeout line at all, while the trailer inside the
  same log said `killed on timeout` -- the log and the exit status told
  different stories about one run. It now exits 124, reports the `TIMEOUT`
  line, and prints the log failure beside it rather than in place of it.

  The verdict and the trailer read one precedence from the same place, so they
  cannot diverge again: what happened to the command outranks what happened to
  gate's own log. A command's own non-zero status is never overwritten by a log
  error; a log error promotes only a `Success` to `Fatal`, and is the whole
  report only where no command ever ran.

- A sha-pinned shared-action `uses:` line is judged by the `# vN.N` version
  comment beside it. `actions-stale-ref` read the ref alone, and a sha is not a
  version, so it reported nothing for any sha pin: measured across 27 sibling
  repositories, 82 of the 86 uses of these actions are sha pins, leaving the
  check looking at 4 bare tags and reporting zero staleness anywhere. A sha
  with no version comment still says nothing.

- `bun.lockb` is recognised wherever `bun.lock` is. Three places asked whether
  a directory was a bun workspace and one answered differently -- the workspace
  walk omitted `bun.lockb`, the package runner accepted it, and doctor stat'd
  `bun.lock` alone -- so a member package under a `bun.lockb`-only root was
  found with no workspace, binaries never resolved against the workspace's
  `node_modules/.bin`, and a global tool ran in place of the project's own
  copy. Both spellings now come from one list.

- `doctor`'s workflow checks are judged from the repository root. A workspace
  member has no `.github` of its own, so every CI finding fired from the
  repository root and none from a member directory, while `no-ci`, which walks
  up, stayed correctly quiet in both. Both resolve the repository the same way
  now, so the file gives one answer wherever doctor is run.

- A turbo task and the `package.json` script of the same name are no longer
  reported as competing declarations. turbo runs that very script, so the two
  are one declaration written in two places; 12 of the fleet's 115
  repositories carry both and printed a `declared twice` warning on every
  invocation, whose named fix -- removing one of them -- would have broken the
  project. A Makefile target competing with a package script is still
  reported.
- A shared-action `uses:` line with a trailing YAML comment is read as the tag
  alone. The ref ran to the end of the line, so `v1.2  # pinned deliberately`
  was compared and then quoted back with the comment attached.
- The Python typecheck gate runs the checker's resolved path through
  `uv run`. `resolve` also reaches `node_modules/.bin` and a parent
  workspace's `.venv`, neither of which `uv run` from the project directory
  would select, so a checker found in one of those was detected as present and
  then failed to execute. `uv run` accepts an absolute path, so the gate keeps
  both the resolved binary and the project environment the `uv run pytest` and
  `uv run ruff` gates already have; run bare, a type checker resolves imports
  against the system interpreter and reports errors that are not in the code.

## [0.3.0] — 2026-08-19

### Removed

- `--also`. Two concurrent gates are two `gate` invocations, and no
  invocation anywhere in the fleet used the flag.

- `--keep` and log retention. systemd-tmpfiles already sweeps `/var/tmp`,
  so gate was keeping a stamp file and an hourly directory scan to repeat what
  the platform does.

- `[defaults]`, `gates.<name>.timeout` and `gates.<name>.toolchain` in
  `.gate.toml`. Measured across every `.gate.toml` in the fleet, `run` had 87
  uses and `serial` 2; these three had none. `run` and `serial` are now the
  whole config surface, and an unknown key is still an error rather than a
  default, so a file using one of these is refused by name.

- Toolchain labels in `--list`. They decided nothing and only printed.

- Automatic serial detection for Next projects. It was the one order gate
  inferred rather than being told. A Next project that needs `build` and
  `typecheck` sequenced against each other now says so, the way every other
  ordering is stated:

  ```toml
  [gates.build]
  serial = true

  [gates.typecheck]
  serial = true
  ```

### Changed

- A refused flag value is reported by name through Go's flag package, so
  `--timeout soon` answers `invalid value "soon" for flag -timeout: wants a
  duration like 90s or 5m`. Single-dash spellings (`-tail 5`) are accepted
  alongside the double-dash ones as a consequence.

- Log filenames end in a random suffix rather than a pid and a counter, since
  os.CreateTemp settles the collision that pairing was carrying. Nothing
  should be parsing them; the path is printed on the verdict line and recorded
  in the log's own trailer.

## [0.2.0] — 2026-08-16

### Security

- Release binaries carry build provenance, verifiable with
  `gh attestation verify <file> --repo Rethunk-Tech/rethunk-gate-cli`.

### Added

- The published Windows binary works: `logDir` is build-tagged, so logs go
  where `TMP`/`TEMP` name them, and shell strings run through `cmd /c`. CI
  gained a `windows-latest` leg.

- Ctrl-C stops the gate instead of orphaning it. gate handles SIGINT and
  SIGTERM, kills each running gate with its whole process group, and exits
  128+the signal. Interrupted gates are reported as stopped rather than failed,
  their logs still end with a trailer, and a second signal ends gate outright.

- `gate doctor` reports a repository with no CI at all (`no-ci`), judged from
  the repository root.

- A declared `vuln` target or script is honoured. It was missing from the roles
  read out of manifests, so the `govulncheck` convention supplied the role
  instead — a convention beating a declaration, invisibly.

- Bare `gate` refuses, with exit 128, to detect gates in a project whose gates
  are already running. Gates carry `GATE_ACTIVE_ROOTS` to their children; only
  detection is refused, so `gate <command>` inside a gate still runs.

- A shadow warning names its fix, once per run rather than once per conflict.

### Changed

- The workflow-linting gate is called `workflows` rather than `ci`, since that
  is what it checks. A declared `ci` target is reported as a note rather than
  claimed — running it would run every other gate a second time.

- The one-line verdict names the command rather than its resolved path, and log
  filenames derive from the command's base name. `--list` and the log trailer
  still carry the full path.

- A gate stopped by an earlier failure is reported as `SKIP` instead of being
  left out. It carries no verdict and does not affect the exit status.

### Fixed

- `--list` notes a nested project `detect.exclude` leaves out, as it does a CI-run one, and `gate --help` names the `fuzz` gate among the roles.
- A configured gate whose `dir` or `run` enters a nested project no longer drops that project's whole detected gate: only the parts whose tool the configured command names are left out, and the note says `nested project` where no workflow names the directory.
- On GitHub Actions a gate whose command was not found, could not start or was interrupted prints its `::error` annotation too, as a failed or timed-out one does.
- `gate -- doctor` ran gate's own doctor instead of a program called `doctor`.
  The `--` was consumed while parsing flags and the word claimed anyway.

- `--tail 0` reported a failing gate as having produced no output, when it had
  simply kept none of it. A command that really wrote nothing reads
  `--- no output ---`.

- Gates detected from a `turbo.json` task graph ran a bare `turbo`, so every
  gate in the project exited 127 wherever turbo lives in `node_modules/.bin`.
  They run the resolved binary now, and where turbo is not installed detection
  stands aside with a note.

## [0.1.0] — 2026-08-16

First tagged release.

### Added

- `gate <command>` runs a command, captures its complete output to a log file,
  and reports one line on success or a bounded failure region on failure. The
  command's exit status is passed through unchanged, including signals as
  128+signal and 127 for a command that could not be executed. See
  [`docs/USAGE.md`](docs/USAGE.md).

- Bare `gate` detects the project and runs its gates: `Makefile` targets, then
  `turbo.json` tasks, then `package.json` scripts, then conventions for Go,
  Python, Node and GitHub workflows. Binaries resolve from `node_modules/.bin`
  and `.venv/bin` before `PATH`. Competing declarations for one role are
  reported rather than resolved silently.

- `--list` prints what was detected, where each gate came from, and what it
  shadows, and runs nothing.

- `--serial` runs gates in order and stops at the first failure.

- `--timeout D` bounds each gate, defaulting to 1m; `0` disables it. A gate
  that overruns is killed with its whole process group and reported as killed
  rather than failed, exiting 124.

- `-C <path>` runs as if gate had been started in `<path>`, with git's own
  semantics. A relative `--log` resolves against it.

- `gate doctor` reports cheap-to-fix problems: missing vulnerability gates, CI
  gaps, superseded tooling, lockfile collisions and stale action pins.
  Read-only, and exits 0 either way.

- `--tail`, `--log`, `--quiet`, `--version` and `--help`.

- Logs are created 0600 in a 0700 directory, and an existing directory with a
  looser mode is tightened on use. A directory named with `--log` is never
  re-permissioned.

- Every log ends with a `[gate]` trailer line recording the exit status and
  duration, after the command's own output.
