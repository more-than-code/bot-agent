#!/usr/bin/env bash
# The change gates, the same commands CI (.github/workflows/checks.yml) runs on
# a release pull request. Authors run `--changed` before opening a pull request
# into dev, and the review thread runs it on the PR branch with the latest
# origin/dev merged in, before it merges (AGENTS.md "Merging into dev").
#
#   scripts/gates.sh --changed [base]  the checks the path map selects for the
#                                      changes since base (default origin/dev)
#   scripts/gates.sh                   every check: go, race, cross
#   scripts/gates.sh go cross          only those checks (CI passes what the path map leaves)
#
# Run as a non-root user: as root the permission and file-mode tests fail or
# test the wrong thing.
set -euo pipefail
cd "$(dirname "$0")/.."

if [ "${1:-}" = --changed ]; then
	# Only the checks the path map selects for this branch's changes since the
	# merge base with base (default origin/dev), as CI does on a release PR.
	base=${2:-origin/dev}
	if out=$(go run ./scripts/pathgates "$base"); then
		echo "$out"
		read -r -a checks <<<"$(sed -n 's/^run: *//p' <<<"$out")"
		if [ ${#checks[@]} -eq 0 ]; then
			echo "gates: the path map selects no checks for these changes"
			exit 0
		fi
	else
		echo "gates: pathgates failed, running every check"
		checks=()
	fi
else
	checks=("$@")
fi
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
