<h1 align="center">rethunk-gate-cli</h1>

<div align="center">

[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](LICENSE)
[![Go](https://img.shields.io/badge/go-1.27+-00ADD8?logo=go&logoColor=white)](go.mod)

</div>

---

`gate` runs a project's gates, captures every byte they write to a log, and
reports the verdict. The wrapped command's exit status passes through unchanged,
except 77 (automake SKIP): that gate is recorded skipped, the pass is partial,
and the run still exits 0.

A pipe through `tail` can invert a gate's verdict. `gate` keeps the status
authoritative and the log complete.

## Highlights

- Runs a project's gates, captures every byte they write to a log, and reports the verdict.
- The wrapped command's exit status passes through unchanged.
- Keeps that status authoritative and the log complete when a pipe through `tail` would invert the verdict.

## Quick start

```bash
make install && gate go test ./...
```

Install options and first run: [HUMANS.md](HUMANS.md#quick-start).

## Documentation

| Doc | Audience |
| --- | --- |
| [HUMANS.md](HUMANS.md) | Running and using `gate` |
| [docs/USAGE.md](docs/USAGE.md) | Detection, configuration, exit codes |
| [AGENTS.md](AGENTS.md) | Internals, invariants, and why |
| [CONTRIBUTING.md](CONTRIBUTING.md) | Process: commits, tests, docs |
| [CHANGELOG.md](CHANGELOG.md) | Release notes |
| [SECURITY.md](SECURITY.md) | Vulnerability disclosure |

## License

MIT. See [LICENSE](LICENSE). © 2026 Rethunk.Tech
