#!/bin/sh
# Prints the section of the changelog for a version, with links that work outside
# of the repository:
#
#	scripts/notes.sh v0.1.0
#
# It fails if there is none, or if it still says "unreleased".
set -eu

[ $# = 1 ] || { echo "usage: $0 vX.Y.Z" >&2; exit 2; }
cd "$(dirname "$0")/.."
base=https://github.com/lorexoff/stormo/blob/$1/

section=$(awk -v version="${1#v}" '/^## / { on = $2 == version } on' CHANGELOG.md)
case $section in
"") echo "notes: no section for $1 in CHANGELOG.md" >&2; exit 1 ;;
*"(unreleased)"*) echo "notes: the section for $1 has no date" >&2; exit 1 ;;
esac
echo "$section" | sed -E -e 1,2d -e "s,\]\(([^):#]+[^):]*)\),](${base}\1),g"
