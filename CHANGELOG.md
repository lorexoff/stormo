# Changelog

Versions follow [Semantic Versioning](https://semver.org). Before 1.0, a minor version can change the protocol,
`stormo.yaml` or the output: it says so here.

## 0.2.0 (2026-12-24)

Several people can share some computers and keep others for themselves: [an office](docs/office.md).

**New**

- A node can take the jobs of some people only: `stormo agent --join - --only ana`, later `stormo agent only ana`. The
  list is on the computer, and `stormo node enroll --only` proposes it. A list that grows stops the node from getting
  jobs until `stormo node resume`.
- What stands before the first dot of an access is the person: `ana.agent` is of `ana`. `ana` can cancel the jobs of
  `ana.agent`, and `stormo cancel` takes several jobs.
- People take turns: the one served least recently goes first, then their folder served least recently. Common
  computers are chosen before reserved ones.
- Each person has their own folder for a project on a node.
- `stormo status` says who sent a job, whom each computer is for, names that no access has and nodes of another
  version. `--brief` counts the nodes you can use.
- `stormo service restart server|agent`: after an update, without installing again.
- A job goes to the free computer that runs the fewest jobs, then to the one with the most processors. Before, a load
  of a hundredth could send it to the slower one.
- `stormo status` says the processors of each computer, and how long it takes for the same jobs as the fastest, once
  they have run enough of them. The second is only told: it chooses nothing.
- `stormo run web1 web2 web3 web4` runs several jobs on one copy of the code and gives one result; `stormo wait 61 62`
  waits for several. It is green only if each of them ran in full and succeeded, on the same code.
- A computer that is full for its own `--max-jobs` says so, instead of `not asking for work`.

**Security**

These are in 0.1.0. Updating the coordinator already helps.

- Text sent by a node reached the terminal of `stormo status` as it was, escape codes and false lines included. Who
  controls a node, or has its token, could do it.
- There was no limit on open requests, on the queue or on the size of a job: somebody with an access, or a node, could
  fill the memory or the queue of the coordinator. Now an access or a node has 128 requests open at most, an access 1000
  unfinished jobs, and a job takes 64 KiB at most.
- Revoking an access did not end its jobs: those queued still ran.
- The coordinator took the word of a node for a success. Now a suite needs tests that ran, none of them failed, and a job
  exit code 0; else it counts as a fault of the node, and the job is tried again. This stops a node with a defect, not one
  that invents the numbers.

**For who updates**

- Update the coordinator first, then the others when you like. A node with a list asks for no work from a coordinator
  of 0.1.0, and a coordinator of 0.1.0 does not cancel jobs on revoke.
- A person who is not `local` starts with one cold run of each project on each node, and takes more disk. The old
  folders are now of `local` only.
- `stormo token revoke` now cancels the unfinished jobs of the access.
- The person is what stands before the first dot: `laptop` and `ana-2`, names that the documents of 0.1.0 proposed,
  count as other people than `local` and `ana`. Make `local.laptop` or `ana.2` and revoke the old one, or put both names
  in the lists.
- In `stormo status --json`, `nodes[].projects` names the folder of a person as `web@ana`; only those of `local` are
  still `web`.
- An agent of 0.1.0 does not start with a `config.yaml` that has a list.
- Once two people have access, `stormo node enroll` asks for `--only` or `--common`.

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
