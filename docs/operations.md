# Running a coordinator

Paths are those of the defaults: the data directory is `~/.stormo/server`, or what `stormo server --data` says.

## The coordinator

It belongs on a computer that is on when the others work. It needs little of it, but a disk with room for the code,
logs and artifacts of the jobs: see [what is deleted](#what-is-deleted). There is one, with no spare: while it is off,
nodes finish the jobs they have and deliver the results when it is back, and clients [run jobs on their own computer
or refuse to](configuration.md#the-client-configyaml).

[Quick start](quick-start.md#the-second-computer) opens it to the network. `stormo server --help` has every option.

## Another address

The address of the coordinator is in each access string, and from there in the configuration of each client and node.
When it changes, start the coordinator with the new `--url`, for the strings to come. On each client, write it in
`~/.stormo/config.yaml`; on each node in `~/.stormo/agent/config.yaml`, and start the agent again:

```yaml
coordinator: https://198.51.100.10:7711
```

Leave the other lines as they are. The fingerprint is that of the key, not of the address: another coordinator at that
address is refused. With a certificate of yours, the new name must be one of the certificate.

Until then a client does not find the coordinator, and [runs jobs on its own computer or refuses
to](configuration.md#the-client-configyaml). Nodes try again by themselves, but only at the address they have.

## Certificates

At the first start the coordinator makes a key and a certificate that never expires. An access string carries the
fingerprint of the key, and who uses it talks to that key only: there is nothing to renew or to trust by hand. The key
is the identity: if you lose it, every client and node has to be told the new one, as after a [restore](#restore).

With a certificate of yours, `stormo server --tls-cert cert.pem --tls-key key.pem`, there is no fingerprint: clients
and nodes check it as a browser does, so the name in `--url` must be one of the certificate. After a renewal in the
same files the new one is used within a minute, with no restart.

## Accesses

The string in `~/.stormo/server/access` is that of `local`, the administrator, and only for who runs the coordinator.
Everybody else, and each computer that sends jobs, gets one of their own, with the least role that will do. For most it
is `user`:

```console
$ stormo token create ana --role user --expires 90d --out ana.access
stormo: access string of ana written to ana.access, not shown again: who gets it gives it to "stormo connect -"
$ stormo token list
NAME        ROLE    STATE  CREATED           EXPIRES           LAST USED
ana         user    valid  2026-12-23 01:19  2027-03-23 01:19  never
local       admin   valid  2026-12-23 01:18  never             2026-12-23 01:18
prometheus  viewer  valid  2026-12-23 01:19  never             never
```

Give the file in a private way. On the other side, `stormo connect - < ana.access`, or `stormo connect --replace -` in
place of an earlier one. [What each role may do](security-model.md#roles) is in the security model.

`stormo token revoke ana` ends an access at once and cancels its unfinished jobs. It names the other accesses of the
same person that are still valid, and the nodes that are left to nobody, with the command that removes them. With an
administrator go the strings for nodes that nobody has used yet. A name is [never used
twice](decisions/names-never-reused.md): to change a token, make an access with another name of the same person, such
as `ana.2`, and revoke the old one.

What stands before the first dot of a name is the person: `ana.agent` is of `ana`. `stormo cancel 12 13` cancels your
jobs and those of the accesses under your name: `ana` can cancel those of `ana.agent`, not the reverse.

An access can have 1000 jobs that are not over, and an access, or a node, 128 requests open at once: what to do [when
one is reached](troubleshooting.md#the-coordinator-refuses).

If no admin access works, make one on the coordinator's computer, as the user that runs it:

```sh
stormo token create rescue --role admin --data ~/.stormo/server --out rescue.access
```

`stormo audit` shows who did what with jobs, nodes and accesses: 10,000 rows at most, and the command for those before,
with `--until`.

## Nodes

| To | Do |
|---|---|
| stop a computer for a while | `stormo node drain n1`, wait for its jobs to end, and later `stormo node resume n1` |
| take it away for good | `stormo node drain n1`, wait, then `stormo node remove n1` |
| give its name to another computer, or join it again | `stormo node enroll n1 --replace`, then `stormo agent --join -` there |

A list of [whose jobs a node takes](office.md) that lets in somebody new drains the node until `stormo node resume`,
which says whose jobs it takes from then on. A node drained so while nobody changed its list calls for a new token:
somebody else may have it.

Without the drain, a removed node can go on with a job for up to a minute while another node starts it again. After a
replacement, a job that the old computer was running starts again about 75 seconds later.

One agent per computer is enough: `--max-jobs` lets it run more jobs. A second one needs another `STORMO_HOME`. Neither
touches the containers of the other, but each counts only its own jobs, so together they can start too many.

The containers and volumes of a job are the Compose project `stormo-<owner>-<job>`. The owner is 12 characters made from
the path of the folder the jobs run in and from a random id in its file `.owner`. An agent removes only what has its own
owner: a project of yours called `stormo-7` stays, and so do those of another computer that uses the same Docker server.
Without that file, a new owner begins and what the old one left is yours to remove.

The folders of the projects, with their caches, stay in `~/.stormo/agent/work`: nothing deletes them. To free space, stop
the agent and delete the folder of a project there; the next job makes it again.

Each person has their own folder for a project: `ana` and `ana.agent` share `web@ana`, `bob` has `web@bob`, and `local`
has `web`. The first job of each runs the setup and takes its own disk.

## Speed of the computers

`stormo status` says how long each computer takes for the same jobs, beside one of them: `speed: about 1.6 times as long
as pc-1 for the same jobs (6 runs)`. It only tells: it does not choose where a job goes, excludes no computer and makes
no job wait.

Each computer is compared, on the jobs that both ran, with the one that comes out fastest over all its jobs, which on
the jobs of those two only can be the slower one. Jobs are told apart by project and name, and those sent with
`--node` count too. A run counts if it succeeded, ran the whole job and not `--fresh`, had other jobs beside for at
most a quarter of its time, and the coordinator did not sleep meanwhile. Only the last 40 attempts of each computer
are looked at, among the last 5000 of all, so that a long history does not slow the coordinator. A number takes 5 runs
of jobs that the other one ran too; until then it says `not known yet`, and a computer that shares no job with it has
no line. A computer replaced under the same name keeps the runs of the old one until they are 40 attempts behind.

## Services

`stormo service install server` and `stormo service install agent` make a LaunchAgent on macOS and a systemd user unit
on Linux, for your user and never for root. What follows `--` is passed to the program:

```sh
stormo service install agent -- --max-jobs 2 --power require
```

- An agent must have joined before: a service never gets an access string.
- The service gets the `PATH` of your login shell at that moment. After you install a tool in a new folder, install
  the service again, or add the folder with `--path-extra`.
- `stormo service restart agent` (or `server`) stops it and starts it again with the file it has. A running job is
  stopped with its agent.
- To change options, or the `PATH` of the service, install again with all of them: the new file replaces the old one.
- On a Mac that nobody has logged in to on its screen, the service cannot start: log in there once. SSH is not enough.
- On Linux it stops when you log out, until you run `loginctl enable-linger`.
- A laptop that sleeps runs nothing: `stormo doctor` on the node says what puts it to sleep.
- The path of the program is kept as it was called, links included, so a package manager can update what is behind it.

`stormo service status` tells the state, the file and the log; `stormo service uninstall agent` removes it.

## Updating

Keep the same version on all computers: one with another protocol is refused, with an error that says which side to
update. When no job runs, replace the program on each, the coordinator first, then run `stormo service restart server`
or `stormo service restart agent`: the services keep their options. `stormo status` says which nodes have another
version.

An agent of 0.1.0 does not start while its `config.yaml` has the line `only`: take it out before going back, and the
computer is then everybody's.

Move the new program over the old one with `mv`, do not copy it with `cp`: macOS ends at once, with `Killed: 9`, a
program whose file was written over.

The coordinator updates its database at the start and first keeps a copy beside it, `stormo.db.v<number>.bak`. An
older program refuses a newer database: to go back, [restore](#restore) a copy made before.

## Backup

```sh
stormo server backup stormo-backup.db                  # the database
stormo server backup stormo-backup.tar --with-files    # everything
```

Run it on the coordinator's machine, as the user that runs the coordinator, which may keep running. The file has mode
600 and appears once complete; write it outside the data directory.

The database holds jobs, nodes, accesses and the audit log, with hashes of the tokens and no token. It does not hold
the code, logs and artifacts of the jobs, `api-token`, `key.pem` and `cert.pem`: the jobs that wait or run at that moment
cannot run after a restore. `--with-files` adds all of these: then the file holds the API token and the key, so keep it as
you keep them. A certificate given with `--tls-cert` is in neither: keep your own copy.

## Restore

1. Stop the coordinator (`stormo service uninstall server`, or end `stormo server`).
2. Move the data directory aside and make it anew:

   ```sh
   mv ~/.stormo/server ~/.stormo/server.old
   mkdir -m 700 ~/.stormo/server
   ```

3. Put the copy in it. An archive made with `--with-files`:

   ```sh
   tar -xpf stormo-backup.tar -C ~/.stormo/server
   ```

   A database alone:

   ```sh
   cp stormo-backup.db ~/.stormo/server/stormo.db
   chmod 600 ~/.stormo/server/stormo.db
   ```

   With a database alone, copy `api-token`, `key.pem` and `cert.pem` from `server.old` too, if they are still there.
   Without them the coordinator makes new ones and says the new `certificate fingerprint` at its start. The tokens of
   clients and nodes still work, but they do not trust the new key: on each, write that fingerprint in
   `~/.stormo/config.yaml` (client) or `~/.stormo/agent/config.yaml` (node, and start the agent again). Or give out new
   access strings: `stormo token create` with another name, because one is never given twice, and
   `stormo node enroll <name> --replace`.

4. Start the coordinator (`stormo server`, or `stormo service install server` with the options of before).
5. Look at `stormo token list`, `stormo status` and `stormo audit --since 30d`, and take away what should not be there:
   the coordinator knows nothing of what was done after the copy.

   - An access revoked after it is valid again: revoke it again. One created after it is unknown: create it again; its name
     is free.
   - A node removed after it is a node again, with its old token: remove it again.
   - A node that joined, or was replaced, after it is refused: enroll it again, with `--replace` if `stormo status` lists it.

What happens to the jobs:

- With an archive made with `--with-files`, those that waited or ran at the time of the copy run again, also if they had
  ended since. One with `retry: never` that ran then is not run again: it ends as `infra_failed`, unless its node still has it.
- With a database alone their code is missing: they fail with the cause `sync`, unless the node that ran one still has it.
  Cancel them and submit again those you need. Earlier jobs have no log and no artifacts.
- Those submitted after the copy are unknown. Their numbers are not given again: new ones start a million later. A
  command that was waiting for one says that the coordinator was restored.

## What is deleted

Once an hour, `stormo server` deletes:

| What | After | Option |
|---|---|---|
| Code of a job | 7 days from its end | `--keep-snapshots` |
| Logs and artifacts | 30 days from the end of the attempt, or with the job if that goes first | `--keep-files` |
| Finished jobs and their attempts | 180 days from their end | `--keep-history` |
| Rows of the audit log | 365 days | |

The least each option takes is one day. Nothing that a queued or running job needs is deleted, nor code uploaded in the
last 24 hours. After a jump of the clock of more than 7 days, which is also what a coordinator that was off for longer
sees, nothing is deleted for a day: a clock set wrong can be set right meanwhile.

The database file does not get smaller: the space of what was deleted is used again.

On a client, `stormo run` removes the folders under `~/.stormo/runs` in which nothing was written for 30 days.
If the last `stormo run` was more than 7 days away, on either side of now, it deletes nothing this time: the clock can be
wrong.

## Health and metrics

`GET /readyz` is open to anyone and answers `ready` (200) or `not ready` (503): the database answers and jobs are being
given out. `GET /healthz` says only that the process answers.

`GET /metrics` is in the text format of Prometheus and needs the token of an access of any role. Make one for it with
`stormo token create prometheus --role viewer`, give the string to `stormo connect -` with `STORMO_HOME` set to an empty
folder, and take `token` from the `config.yaml` written there.

```yaml
scrape_configs:
  - job_name: stormo
    scheme: https
    authorization: { credentials_file: /etc/prometheus/stormo-token }
    tls_config: { insecure_skip_verify: true } # the certificate of Stormo is its own; not needed with --tls-cert
    static_configs: [{ targets: ["build.example.com:7711"] }]
```

With `insecure_skip_verify` Prometheus sends its token without checking who answers: on a network you do not trust,
start the coordinator with `--tls-cert`.

Names of nodes and causes are labels; names of projects, jobs, accesses and tests are nowhere. Counters start again
with the coordinator.

| Metric | |
|---|---|
| `stormo_jobs_queued{reason}` | waiting jobs: `busy`, `resources`, `offline`, or `none` if just arrived |
| `stormo_jobs_running` | |
| `stormo_jobs_finished_total{state}` | |
| `stormo_job_wait_seconds` | histogram: submission to first start |
| `stormo_job_duration_seconds` | histogram: first start to end |
| `stormo_attempts_started_total` | |
| `stormo_attempts_failed_total{cause}` | |
| `stormo_nodes{state}` | `online`, `offline`, `drained` |
| `stormo_node_last_heartbeat_age_seconds{node}` | |
| `stormo_node_disk_free_bytes{node}` | |
| `stormo_data_bytes{part}` | `database`, `archive`, `leases`; the last two as of the last hourly pass |
| `stormo_data_free_bytes` | disk of the data directory |

## A node in a container

It works, with two things to know. Stormo reads the memory, the processors and the load of the whole machine, not the
limits of the container: with a limit of memory, give the node little to do with `--max-jobs 1`. And start the
container with `docker run --init`: otherwise nobody collects the processes that have ended, and their numbers run out
in the end.

## Limits of a node

`stormo agent` (or `stormo service install agent -- ...`) takes:

| Option | Default | |
|---|---|---|
| `--min-free-disk GiB` | 10 | with less free, no job |
| `--max-load N` | 1.5 | load per CPU from which no heavy job comes; 1000 for no limit |
| `--min-free-memory PERCENT` | 15 | with less RAM available, no heavy job |
| `--power ignore\|warn\|require` | warn | on battery: say nothing, say it, or get no job; running ones go on |

Whose jobs a node takes is not an option of the service: it is a list on the computer, `only` in
`~/.stormo/agent/config.yaml`. `stormo agent --join - --only ana` writes it at the join, and `stormo agent only ana`
later, with no restart: [share computers in an office](office.md).
