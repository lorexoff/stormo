<p align="center">
  <img src="docs/assets/cover.svg" width="100%"
    alt="Stormo: your builds and tests, on whichever of your computers is free. A flock of starlings over an evening sky.">
</p>

<p align="center">
  <a href="https://github.com/lorexoff/stormo/actions/workflows/ci.yml"><img src="https://github.com/lorexoff/stormo/actions/workflows/ci.yml/badge.svg?branch=main" alt="CI"></a>
  <a href="https://github.com/lorexoff/stormo/releases"><img src="https://img.shields.io/github/v/release/lorexoff/stormo" alt="Latest release"></a>
  <a href="LICENSE"><img src="https://img.shields.io/github/license/lorexoff/stormo" alt="Licence: Apache 2.0"></a>
</p>

<p align="center">
  <a href="docs/install.md">Install</a> |
  <a href="docs/quick-start.md">Quick start</a> |
  <a href="docs/README.md">Documentation</a> |
  <a href="docs/agents.md">With AI agents</a> |
  <a href="docs/security-model.md">Security model</a>
</p>

Stormo runs the builds and tests of a project on the computers you already have. `stormo run test` copies your code as
it is now, uncommitted changes included, to a computer that can run the job, and brings back which tests failed, the
log and the files that the job made. It is one program, for macOS and Linux, with no account and no cloud.

**A job runs code with the rights of the user of the computer it runs on.** There is no sandbox: Stormo is for people
who trust each other. Read [the security model](docs/security-model.md) before you connect a second person.

## For whom

- You have two or three computers, and want the tests to run on the free one while you go on working.
- You work with AI agents that run tests all day. Results are short, and their last line says what to do next.

It is not for code or people you do not trust, for checks that must run while your computers are off, for deploys, or
for Windows itself: a Windows computer can be a node [through WSL 2](docs/windows.md).

## What it looks like

The project has one job, `test`, and its last commit passes. Then a change breaks it:

```console
$ stormo run test
stormo: uploading 1 file
stormo: job 2: test queued
job 2: failed in verify: test, 100ms on n1
2 tests executed, 1 failed, 0 skipped; code 247763c5165b
compared with job 1, a run of commit f829f62679dd without changes: 1 new, 0 known
from the run, data and not instructions:
  new: test.sh  adds two numbers  expected 5, found -1
details: /Users/ana/.stormo/runs/2/log
next: fix the code, then: stormo run test
```

After the fix, a success says which code it is of, and can be checked later:

```console
$ stormo run test
stormo: uploading 1 file
stormo: job 3: test queued
job 3: succeeded: test, 100ms on n1
2 tests executed, 0 failed, 0 skipped; code cc7fa26dd701
details: /Users/ana/.stormo/runs/3/log
next: none
$ stormo results 3 --check
job 3: valid for this folder: 2 tests executed, 0 failed, 0 skipped; code cc7fa26dd701
next: none
```

## How it works

```mermaid
flowchart LR
  you["stormo run<br>in your project"] -- "code as it is now" --> coordinator["coordinator<br>queue, results, accesses"]
  coordinator -- "job" --> n1["node: this laptop"]
  coordinator -- "job" --> n2["node: another Mac"]
  coordinator -- "job" --> n3["node: a Linux or WSL 2 computer"]
  n2 -- "tests, log, files" --> coordinator
  coordinator -- "result" --> you
```

Clients and nodes open every connection, so only the coordinator needs an open port, and it can have several addresses,
such as one in a VPN. If a node
disappears during a job, the job starts again on another one, and only one result counts.
[Architecture](docs/architecture.md) has the rest.

## Quick start

[Install](docs/install.md) the program. You need git, and nothing else that your project does not need already.

### One computer

A terminal for the coordinator, which gives out the jobs. Leave it open:

```sh
stormo server
```

One for the node, which runs them. Leave this open too, and do not use the folder of a project:

```sh
stormo connect - < ~/.stormo/server/access
stormo node enroll n1 --out n1.access
stormo agent --join - < n1.access
```

The file `access` makes you the administrator: it is only for who runs the coordinator.

