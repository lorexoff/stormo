# Examples

One small project for each language, with one test and a `stormo.yaml`. None of them needs a package from the network,
except Flutter's own.

| Folder | The job runs | Tells which tests failed |
|---|---|---|
| [`go`](go) | `go test ./...` | no: only the exit code and the log |
| [`node`](node) | `node --test`, with the JUnit reporter of Node | yes |
| [`python`](python) | `python3 -m unittest discover` | no: `unittest` writes no report, `pytest` does |
| [`flutter`](flutter) | `flutter test` | no: only the exit code and the log |

To try one, copy its folder out of this repository and make it a git repository of its own:

```sh
cp -r examples/node ~/stormo-node
cd ~/stormo-node
git init
stormo run test
```

`stormo validate` accepts all of them. The Go, Node and Python ones have been run through Stormo, passing and failing,
with Go 1.25, Node 24.12 and Python 3.12. **The Flutter one has not been run with its real tool yet.**

A Go project gets reports from gotestsum, a Python one from pytest: with these among its dependencies, `stormo init`
proposes the job with a [suite](../docs/configuration.md#suites).
