#!/bin/sh
set -eu
HERE=$(cd "$(dirname "$0")" && pwd)
BIN="$HERE/../files/usr/sbin/osi-backend"
SCRATCH="${OSI_TEST_SCRATCH:?set OSI_TEST_SCRATCH to a scratch directory}"
suite=$(mktemp -d "$SCRATCH/backend-reboot.XXXXXX")
trap 'rm -rf "$suite"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }
mkdir "$suite/bin"
export PATH="$suite/bin:$PATH" OSI_BACKEND_WAIT_SECONDS=2
export OSI_BACKEND_REBOOT="$suite/bin/reboot"

cat > "$suite/bin/fsync" <<'STUB'
#!/bin/sh
set -eu
echo "fsync $1" >> "$R/events"
case "$1" in
    "$R/etc/osi-backend.tmp."*) [ ! -e "$R/fail-file" ] ;;
    "$R/etc")
        if [ -e "$R/fail-dir" ] && [ -e "$R/renamed" ]; then
            /bin/cat "$R/etc/osi-backend" > "$R/visible-at-fault"
            rm "$R/fail-dir"
            exit 1
        fi
        ;;
esac
STUB
cat > "$suite/bin/head" <<'STUB'
#!/bin/sh
set -eu
if [ "$*" = "-n1 $R/etc/osi-backend" ] && [ -e "$R/fail-readback" ] && [ -e "$R/renamed" ]; then
    /bin/cat "$R/etc/osi-backend" > "$R/visible-at-fault"
    rm "$R/fail-readback"
    exit 1
fi
exec /usr/bin/head "$@"
STUB
cat > "$suite/bin/mv" <<'STUB'
#!/bin/sh
set -eu
for dest do :; done
if [ "$dest" = "$R/etc/osi-backend" ]; then
    [ ! -e "$R/fail-rename" ]
    if [ -e "$R/renamed" ]; then [ ! -e "$R/fail-restore" ]; fi
    if [ -e "$R/data/osi-backend/fallback.log.pending" ]; then echo pending >> "$R/events"; fi
    /bin/mv "$@"
    echo rename >> "$R/events"
    touch "$R/renamed"
else
    exec /bin/mv "$@"
fi
STUB
cat > "$suite/bin/reboot" <<'STUB'
#!/bin/sh
set -eu
echo reboot >> "$R/events"
if [ -x "$R/competing-start" ]; then "$R/competing-start"; fi
[ ! -e "$R/refuse-reboot" ]
STUB
cat > "$suite/bin/ubus" <<'STUB'
#!/bin/sh
echo '{}'
STUB
printf '#!/bin/sh\nexit 0\n' > "$suite/bin/sync"
chmod +x "$suite/bin/"*

setup() {
    R="$suite/$1"
    mkdir -p "$R/etc/init.d" "$R/etc/rc.d" "$R/var/lock" "$R/var/run" "$R/run" "$R/data/osi-backend"
    export R OSI_BACKEND_ROOT="$R" OSI_BACKEND_RUNNING_DIR="$R/run"
    : > "$R/events"
    for service in osi-edge node-red; do
        backend=$service; k=99
        if [ "$service" = osi-edge ]; then backend=edge; k=10; fi
        cat > "$R/etc/init.d/$service" <<STUB
#!/bin/sh
set -eu
tls_check_exec() {
    echo tls >> "$R/events"
    flock -n "$R/var/lock/osi-backend.lock" true || echo tls-under-lock >> "$R/events"
    [ ! -e "$R/fail-tls" ] || { echo 'synthetic endpoint failed'; return 1; }
}
[ "\${0##*/}" != osi-edge-tls ] || return 0
echo "\$1 $service" >> "$R/events"
case "\$1" in
    tls_check) tls_check_exec ;;
    enable)
        [ ! -e "$R/fail-enable" ] || exit 1
        ln -sf ../init.d/$service "$R/etc/rc.d/S99$service"
        ln -sf ../init.d/$service "$R/etc/rc.d/K$k$service"
        ;;
    enabled)
        [ ! -e "$R/fail-enabled" ] &&
        [ -L "$R/etc/rc.d/S99$service" ] && [ -L "$R/etc/rc.d/K$k$service" ]
        ;;
    disable) exit 98 ;;
    start)
        [ ! -e "$R/refuse-start" ] || exit 0
        touch "$R/run/$backend"
        ;;
    stop) rm -f "$R/run/$backend" ;;
