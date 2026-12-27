#!/usr/bin/env bash
# Every check this repository has to pass, from anywhere in the clone.

set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."

log() { printf '\n=== %s\n' "$*"; }
die() { printf 'error: %s\n' "$*" >&2; exit 1; }

for tool in go gofmt git; do
    command -v "$tool" >/dev/null || die "$tool is not on PATH"
done
[ -f go.mod ] || die "there is no go.mod yet, so nothing to check"

# Never a workspace: this module is checked against the tagged versions its
# go.mod requires.
export GOWORK=off

scratch="$(mktemp -d)"
# What runs in the background, if anything, writes there.
trap 'wait; rm -rf "$scratch"' EXIT

# Compared before and after rather than required clean, so that the checks can
# run on a change that is not committed yet.
tree_state() { git status --porcelain | LC_ALL=C sort; git diff; }
tree_before="$(tree_state)"

log "toolchain"
go version

# gofmt -l exits 0 whether or not it found anything.
log "gofmt"
unformatted="$(gofmt -l .)"
[ -z "$unformatted" ] || { gofmt -d .; die "these files are not gofmt'd: $unformatted"; }

# Before anything that would fail on a stale go.mod with a less helpful message.
# -diff prints what tidy would change, and changes nothing.
log "go.mod is tidy"
go mod tidy -diff || die "go.mod or go.sum is not tidy, run 'go mod tidy'"

log "go vet"
go vet ./...

# A file that starts as a copy of another may keep the comment of its package. go doc
# then prints that for the wrong one, and go vet says nothing.
log "package comments name their own package"
# grep exits 1 when it finds none, which is no failure, and 2 on a real one.
misnamed="$({ grep -rn --include='*.go' '^// Package ' . || [ $? -eq 1 ]; } | while IFS=: read -r file line comment; do
    read -r _ _ name _ <<<"$comment"
    name="${name%%[![:alnum:]_]*}" # without the full stop of "Package x."
    # The clause may have a comment, as in: package x // import "example.org/x"
    grep -qxE "package ${name}(_test)?( /.*)?" "$file" || printf '\n%s:%s: %s' "$file" "$line" "$comment"
done)"
[ -z "$misnamed" ] || die "these comments name another package than that of their file:$misnamed"

log "go build"
CGO_ENABLED=0 go build -o "$scratch/cams-mock" ./bin/cams-mock
"$scratch/cams-mock" --help >/dev/null

# Captured first: under pipefail, a grep -q that leaves early fails the pipe.
log "no juju/errors"
deps="$(go list -deps -test ./...)"
if grep -qx 'github.com/juju/errors' <<<"$deps"; then
    die "github.com/juju/errors is linked: wrap with fmt.Errorf and %w"
fi

# It is code like any other to the compiler, since tests of several packages share it.
log "only tests import servicetest"
imports="$(go list -f '{{range .Imports}}{{$.ImportPath}} imports {{.}}{{"\n"}}{{end}}' ./...)"
if grep '/internal/service/servicetest$' <<<"$imports"; then
    die "servicetest is for tests alone: import it from a _test.go file"
fi

# The race detector has memory of its own, so what the program takes is measured without
# it, beside the other tests.
CGO_ENABLED=0 go test -count=1 -timeout 5m -run '^TestMemory' ./bin/cams-mock >"$scratch/memory" 2>&1 &
memory=$!

log "go test -race"
raced=true
go test -race -count=1 -timeout 15m ./... || raced=false

log "memory"
wait "$memory" || { cat "$scratch/memory"; die "cams-mock takes too much memory, or its tests of it fail"; }
cat "$scratch/memory"
"$raced" || die "the tests fail"

log "the working tree is unchanged"
[ "$(tree_state)" = "$tree_before" ] || { git status --short; die "the checks changed the working tree"; }

log "OK"
