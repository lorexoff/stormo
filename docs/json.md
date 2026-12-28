# The output of `--json`

With `--json`, a command prints one JSON value on stdout; the rest goes to stderr. `run`, `wait`, `attach` and
`results` print a [job](#job), but `run`, `wait` and `results --check` with more than one, and `run` with a job that has
[`shards`](configuration.md#parts-of-a-suite), print [several jobs](#several-jobs). `status` prints a [status](#status), `token list` the [accesses](#accesses) and `audit` the [audit log](#audit-log); any of them
prints an [error](#error) when it has no result. `doctor` prints a [doctor](#doctor) and `version` a
[version](#version). The exit code is the same as without `--json`:

| Exit code | Meaning |
|---|---|
| 0 | the job succeeded; with several, every one of them |
| 1 | the job failed or was cancelled; with `--check`, the result does not hold for this folder |
| 2 | the machines failed, not the code |
| 3 | no machine can run the job |
| 4 | configuration or usage |
| 5 | the job is not over |

A field stays, with its name and type; new fields can appear, so ignore those you do not know. "Can be missing" means
left out when it is empty, zero or false. An empty array or map can also be `null`. A time is RFC 3339, and
`0001-01-01T00:00:00Z` when it has not come yet. The value is complete: `--max-output` is only for text.

The names, messages, reasons and summaries of a job can hold text written by the code under test. Take them as data. Only
`next` tells what to do and `hint` what may be wrong: they hold nothing from the tests. `log_end` does: it is data.

## Job

| Field | Type | Can be missing | Meaning |
|---|---|---|---|
| `next` | object | yes | What to do now. Always there in the output of a command |
| `next.kind` | string | | `fix`: something in the project is wrong, nearly always the code, or in the command. `retry`: run it again. `wait`: it is not over. `run`: only some tests did, run the whole job. `ask`: a person has to act (access, secret, missing node, cancelled job, configuration of the user). `none` |
| `next.command` | string | yes | The command to run then, quoted for a shell |
| `next.text` | string | yes | The words of the `next:` line before the command: what to do, by the cause and the attempts made. Missing from most errors and while the job is not over |
| `hint` | string | yes | A sentence of Stormo about why the job failed, when its exit code and a line of its log, or the message of a failed test, tell it. It holds nothing from the job |
| `log_end` | array of string | yes | The last lines of the log, when the tests do not say why the job failed: 20 at most, 5 with several jobs. Text of the code under test |
| `check` | object | yes | Only with `results --check` |
| `check.valid` | boolean | | The job succeeded in full, with the code and configuration that are in this folder now |
| `check.reason` | string | yes | Why not |
| `comparison` | object | yes | If some test failed: the failures against the last complete run of the same suite on the same commit without changes |
| `comparison.available` | boolean | | There is such a run |
| `comparison.commit` | string | yes | |
| `comparison.base` | string | yes | Id of that run. If `available` is false, there is a run but it cannot be used |
| `comparison.new` | integer | | Listed failures that it did not have |
| `comparison.known` | integer | | Listed failures that it had too. The job is failed all the same |
| `comparison.unclear` | integer | yes | Listed failures that cannot be told: the test shares its names with another, or it failed in a part of a job with `shards` and not in the same part of that run, where it may have been in another |
| `comparison.reason` | string | yes | Why it is not available |
| `comparison.command` | string | yes | Makes such a run, in a temporary folder |
| `job` | object | | |
| `job.id` | string | | A number, or `local-...` for a job that ran without the coordinator |
| `job.project` | string | | `project` of `stormo.yaml` |
| `job.name` | string | | Name of the job in `stormo.yaml` |
| `job.snapshot_id` | string | | SHA-256 that identifies the code the job ran on |
| `job.state` | string | | `queued`, `running`, `succeeded`, `failed`, `infra_failed`, `cancelled` or `no_node` |
| `job.node_id` | string | | Node of the current or last attempt; `local` for this machine |
| `job.outcome` | object | | The result, once the job is over |
| `job.outcome.success` | boolean | | |
| `job.outcome.cause` | string | yes | `command`, `artifacts`, `setup`, `timeout`, `config`, `node_lost`, `memory`, `disk`, `sync`, `services`, `tool`, `agent_stopped`, `coordinator` or `deadline` |
| `job.outcome.exit_code` | integer | | As in the table above, not the code of the command |
| `job.outcome.stage` | string | yes | Where it ended: `sync`, `setup`, `services`, `run`, `verify`, `artifacts` or `done` |
| `job.outcome.reason` | string | yes | Why it failed, if the tests do not say it |
| `job.outcome.summary` | string | yes | What there is to know beyond the tests, on one or more lines: the reason, warnings, what was not delivered |
| `job.outcome.tests` | object | yes | Only for a job with a `suite` whose reports were read |
| `job.outcome.tests.executed` | integer | | |
| `job.outcome.tests.failed` | integer | | All failures, also those not listed |
| `job.outcome.tests.skipped` | integer | | |
| `job.outcome.tests.set` | string | yes | Hash of the tests that ran, whatever their order and result: equal for the same ones. A node older than 0.3 does not say it |
| `job.outcome.tests.all` | string | yes | The same for all the tests in the reports, also the skipped ones |
| `job.outcome.tests.warnings` | integer | yes | Tests with a warning, or risky, whatever their result, and test files that Node counts as one test |
| `job.outcome.tests.incomplete` | boolean | yes | There can be more failures: a report is missing or in doubt, or a command failed without saying why |
| `job.outcome.tests.failures` | array of object | yes | The first 100 at most |
| `job.outcome.tests.failures[].package` | string | yes | Folder of the package with `pnpm-packages`, `classname` with `junit` |
| `job.outcome.tests.failures[].test` | string | | Name of the test; `suite` for a failure of the suite itself |
| `job.outcome.tests.failures[].file` | string | yes | File of the test from the root of the project, if known |
| `job.outcome.tests.failures[].line` | integer | yes | Line in that file, where the test failed if the report tells it |
| `job.outcome.tests.failures[].message` | string | | One line, 300 bytes at most |
| `job.outcome.tests.failures[].key` | string | yes | Identity of the test, from its whole package, file and name: the same in every run |
| `job.outcome.tests.failures[].cut` | string | yes | Which of `package`, `test` and `file`, with commas, `--failed` cannot ask for the test by: they were cut or cleaned, or no such file was found |
| `job.outcome.tests.failures[].shared` | boolean | yes | Another test that ran has the same names, so this one has no `status` |
| `job.outcome.tests.failures[].suite` | boolean | yes | The failure is of the suite itself, such as of its teardown, not of a test |
| `job.outcome.tests.failures[].status` | string | yes | `new` or `known`, if `comparison` is available |
| `job.outcome.tests.problems` | array of string | yes | Why the reports cannot be trusted, 20 at most: any of them fails the job |
| `job.outcome.tools` | map of string | yes | Version on the node of each tool in `needs.tools`; a command has none and is not here |
| `job.outcome.partial` | boolean | yes | Only some of the tests were asked for, with `--failed`: a success is not one of the whole job |
| `job.created` | time | | When it was submitted |
| `job.finished` | time | | |
| `job.wait` | string | | Why it is queued: `offline`, `busy`, `resources` or empty |
| `job.wait_reason` | string | | The same in words |
| `job.wait_since` | time | | |
| `job.failed` | map of time | | Last infrastructure failure of this job on each node |
| `job.commit` | string | yes | Commit of the folder it was submitted from |
| `job.dirty` | boolean | yes | That folder had changes since the commit |
| `job.only` | array of object | yes | The tests to repeat, with `--failed` |
| `job.only[].package` | string | yes | As in `job.outcome.tests.failures[]`, here and below |
| `job.only[].test` | string | | |
| `job.only[].file` | string | yes | |
| `job.only[].line` | integer | yes | Not used |
| `job.only[].message` | string | | Not used |
| `job.only[].key` | string | yes | |
| `job.only[].cut` | string | yes | |
| `job.only[].shared` | boolean | yes | Not used |
| `job.only[].suite` | boolean | yes | |
| `job.only[].status` | string | yes | Not used |
| `job.fresh` | boolean | | `--fresh` |
| `job.forced_node` | string | | `--node` |
| `job.setup` | string | | Setup command of the project |
| `job.key` | string | | Equal for jobs that run the same thing |
| `job.submitter` | string | | Name of the access that submitted it; also `local` for a job that ran without the coordinator |
| `job.source` | string | | Identifies the folder it was submitted from, without its path |
| `job.spec` | object | | The job of `stormo.yaml`, with the defaults applied |
| `job.spec.run` | string | yes | Command |
| `job.spec.setup` | string | yes | Setup command of the job |
| `job.spec.setup_secrets` | array of string | yes | Names of the secrets of that setup |
| `job.spec.secrets` | array of string | yes | Names of the secrets of the job |
| `job.spec.project_setup_secrets` | array of string | yes | Names of the secrets of the project setup |
| `job.spec.project_setup_inputs` | array of string | yes | Files whose change repeats the project setup |
| `job.spec.cwd` | string | yes | Folder of the command |
| `job.spec.weight` | string | yes | `heavy` or `light` |
| `job.spec.retry` | string | yes | `never`, or missing |
| `job.spec.needs` | object | | What a node must offer |
| `job.spec.needs.os` | array of string | yes | |
| `job.spec.needs.tools` | map of string | yes | Tool, or command, and version |
| `job.spec.needs.services` | array of string | yes | |
| `job.spec.needs.devices` | array of string | yes | |
| `job.spec.needs.location` | string | yes | `local`, or missing |
| `job.spec.env` | map of string | yes | Variables |
| `job.spec.suite` | object | yes | Test suite, instead of `run` |
| `job.spec.suite.type` | string | | `junit` or `pnpm-packages` |
| `job.spec.suite.run` | string | yes | |
| `job.spec.suite.reports` | array of string | yes | |
| `job.spec.suite.rerun` | string | yes | Command that runs only some tests, with `{{files}}`, `{{names}}` or `{{regex}}`. If it is a package script that joins its arguments, `{{files}}` is the safe choice |
| `job.spec.suite.filter` | array of string | yes | |
| `job.spec.suite.no_tests` | array of string | yes | |
| `job.spec.suite.require_executed` | array of object | yes | Tests that must have run |
| `job.spec.suite.require_executed[].field` | string | yes | |
| `job.spec.suite.require_executed[].match` | string | | |
| `job.spec.cache_dirs` | array of string | yes | |
| `job.spec.artifacts` | array of string | yes | |
| `job.spec.timeout` | integer | yes | Nanoseconds |
| `attempts` | array of object | | The runs of the job, oldest first |
| `attempts[].number` | integer | | Counts the started ones; 0 for one that never started |
| `attempts[].job_id` | string | | |
| `attempts[].node_id` | string | | |
| `attempts[].lease` | string | | Identifies the attempt; empty for a local job |
| `attempts[].state` | string | | `assigned`, `started`, `suspect`, `superseded` or `done` |
| `attempts[].cause` | string | | As `job.outcome.cause`; empty for a success |
| `attempts[].assigned` | time | | |
| `attempts[].started` | time | | |
| `attempts[].ended` | time | | |
| `attempts[].expires` | time | | When the node counts as silent |
| `attempts[].deadline` | time | | When the coordinator gives the attempt up |

## Several jobs

What `run`, `wait` and `results --check` print with more than one job, or with one that has `shards`: its parts are jobs. Whoever adds
`shards` to a job changes what a script reads from `run`. Else, with one they print a [job](#job).

| Field | Type | Can be missing | Meaning |
|---|---|---|---|
| `jobs` | array of object | | Every job asked for, in that order, each as in [job](#job). Its `next` is about it alone |
| `exit_code` | integer | | The exit code of the command, for all of them: the first of 5, 1, 4, 3 and 2 that a job has, and 0 only if every job succeeded in full, on the same code, and the parts of a job with `shards` are all there and ran different tests |
| `tests` | object | yes | The tests of all the jobs together. Missing if none has a `suite`, or if one that has does not tell its tests |
| `tests.executed` | integer | | |
| `tests.failed` | integer | | |
| `tests.skipped` | integer | | |
| `check` | object | yes | Only with `results --check` |
| `check.valid` | boolean | | As in a job, for all of them |
| `check.reason` | string | yes | Why not |
| `next` | object | yes | What to do now, for all of them. Always there in the output of a command |
| `next.kind` | string | | As in a job |
| `next.command` | string | yes | As in a job |
| `next.text` | string | yes | As in a job |

If there is no result of all of them, such as when a job is not known or ran on other code, or when a part is missing
or two ran the same tests, the value is an [error](#error).

## Error

| Field | Type | Can be missing | Meaning |
|---|---|---|---|
| `error` | string | | What went wrong, on one or more lines |
| `exit_code` | integer | | The exit code of the command |
| `next` | object | yes | What to do now, as in a job |
| `next.kind` | string | | As in a job |
| `next.command` | string | yes | As in a job |
| `next.text` | string | yes | As in a job |

## Status

| Field | Type | Can be missing | Meaning |
|---|---|---|---|
| `queued` | integer | | Jobs that wait |
| `running` | integer | | Jobs that run |
| `jobs` | array of object | | The queued and running ones, the last first, 20 at most |
| `jobs[].id` | string | | |
| `jobs[].submitter` | string | yes | Name of the access that sent it. Missing from an earlier coordinator |
| `jobs[].project` | string | | |
| `jobs[].name` | string | | |
| `jobs[].state` | string | | `queued` or `running` |
| `jobs[].node_id` | string | yes | |
| `jobs[].wait` | string | yes | Why a queued job waits: `offline`, `busy` or `resources` |
| `jobs[].wait_reason` | string | yes | The same in words |
| `version` | string | yes | Version of the coordinator, as in [version](#version). Missing from an earlier one |
| `access` | object | yes | The access that asks. Missing from an older coordinator |
| `access.name` | string | | |
| `access.role` | string | | `viewer`, `user` or `admin` |
| `access.expires` | time | | `0001-01-01T00:00:00Z` if it does not expire |
| `nodes` | array of object | | |
| `nodes[].id` | string | | Name |
| `nodes[].online` | boolean | | |
| `nodes[].drained` | boolean | | It gets no new jobs |
| `nodes[].last_seen` | time | | When it was last heard; `0001-01-01T00:00:00Z` if it never connected |
| `nodes[].heavy` | integer | | Heavy jobs it has now |
| `nodes[].light` | integer | | Light jobs it has now |
| `nodes[].projects` | array of string | | Folders it has ready, latest first: `web` is the project `web` for the jobs of `local`, `web@ana` for those of `ana`. Until 0.1.0 always the project alone |
| `nodes[].no_access` | array of string | yes | The names of `nodes[].info.limits.only` that cover no valid access |
| `nodes[].speed` | object | yes | How fast it is, compared on the jobs that both ran with the node that comes out fastest over all its jobs, which on those two nodes' jobs only can be the slower one (`times` is then under 1): only told, it does not choose where a job goes. Missing without such runs, and from an earlier coordinator |
| `nodes[].speed.times` | number | yes | How many times as long as that node, one decimal; `1` for that node. Missing while not known: it takes 5 recent runs of jobs that that node ran too |
| `nodes[].speed.than` | string | yes | That node. Missing for itself, and while not known |
| `nodes[].speed.runs` | integer | | Its runs of jobs that that node ran too; for itself, those that any other node ran |
| `nodes[].info` | object | | What the node says about itself |
| `nodes[].info.version` | string | yes | Version of its agent. Missing from an earlier one |
| `nodes[].info.os` | array of string | | |
| `nodes[].info.arch` | string | | |
| `nodes[].info.cpus` | integer | | |
| `nodes[].info.ram_bytes` | integer | | |
| `nodes[].info.ram_free` | integer | | Bytes |
| `nodes[].info.disk_free` | integer | | Bytes |
| `nodes[].info.load` | number | | Load average |
| `nodes[].info.tools` | map of string | | Versions; `unknown` if it could not be found in time |
| `nodes[].info.devices` | array of string | | |
| `nodes[].info.docker_running` | boolean | | |
| `nodes[].info.on_ac` | boolean | | Not on battery |
| `nodes[].info.power_issues` | array of string | | Settings that can put it to sleep |
| `nodes[].info.commands` | map of boolean | yes | Never told by the coordinator |
| `nodes[].info.secrets` | map of array of string | yes | Never told by the coordinator |
| `nodes[].info.limits` | object | yes | What the node was started with. Missing from an earlier agent |
| `nodes[].info.limits.min_disk_free` | integer | yes | Bytes; with less, no job. Missing: 10 GiB |
| `nodes[].info.limits.max_load` | number | yes | Load per CPU; from there, no heavy job. Missing: 1.5 |
| `nodes[].info.limits.min_memory_free` | number | yes | Fraction of the RAM; with less available, no heavy job. Missing: 0.15 |
| `nodes[].info.limits.power` | string | yes | `ignore`, `warn` or `require`. Missing: `warn` |
| `nodes[].info.limits.only` | array of string | yes | The accesses whose jobs it takes. Missing: all. It is `(invalid list)`, which covers no access, if the node sent what is not a list of names |

## Accesses

| Field | Type | Can be missing | Meaning |
|---|---|---|---|
| `tokens` | array of object | | By name, the revoked ones last |
| `tokens[].name` | string | | Never given twice. `local` is the one of the coordinator's data directory |
| `tokens[].role` | string | | `viewer`, `user` or `admin` |
| `tokens[].state` | string | | `valid`, `expired` or `revoked` |
| `tokens[].created` | time | | |
| `tokens[].expires` | time | | `0001-01-01T00:00:00Z` if it does not expire |
| `tokens[].last_used` | time | | To the minute |

## Audit log

| Field | Type | Can be missing | Meaning |
|---|---|---|---|
| `events` | array of object | | Oldest first, the last 10,000 at most |
| `events[].time` | time | | |
| `events[].who` | string | | `access:NAME`, `node:NAME`, `coordinator` for what it does by itself, `data-directory` for `token create --data`, `unknown` for refused requests of nobody known or of more than one access |
| `events[].action` | string | | `job.submitted`, `job.cancelled`, `job.finished`, `node.invited`, `node.joined`, `node.replaced`, `node.drained`, `node.resumed`, `node.widened` (its list let in somebody new, and that drained it; no row if it was drained already), `node.removed`, `node.uninvited` (invitations taken back with the admin that was revoked), `access.created`, `access.replaced` (`local` got a new token), `access.revoked` or `access.refused` |
| `events[].object` | string | yes | `job:ID`, `node:NAME` or `access:NAME` |
| `events[].outcome` | string | | `ok`, `refused`, or the state of a job that is over |
| `events[].detail` | string | yes | Project and name of a job, role of a new access, nodes of the invitations taken back, `replace` for an invitation that replaces a node, the old and the new list for `node.widened`, whose jobs the node takes from then on for `node.resumed` |
| `events[].count` | integer | | More than 1 only for `access.refused`, which has one row a minute at most, and `node.uninvited` |
| `more` | boolean | | There are older rows in the time asked for: `audit --until`, with the time of the first event, shows them |

## Doctor

`doctor --json` prints this. `exit_code` is 4 if a check fails, else 0; with wrong usage it prints an [error](#error).

| Field | Type | Can be missing | Meaning |
|---|---|---|---|
| `checks` | array of object | | What was looked at |
| `checks[].id` | string | | One of the ids below. They stay; new ones can appear |
| `checks[].status` | string | | `ok`, `warn` or `fail` |
| `checks[].detail` | string | | What was seen. The home folder of the user is written `~`, here and in `fix` |
| `checks[].fix` | string | yes | What solves it; left out when `ok` |
| `exit_code` | integer | | |

A check that does not apply, or could not be made, is left out. `*` is `client`, for the way of this machine to the
coordinator, or `node`, for that of its agent.

| Id | What it looks at |
|---|---|
| `client.config`, `node.config` | The configuration file |
| `*.coordinator` | The coordinator answers |
| `*.fingerprint` | Its certificate |
| `*.clock` | The two clocks |
| `*.protocol` | The two versions of the protocol |
| `client.access`, `node.registration` | The token is accepted |
| `client.role` | The name of the access and what its role may do; always `ok` |
| `client.expiry` | The access expires; `warn` in the last 7 days |
| `*.version` | This program, or the running agent, against the coordinator; `warn` only between two releases |
| `node.hold` | `stormo update`, or another process, keeps the node from taking jobs; only then |
| `project.file` | `stormo.yaml` |
| `git` | git and the repository |
| `node.service` | The service of the agent |
| `node.only` | Whose jobs the node takes; `warn` if everybody's, on the computer of the coordinator, when somebody else has an access or that cannot be known |
| `node.tools` | Build tools |
| `node.docker`, `node.compose` | Docker |
| `node.disk` | Free space |
| `node.power`, `node.sleep` | Power and sleep |
| `node.secrets` | The secrets the project asks for |
| `node.folders` | How many folders of projects the node keeps and what they take; always `ok` |

## Version

`version --json` prints this.

| Field | Type | Can be missing | Meaning |
|---|---|---|---|
| `version` | string | | Tag of a release or of `go install`; a pseudo-version or `(devel)` for another build |
| `commit` | string | yes | Commit of the source. Left out if the binary does not record it, as with `go install` |
| `modified` | boolean | | The source had changes since that commit |
| `protocol` | integer | | Version of the protocol between the machines: it must be the same on all of them |
| `go_version` | string | | Go that built the binary |
| `platform` | string | | As `linux/amd64` |
