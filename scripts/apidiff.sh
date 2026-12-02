#!/bin/sh
#
# The compatibility gate: fail on an incompatible change to what a consumer
# can import.
#
# The working tree is compared with the latest release tag reachable from
# HEAD, the newest version a consumer may be on. A change is incompatible
# when code that compiled against the tag may not compile against the tree:
# an exported name removed or given another type, a method added to an
# interface, a package removed. Additions are compatible. Every change is
# printed, and the exit status is non-zero when one is not.
#
# Internal packages and commands are not compared: no consumer can import
# them. No list of packages is kept here. It is read from each tree, so a
# package added or removed is seen.
#
# apidiff reports and does not fail, so the exit status is decided here. It
# is pinned, because a newer apidiff can judge the same change differently.
#
# The tag must be in the repository: a shallow clone fails here rather than
# pass.
#
# Before v1.0.0 a minor release may break the API, if it says so: when the
# tag is v0.x.y and the first release heading of CHANGELOG.md is the next
# minor, v0.(x+1).0, with a "Breaking changes" section under it, an
# incompatible change is printed and accepted. Anything else still fails.

set -eu

# One collation, so sort and comm agree on every machine.
LC_ALL=C
export LC_ALL
# The module as it is, whatever workspace is around it.
GOWORK=off
export GOWORK

apidiff() {
	go run golang.org/x/exp/cmd/apidiff@v0.0.0-20261124000051-d6646c509b6d "$@"
}

# The tree this script lives in, wherever it is called from.
cd "$(dirname "$0")/.."

# Only a release tag is a baseline: any other, made after a break, would
# hide it.
tag=$(git describe --tags --abbrev=0 --match 'v[0-9]*') || {
	echo "apidiff: no release tag (v and a version number, as v0.1.0) is reachable from HEAD, so there is nothing to compare against. A shallow clone has no tags." >&2
	exit 1
}
echo "apidiff: comparing with $tag"

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir "$work/old"
git archive "$tag" | tar -x -f - -C "$work/old"

# importable DIR OUT lists in OUT, sorted, the packages a consumer can
# import in the module at DIR: every package in it but the commands and the
# internal ones. go list has no Internal field, so the path element is what
# is read.
importable() {
	(cd "$1" && go list -f '{{if ne .Name "main"}}{{.ImportPath}}{{end}}' ./...) >"$2.all"
	sed -e '/\/internal\//d' -e '/\/internal$/d' "$2.all" >"$2"
	sort -o "$2" "$2"
}
importable "$work/old" "$work/old.pkgs"
importable . "$work/new.pkgs"

# A package in both trees is compared; one the tag has and the tree does not
# is removed; the reverse is added.
comm -12 "$work/old.pkgs" "$work/new.pkgs" >"$work/both"
comm -23 "$work/old.pkgs" "$work/new.pkgs" >"$work/removed"
comm -13 "$work/old.pkgs" "$work/new.pkgs" >"$work/added"

failed=
changed=

# Export data is written from each tree, then compared.
while IFS= read -r pkg; do
	(cd "$work/old" && apidiff -w "$work/old.x" "$pkg")
	apidiff -w "$work/new.x" "$pkg"
	apidiff "$work/old.x" "$work/new.x" >"$work/report"
	apidiff -incompatible "$work/old.x" "$work/new.x" >"$work/breaking"
	if [ -s "$work/report" ]; then
		changed=yes
		echo "$pkg:"
		sed 's/^/  /' "$work/report"
	fi
	if [ -s "$work/breaking" ]; then
		failed=yes
	fi
done <"$work/both"

while IFS= read -r pkg; do
	changed=yes
	failed=yes
	echo "$pkg:"
	echo '  Incompatible changes: package removed'
done <"$work/removed"

while IFS= read -r pkg; do
	changed=yes
	echo "$pkg:"
	echo '  Compatible changes: package added'
done <"$work/added"

if [ -n "$failed" ]; then
	# The next minor of a v0 tag, and the first release CHANGELOG.md
	# declares.
	next=$(echo "$tag" | sed -n 's/^v0\.\([0-9][0-9]*\)\.[0-9][0-9]*$/\1/p')
	declared=$(sed -n 's/^## \(v[0-9][0-9.]*\)[[:space:]]*$/\1/p' CHANGELOG.md 2>/dev/null | head -n 1)
	if [ -n "$next" ] && [ "$declared" = "v0.$((next + 1)).0" ] &&
		sed -n "/^## $declared/,/^## v/p" CHANGELOG.md | grep -q '^### Breaking changes'; then
		echo "apidiff: incompatible with $tag, as CHANGELOG.md declares for $declared, a v0 minor release"
		exit 0
	fi
	echo "apidiff: a package a consumer can import changed incompatibly since $tag" >&2
	exit 1
fi
if [ -n "$changed" ]; then
	echo "apidiff: compatible with $tag"
else
	echo "apidiff: no API change since $tag"
fi
