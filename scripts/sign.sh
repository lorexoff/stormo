#!/bin/sh
# Signs the checksums of a draft release, so that "stormo update" takes it:
#
#	scripts/sign.sh v0.3.1 [KEY]
#
# KEY is ~/.ssh/stormo/release, the everyday key. It signs only files that
# GitHub's attestation says the release workflow built from your signed tag, and
# it stops at the first doubt. It asks for one touch.
set -eu

fail() { echo "sign: $*" >&2; exit 1; }

[ $# = 1 ] || [ $# = 2 ] || { echo "usage: $0 vX.Y.Z [KEY]" >&2; exit 2; }
version=$1
key=${2:-$HOME/.ssh/stormo/release}
echo "$version" | grep -q -x 'v[0-9]*\.[0-9]*\.[0-9]*' || fail "$version is not vX.Y.Z"
[ -f "$key" ] || fail "no key in $key"
key=$(cd "$(dirname "$key")" && pwd)/$(basename "$key")
cd "$(dirname "$0")/.."
repo=lorexoff/stormo

# The commit is the one of your own tag, not what GitHub calls by that name. git
# would take a PGP or X.509 signature of the keyring too: only one of SSH counts.
object=$(git rev-parse -q --verify "refs/tags/$version") && tag=$(git cat-file tag "$object") &&
	[ "$(printf '%s\n' "$tag" | grep '^-----BEGIN ')" = "-----BEGIN SSH SIGNATURE-----" ] &&
	git -c gpg.format=ssh -c gpg.ssh.allowedSignersFile="$PWD/internal/update/allowed_signers" \
		-c gpg.program=false -c gpg.openpgp.program=false -c gpg.x509.program=false verify-tag "$object" ||
	fail "there is no tag $version here signed by a key in internal/update/allowed_signers"
# What is signed is what the tag says inside: a name can be moved to an old tag.
header=$(printf '%s\n' "$tag" | sed '/^$/q')
printf '%s\n' "$header" | grep -q -x -F "tag $version" || fail "the tag $version says another version inside"
printf '%s\n' "$header" | grep -q -x "type commit" || fail "the tag $version is not of a commit"
commit=$(git rev-parse "$object^{commit}")

draft=$(gh release view "$version" --repo "$repo" --json isDraft --jq .isDraft) || fail "no release $version"
[ "$draft" = true ] || fail "$version is not a draft: what is published is not signed again"

dir=$(mktemp -d)
trap 'rm -rf "$dir"' EXIT
trap 'exit 1' INT TERM
gh release download "$version" --repo "$repo" --dir "$dir" || fail "download failed"
cd "$dir"
[ -f SHA256SUMS ] || fail "the draft has no SHA256SUMS"

# The checksums list every other file of the draft, as it is, and nothing else.
if command -v sha256sum >/dev/null; then sum=sha256sum; else sum="shasum -a 256"; fi
set --
for file in *; do
	[ "$file" = SHA256SUMS ] || set -- "$@" "$file"
done
[ "$($sum "$@" | LC_ALL=C sort)" = "$(LC_ALL=C sort SHA256SUMS)" ] ||
	fail "SHA256SUMS does not say what the files of the draft are"
for platform in darwin_arm64 darwin_amd64 linux_arm64 linux_amd64; do
	[ -f "stormo_${version}_$platform" ] || fail "the draft has no stormo_${version}_$platform"
done

for file in "$@"; do
	gh attestation verify "$file" --repo "$repo" \
		--signer-workflow "$repo/.github/workflows/release.yml" \
		--source-ref "refs/tags/$version" --source-digest "$commit" \
		--deny-self-hosted-runners ||
		fail "GitHub does not prove that $file was built from $version ($commit)"
done

echo "sign: all files of $version were built by the release workflow from $commit"
echo "sign: now touch the sensor (another key asks for its passphrase)"
# The library of macOS that reaches a key in the Secure Enclave.
export SSH_SK_PROVIDER=/usr/lib/ssh-keychain.dylib
ssh-keygen -Y sign -f "$key" -n stormo-release SHA256SUMS || fail "not signed"

# The program of the release says whether it takes the signature.
machine=$(uname -m)
case $machine in
x86_64) machine=amd64 ;;
aarch64) machine=arm64 ;;
esac
program=./stormo_${version}_$(uname -s | tr '[:upper:]' '[:lower:]')_$machine
chmod +x "$program"
"$program" update --check --from "$dir" "$version" || fail "$version does not take this signature: nothing was uploaded"

gh release upload "$version" SHA256SUMS.sig --repo "$repo" || fail "upload failed"
echo "sign: signed. To publish:"
echo "  gh release edit $version --repo $repo --draft=false --latest"