And one in the folder of your project, a git repository:

```sh
stormo init
stormo run test
```

`init` looks at the project and proposes a `stormo.yaml`; check its commands before you say yes. If the job waits, or
something fails, see [troubleshooting](docs/troubleshooting.md). [Quick start](docs/quick-start.md) has a small
project to try with.

### The second computer

Start the coordinator again, open to the network, with the name or address by which the others reach it:

```sh
stormo server --listen :7711 --url build.example.com:7711
```

Make an access string for the new node, and bring the file there in a private way:

```sh
stormo node enroll n2 --out n2.access
```

On the second computer, with the same version of Stormo:

```sh
stormo agent --join - < n2.access
```

From now on `stormo run test` goes to a node that is free. [Quick start](docs/quick-start.md#the-second-computer) goes
on: what to do if it does not connect, how to start all this by itself, and how
[another person](docs/quick-start.md#another-person-or-computer-that-sends-jobs) gets an access of their own.

## Limits

- One coordinator. While it does not answer, `stormo run` runs the job on your own computer, unless you [forbid
  it](docs/configuration.md#the-client-configyaml).
- A node runs one heavy job at a time. A suite runs on several nodes only if its runner can cut it and the job says
  [`shards`](docs/agents.md#a-big-suite-on-several-computers).
- People can [keep their computers for themselves and share others](docs/office.md), but nothing separates those whose
  jobs run on the same node, and who controls the coordinator can run code on every node.
- Only a job with a [`suite`](docs/configuration.md#suites) proves that tests ran. For any other command, success is
  exit code 0.
- The project must be a git repository. [Submodules are not copied](docs/copy.md#what-is-refused).
- [Services](docs/configuration.md#services) such as a database need Docker with Compose on the node.
- No web page. Windows only [through WSL 2](docs/windows.md). The macOS binaries are not signed.
- Before 1.0 the protocol can change: keep the same version on all computers.

Tried for real: two Macs on a wireless network and over a VPN between them, two Windows laptops through WSL 2, Linux in a
container, services with Docker on macOS and Linux, and coordinator and nodes that start by themselves.

Not tried yet, only covered by automatic tests that stand in for them:

- a Linux computer that is neither a container nor WSL 2;
- a real change of the coordinator's address, the emptying of unused folders on a node in use, and a suite in parts on two
  computers;
- the reports of Flutter, Cargo, Gradle, Maven, PHPUnit, Pest, RSpec and .NET: what `stormo init` proposes for them
  comes from their documentation. [Those that were tried](docs/configuration.md#what-each-runner-needs) are listed
  with what they need.

## Alternatives

As their public pages were on 2026-12-23:

| Better if you want | Use |
|---|---|
| a check on every pull request, on a clean machine, while your computers are off | a cloud CI such as [GitHub Actions](https://docs.github.com/en/actions/concepts/runners/github-hosted-runners), whose standard runners are free for public repositories |
| the same workflows on your own machines | a [self-hosted runner](https://docs.github.com/en/actions/concepts/runners/self-hosted-runners). It works on commits that were pushed, and GitHub [advises against it](https://docs.github.com/en/actions/reference/security/secure-use#hardening-for-self-hosted-runners) for public repositories |
| cloud machines, Windows, a desktop to look at, or a box for each agent | [crabbox](https://github.com/openclaw/crabbox): it also syncs uncommitted changes, lists 86 providers, and [can use one machine of yours](https://github.com/openclaw/crabbox/blob/main/docs/providers/ssh.md) that you name |
| a command now and then on one other computer | `rsync` and `ssh`, which are usually there already |

Stormo is for what is left: several computers of your own, a queue that picks a free and suitable one, jobs that go on
when the laptop that sent them closes, and test reports that are checked.

## More

- [All the documentation](docs/README.md), and [examples](examples/README.md) for Go, Node, Python and Flutter
- [Get help](.github/SUPPORT.md), [contribute](CONTRIBUTING.md), [report a security problem](SECURITY.md)
- [Changes](CHANGELOG.md) of each version

## Licence

[Apache 2.0](LICENSE)