esac
STUB
        chmod +x "$R/etc/init.d/$service"
    done
    ln -s ../init.d/node-red "$R/etc/rc.d/S99node-red"
    ln -s ../init.d/node-red "$R/etc/rc.d/K99node-red"
    echo node-red > "$R/etc/osi-backend"
    touch "$R/run/node-red"
}
run_fail() {
    rc=0
    "$BIN" "$@" 2>"$R/log" || rc=$?
    [ "$rc" -eq 1 ] || fail "expected exit 1 for $* (got $rc)"
}
assert_no_start_stop() {
    if grep -Eq '^(start|stop|disable) ' "$R/events"; then fail "manual switch invoked a live service action"; fi
}
assert_no_reboot() {
    if grep -Fxq reboot "$R/events"; then fail "unexpected reboot"; fi
    assert_no_start_stop
}

setup stale-choice-temp
for suffix in 123 456 backup; do echo old > "$R/etc/osi-backend.tmp.$suffix"; done
"$BIN" status > /dev/null
[ -f "$R/etc/osi-backend.tmp.123" ] || fail "status removed a choice temp file"
(
    exec 8>"$R/var/lock/osi-backend.lock"
    flock -n 8
    rc=0
    "$BIN" use edge 8>&- || rc=$?
    [ "$rc" -eq 75 ] || fail "competing selector did not refuse with lock held"
    [ -f "$R/etc/osi-backend.tmp.123" ] || fail "competing selector removed a live temp file"
)
"$BIN" use edge
[ ! -e "$R/etc/osi-backend.tmp.123" ] && [ ! -e "$R/etc/osi-backend.tmp.456" ] || fail "stale choice temp files survived the locked switch"
[ "$(cat "$R/etc/osi-backend.tmp.backup")" = old ] || fail "unrelated choice backup changed"
[ "$(cat "$R/etc/osi-backend")" = edge ] && [ "$(grep -cx reboot "$R/events")" = 1 ] || fail "cleanup changed the selected backend or reboot count"

setup stale-choice-remove-fails
printf '#!/bin/sh\n[ "$*" != "-f $R/etc/osi-backend.tmp.123" ] || exit 1\nexec /bin/rm "$@"\n' > "$suite/bin/rm"
chmod +x "$suite/bin/rm"
touch "$R/etc/osi-backend.tmp.123"
"$BIN" restart 2>&- || fail "cleanup failure aborted a locked restart"
[ -f "$R/etc/osi-backend.tmp.123" ] || fail "fixture did not retain the undeletable temp file"
[ "$(tr '\n' '|' < "$R/events")" = 'stop node-red|start node-red|' ] || fail "cleanup failure changed restart order"
/bin/rm "$suite/bin/rm"

setup manual-edge
touch "$R/data/osi-backend/fallback.log.pending"
echo 'prior reason=runtime-crash-loop previous=edge' > "$R/data/osi-backend/fallback.log"
"$BIN" use edge
[ "$(cat "$R/etc/osi-backend")" = edge ] && [ -L "$R/etc/rc.d/S99osi-edge" ] || fail "target not committed"
[ "$(grep -cx reboot "$R/events")" = 1 ] || fail "one reboot expected"
if grep -Fxq tls-under-lock "$R/events"; then fail "TLS ran under the selector lock"; fi
[ ! -e "$R/data/osi-backend/fallback.log.pending" ] && ! grep -Fxq pending "$R/events" || fail "pending marker crossed rename"
[ -s "$R/data/osi-backend/fallback.log.previous" ] || fail "fallback history lost"
[ -L "$R/etc/rc.d/S99node-red" ] && [ -e "$R/run/node-red" ] || fail "old runtime or link changed"
[ "$(grep -E '^(tls|enable |enabled |rename|reboot)' "$R/events" | tr '\n' '|')" = 'tls|enable osi-edge|enabled osi-edge|rename|reboot|' ] || fail "boot-link and choice order"
assert_no_start_stop

