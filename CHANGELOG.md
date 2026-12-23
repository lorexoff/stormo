# Changelog

Versions follow [Semantic Versioning](https://semver.org). Before 1.0, a minor version can change the protocol,
`stormo.yaml` or the output: it says so here.

## 0.1.0 (2026-12-23)

The first version, for macOS and Linux. Windows computers can be nodes [through WSL 2](docs/windows.md).

**Run**

- `stormo run` sends the current code, uncommitted changes included, to a free node that has what the job needs, or runs
  it on this computer while there is no coordinator.
- Only what changed is sent, in one compressed stream. An interrupted copy goes on from where it was.
- `stormo init` proposes a `stormo.yaml` for Go, Node, Python, Flutter, Rust, PHP, Ruby, Java and .NET projects.
- Services such as a database, new for each job, with Docker Compose.

**Results**

- A suite passes only if its reports show that the tests ran: JUnit XML of gotestsum, pytest, Vitest, Bun, Node, Jest and
  Mocha, and pnpm workspaces with Vitest.
- Failures that are new are told from those that were there before.
- `--failed` repeats only the tests that failed. `stormo results --check` says whether a success is still of this code.
- Short output for AI agents, with a last line that says what to do next. `--json` everywhere.

**Coordinator and nodes**

- A queue that picks the node by system, tools, load, memory and disk.
- A job that loses its node starts again on another one, and only one result counts.
- Start at login or boot with launchd and systemd.
- `stormo doctor` finds what is wrong with a computer, and says the command that solves it.
- Backup and restore, metrics for Prometheus, and limits on what is kept.

**Security**

- TLS 1.3 on every connection, with the certificate checked by its fingerprint.
- Accesses with three roles and an expiry, ended at once when revoked, and an audit log.
- Secrets stay on the nodes, and their values are hidden in logs and results.

What it does not do, and what was not tried yet, is in the [limits](README.md#limits).
