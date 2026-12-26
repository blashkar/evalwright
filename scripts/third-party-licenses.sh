#!/bin/sh
# Usage: scripts/third-party-licenses.sh DEST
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

modules=$(mktemp)
trap 'rm -f "$modules"' EXIT
go list -deps -f '{{with .Module}}{{if not .Main}}{{.Path}} {{.Dir}}{{end}}{{end}}' ./cmd/evalwright | sort -u >"$modules"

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
