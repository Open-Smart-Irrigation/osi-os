#!/bin/sh
# Tests osi-backend against a scratch root with stub init scripts.
set -eu
HERE=$(cd "$(dirname "$0")" && pwd)
BIN="$HERE/../files/usr/sbin/osi-backend"
SCRATCH="${OSI_TEST_SCRATCH:?set OSI_TEST_SCRATCH to a scratch directory}"
fail() { echo "FAIL: $*"; exit 1; }
setup() {
    R="$SCRATCH/root.$1"; rm -rf "$R"; mkdir -p "$R/etc/init.d" "$R/var/lock" "$R/run"
    for svc in node-red osi-edge; do
        name=$svc; [ "$svc" = osi-edge ] && name=edge
        cat > "$R/etc/init.d/$svc" <<STUB
#!/bin/sh
echo "\$1 $svc" >> "$R/calls"
case "\$1" in
  start) touch "$R/run/$name" ;;
  stop) [ -e "$R/run/$name.stuck" ] || rm -f "$R/run/$name" ;;
esac
STUB
        chmod +x "$R/etc/init.d/$svc"
    done
    touch "$R/run/node-red"
    export OSI_BACKEND_ROOT="$R" OSI_BACKEND_RUNNING_DIR="$R/run" OSI_BACKEND_WAIT_SECONDS=2
}
# 1. default is node-red; switching to edge stops+disables node-red before enabling+starting edge
setup 1
[ "$("$BIN" status | head -n1)" = node-red ] || fail "default choice"
"$BIN" use edge 2>/dev/null
[ "$(cat "$R/etc/osi-backend")" = edge ] || fail "choice not recorded"
[ "$(tr '\n' ' ' < "$R/calls")" = "stop node-red disable node-red enable osi-edge start osi-edge " ] || fail "order: $(cat "$R/calls")"
[ -e "$R/run/edge" ] && [ ! -e "$R/run/node-red" ] || fail "end state"
# 2. and back
: > "$R/calls"; "$BIN" use node-red 2>/dev/null
[ "$(tr '\n' ' ' < "$R/calls")" = "stop osi-edge disable osi-edge enable node-red start node-red " ] || fail "rollback order: $(cat "$R/calls")"
# 3. a backend that does not stop blocks the start of the other one
setup 3; touch "$R/run/node-red.stuck"
if "$BIN" use edge 2>/dev/null; then fail "started while node-red still runs"; fi
grep -q "start osi-edge" "$R/calls" && fail "edge started"
[ "$(cat "$R/etc/osi-backend")" = edge ] || fail "choice should still be recorded for the next attempt"
# 4. unknown backend and a missing init script change nothing
setup 4
if "$BIN" use rust 2>/dev/null; then fail "unknown accepted"; fi
rm "$R/etc/init.d/osi-edge"
if "$BIN" use edge 2>/dev/null; then fail "missing init accepted"; fi
[ ! -e "$R/etc/osi-backend" ] && [ ! -e "$R/calls" ] || fail "changed something"
# 5. a concurrent run is refused
setup 5; exec 8>"$R/var/lock/osi-backend.lock"; flock -n 8
set +e; "$BIN" use edge 2>/dev/null; rc=$?; set -e
[ "$rc" = 75 ] || fail "lock not honoured (rc=$rc)"
echo "osi-backend tests: PASS"
