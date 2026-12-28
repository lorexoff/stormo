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
| What `stormo update` takes | `SHA256SUMS`, signed with `ssh-keygen` by the maintainer |

The script runs on any machine, so a release can be rebuilt and compared. The binaries are the same byte for byte; the
SBOMs have the time they were made.

The files are the bare binaries, with no archive: one download, checked and made executable.

The job that builds cannot write. The one that can write runs no code of the repository and makes a draft, which a
person publishes.

## The signature

The program must be able to check a release by itself, on any computer. Checking the attestation in the program takes
many modules, or our own code and roots that change, and it only says that this repository built the file: who takes the
account can do that too. So the checksums are signed with OpenSSH, after the attestation was checked, and the program
holds the two public keys, in [`internal/update/allowed_signers`](../../internal/update/allowed_signers). The workflow
never sees a key, and no release can be built (also an old one, from 0.3 on) without both keys in that file.

- **The everyday key** is in the Secure Enclave of the maintainer's Mac: each use asks for a touch, and it cannot be
  copied. It signs the tags too.
- **The spare key** is an Ed25519 key with a passphrase, kept in a password manager and away from the Mac, the passphrase
  on paper. It is used if the Mac or the everyday key is lost.

The keys are made once, on the Mac, at its keyboard:

```sh
sc_auth create-ctk-identity -l stormo-release -k p-256-ne -t bio
mkdir -p -m 700 ~/.ssh/stormo && cd ~/.ssh/stormo
ssh-keygen -w /usr/lib/ssh-keychain.dylib -K -N ""   # empty PIN, then touch. The file is a reference, not a key
mv id_ecdsa_sk_rk release && mv id_ecdsa_sk_rk.pub release.pub
gh ssh-key add release.pub --type signing --title stormo-release
```

The spare one is made with `ssh-keygen -t ed25519 -a 200`, added to GitHub as a signing key too, and then only its
`.pub` stays on the Mac. Turn on immutable releases in the settings of the repository, so that what is published cannot
change.

**The certificate of the everyday key** was made by macOS for one year. What happens to the key after that date is not
known: look at it with `sc_auth list-ctk-identities`, and put a new key in a release before then.

**To change a key**, make the new one and put it in `allowed_signers` in place of the old one. The tag and the checksums
of that release are signed with the key that stays, because the older programs and the new one must both know it: to
replace the everyday key, sign with the spare. Programs older than that release must go through it. Name it in
[install](../install.md#updating). If both keys are lost, everybody installs by hand once.

## Steps

1. In `CHANGELOG.md`, put the date in place of `unreleased`, and merge that to `main`.
2. When CI is green on that commit, sign a tag on it with the everyday key, and push it. The key is one added to your
   GitHub account as a signing key. The workflow has no key: it asks GitHub.

   ```sh
   export SSH_SK_PROVIDER=/usr/lib/ssh-keychain.dylib
   git -c gpg.format=ssh -c user.signingkey="$HOME/.ssh/stormo/release.pub" tag -s vX.Y.Z -m vX.Y.Z
   git push origin vX.Y.Z
   ```

3. The workflow refuses a tag that GitHub cannot verify, that is not on `main`, or whose commit has no green CI. Else it
   makes a draft, with [the section of the changelog](../../scripts/notes.sh) as its text.
4. Sign it, with `gh` logged in:

   ```sh
   scripts/sign.sh vX.Y.Z
   ```

   [The script](../../scripts/sign.sh) wants a draft and your signed tag, downloads the files, has GitHub's attestation
   prove that each one was built by the release workflow from the commit of that tag, and checks `SHA256SUMS` against
   them. Only then it asks for a touch: touch only when it asks. It has the downloaded program check the signature, and
   uploads `SHA256SUMS.sig`. With the spare key: `scripts/sign.sh vX.Y.Z FILE`, the key in a file of mode 600 that you
   remove afterwards.
5. Publish, with the command that the script prints.

A `v*` tag cannot be moved or deleted. So try a new key first on a tag with another name, see that GitHub says it is
verified (`gh api repos/lorexoff/stormo/git/tags/OBJECT --jq .verification.verified`), and delete it.

## What an older program expects

The program that is installed does the update to the next release, and it cannot be corrected any more. So every release
must keep what 0.3.0 expects, or name in [install](../install.md#updating) a release to go through first.
[`contract_test.go`](../../internal/cli/contract_test.go) holds what is marked with a T, with the bytes of 0.3.0: when it
fails, the program is wrong, not the test.

| What | As 0.3.0 wants it |
|---|---|
| Address (T, in `internal/update`) | `https://github.com/lorexoff/stormo/releases`, with `latest/download/` and `download/vX.Y.Z/`, HTTPS, five redirects at most. The repository does not move |
| Files | `SHA256SUMS` (64 KiB), `SHA256SUMS.sig` (16 KiB), and for each system `stormo_vX.Y.Z_OS_ARCH`, not packed (100 MiB). A version is `vX.Y.Z`, with nothing after |
| `SHA256SUMS` | On each line 64 small hexadecimal digits, two spaces and a name without blanks. One line for each system |
| Signature | One, of OpenSSH, with `sha512` and the namespace `stormo-release`, by one of the two keys of 0.3.0, the everyday one with a touch |
| The new program | `version --json` ends within a minute, exits with 0 and says `version` and `platform`, such as `darwin/arm64` (T) |
| Service files | They stay as they are: the commands `server` and `agent` and the options written there are still accepted (T) |
| `run/server.json` | Written before the first change of the data that is not the update of the database: `version`, `pid`, `started`, `ready` (T). `ready` within 10 minutes, the update of the database included |
| `run/agent.json` | `version`, `pid`, `started`, `jobs`, `held`, `heartbeat`, `coordinator`; without the last three when there is nothing to say (T). A `heartbeat` that was accepted within a minute of the start |
| `agent/hold` | A `flock` on it holds the agent, and the text in it is the ID that goes in `held` (T) |
| Database | `stormo.db` in the folder of `--data`, with its version in `user_version`. Before an update of it from version N, a copy in `stormo.db.vN.bak` (T). `lock`, beside it, is locked while a coordinator runs |
| Every other file of the home and of `--data` | Still readable by the program of before: when an update goes back, only the database is put back |
| `Stormo-Version` | On the answers to an accepted token (T: its name). A coordinator of another protocol checks the token, then sends it with its refusal, together with `Stormo-Protocol`: without it a client or node of before cannot know which version to take |

## CI on main

A merge does not repeat the CI that its pull request ran, when the files are the same: the run on main then skips its
jobs and succeeds. [`scripts/tested.sh`](../../scripts/tested.sh) asks for a green run of CI that checked out the same git
tree, of the pull request from this repository that was merged into `main` as this commit, at its last head, with the
same `ci.yml`. In any other case CI runs in full. To have it in full again for a
commit that was skipped, run the whole workflow again after removing the `tree-` artifact of the pull request.

Look again if we want packages (Homebrew, deb) or signed macOS binaries.
