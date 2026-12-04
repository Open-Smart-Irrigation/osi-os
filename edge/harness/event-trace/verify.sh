#!/usr/bin/env bash
# Run inside osi-heavy. Every mutable input lives under a new evidence root.
set -Eeuo pipefail
fail() { printf 'event-trace setup: %s\n' "$*" >&2; exit 2; }
trap 'status=$?; printf "event-trace verification incomplete (command status %s)\n" "$status" >&2; exit 2' ERR

[[ $# -ge 1 ]] || fail 'usage: bash verify.sh NEW_EVIDENCE_DIR [CASE ...]'
[[ -n "${OSI_HEAVY_HOLDER:-}" && -n "${OSI_HEAVY_UNIT:-}" ]] || fail 'run under contained osi-heavy admission'
[[ "$(< /proc/self/cgroup)" == *"/${OSI_HEAVY_UNIT%.scope}.scope"* ]] ||
    fail 'verification is outside its osi-heavy scope'
for name in OSI_TRACE_NPM_CACHE OSI_TRACE_SQLITE_PREBUILD OSI_TRACE_ORACLE_NODE GOMODCACHE; do
    [[ -n "${!name:-}" ]] || fail "set $name to its offline input"
done

checkout=$(git -C "$(dirname "$0")" rev-parse --show-toplevel)
head=$(git -C "$checkout" rev-parse HEAD)
candidate=${OSI_TRACE_CANDIDATE_REF:-"$head"}
control=${OSI_TRACE_CONTROL:-none}
[[ "$candidate" =~ ^[0-9a-f]{40}$ ]] || fail 'candidate must be a full Git commit ID'
[[ "$control" == none || "$control" == shared-writer || "$control" == ack-on-report-error ]] || fail 'unknown trace control'
[[ "$control" == none || "$candidate" == "$head" ]] || fail 'a candidate control needs the current candidate'
git -C "$checkout" cat-file -e "$candidate^{commit}" || fail 'candidate commit is unavailable'
out=$(realpath -m "$1")
shift
[[ "$out" == /home/* ]] || fail 'evidence must be under /home'
[[ -d "$OSI_TRACE_NPM_CACHE/_cacache" && -f "$OSI_TRACE_SQLITE_PREBUILD" &&
   -x "$OSI_TRACE_ORACLE_NODE" && -d "$GOMODCACHE" ]] || fail 'one or more offline inputs are missing'
[[ "$(uname -s):$(uname -m)" == Linux:x86_64 ]] || fail 'the pinned native oracle is for Linux x86_64'
[[ "$("$OSI_TRACE_ORACLE_NODE" -p process.versions.node)" == 20.18.3 ]] || fail 'wrong oracle Node version'
mkdir "$out" || fail 'evidence directory must be new'
mkdir "$out/tmp" "$out/npm" "$out/go-build"
export TMPDIR="$out/tmp" GOTMPDIR="$out/tmp" GOCACHE="$out/go-build"
export GOMAXPROCS=2 GOFLAGS=-p=2 GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off CGO_ENABLED=0
export UV_THREADPOOL_SIZE=2
unset NODE_PATH NODE_OPTIONS
export OSI_ORACLE_NODE="$(realpath "$OSI_TRACE_ORACLE_NODE")"
export OSI_TRACE_INPUTS="$out/inputs.txt"
driver=$(command -v node)
sqlite_cli=$(command -v sqlite3)
node_dir=$(dirname "$OSI_ORACLE_NODE")

set -x
git -C "$checkout" worktree add --detach "$out/source" "$head"
cd "$out/source"
fixture=scripts/fixtures/release-smoke
[[ ! -e "$fixture/node_modules" ]] || fail 'expected a fresh release-smoke checkout'
cp -a --reflink=auto "$OSI_TRACE_NPM_CACHE/_cacache" "$out/npm/"
: > "$out/npm/user.rc"
: > "$out/npm/global.rc"
PATH="$node_dir:$PATH" npm ci --offline --ignore-scripts --no-audit --no-fund --no-update-notifier --userconfig "$out/npm/user.rc" --globalconfig "$out/npm/global.rc" --cache "$out/npm" --prefix "$fixture"
native="$fixture/node_modules/sqlite3/build/Release/node_sqlite3.node"
mkdir -p "$(dirname "$native")"
# Extract only the prebuild member, then check the exact bytes before loading it.
tar -xOzf "$OSI_TRACE_SQLITE_PREBUILD" build/Release/node_sqlite3.node > "$native"
native_sha=c9bd0419f77efb3b5d3a691fda04e265f740ad8dc195f0b56003cdeac92e9a34
printf '%s  %s\n' "$native_sha" "$native" | sha256sum -c -
"$OSI_ORACLE_NODE" - "$PWD/$fixture" <<'NODE'
const assert = require('node:assert/strict');
const { createRequire } = require('node:module');
const load = createRequire(process.argv[2] + '/package.json');
assert.equal(load('node-red/package.json').version, '3.1.15');
assert.equal(load('sqlite3/package.json').version, '5.1.7');
assert.equal(load('sqlite3').VERSION, '3.44.2');
for (const module of ['aedes', 'mqtt', '@grpc/grpc-js', '@chirpstack/chirpstack-api/api/device_grpc_pb']) load(module);
NODE
{
  printf 'head %s\ncandidate %s\ncontrol %s\nnpm-cache %s\nmodule-cache %s\n' \
    "$head" "$candidate" "$control" "$(realpath "$OSI_TRACE_NPM_CACHE")" "$(realpath "$GOMODCACHE")"
  "$driver" --version
  PATH="$node_dir:$PATH" npm --version
  go version
  cc --version
  "$sqlite_cli" --version
  sha256sum "$fixture/package-lock.json" "$OSI_ORACLE_NODE" "$driver" "$sqlite_cli" "$OSI_TRACE_SQLITE_PREBUILD" "$native" edge/go/go.mod edge/go/go.sum
} > "$OSI_TRACE_INPUTS"

git diff --check 15535a52b9470c33595c6f8e7bf1c834d47f4753 "$head"
"$driver" .claude/skills/anti-slop-writing/slop-check.js edge/harness/event-trace/DESIGN.md edge/harness/event-trace/README.md
"$driver" --test --test-concurrency=1 edge/harness/event-trace/compare.test.js edge/harness/event-trace/verdict.test.js
cc -O2 -Wall -Wextra -Werror -fPIC -shared -o "$out/oracle-clock.so" edge/harness/event-trace/oracle-clock.c
export OSI_TRACE_CLOCK_LIB="$out/oracle-clock.so"
(
  cd edge/go
  go mod verify
  go test -count=1 -p=1 -parallel=2 ./cmd/osi-edge ./internal/ingest
)
candidate_source="$out/source"
if [[ "$candidate" != "$head" || "$control" != none ]]; then
    candidate_source="$out/candidate-source"
    git -C "$checkout" worktree add --detach "$candidate_source" "$candidate"
fi
if [[ "$control" == shared-writer ]]; then
    writer="$candidate_source/edge/go/cmd/osi-edge/valve_writer.go"
    [[ "$(rg --count --fixed-strings 'key := valveWriterKey(eui)' "$writer")" == 1 ]] || fail 'shared-writer control seam changed'
    sed -i 's/key := valveWriterKey(eui)/key := "event-trace-shared-writer"/' "$writer"
    git -C "$candidate_source" diff -- edge/go/cmd/osi-edge/valve_writer.go > "$out/control.patch"
elif [[ "$control" == ack-on-report-error ]]; then
    ingest="$candidate_source/edge/go/internal/ingest/ingest.go"
    seam='if c := d.uplink.replay; c != nil && errors.Is(err, errReplay) {'
    [[ "$(rg --count --fixed-strings "$seam" "$ingest")" == 1 ]] || fail 'PUBACK control seam changed'
    sed -i "s/$seam/if c := d.uplink.replay; c != nil \&\& errors.Is(err, errReplay) \&\& false {/" "$ingest"
    git -C "$candidate_source" diff -- edge/go/internal/ingest/ingest.go > "$out/control.patch"
    [[ -s "$out/control.patch" ]] || fail 'PUBACK control did not alter the candidate'
fi
(
  cd "$candidate_source/edge/go"
  go mod verify
  go build -tags eventtrace -trimpath -o "$out/osi-edge" ./cmd/osi-edge
)
go version -m "$out/osi-edge" > "$out/go-build.txt"
modified=false
[[ "$control" == none ]] || modified=true
awk -v revision="$candidate" -v modified="$modified" '
    $1 == "build" && $2 == "vcs.revision=" revision { match_revision++ }
    $1 == "build" && $2 == "vcs.modified=" modified { match_modified++ }
    END { exit (match_revision != 1 || match_modified != 1) }
' "$out/go-build.txt" || fail 'candidate build metadata does not match its pinned checkout'
export OSI_TRACE_CANDIDATE_COMMIT="$candidate" OSI_TRACE_CANDIDATE_CONTROL="$control"
sha256sum "$out/osi-edge" "$OSI_TRACE_CLOCK_LIB" >> "$OSI_TRACE_INPUTS"
status=0
"$driver" edge/harness/event-trace/paired.js "$out/paired" "$out/osi-edge" "$@" || status=$?
case "$status" in
  0|1) exit "$status" ;;
  *) exit 2 ;;
esac
