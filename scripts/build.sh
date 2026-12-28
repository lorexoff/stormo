#!/bin/sh
# Builds the files of a release, without publishing anything:
#
#	scripts/build.sh v0.1.0 /tmp/dist
#
# The source must have no changes, and the output folder must be outside of it.
set -eu

[ $# = 2 ] || { echo "usage: $0 vX.Y.Z OUTDIR" >&2; exit 2; }
version=$1
mkdir -p "$2"
out=$(cd "$2" && pwd)
cd "$(dirname "$0")/.."

sbom=github.com/CycloneDX/cyclonedx-gomod/cmd/cyclonedx-gomod@v1.12.0

fail() { echo "build: $*" >&2; exit 1; }

# Without both keys nobody could update from this release: see internal/update/allowed_signers.
env GOENV=off GOFLAGS= go run scripts/keys.go || fail "a release needs the two real keys in internal/update/allowed_signers"
[ -z "$(git status --porcelain)" ] || fail "the source has changes"
commit=$(git rev-parse HEAD)
: >"$out/.modules"

for platform in darwin/arm64 darwin/amd64 linux/arm64 linux/amd64; do
	os=${platform%/*} arch=${platform#*/}
	name=stormo_${version}_${os}_${arch}
	echo "build: $name"
	# Nothing of this machine's settings changes the bytes.
	env GOENV=off GOFLAGS= GOEXPERIMENT= GOAMD64=v1 GOARM64=v8.0 CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" \
		go build -trimpath -buildvcs=true -ldflags "-s -w -X main.version=$version" -o "$out/$name" ./cmd/stormo

	for path in "$HOME/" "$PWD" "$(go env GOPATH)" "$(go env GOMODCACHE)" "$(go env GOCACHE)" "$(go env GOROOT)"; do
		if LC_ALL=C grep -q -a -F -e "$path" "$out/$name"; then
			fail "$name holds the path $path"
		fi
	done
	info=$(go version -m "$out/$name")
	echo "$info" | grep -q "vcs.revision=$commit" || fail "$name does not record commit $commit"
	echo "$info" | grep -q "vcs.modified=false" || fail "$name records a changed source"

	go run "$sbom" bin -json -noserial -version "$version" -output "$out/$name.cdx.json" "$out/$name"
	GOOS=$os GOARCH=$arch CGO_ENABLED=0 go list -deps \
		-f '{{with .Module}}{{if not .Main}}{{.Path}} {{.Version}} {{.Dir}}{{end}}{{end}}' ./cmd/stormo >>"$out/.modules"
done

# The licences of what is linked in go with the binaries.
cp LICENSE "$out/LICENSE"
{
	printf '== Go\n\n'
	cat "$(go env GOROOT)/LICENSE"
	sort -u "$out/.modules" | while read -r module moduleVersion dir; do
		printf '\n== %s %s\n' "$module" "$moduleVersion"
		found=
		for file in "$dir"/*LICENSE* "$dir"/NOTICE*; do
			[ -f "$file" ] || continue
			printf '\n'
			cat "$file"
			found=1
		done
		[ -n "$found" ] || fail "no licence in $module"
	done
} >"$out/THIRD_PARTY_LICENSES"
rm "$out/.modules"

# The binary of this machine says what was built.
host=$out/stormo_${version}_$(go env GOHOSTOS)_$(go env GOHOSTARCH)
said=$("$host" version --json)
for field in "\"version\":\"$version\"" "\"commit\":\"$commit\"" '"modified":false'; do
	case $said in
	*"$field"*) ;;
	*) fail "version --json says $said, not $field" ;;
	esac
done

cd "$out"
if command -v sha256sum >/dev/null; then sum=sha256sum; else sum="shasum -a 256"; fi
$sum stormo_* LICENSE THIRD_PARTY_LICENSES >SHA256SUMS
echo "build: done, in $out"
