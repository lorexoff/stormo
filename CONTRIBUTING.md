# Contributing

Bugs and questions go in an issue. For anything larger than a fix, open an issue first: Stormo does few things on
purpose, and [decisions](docs/decisions/README.md) says why. A security problem goes [somewhere
else](SECURITY.md#report-a-problem).

## Build and test

You need git and Go, in the version of `go.mod` or later. No Docker.

```sh
make build        # bin/stormo
make check        # format, vet, linters, known vulnerabilities
make test         # all the tests, with the race detector, then the simulation
go test -race ./internal/store    # one package, while you work
```

The tests start coordinators and nodes on this computer, in temporary folders. They do not touch your `~/.stormo`. In a
container, start that with `docker run --init`: some tests look for processes that must have ended.

With Docker, `STORMO_E2E_DOCKER=1 go test -count=1 -run '^TestPostgresService$' ./test/e2e` tries a real service. CI
runs it for every change.

## What a change must bring

- **A test that fails without it.** Write it first and see it fail. A fix of a bug has a test that shows the bug.
- **No weaker test.** Do not skip a test, widen what it accepts or remove a case to make it pass. An assertion changes
  only if the behaviour changes on purpose: the commit says so, and the new one is as strict.
- **Never a false success.** If Stormo cannot tell whether the tests ran and passed, the job fails.
- **The pages that speak of it.** Tests compare the documents with the program: the keys of the configuration, the
  fields of `--json`, the commands and options, the `stormo.yaml` in the examples. A block of a page that holds one is
  marked `yaml stormo.yaml`.
- **The number of the protocol**, `api.Protocol`, if a computer with an earlier version would misunderstand the
  change, even when the JSON can still be read. A field that it would silently ignore is such a case.
- **A line in the [changelog](CHANGELOG.md)**, if who uses Stormo can notice it.

A new dependency needs a good reason: say in the pull request what the standard library lacks.

## Style

- `make check` decides on the format.
- The smallest change that works. No options or layers for later.
- A comment says why, not what. A known limit is marked `limit:`, with what would lift it.
- Messages for the user say what is wrong and what to do, and never repeat a secret.
- Text is in plain English, in short sentences.

## Commits and pull requests

- [Conventional Commits](https://www.conventionalcommits.org): `fix(store): ...`, `feat(cli): ...`, `docs: ...`. The
  body says what changes for the user and why.
- One subject for each pull request.
- If an AI wrote part of it, say so with a `Co-Authored-By` line. You answer for all of it.
- No tokens, access strings, private names or addresses, also in tests: use `example`, `n1` and `build.example.com`.

What you contribute is under the [licence](LICENSE) of the project. Everybody follows the [code of
conduct](CODE_OF_CONDUCT.md).
