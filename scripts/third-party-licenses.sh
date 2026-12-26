#!/bin/sh
# Usage, from the repository root: scripts/third-party-licenses.sh DEST
#
# Copies into DEST the licences that must ship with an evalwright binary:
# Go's, since the binary includes its runtime and standard library, and
# the licence and notice files of every module the build links. GOOS and
# GOARCH choose the platform, as for go build, since what is linked
# differs by platform. Fails if a linked module has no licence file.
set -eu

dest=$1
goroot=$(go env GOROOT)
mkdir -p "$dest/go"
cp "$goroot/LICENSE" "$dest/go/"
if [ -f "$goroot/PATENTS" ]; then cp "$goroot/PATENTS" "$dest/go/"; fi

listed=$(mktemp)
modules=$(mktemp)
trap 'rm -f "$listed" "$modules"' EXIT
# Written to a file before sorting, since sh has no pipefail: in a pipe, a
# failing go list would go unnoticed and the licences would be left out.
go list -deps -f '{{with .Module}}{{if not .Main}}{{.Path}} {{.Dir}}{{end}}{{end}}' ./cmd/evalwright >"$listed"
sort -u "$listed" | sed '/^$/d' >"$modules"
# The command always links some modules, so none means the list is wrong.
if [ ! -s "$modules" ]; then
	echo "go list found no modules that the binary links" >&2
	exit 1
fi

while read -r module dir; do
	[ -n "$module" ] || continue
	licensed=
	mkdir -p "$dest/$module"
	for file in "$dir"/*; do
		case "$(basename "$file")" in
		[Ll][Ii][Cc][Ee][Nn][CcSs][Ee]* | COPYING*)
			cp "$file" "$dest/$module/"
			licensed=1
			;;
		NOTICE* | PATENTS*) cp "$file" "$dest/$module/" ;;
		esac
	done
	if [ -z "$licensed" ]; then
		echo "$module has no licence file to ship with the binary" >&2
		exit 1
	fi
done <"$modules"