setup manual-node-red
rm "$R/run/node-red"
touch "$R/run/edge"
echo edge > "$R/etc/osi-backend"
"$BIN" use node-red
[ "$(cat "$R/etc/osi-backend")" = node-red ] && [ "$(grep -cx reboot "$R/events")" = 1 ] || fail "Node-RED selection"
assert_no_start_stop

setup same-target
"$BIN" use node-red
[ ! -s "$R/events" ] || fail "same target is not a no-op"
setup same-target-go
rm "$R/run/node-red"
touch "$R/run/edge" "$R/fail-tls"
echo edge > "$R/etc/osi-backend"
"$BIN" use edge
[ ! -s "$R/events" ] || fail "same Go target ran preflight"

setup invalid
rc=0
"$BIN" use other 2>/dev/null || rc=$?
[ "$rc" -eq 2 ] && [ ! -s "$R/events" ] || fail "invalid target"
rm "$R/etc/init.d/osi-edge"
run_fail use edge
assert_no_reboot

for fault in tls enable enabled file rename dir readback; do
    setup "fault-$fault"
    touch "$R/fail-$fault" "$R/data/osi-backend/fallback.log.pending"
    run_fail use edge
    assert_no_reboot
    [ "$(cat "$R/etc/osi-backend")" = node-red ] && [ -e "$R/run/node-red" ] || fail "old backend lost for $fault"
    [ -L "$R/etc/rc.d/S99node-red" ] || fail "old boot link lost for $fault"
    case "$fault" in
        tls|enable|enabled)
            [ -e "$R/data/osi-backend/fallback.log.pending" ] || fail "pending marker cleared for $fault"
            ;;
        file|rename)
            [ -L "$R/etc/rc.d/S99osi-edge" ] &&
            [ ! -e "$R/data/osi-backend/fallback.log.pending" ] || fail "pre-rename link or marker state for $fault"
            ;;
        dir|readback)
            [ "$(cat "$R/visible-at-fault")" = edge ] &&
            [ -L "$R/etc/rc.d/S99osi-edge" ] &&
            [ ! -e "$R/data/osi-backend/fallback.log.pending" ] || fail "post-rename fault receipt for $fault"
            ;;
    esac
done

setup restore-default
rm "$R/etc/osi-backend"
touch "$R/fail-readback"
run_fail use edge
assert_no_reboot
[ ! -e "$R/etc/osi-backend" ] && [ -e "$R/run/node-red" ] || fail "implicit Node-RED choice not restored"

setup persistent-post-rename
touch "$R/fail-dir" "$R/fail-restore"
run_fail use edge
assert_no_reboot
[ "$(cat "$R/etc/osi-backend")" = edge ] || fail "expected visible new choice after failed restoration"
grep -Fq 'could not restore previous selection' "$R/log" || fail "missing restoration error"

setup reboot-refused
touch "$R/refuse-reboot"
run_fail use edge
[ "$(grep -cx reboot "$R/events")" = 1 ] && [ "$(cat "$R/etc/osi-backend")" = node-red ] || fail "refused reboot receipt"
assert_no_start_stop

setup restart-node-red
"$BIN" restart
[ "$(tr '\n' '|' < "$R/events")" = 'stop node-red|start node-red|' ] || fail "selected Node-RED restart"
setup restart-edge
echo edge > "$R/etc/osi-backend"
rm "$R/run/node-red"
touch "$R/run/edge"
"$BIN" restart
[ "$(tr '\n' '|' < "$R/events")" = 'stop osi-edge|start osi-edge|' ] || fail "selected Go restart"
touch "$R/data/osi-backend/fallback.log.pending"
rc=0
"$BIN" restart || rc=$?
[ "$rc" -eq 75 ] && [ -e "$R/run/edge" ] || fail "pending handoff restart defer"
rm "$R/data/osi-backend/fallback.log.pending"
touch "$R/refuse-start"
run_fail restart
[ ! -e "$R/run/edge" ] || fail "empty procd declaration treated as ready"

echo 'osi-backend reboot and restart tests: PASS'
