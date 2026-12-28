# Install

Stormo is one program, the same on every machine. Use the same version on all of them.

## A released binary

From the [releases page](https://github.com/lorexoff/stormo/releases), download `SHA256SUMS` and the binary of your
machine into a new, empty folder: `stormo_<version>_<darwin|linux>_<arm64|amd64>`. `darwin` is macOS, `arm64` includes
Apple silicon. With the [GitHub CLI](https://cli.github.com), in that folder, for the latest release on a Mac with Apple
silicon:

```sh
gh release download --repo lorexoff/stormo --pattern SHA256SUMS --pattern 'stormo_*_darwin_arm64'
```

The commands below are for that file: on another machine write its system and processor in place of `darwin_arm64`.

Check it, on macOS:

```sh
shasum -a 256 --ignore-missing -c SHA256SUMS
```

On Linux:

```sh
sha256sum --ignore-missing -c SHA256SUMS
```

The line of your file must end with `OK`. This says that the download is whole, not who made it.

### The signature

From 0.3.0, `SHA256SUMS` is signed by the maintainer, in `SHA256SUMS.sig`. To check it by hand, download that file too,
and [`allowed_signers`](../internal/update/allowed_signers), which holds the two keys:

```sh
curl -fsSLO https://raw.githubusercontent.com/lorexoff/stormo/main/internal/update/allowed_signers
ssh-keygen -Y verify -f allowed_signers -I release -n stormo-release -s SHA256SUMS.sig <SHA256SUMS
```

It must say `Good "stormo-release" signature`. A release signed with the spare key needs `-I recovery` instead of
`-I release`. The file of the keys comes from the same repository as the release: it is worth as much as your trust in
that, the first time. From then on the program has the keys inside, and [`stormo update`](#updating) does this check by
itself.

### Who made it

A release made by the release workflow has an attestation, and this says that the file was built by that workflow:

```sh
gh attestation verify stormo_*_darwin_arm64 --repo lorexoff/stormo
```

It ends without an error when the attestation is good.

| Release | Attestation |
|---|---|
| 0.1.0 | yes |
| 0.2.0 | no: it was built on the maintainer's computer, and the command answers `HTTP 404` |
| 0.3.0 | no, as 0.2.0; its checksums are [signed](#the-signature) |

The tag of each release is signed. This asks GitHub whether it can verify the signature of the tag of the latest
release, and must print `true`:

```sh
tag=$(gh release view --repo lorexoff/stormo --json tagName --jq .tagName)
object=$(gh api "repos/lorexoff/stormo/git/ref/tags/$tag" --jq .object.sha)
gh api "repos/lorexoff/stormo/git/tags/$object" --jq .verification.verified
```

A signed tag vouches for the source, not for the files of the release. The build gives the same bytes from the same
source, so a release without an attestation can be built again and compared. For 0.2.0, which was built before its
commit had the tag, with git and Go:

```sh
git clone https://github.com/lorexoff/stormo stormo-0.2.0
cd stormo-0.2.0
git checkout v0.2.0
git tag -d v0.2.0
GOTOOLCHAIN=go1.27.5 scripts/build.sh v0.2.0 ../rebuilt
grep -v cdx ../rebuilt/SHA256SUMS
```

The lines of the four binaries, `LICENSE` and `THIRD_PARTY_LICENSES` must be those of the `SHA256SUMS` of the release.
The `.cdx.json` files hold the time they were made, and differ.

Then put it in a folder of your `PATH`, before `stormo service install`, which remembers where it is:

```sh
chmod +x stormo_*_darwin_arm64
mkdir -p ~/.local/bin
mv stormo_*_darwin_arm64 ~/.local/bin/stormo
```

The binaries are not signed for macOS. One downloaded with a browser is blocked until you run
`xattr -d com.apple.quarantine ~/.local/bin/stormo`.

## With Go

```sh
go install github.com/lorexoff/stormo/cmd/stormo@latest
```

It puts the program in `~/go/bin`: that folder must be in your `PATH`.

## From source

With git, make and Go, in the version of `go.mod` or later:

```sh
git clone https://github.com/lorexoff/stormo
cd stormo
make build
```

The program is `bin/stormo`: put it in a folder of your `PATH`, as above.

## Updating

```sh
stormo update
```

It takes only a release signed by one of the two keys inside the program, replaces the program and restarts its
services: [updating](operations.md#updating) says which version it takes and what it does.

- **To 0.3.0** there is no `stormo update` yet: replace the program by hand, on every computer.
- A program installed with `go install` or built from source is not from a release, and `stormo update` refuses it:
  update it the way you installed it, or install a released binary as above.
- A program much older than a release may not know the key that signed it. It must first go to the release that brought
  the new key, with `stormo update VERSION`. No key has changed so far.
