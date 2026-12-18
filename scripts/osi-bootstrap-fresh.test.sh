#!/bin/sh
# Exercises the first-boot ChirpStack caller and its one-shot on a scratch root.
# Each fixture builds a root with stand-ins for logger, uci, curl, pgrep, sync
# and sleep, and fake identityd, osi-edge and restart-request scripts.
# Run: OSI_TEST_SCRATCH=<directory outside /tmp> sh scripts/osi-bootstrap-fresh.test.sh
set -eu

HERE=$(cd "$(dirname "$0")" && pwd)
OVERLAY=${OSI_BOOTSTRAP_TEST_OVERLAY:-$HERE/../conf/full_raspberrypi_bcm27xx_bcm2712/files}
SCRATCH=${OSI_TEST_SCRATCH:?set OSI_TEST_SCRATCH to a scratch directory}
base=$(mktemp -d "$SCRATCH/osi-bootstrap-fresh.XXXXXX")
trap 'rm -rf "$base"' EXIT
export PATH="$base/bin:$PATH"
passed=0
failed=0
roots=0
host_path="$PATH"

fail() {
	failed=$((failed + 1))
	printf 'FAIL %s\n' "$*" >&2
}

# check NAME DESCRIPTION COMMAND...
check() {
	name="$1"
	description="$2"
	shift 2
	if "$@" >/dev/null 2>&1; then
		passed=$((passed + 1))
	else
		fail "$name: $description"
	fi
}

no_node_call() {
	! grep -nE '(^|[^a-zA-Z_-])node([^a-zA-Z_.-]|$)|\.js([^a-zA-Z]|$)' "$1" >/dev/null 2>&1
}

# credentials ROOT [SLOT-VALUE]
credentials() {
	mkdir -p "$1/srv/node-red"
	printf 'CHIRPSTACK_APP_SENSORS=%s\n' "${2:-11111111-2222-3333-4444-555555555555}" >"$1/srv/node-red/.chirpstack.env"
}

# make_root: a blank installation under $root.
make_root() {
	root="$base/root$((roots = roots + 1))"
	export OSI_BOOTSTRAP_ROOT="$root"
	export OSI_BOOTSTRAP_TRIES=2 OSI_BOOTSTRAP_WAIT=1
	mkdir -p "$root/etc/uci-defaults" "$root/etc/init.d" "$root/usr/libexec" "$root/bin" \
		"$root/srv/node-red" "$root/data/db" "$root/etc/config" "$root/tmp"
	cp "$OVERLAY/etc/uci-defaults/95_osi_bootstrap_enable" "$root/etc/uci-defaults/95_osi_bootstrap_enable"
	cp "$OVERLAY/etc/init.d/osi-bootstrap" "$root/caller"
	: >"$root/log"
	: >"$root/calls"
	: >"$root/restarts"
	# rc.common is not available here: a wrapper answers enable and sources
	# the caller for everything else.
	cat >"$root/etc/init.d/osi-bootstrap" <<WRAP
#!/bin/sh
[ "\${1:-}" = enable ] && { : >"$root/enabled"; exit 0; }
. "$root/caller"
"\$@"
WRAP
	chmod 755 "$root/etc/init.d/osi-bootstrap"
	cat >"$root/etc/init.d/osi-identityd" <<'IDENTITYD'
#!/bin/sh
case "${1:-}" in
enable) exit 0 ;;
ready) [ ! -f "$OSI_BOOTSTRAP_ROOT/identityd-not-ready" ] ;;
*) exit 1 ;;
esac
IDENTITYD
	cat >"$root/etc/init.d/osi-edge" <<'EDGE'
#!/bin/sh
case "${1:-}" in
enable) exit 0 ;;
provision_fresh)
	echo provision_fresh >>"$OSI_BOOTSTRAP_ROOT/calls"
	mode=$(cat "$OSI_BOOTSTRAP_ROOT/provision-mode" 2>/dev/null || echo ok)
	case "$mode" in
	fail) exit 1 ;;
	publish-fail | ok)
		mkdir -p "$OSI_BOOTSTRAP_ROOT/srv/node-red"
		printf 'CHIRPSTACK_APP_SENSORS=11111111-2222-3333-4444-555555555555\n' \
			>"$OSI_BOOTSTRAP_ROOT/srv/node-red/.chirpstack.env"
		[ "$mode" = ok ] ;;
	*) exit 1 ;;
	esac ;;
esac
EDGE
	cat >"$root/usr/libexec/osi-identityd.sh" <<'RESTART'
