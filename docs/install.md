# Install

Stormo is one program, the same on every machine. Use the same version on all of them.

## A released binary

From the [releases page](https://github.com/lorexoff/stormo/releases), download `SHA256SUMS` and the binary of your
machine: `stormo_<version>_<darwin|linux>_<arm64|amd64>`. `darwin` is macOS, `arm64` includes Apple silicon.

Check it, on macOS:

```sh
shasum -a 256 --ignore-missing -c SHA256SUMS
```

On Linux:

```sh
sha256sum --ignore-missing -c SHA256SUMS
```

The line of your file must end with `OK`. With the [GitHub CLI](https://cli.github.com) you can also check that the
file was built by the release workflow of this repository:

```sh
gh attestation verify stormo_v0.1.0_darwin_arm64 --repo lorexoff/stormo
```

Then put it in a folder of your `PATH`, before `stormo service install`, which remembers where it is:

```sh
chmod +x stormo_v0.1.0_darwin_arm64
mkdir -p ~/.local/bin
mv stormo_v0.1.0_darwin_arm64 ~/.local/bin/stormo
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
