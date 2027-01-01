#!/bin/sh
# Write the license texts of Go and the modules in the binary. A release has to ship
# them with it; the file isn't committed.
#
#   scripts/gen-notices.sh [FILE]    FILE: default NOTICES
set -eu

cd "$(dirname -- "$0")/.."
dest=${1:-NOTICES}
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
out="$work/NOTICES"

cat >"$out" <<'HEADER'
THIRD-PARTY NOTICES
===================

Go's standard library and the modules compiled into `entire-agent-devin` on Linux,
macOS or Windows, with the license files each of them ships.
HEADER

# The modules differ between systems, so list them for each.
for os in linux darwin windows; do
	for arch in amd64 arm64; do
		GOOS=$os GOARCH=$arch CGO_ENABLED=0 go list -deps -f \
			'{{with .Module}}{{if not .Main}}{{.Path}} {{.Version}}	{{.Dir}}{{end}}{{end}}' \
			./cmd/entire-agent-devin >>"$work/all"
	done
done
LC_ALL=C sort -u "$work/all" >"$work/modules"
[ -s "$work/modules" ] || { printf '%s: found no modules\n' "$0" >&2; exit 1; }

printf 'Go standard library\t%s\n' "$(go env GOROOT)" | cat - "$work/modules" >"$work/parts"

rule=$(printf '%080d' 0 | tr 0 -)
while IFS='	' read -r name dir; do
	found=0
	for file in "$dir"/LICENSE* "$dir"/COPYING* "$dir"/NOTICE* "$dir"/PATENTS*; do
		[ -f "$file" ] || continue
		found=1
		printf '\n%s\n%s: %s\n%s\n\n' "$rule" "$name" "${file##*/}" "$rule" >>"$out"
		tr -d '\r' <"$file" >>"$out"
	done
	if [ "$found" -eq 0 ]; then
		printf '%s: no license file in %s\n' "$0" "$name" >&2
		exit 1
	fi
done <"$work/parts"

cp "$out" "$dest"
