# Configuration

| File | Where | Holds |
|---|---|---|
| [`stormo.yaml`](#the-project-stormoyaml) | root of the project | its jobs |
| [`stormo.services.yml`](#services) | root of the project, if a job needs services | a Compose file |
| [`config.yaml`](#the-client-configyaml) | `~/.stormo` on each client | which coordinator to use |
| `addresses.json` | beside each `config.yaml` | [other addresses](operations.md#another-address) of the coordinator; written by Stormo |
| [`<project>.env`](#secrets) | `~/.stormo/secrets` on each node | the secrets of a project |

The options of the coordinator and of a node are in [operations](operations.md).

`stormo init` proposes a `stormo.yaml` and `stormo validate` checks it. A mistake ends with exit code 4 before
anything runs, and an unknown key is a mistake too: it says the line and the closest key.

## The project: `stormo.yaml`

```yaml stormo.yaml
version: 1
project: example
setup:
  run: npm ci
  secrets: [NPM_TOKEN]
  inputs: [scripts/postinstall.js]
cache_dirs: [node_modules]
snapshot:
  exclude: ["docs/**", "*.mp4"]
  allow: [test/fixtures/ca.pem]
jobs:
  test:
    needs: { tools: { node: ">=22" } }
    timeout: 20m
    suite:
      type: junit
      run: npx vitest run --reporter=junit --outputFile.junit=reports/junit.xml
      rerun: npx vitest run --reporter=junit --outputFile.junit=reports/junit.xml {{files}}
      reports: ["reports/*.xml"]
      require_executed: [{ field: file, match: "test/integration/**" }]
  lint:
    run: npm run lint
    weight: light
```

In the tables, a path is written from the root of the project, with `/`. A path that is absolute, or has `..` or `\`,
is refused everywhere. In a pattern `*` stays inside a folder, and `**` does not.

The coordinator takes 64 KiB at most for the commands, variables and lists of one job: move long scripts into files of
the project.

| Key | Type | Default | Meaning, and what is refused |
|---|---|---|---|
| `version` | integer | 1 | Format of the file. Any other number is refused |
| `project` | string | none, needed | Name of the project. Lowercase letters, digits, `.`, `_` and `-`, 63 at most, starting with a letter or digit. Two projects with one name share secrets on the nodes, and the folder of each person |
| `setup` | string or map | none | Command that prepares the project, or the three keys below. It runs in the root, before the first job, and again only when [something it depends on](#the-two-setups) changes |
| `setup.run` | string | none | The command. A `setup` with other keys and no `run` is refused |
| `setup.secrets` | list of strings | none | [Secrets](#secrets) it gets |
| `setup.inputs` | list of strings | none | Patterns of other files it reads: when one changes, the setup runs again. `stormo validate` refuses one that matches no file |
| `cache_dirs` | list of strings | none | Folders kept from one job to the next. With a `/` it is that folder; a name alone matches at any depth. `*` and `.` are refused |
| `snapshot` | map | none | What is [copied](copy.md) |
| `snapshot.exclude` | list of strings | none | Patterns of files and folders to leave out. One that matches nothing gives a warning |
| `snapshot.allow` | list of strings | none | Files that [look like keys](copy.md#what-is-refused) and may be copied, or folders that hold them. Refused if git does not track it, or if it needs no permission |
| `jobs` | map of maps | none | The jobs, by name. A name has the same rules as `project` |

All that a job leaves outside `cache_dirs` is removed before the next one. A tool that keeps its cache in the home of
the user, such as Go or npm, needs nothing here.

### A job

| Key | Type | Default | Meaning, and what is refused |
|---|---|---|---|
| `jobs.<name>.run` | string | none | Command, given to `sh -c`. A job has either `run` or `suite`: both, or neither, is refused |
| `jobs.<name>.suite` | map | none | Tests with [reports](#suites) |
| `jobs.<name>.cwd` | string | the root | Folder where `run`, `suite.run` and `suite.rerun` run |
| `jobs.<name>.setup` | string or map | none | Command before this job. It runs every time, in the root, with the `env` and the services of the job |
| `jobs.<name>.setup.run` | string | none | The command, as for the project |
| `jobs.<name>.setup.secrets` | list of strings | none | Secrets for this setup, in addition to those of the job |
| `jobs.<name>.secrets` | list of strings | none | [Secrets](#secrets) the job gets |
| `jobs.<name>.env` | map of strings | none | Variables. `{{postgres.port}}` becomes the port of the service `postgres`. Refused: a service that is not in `needs.services`, a name that is also in `secrets` |
| `jobs.<name>.cache_dirs` | list of strings | none | The same as `cache_dirs` of the project: it counts for all its jobs |
| `jobs.<name>.shards` | integer | none | In how many [parts](#parts-of-a-suite) the suite runs, from 2 to 20. Refused without a `junit` suite, without both `$STORMO_SHARD` and `$STORMO_SHARDS` in `suite.run`, and without exactly one system in `needs.os`. Also refused: `location: local`, `require_executed`, either variable in `env` or in `suite.rerun`, a name over 56 characters, another job named as a part |
| `jobs.<name>.artifacts` | list of strings | none | Patterns of files to bring back, from the root also if there is a `cwd`. If one matches nothing, a job that succeeded fails. At most 10,000 files and 2 GiB for each run |
| `jobs.<name>.timeout` | duration | `1h` | For the whole job, setup and services included. Such as `90s` or `1h30m`; a negative one is refused |
| `jobs.<name>.weight` | string | `heavy` | `heavy` or `light`. A node runs one heavy job and two light ones at a time; only heavy ones wait for free memory and processor |
| `jobs.<name>.retry` | string | none | `never`: not again after a [failure of the machine](architecture.md#attempts). Without it, up to three times. A job that reaches its `timeout` is not run again, with or without it |
| `jobs.<name>.needs` | map | none | What the node must offer |

A job gets `CI=true` and `STORMO_JOB=true`, its `env` and secrets and, of the variables of the node, only those that programs need to work,
such as `PATH`, `HOME`, `LANG`, `JAVA_HOME`, `ANDROID_HOME`, `DOCKER_HOST` and the proxies. Declare any other in
`env`.

It also gets `STORMO_COMMIT` and `STORMO_DIRTY`, the commit you started from and whether you had changes, if the project
has a commit. Its folder is a [git repository](copy.md#git-in-a-job) with the files as they were copied.

When the command ends, or the job is cancelled, Stormo ends what it left running. Only a process that moved to a
session of its own, with `setsid` or as a daemon, stays: stop it in the command.

### What a node must offer

| Key | Type | Default | Meaning, and what is refused |
|---|---|---|---|
| `jobs.<name>.needs.os` | list of strings | any | `macos`, `linux`: one of them is enough |
| `jobs.<name>.needs.tools` | map of strings | none | Tool and version: `"*"`, `">=22"`, or a version, met by every version that begins with it: `"22"` by 22.3.0, `"22.3"` by 22.3.1 and not by 22.4.0. A pre-release such as `"1.24rc1"` must be the same text. Anything else is refused. Any other program by the name of its command, only with `"*"` |
| `jobs.<name>.needs.services` | list of strings | none | [Services](#services) to start. Refused if not in `stormo.services.yml` |
| `jobs.<name>.needs.devices` | list of strings | none | `ios-simulator`: a Mac with an iOS simulator that is not in use |
| `jobs.<name>.needs.location` | string | none | `local`: the job runs only on the computer that sends it, without the coordinator: for one that signs with your keys, for example |

Stormo finds these tools by itself: `android-sdk`, `bun`, `cargo`, `deno`, `docker`, `dotnet`, `flutter`, `go`,
`gradle`, `java`, `maven`, `node`, `php`, `pnpm`, `python`, `ruby`, `rust`, `xcode`. `stormo status` shows which of
them each node has. A job that needs one that no node has is refused with exit code 3.

Any other name is a command, such as `initdb` and `psql` above. Ask for the programs that your tests start: the job then
goes only to a node that has them, instead of failing on one that does not. A command counts if it is in the `PATH` that
jobs get. What the setup installs, or is in `node_modules/.bin`, is not for this key.

- The version is always `"*"`: Stormo does not run the command, so it knows no version of it. The name has letters,
  digits, `.`, `_`, `+` and `-`, 64 at most, and no folder. One job can ask for 64 commands.
- The nodes are asked when the first job needs a command, so in the first seconds that job waits with
  `psql not looked for yet`. From then on a job that needs a command that no node has is refused at once, with exit
  code 3. A program that you install on a node counts within 15 seconds.
- A node whose agent is older than 0.3 cannot tell and gets no such job. An older coordinator refuses the job with
  `psql missing`.

### The two setups

The setup of the project is for what all jobs share, such as the dependencies. It runs again when one of these
changes:

- its command, a file that the command names, or one in `setup.inputs`;
- a lock file, anywhere in the project: `package-lock.json`, `pnpm-lock.yaml`, `go.sum`, `requirements*.txt` and the
  like;
- the version of a tool in `needs.tools`;
- the names of its secrets, or `cache_dirs`.

It gets neither `env` nor the services of a job: what needs them goes in the `setup` of the job, which always runs.

It also runs again if one of its `cache_dirs` is gone, and with `stormo run test --fresh`, which starts from an empty
folder.

What it makes must be in `cache_dirs`, or be lost before the next job. And it must not change files of the project:
Stormo puts them back, so it would run at every job. In both cases the result has a warning that names the files. That
is why `npm ci` is right here and `npm install`, which can rewrite `package-lock.json`, is not.

### Suites

A command that ends well says only that it ended well: maybe it ran no test. With a `suite`, Stormo reads the reports
of the tests. The job succeeds if the command does, every report can be read, at least one test ran and none failed.
The result names each failed test.

| Key | Type | Default | Meaning, and what is refused |
|---|---|---|---|
| `jobs.<name>.suite.type` | string | none, needed | `junit`: any runner that writes JUnit XML. `pnpm-packages`: the packages of a pnpm workspace that test with Vitest |
| `jobs.<name>.suite.run` | string | none | Command that runs the tests. Needed with `junit`, refused with `pnpm-packages` |
| `jobs.<name>.suite.reports` | list of strings | none | Patterns of the reports it writes, from the root also if there is a `cwd`. The same as `run`. Old ones are removed before each run, so a pattern that matches a file of the project is refused |
| `jobs.<name>.suite.rerun` | string | none | Command for [`--failed`](#repeating-the-failed-tests). Only with `junit` |
| `jobs.<name>.suite.filter` | list of strings | none | Folders of the packages, as in pnpm: `./apps/*`, `./libs/**`. Only with `pnpm-packages`. A package with test files outside of it is refused, so that none is forgotten |
| `jobs.<name>.suite.no_tests` | list of strings | none | Folders of packages left out of `filter` on purpose. Only with `pnpm-packages` |
| `jobs.<name>.suite.require_executed` | list of maps | none | Tests that must have run and not been skipped, or the job fails. With `pnpm-packages`, instead of a map, a string with a pattern of files |
| `jobs.<name>.suite.require_executed[].field` | string | none, needed | With `junit`: where to look, `file`, `classname`, `suite` or `name`. Runners fill them in different ways: look in a report |
| `jobs.<name>.suite.require_executed[].match` | string | none, needed | Pattern for that field |

A test that fails and then passes under the same name in the same report counts as failed. A runner that repeats flaky
tests must write such a failure as `<flakyFailure>`, as Maven Surefire does. `gotestsum --rerun-fails` and the `retry` of
`bun test` do not: the job fails.

### What each runner needs

Tried with real runs: gotestsum 1.13 (Go 1.27), pytest 9.2 (Python 3.12), Vitest 5.1, Bun 1.3.11 and the runner of
Node 24.12, Jest 30 with jest-junit 17, Mocha 11 with mocha-junit-reporter 2.2. `stormo init` proposes the suite for
the first four. For the others write `suite.run` yourself:

| Runner | `suite.run` |
|---|---|
| Node | `mkdir -p reports && node --test --test-reporter=junit --test-reporter-destination=reports/junit.xml` |
| Jest | `JEST_JUNIT_OUTPUT_DIR=reports JEST_JUNIT_ADD_FILE_ATTRIBUTE=true JEST_JUNIT_REPORT_TEST_SUITE_ERRORS=true npx jest --ci --reporters=default --reporters=jest-junit` |
| Mocha | `npx mocha --reporter mocha-junit-reporter --reporter-options mochaFile=reports/junit.xml,includePending=true` |

- Jest: without the first variable the failed tests have no file, without the second a test file that does not load is
  not in the report.
- Mocha: without `includePending` a skipped test makes the report look incomplete, and the job fails. A test outside
  every `describe` has no file. mocha-junit-reporter 2.2.1 does not run with Mocha 12. A promise
  that was rejected with nobody waiting for it did not fail the run.
- Node: a test file that declares no test counts as one passed test. So does a file whose test calls
  `process.exit(0)`, and the tests after it are lost. The job does not fail: the result counts such a file among the
  tests with warnings and says that Node does not tell whether it holds any. A failing `after()` inside a `describe`
  is neither in the report nor in the exit code. A failure that says `]]>` can make the whole report invalid.
- Jest: `it.todo` is written as a passed test.
- Bun: a failure has no message, only a type such as `AssertionError`: read the log.
- Go: the report has no file or line, they are in the message.

A workspace of packages, with a service, artifacts and the other keys of a job:

```yaml stormo.yaml
project: example
setup: pnpm install --frozen-lockfile
cache_dirs: [node_modules]
jobs:
  test:
    needs:
      os: [linux, macos]
      tools: { node: ">=22", pnpm: "*", initdb: "*", psql: "*" }
      services: [postgres]
    setup: { run: pnpm db:migrate, secrets: [SEED_KEY] }
    env: { DATABASE_URL: "postgres://postgres:postgres@127.0.0.1:{{postgres.port}}/postgres" }
    secrets: [PAYMENTS_TEST_KEY]
    suite:
      type: pnpm-packages
      filter: ["./apps/*", "./libs/**"]
      no_tests: [tools/scripts]
      require_executed: ["**/test/integration/**"]
  app:
    cwd: apps/mobile
    needs: { devices: [ios-simulator] }
    cache_dirs: [apps/mobile/build]
    run: ./build.sh
    artifacts: ["apps/mobile/build/out/**"]
  release:
    needs: { location: local }
    retry: never
    run: ./release.sh
```

### Parts of a suite

With `shards: 4` the job is four jobs, `web.1of4` to `web.4of4`. Each gets its number in `STORMO_SHARD` and 4 in
`STORMO_SHARDS`, and the command says which tests are its own:

```yaml stormo.yaml
project: example
jobs:
  web:
    shards: 4
    needs: { os: [linux] }
    suite:
      type: junit
      reports: ["reports/*.xml"]
      run: npx vitest run --shard=$STORMO_SHARD/$STORMO_SHARDS --reporter=junit --outputFile.junit=reports/junit.xml
```

`stormo run web` sends all the parts and gives one result. `stormo jobs` shows the job with `4 parts`.

Pass the number to the runner:

| Runner | In `suite.run` |
|---|---|
| Vitest | `npx vitest run --shard=$STORMO_SHARD/$STORMO_SHARDS` |
| Jest | `npx jest --shard=$STORMO_SHARD/$STORMO_SHARDS` |
| Playwright | `npx playwright test --shard=$STORMO_SHARD/$STORMO_SHARDS` |
| pytest with pytest-split | `pytest --splits $STORMO_SHARDS --group $STORMO_SHARD` |
| Go, by package | `list=$(go list ./...) && go test $(echo "$list" \| awk "NR % $STORMO_SHARDS == $STORMO_SHARD % $STORMO_SHARDS")` |

The rest of the command must still write the JUnit report; for Go put the same list in a runner that does. Have no more
parts than test files, or packages. These commands were tried only in small trials, not on real projects, and we have
not yet run the parts of a suite on two real computers.

`pnpm test -- --shard=...` loses the option, so every part runs all the tests. `pnpm test --shard=...` and `npm test --
--shard=...` keep it. A part number written by hand, as in `vitest run --shard=1/4`, is refused: every part would
run that share.

**What a success proves.** Every part, from 1 to the last, succeeded on the same code and configuration, each ran at
least one test, and Stormo saw no sign that two of them ran the same ones. So a suite that skips the tests of the other
parts by itself must not run any test in more than one.

**What it cannot see.**

- A test that the runner puts in no part. Stormo does not know the list of your tests.
- A command that gives every part the same share, in a form that is not refused. Stormo usually notices, because the
  parts ran the same tests. It compares the names of the tests, so names that change at each run, with a time, a
  random value or a port in them, hide it. It can also miss it when the computers do not skip, or do not report, the
  same tests.

Everybody who uses the project needs Stormo 0.3 before `shards` goes in `stormo.yaml`: an older client refuses the
file. With a node or a coordinator older than 0.3, Stormo knows only how many tests each part had: if two parts had as
many, it cannot tell, and there is no success.

### Repeating the failed tests

`stormo run test --failed` runs only the tests that failed in the last run from this folder. With `pnpm-packages` it
works by itself. With Go, all the subtests of a failed test run again. With `junit`, `suite.rerun` says how, with one of these where the command takes the tests, outside
quotes:

| In the command | Becomes |
|---|---|
| `{{files}}` | the files of the tests |
| `{{names}}` | their names, each one word |
| `{{regex}}` | one expression that matches the names, such as `^(TestA\|TestB)$` |

The names come from the report, that is, from the code under test. Stormo passes them in variables, so that the shell
does not read them as commands. If your command is a package script, such as `npm test -- {{files}}`, a second shell
can read them: a name with special characters then changes, and the result says that the test did not run. There
`{{files}}` is the safe choice, because Stormo refuses files with such names.

## Services

`stormo.services.yml` is a Compose file. Each job that names a service in `needs.services` gets its own, started
before the job and removed with its data after it. The node needs Docker with Compose. One key is of Stormo:

```yaml stormo.services.yml
x-stormo:
  provides:
    postgres: [DATABASE_URL]
services:
  postgres:
    image: postgres:17-alpine
    environment: { POSTGRES_PASSWORD: postgres }
    ports: ["127.0.0.1::5432"]
    healthcheck:
      test: ["CMD", "pg_isready", "-h", "127.0.0.1", "-U", "postgres"]
      interval: 1s
      retries: 60
```

`x-stormo.provides` lists, for each service, the variables that a job needs to use it. A job that needs the service
and does not have them in `env` is refused: it would go on without the database, or with another one. There is no
default.

A port written as `127.0.0.1::5432` gets a free number on the node, which `{{postgres.port}}` gives to the job. With
several ports it is that of the lowest one in the container. Give the service a `healthcheck`: the job starts when it
passes. The file can use the variables in `env` of the job, but not its secrets.

Refused, because jobs would meet each other or your own data:

- a port that is not on `127.0.0.1` or `::1`, and `network_mode: host`;
- `container_name`, and networks or volumes with a `name` or `external`;
- network drivers other than `bridge`, volumes with `driver_opts`, `volumes_from` a container;
- a folder mounted from outside the project, or without `:ro`. For data, use a named volume.

What stays possible, and what that means, is in [the security model](security-model.md#docker).

## Secrets

A secret is on the nodes that may use it, never in `stormo.yaml`, on the coordinator or on the client. On the node, in
`~/.stormo/secrets/example.env` for the project `example`:

```
# one NAME=value on each line
NPM_TOKEN=npm_exampleexampleexample
PAYMENTS_TEST_KEY=sk_test_example
```

| Part | Rule |
|---|---|
| file | mode 600, or it is refused: `chmod 600 ~/.stormo/secrets/example.env` |
| name | letters `A` to `Z`, digits and `_`, not starting with a digit. Any other name refuses the whole file |
| value | all that follows `=`, quotes included, up to the end of the line without the last blanks. No default |
| empty lines, and those that start with `#` | skipped |

A job gets only the names it lists in `secrets`, a setup only those in `setup.secrets`. It goes to a node that has all
of them. A new file is noticed within a minute. A job that runs on the computer that sends it looks there for the same
file.

In logs and results the values are [replaced by `***`](security-model.md#secrets).

## The client: `config.yaml`

`stormo connect` writes `~/.stormo/config.yaml`, mode 600, from [an access string](operations.md#accesses):

```yaml config.yaml
coordinator: https://build.example.com:7711
fingerprint: sha256:238eb9bf433f7cb85a9d84e9d2f28067064d6a37b1f90beec5831c507ee32e7c
token: 5f0c8d1b7a3e4926...
fallback: never
```

| Key | Type | Default | Meaning, and what is refused |
|---|---|---|---|
| `coordinator` | string | none, needed | Address of the coordinator. Refused if it is not `https://`, or has a path, a user or a query |
| `fingerprint` | string | none | Key that the coordinator must show. Without it the system must trust the certificate, as in a browser |
| `token` | string | none, needed | Secret of your access. A file that other users can read is refused |
| `fallback` | string | `local` | While the coordinator does not answer: `local` runs the job on this computer, if it has what the job needs; `never` ends with exit code 2 |

`fallback` is the one to change by hand, and `coordinator` if its [address](operations.md#another-address) changed and
Stormo cannot find the new one. A
job with services runs on this computer only with `--allow-local-services`.

A node has a file of its own, `~/.stormo/agent/config.yaml`, with `coordinator`, `fingerprint`, `token`, `code`, a
hash of the code it joined with, and `only`, whose jobs it takes, such as `[ana, bob]`. `stormo agent --join -` writes
it. Change only `coordinator`, if a new [address](operations.md#another-address) is not found, and `only`, better with
`stormo agent only ana,bob`: the agent reads it again by itself. Without `only` the node takes the jobs of everybody.
With an `only` that is empty or cannot be read it takes nobody's.

## Variables of Stormo

| Variable | Default | Meaning |
|---|---|---|
| `STORMO_HOME` | `~/.stormo` | Folder where Stormo keeps everything |
| `STORMO_WAIT_LIMIT` | `9m` | How long `run`, `wait`, `attach` and `update` wait before they end with exit code 5. `0` for no limit; `--wait-limit` wins over it |