#!/bin/sh
[ "${1:-}" = request-restart ] || exit 2
echo "$2 $3" >>"$OSI_BOOTSTRAP_ROOT/restarts"
[ ! -f "$OSI_BOOTSTRAP_ROOT/restart-fails" ]
RESTART
	chmod 755 "$root/etc/init.d/osi-identityd" "$root/etc/init.d/osi-edge" "$root/usr/libexec/osi-identityd.sh"
	printf '#!/bin/sh\necho "$*" >>"%s/log"\n' "$root" >"$root/bin/logger"
	printf '#!/bin/sh\necho "$1" >>"%s/curl-tries"\n[ -f "%s/curl-ready" ]\n' "$root" "$root" >"$root/bin/curl"
	printf '#!/bin/sh\n[ "$1" = -x ] && [ -f "%s/runtime-running" ]\n' "$root" >"$root/bin/pgrep"
	# Stand-in for uci show: it fails when the fixture asks for a failed read,
	# and otherwise prints what the fixture put in uci-show, in the form uci
	# prints (each value in single quotes).
	printf '#!/bin/sh\n[ -f "%s/uci-fail" ] && exit 1\n[ -f "%s/uci-show" ] && cat "%s/uci-show"\nexit 0\n' "$root" "$root" "$root" >"$root/bin/uci"
	printf '#!/bin/sh\nexit 0\n' >"$root/bin/sync"
	printf '#!/bin/sh\nexit 0\n' >"$root/bin/sleep"
	chmod 755 "$root/bin/"*
	# From here every command the scripts name is this fixture's stand-in.
	export PATH="$root/bin:$host_path"
	: >"$root/curl-ready"
	stamp="$root/etc/osi-bootstrap.done"
	fresh="$root/etc/osi-bootstrap.fresh-install"
}

one_shot() {
	OSI_BOOTSTRAP_ROOT="$root" sh "$root/etc/uci-defaults/95_osi_bootstrap_enable"
}

run_caller() {
	OSI_BOOTSTRAP_ROOT="$root" sh "$root/etc/init.d/osi-bootstrap" start
}

calls() {
	[ "$(wc -l <"$root/calls" | tr -d ' ')" = "$1" ]
}

logged() {
	grep -q -- "$1" "$root/log"
}

not_logged() {
	! grep -q -- "$1" "$root/log"
}

no_restarts() {
	[ ! -s "$root/restarts" ]
}

# ---- the one-shot on a blank installation
make_root
one_shot
check f1 enables-the-caller test -f "$root/enabled"
check f1 records-blank test -f "$fresh"
check f1 says-so logged "blank installation recorded"

# ---- the first boot provisions and records the completion
run_caller
check f1 provisions-once calls 1
check f1 stamps test -f "$stamp"
check f1 removes-the-record test ! -f "$fresh"
check f1 no-restart-needed no_restarts

# ---- a second boot does nothing
run_caller
check f1 idempotent calls 1

# ---- ChirpStack not ready on boot one, ready on boot two: the database the
# runtime creates meanwhile is not a signal.
make_root
one_shot
rm -f "$root/curl-ready"
run_caller
check f2 waits-without-provisioning calls 0
check f2 keeps-the-record test -f "$fresh"
check f2 no-stamp test ! -f "$stamp"
check f2 says-why logged "not ready"
: >"$root/data/db/farming.db"
: >"$root/curl-ready"
run_caller
check f2 provisions-on-boot-two calls 1
check f2 stamps test -f "$stamp"
check f2 removes-the-record test ! -f "$fresh"

# ---- credentials published before the stamp: offered again, never deleted
make_root
one_shot
echo publish-fail >"$root/provision-mode"
run_caller
check f3 first-attempt-failed calls 1
check f3 credentials-published test -f "$root/srv/node-red/.chirpstack.env"
check f3 no-stamp test ! -f "$stamp"
check f3 keeps-the-record test -f "$fresh"
echo ok >"$root/provision-mode"
run_caller
check f3 offered-again calls 2
check f3 stamps test -f "$stamp"
check f3 removes-the-record test ! -f "$fresh"

# ---- a plain failure leaves the record for the next boot
make_root
one_shot
echo fail >"$root/provision-mode"
run_caller
check f3b no-stamp test ! -f "$stamp"
check f3b keeps-the-record test -f "$fresh"

# ---- an imported card: completion and credentials; never from fresh
make_root
: >"$stamp"
credentials "$root"
: >"$root/data/db/farming.db"
one_shot
check f4 no-record test ! -f "$fresh"
run_caller
check f4 never-provisions calls 0
check f4 not-called-ambiguous not_logged "ambiguous"
check f4 enables-the-caller test -f "$root/enabled"

# ---- credentials without a completion and without the record: ambiguous
make_root
credentials "$root"
one_shot
check f5 no-record test ! -f "$fresh"
check f5 says-earlier-state logged "earlier state"
run_caller
check f5 never-provisions calls 0
check f5 no-stamp test ! -f "$stamp"
check f5 says-ambiguous logged "ambiguous"
check f5 credentials-untouched test -f "$root/srv/node-red/.chirpstack.env"

