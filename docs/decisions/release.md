# How a release is made

A short script, [`scripts/build.sh`](../../scripts/build.sh), and a workflow. No release tool.

A release is four `go build` of one program. A tool such as GoReleaser would add a configuration file, its own action
and binary to trust, and another one (Syft) for the SBOM. What we need is already at hand:

| Need | How |
|---|---|
| Same bytes from the same source | `go build -trimpath`, no cgo, Go version fixed by `go.mod` |
| Checksums | `sha256sum` |
| SBOM | `cyclonedx-gomod`, run with `go run` at a fixed version and checked by the Go checksum database. It reads each binary: one CycloneDX file for each |
| Licences | the licence files of the modules that are linked in |
| Provenance | GitHub's attestation: signed with the identity of the workflow run, no key or secret of ours |

The script runs on any machine, so a release can be rebuilt and compared. The binaries are the same byte for byte; the
SBOMs have the time they were made.

The files are the bare binaries, with no archive: one download, checked and made executable.

The job that builds cannot write. The one that can write runs no code of the repository and makes a draft, which a
person publishes.

## Steps

1. In `CHANGELOG.md`, put the date in place of `unreleased`, and merge that to `main`.
2. When CI is green on that commit, sign a tag on it: `git tag -s v0.1.0 -m v0.1.0`, then push the tag.
3. The workflow refuses a tag that GitHub cannot verify, that is not on `main`, or whose commit has no green CI. Else it
   makes a draft, with [the section of the changelog](../../scripts/notes.sh) as its text.
4. Download a binary from the draft, check it as [install](../install.md) says, and publish.

Look again if we want packages (Homebrew, deb) or signed macOS binaries.
