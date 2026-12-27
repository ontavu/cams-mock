#!/usr/bin/env bash
# Every check this repository has to pass, from anywhere in the clone, but for those of
# the image, which need a Docker daemon: they are in ci/image.sh, which this does not call.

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
# For who works on a Mac: nothing else here compiles what is for another system than Linux.
GOOS=darwin go vet ./...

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

# The header of AGENTS.md, "Licence header on every .go file". Without the blank line after
# it, Go takes the notice for the comment of the package, and go vet says nothing.
log "licence header"
notice="$(cat <<'EOF'
// Copyright (c) 2022-2024 The authors (see the AUTHORS file)
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as
// published by the Free Software Foundation, either version 3 of the
// License, or (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <http://www.gnu.org/licenses/>.
EOF
)"
# The dot keeps $(...) from dropping the blank line.
expected="$notice"$'\n\n.'
head_lines="$(($(wc -l <<<"$notice") + 1))"
find . -name '*.go' -type f -print0 >"$scratch/go-files"
unlicensed=""
while IFS= read -r -d '' file; do
    [ "$(head -n "$head_lines" "$file" && echo .)" = "$expected" ] || unlicensed+=" $file"
done <"$scratch/go-files"
[ -z "$unlicensed" ] || die "these files do not start with the licence notice and a blank line:$unlicensed"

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

# report FILE reads what `go test -v` prints, and prints what go test does without -v, which says
# nothing of the tests skipped: these are added to the file, each with its reason.
report() {
    awk -v skipped="$1" '
        /^=== / { test = $3; next }
        /^ *--- (PASS|SKIP): / { ended[$3] }
        /^ *--- PASS: / || /^PASS$/ { next }
        /^ *--- SKIP: / { left[++skips] = $3; next }
        /^ *--- FAIL: / { kept[++lines] = $0; next }
        # What a test logs, and the other lines of it. The last is why it was skipped.
        /^    [^ ]+\.go:[0-9]+: / { logs[test] = logs[test] $0 "\n"; sub(/^ +/, ""); reason[test] = $0; next }
        /^        / { logs[test] = logs[test] $0 "\n"; sub(/^ +/, ""); reason[test] = reason[test] " " $0; next }
        # The end of a package. Of one that fails, all that is left is shown: what was printed,
        # and the tests that fail, each with its logs under it. When none says that it fails, as
        # by os.Exit, the logs of those that have not ended.
        /^(ok  |FAIL|\?   )\t/ {
            failed = 0
            for (i = 1; i <= lines && /^FAIL/; i++) {
                print kept[i]
                if (kept[i] !~ /^ *--- FAIL: /) continue
                failed = 1
                split(kept[i], words, " ")
                match(kept[i], /^ */)
                margin = substr(kept[i], 1, RLENGTH)
                many = split(logs[words[3]], said, "\n")
                for (j = 1; j < many; j++) print margin said[j]
            }
            if (/^FAIL/ && !failed) for (name in logs) if (!(name in ended)) printf "%s", logs[name]
            for (i = 1; i <= skips; i++) print left[i] " of " $2 ": " reason[left[i]] >>skipped
            print
            fflush() # else a CI job shows nothing until the end; mawk still reads by large blocks
            lines = skips = 0; test = ""
            split("", logs); split("", reason); split("", ended)
            next
        }
        { kept[++lines] = $0 }
        END { for (i = 1; i <= lines; i++) print kept[i] }'
}
: >"$scratch/skipped"

# The race detector has memory of its own, so what the program takes is measured without
# it, beside the other tests.
CGO_ENABLED=0 go test -v -count=1 -timeout 5m -run '^TestMemory' ./bin/cams-mock >"$scratch/memory" 2>&1 &
memory=$!

log "go test -race"
raced=true
go test -v -race -count=1 -timeout 15m ./... | report "$scratch/skipped" || raced=false

log "memory"
wait "$memory" || { cat "$scratch/memory"; die "cams-mock takes too much memory, or its tests of it fail"; }
grep -v -e '^=== ' -e '^ *--- PASS: .*/' "$scratch/memory" # with the figures
"$raced" || die "the tests fail"

log "the working tree is unchanged"
[ "$(tree_state)" = "$tree_before" ] || { git status --short; die "the checks changed the working tree"; }

# A test that has passed in one of the two runs was not skipped: those of the memory are, by
# the race detector.
log "skipped tests"
report "$scratch/skipped" <"$scratch/memory" >/dev/null
sed -n 's/^--- PASS: \([^ ]*\) .*/\1/p' "$scratch/memory" >"$scratch/passed"
awk 'NR == FNR { passed[$1]; next } !($1 in passed) { print; n++ } END { if (!n) print "none" }' \
    "$scratch/passed" "$scratch/skipped"

log "OK"
