# Changelog

Versions follow [Semantic Versioning](https://semver.org). Before 1.0, a minor version can change the protocol,
`stormo.yaml` or the output: it says so here.

## 0.3.0 (2026-12-28)

**What can break**

- A job's folder is now a git repository. `git init && git add -A && git commit` in a job finds nothing to commit and
  fails: remove it, or put `rm -rf .git` before it.
- `go build` in a container with another user stops with `error obtaining VCS status`: add `-buildvcs=false`.
- A tool that installs git hooks in the `setup` now finds a repository. Husky is told not to (`HUSKY=0`); if another
  writes files, a warning names them and the setup runs at every job: add them to `cache_dirs`.
- A job that reaches its `timeout` is no longer run again by itself. It ends at once as `infra_failed`.
- What reads the text of a result must look again. A command ended by a signal exits with 128 plus its number and
  says its name, such as `run exited with code 139 (segmentation fault)`, not -1. A timeout also says how long nothing
  had been printed. `next:` says what to do by the cause. The title says `attempt 2` for a job that was run again. A
  failed result has two new parts, `hint` and `end of the log`. `status` and the reasons of a waiting job say
  `offline for 4 days`, and `never connected`. A speed not known yet says `too few recent runs to tell (2 of 5)`.
- A node now empties folders that no job used for 30 days, caches included: the next job there is cold.
  `--keep-folders 0` keeps them.
- `init` now writes `uv`, `poetry` and `composer` in `needs.tools`. A coordinator older than 0.3 refuses such a job
  with `uv missing`.

**New**

- `stormo update` replaces the program with a release signed by the maintainer and restarts its services, waiting for
  the jobs of the node; if a service does not work, the program of before returns. `--check` only says what there is:
  [updating](docs/operations.md#updating).
- A job gets `STORMO_JOB=true`: `stormo update` refuses to run in one, which it would end halfway.
- `stormo doctor` and `stormo status` say which computers run another release than the coordinator, and where to run
  `stormo update`; `stormo service status` says which version runs. The answers of the coordinator to an accepted token
  carry its version, in `Stormo-Version`.
- The checksums of a release are signed, in `SHA256SUMS.sig`: [the signature](docs/install.md#the-signature).
- A job runs in a git repository with one commit that holds the copy, so `git diff --exit-code`, `git status` and
  `git ls-files` work; history does not: [git in a job](docs/copy.md#git-in-a-job). The job also gets `STORMO_COMMIT`
  and `STORMO_DIRTY`. It needs a 0.3 agent on the node. Tried with git 2.54 on macOS and 2.39 on Linux.
- `shards: 4` on a job with a `junit` suite runs it in four parts, on the computers that are free, with one result:
  [parts of a suite](docs/configuration.md#parts-of-a-suite), which also says what a success cannot see. The runner
  commands there were tried only in small trials.
- `stormo results` with `--check` takes several ids. A result says in `tests.set` and `tests.all` which tests ran and
  which there were.
- `needs.tools` takes any command, such as `psql: "*"`: the job goes only to a node that has it in its `PATH`.
- `stormo server --url` takes several addresses, with commas. The coordinator also tells clients and nodes where it
  can be found: they use these addresses by themselves when the one in their configuration does not answer.
- A failed result shows the last lines of its log and, when the cause is known, a hint. With `--json`: `hint`,
  `log_end` and `next.text`.
- `stormo agent --keep-folders` (30d). With the disk short of `--min-free-disk`, a node empties one folder at a time,
  unused for a day at least. `stormo doctor` says how much the folders take.
- `stormo status` says since when a node is offline.

**Changed**

- A named pipe that a job left in the place of a folder or a file could stop a node, or a command on its computer,
  for ever.
- A job could leave in its folder what refused every later job of the project: a `meta/lock` that is not a file, or a
  broken git store. The next job now removes them.
- Who had many jobs that ask for commands could keep those of others from being looked for. The questions to the
  nodes now take turns by person.
- Text that a person cannot see, such as Unicode tags, is taken out of what a result says.
- The hints about a missing command say to install it only if the project uses it.
- A node checks a copy that has not changed faster: about four times, with 20,000 files on a Mac.
- An upload that is cut gives up only after two rounds in a row that bring no file.
- golang.org/x/sys 0.51.0.

**For who updates**

- The step to 0.3.0 is by hand on every computer: `stormo update` comes with it, and does the next ones.
- Update the coordinator first, then the nodes, then the clients. The protocol is the same, so older nodes and clients
  go on working meanwhile.
- Before `shards` goes in a `stormo.yaml`, update the coordinator, the nodes and everybody who uses the project: an
  older client refuses the file. A script that reads `run --json` gets several jobs for such a job, not one.
- A command in `needs.tools` needs a 0.3 coordinator and a 0.3 agent on the node.
- A client of 0.2.0 refuses an access string that holds more than one address.
- To go back to 0.2.0: install the coordinator again with one address in `--url`, or it does not start. Take
  `--keep-folders` out of the agent's service, and out of `stormo.yaml` what 0.2.0 does not know.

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
