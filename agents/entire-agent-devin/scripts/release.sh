#!/bin/sh
# Build the archives for a release, and their checksums.txt.
#
#   scripts/release.sh DIR    DIR: a new or empty directory
#
# Each archive holds the program, this repository's license, and the licenses of
# Go and the modules compiled into the program, which must be shipped with it.
set -eu

[ $# -eq 1 ] || { echo "usage: $0 DIR" >&2; exit 2; }
mkdir -p "$1"
dist=$(cd "$1" && pwd)
[ -z "$(ls -A "$dist")" ] || { echo "$0: $dist is not empty" >&2; exit 1; }
cd "$(dirname -- "$0")/.."
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
cp ../../LICENSE "$work/LICENSE"

export CGO_ENABLED=0 GOWORK=off GOFLAGS=-mod=readonly
for target in linux_amd64 linux_arm64 darwin_amd64 darwin_arm64; do
	export GOOS="${target%_*}" GOARCH="${target#*_}"
	go build -trimpath -o "$work/entire-agent-devin" ./cmd/entire-agent-devin

	# The modules differ between systems, so list them for each.
	go list -deps -f '{{with .Module}}{{if not .Main}}{{.Path}} {{.Version}}	{{.Dir}}{{end}}{{end}}' \
		./cmd/entire-agent-devin >"$work/modules"
	[ -s "$work/modules" ] || { echo "$0: found no modules for $target" >&2; exit 1; }
	printf 'Go\t%s\n' "$(go env GOROOT)" >"$work/parts"
	LC_ALL=C sort -u "$work/modules" >>"$work/parts"
	echo "Licenses of the software in entire-agent-devin for $target" >"$work/NOTICES"
	while IFS='	' read -r name dir; do
		found=""
		for file in "$dir"/LICENSE* "$dir"/COPYING* "$dir"/NOTICE* "$dir"/PATENTS*; do
			[ -f "$file" ] || continue
			found=yes
			printf '\n==== %s: %s ====\n\n' "$name" "${file##*/}"
			cat "$file"
		done >>"$work/NOTICES"
		[ -n "$found" ] || { echo "$0: no license file in $name" >&2; exit 1; }
	done <"$work/parts"

	tar -czf "$dist/entire-agent-devin_$target.tar.gz" -C "$work" entire-agent-devin LICENSE NOTICES
done

cd "$dist"
if command -v sha256sum >/dev/null; then sha256sum -- *.tar.gz; else shasum -a 256 -- *.tar.gz; fi >checksums.txt
