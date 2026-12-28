# Architecture

One program with three roles. Clients and nodes open the connections, always to the coordinator:

```
stormo run  ──►  stormo server  ◄──  stormo agent   on each node
client           queue, results,     folders of the projects,
                 accesses            services, commands, reports
```

| Role | Keeps | In `~/.stormo` |
|---|---|---|
| Client | its connection, an index of the files already read, logs and artifacts of its runs | `config.yaml`, `cache`, `runs` |
| Coordinator | database, code by content, logs and artifacts | `server` |
| Node | its registration, a folder for each project, results not delivered yet | `agent`, `secrets` |

## The life of a job

1. **Copy.** `stormo run` lists [the files of the project](copy.md) with git and takes the SHA-256 of each. The list
   has a hash too: it is the `code` of a result. The coordinator says which contents it lacks, and gets only those,
   [in one stream](decisions/one-compressed-stream.md).
2. **Queue.** The coordinator checks the job again and refuses it at once if no node could ever run it. The same job
   on the same code, sent again by the same access while the first is not over, is the same job: the second command
   waits for it too.
3. **Choice.** People take turns, and so do the folders of each: see below.
4. **Run.** The node brings its folder of the project up to date, runs [the setup](configuration.md#the-two-setups) if
   needed, starts the services, runs the command and reads the reports. One runner does this, on a node and on your
   own computer.
5. **Delivery.** Log, artifacts and result go to the coordinator, and from there to the client. A node that cannot
   deliver keeps them on its disk and tries again, also after a restart.

Closing the client stops none of this.

## Which job

1. The person served least recently: `ana` and `ana.agent` are one. A node that takes only one's own jobs costs no turn.
2. Of that person, a job without `--node` that at most one common node could ever run: elsewhere it cannot go.
3. Then the folder served least recently, and there the oldest job. One that no node can take now is passed over.

Who is new enters behind. After a restart of the coordinator all are new, and enter in the order of their jobs.

One large burst from one folder can wait longer than it would with the oldest job first.

## Which node

A node is **suitable** if it takes the jobs of this person and has the system, tools, devices and secrets that the job
needs. A job without any suitable node is refused with exit code 3; the answer ends with the nodes that are only for
others. While a job waits, its reason does not name those. Among the suitable ones, a node can be **used now** if it is online, not drained,
has a free place and enough disk, and for a heavy job also enough free memory and processor.

Of those that can be used now, Stormo prefers one on which this job has not failed, then a common one, which spares the
computer that somebody sits at, then one that has the folder of the project ready for this person, then the one that
runs the fewest jobs, then the one with the most processors, then the least loaded.

While none can be used, the job waits:

| All the suitable nodes are | It waits |
|---|---|
| busy with other jobs | until one is free: every job has a time limit |
| free, but short of disk, memory or processor, or on battery with `--power require` | 30 minutes |
| off or drained | 2 minutes |

Then it ends with exit code 3.

## Attempts

A run of a job on a node is an attempt. If the machine fails, not the code, the job starts again, on another node if
there is one, up to three attempts in all:

| Failed because of | Again |
|---|---|
| a node that disappeared, memory, disk, the copy, services, a program that is not there, an agent that was stopped | yes |
| the setup | once |
| the command, the tests, missing artifacts, the configuration, the time limit | no |

With `retry: never`, a job that has started never starts again. What happens when a node disappears, and why a job can
for a moment run twice but has one result, is in [leases](decisions/leases.md).

## Code

| Package | Does |
|---|---|
| `internal/cli` | the commands |
| `internal/api`, `internal/tlsid` | what the parts send each other; certificates and access strings |
| `internal/config` | `stormo.yaml` and the services file |
| `internal/snapshot` | the copy of the project, on the client |
| `internal/server`, `internal/store`, `internal/archive`, `internal/sched` | the coordinator: requests, database, contents, choice of the node |
| `internal/agent` | the node: heartbeats, requests for work, delivery |
| `internal/runner`, `internal/workspace`, `internal/services`, `internal/report`, `internal/mask`, `internal/nowait` | a job: commands, folder, containers, reports, hidden secrets, files that a job may have replaced |
| `internal/platform`, `internal/service` | what differs between macOS and Linux |
| `internal/sim` | a simulation of nodes and networks that fail, for the tests |

## Speed

What a user waits for beyond the command of the job, on a MacBook Air M4, with a project of 6,400 files and a simulated
line of 1 Gb/s with 2 ms there and back:

| Run | Time |
|---|---|
| the first, with every file to copy | 2.3 s |
| with one file changed since the last, median of 9 | 0.77 s |

Repeat it with `make bench`, on a computer that does nothing else: it prints the load too.

Between two such computers on a wireless network, with 6 ms there and back at best and 17 ms on average, 6,400 files
and 84 MB, each time with new contents. Medians of 3 first copies and 9 changes:

| | Stormo, with a job that does nothing | `rsync -a` over ssh, the copy alone |
|---|---|---|
| the first | 3.7 s | 3.9 s |
| with one file changed | 0.92 s | 0.71 s |

A run asks the coordinator about ten times, one after the other, so a far one costs more: with a simulated line of
20 Mb/s and 100 ms, a run with one file changed takes 2.1 s, and a first copy as long as the line needs.