# ---- the runtime already running: a coordinated restart is requested
make_root
one_shot
: >"$root/runtime-running"
run_caller
check f6 provisions calls 1
check f6 requests-restart grep -qx "chirpstack_bootstrap 60" "$root/restarts"
check f6 stamps test -f "$stamp"
check f6 removes-the-record test ! -f "$fresh"

# ---- the restart request fails: no completion until it succeeds
make_root
one_shot
: >"$root/runtime-running"
: >"$root/restart-fails"
run_caller
check f7 provisions calls 1
check f7 no-stamp test ! -f "$stamp"
check f7 keeps-the-record test -f "$fresh"
check f7 says-why logged "restart request failed"
rm -f "$root/restart-fails"
run_caller
check f7 stamps-after-success test -f "$stamp"
check f7 removes-the-record test ! -f "$fresh"

# ---- identityd not ready: nothing happens, the record stays
make_root
one_shot
: >"$root/identityd-not-ready"
run_caller
check f8 no-provisioning calls 0
check f8 keeps-the-record test -f "$fresh"
rm -f "$root/identityd-not-ready"
run_caller
check f8 provisions-when-ready calls 1

# ---- a completion with a leftover record tidies the record
make_root
: >"$stamp"
credentials "$root"
: >"$fresh"
run_caller
check f9 no-provisioning calls 0
check f9 removes-leftover-record test ! -f "$fresh"

# ---- each earlier state alone keeps the one-shot from recording
for state in stamp credentials provision-dir farm-db farm-wal farm-shm farm-journal \
	recovery-hold repair-lock writer-hold uci-slot; do
	make_root
	case "$state" in
	stamp) : >"$stamp" ;;
	credentials) credentials "$root" ;;
	provision-dir) mkdir -p "$root/data/osi-provision" ;;
	farm-db) : >"$root/data/db/farming.db" ;;
	farm-wal) : >"$root/data/db/farming.db-wal" ;;
	farm-shm) : >"$root/data/db/farming.db-shm" ;;
	farm-journal) : >"$root/data/db/farming.db-journal" ;;
	recovery-hold) : >"$root/data/db/farming.db.osi-recovery" ;;
	repair-lock) : >"$root/data/db/farming.db.legacy-device-fk-repair.lock" ;;
	writer-hold) : >"$root/data/db/farming.db.legacy-device-fk-writer-hold" ;;
	uci-slot)
		: >"$root/etc/config/osi-server"
		printf '%s\n' "osi-server.cloud.chirpstack_app_sensors='11111111-2222-3333-4444-555555555555'" >"$root/uci-show" ;;
	esac
	one_shot
	check "f10-$state" no-record test ! -f "$fresh"
	check "f10-$state" enables-the-caller test -f "$root/enabled"
	run_caller
	check "f10-$state" never-provisions calls 0
done

# ---- the configuration exists (96_osi_server_config has run, or state was
# copied): its ChirpStack slots decide, and a read that fails decides against.
make_root
: >"$root/etc/config/osi-server"
printf '%s\n' "osi-server.cloud.firmware_version='0.9.0'" \
	"osi-server.cloud.chirpstack_app_sensors=''" "osi-server.cloud.chirpstack_profile_kiwi=''" >"$root/uci-show"
one_shot
check f10-empty-quoted-slots-are-blank records test -f "$fresh"

make_root
: >"$root/etc/config/osi-server"
printf '%s\n' "osi-server.cloud.firmware_version='1.0.0'" >"$root/uci-show"
one_shot
check f10-configuration-without-slots-is-blank records test -f "$fresh"

make_root
: >"$root/etc/config/osi-server"
: >"$root/uci-fail"
one_shot
check f11 unreadable-configuration-makes-no-record test ! -f "$fresh"
check f11 enables-the-caller test -f "$root/enabled"
check f11 says-why logged "cannot be read"
check f11 says-ambiguous logged "ambiguous"
check f11 not-called-blank not_logged "blank installation recorded"
run_caller
check f11 never-provisions calls 0
rm -f "$root/uci-fail"
one_shot
check f11 readable-again-records test -f "$fresh"

# ---- neither script runs JavaScript
check f11 caller-has-no-node no_node_call "$OVERLAY/etc/init.d/osi-bootstrap"
check f11 one-shot-has-no-node no_node_call "$OVERLAY/etc/uci-defaults/95_osi_bootstrap_enable"

printf 'osi-bootstrap-fresh: %d passed, %d failed\n' "$passed" "$failed"
[ "$failed" = 0 ]
