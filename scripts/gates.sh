#!/usr/bin/env bash
# The change gates' commands. The path map (.github/path-gates.json, `commands`)
# calls this once per check before a merge into dev, and CI
# (.github/workflows/checks.yml) calls it on a release pull request with the
# checks the map leaves. How to run the ones a branch needs: AGENTS.md "Merging
# into dev".
#
#   scripts/gates.sh                   every check: go, race, cross
#   scripts/gates.sh go cross          only those checks (CI passes what the path map leaves)
#
# Run as a non-root user: as root the permission and file-mode tests fail or
# test the wrong thing.
set -euo pipefail
cd "$(dirname "$0")/.."

checks=("$@")
[ ${#checks[@]} -gt 0 ] || checks=(go race cross)
has() {
	local c
	for c in "${checks[@]}"; do [ "$c" = "$1" ] && return 0; done
	return 1
}
for c in "${checks[@]}"; do
	case "$c" in go | race | cross) ;; *) echo "gates: unknown check $c" >&2; exit 2 ;; esac
done
[ "$(id -u)" -ne 0 ] || { echo "gates: run as a non-root user" >&2; exit 1; }

if has go; then
	echo "== gofmt -l ."
	out=$(gofmt -l .)
	[ -z "$out" ] || { echo "$out"; exit 1; }
	echo "== go build ./... ; go vet ./..."
	go build ./...
	go vet ./...
	echo "== go test -count=1 ./... (with the packaging and installer tests)"
	go test -count=1 ./...
	echo "== go test -count=1 -tags release ./internal/release (release keys are real)"
	go test -count=1 -tags release ./internal/release
	echo "== node --test scripts/path-map.test.mjs (the path map against the code)"
	node --test scripts/path-map.test.mjs
fi

if has race; then
	echo "== go test -race -count=1 ./..."
	go test -race -count=1 ./...
fi

if has cross; then
	for arch in amd64 arm64; do
		echo "== CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -trimpath ./cmd/..."
		CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -trimpath ./cmd/...
	done
fi
echo "gates passed: ${checks[*]}"
