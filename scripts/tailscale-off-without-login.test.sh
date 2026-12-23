#!/bin/sh
# Runs 99_tailscale_init, osi-tailscale-login.sh and the osi-tailscale-login init script
# with stand-ins for uci, tailscale, jsonfilter and procd.
# Usage: [OSI_TEST_SCRATCH=DIR] [OSI_TEST_SHELL="busybox ash"] tailscale-off-without-login.test.sh
# Not covered: the image's own uci, procd and tailscaled; the emulator gates do that.
set -eu
repo=$(CDPATH= cd "$(dirname "$0")/.." && pwd)
files=$repo/conf/full_raspberrypi_bcm27xx_bcm2712/files
sh_=${OSI_TEST_SHELL:-sh}
work=$(mktemp -d "${OSI_TEST_SCRATCH:-${TMPDIR:-/tmp}}/tailscale-off.XXXXXX")
trap 'rm -rf "$work"' EXIT
mkdir "$work/bin"
KEY=tskey-auth-kSpaceCase-0123
stub() { cat >"$work/bin/$1"; chmod 755 "$work/bin/$1"; }
stub uci <<'U'
#!/bin/sh
case "$*" in
*state_file) [ -n "${UCI_STATE:-}" ] && echo "$UCI_STATE" ;;
*hostname) echo osi-test ;;
esac
U
# Functions, because Ubuntu's busybox takes its own logger and sleep before any file in PATH.
own='logger() { echo "$*" >>"$S/logged"; }; sleep() { :; };'
stub jsonfilter <<'J'
#!/bin/sh
[ "$*" = '-e @.BackendState' ] && cat
J
# tailscale: "status" gives the next word of $S/states, the last one again and again.
stub tailscale <<'T'
#!/bin/sh
if [ "$1" = status ]; then
	head -n 1 "$S/states"
	[ "$(wc -l <"$S/states")" -le 1 ] || { sed 1d "$S/states" >"$S/states.new"; mv "$S/states.new" "$S/states"; }
	exit 0
fi
printf '%s\n' "$@" >"$S/up"
for a in "$@"; do
	case "$a" in
	up | --auth-key=file:/* | --hostname=* | --advertise-tags=* | --accept-dns=*) ;;
	*) echo "flag $a" >"$S/wrong"; exit 1 ;;
	esac
done
f=$(sed -n 's/^--auth-key=file://p' "$S/up")
[ -s "$f" ] || { echo "no key file" >"$S/wrong"; exit 1; }
echo "key $(cat "$f")"
echo "key $(cat "$f")" >&2
exit "${UP_RC:-0}"
T
failed=0; cases=0
result() { cases=$((cases + 1)); if [ "$2" = 0 ]; then echo "ok   $1"; else echo "FAIL $1: $3"; failed=1; fi; }
new() { S=$work/$1; export S; mkdir -p "$S/etc/tailscale" "$S/etc/init.d" "$S/etc/rc.d" "$S/proc" "$S/data" "$S/dev" "$S/usr/libexec"; cp "$files/usr/libexec/osi-import-state.sh" "$S/usr/libexec/"; : >"$S/logged"; : >"$S/dev/kmsg"
	echo "root=/dev/mmcblk0p2 rootwait" >"$S/proc/cmdline"
	ln -s ../init.d/tailscale "$S/etc/rc.d/S99tailscale" # the image ships the link
	cat >"$S/etc/init.d/tailscale" <<'I'
#!/bin/sh
case "$1" in
enable) [ -z "${ENABLE_FAILS:-}" ] || exit 1; ln -sf ../init.d/tailscale "$S/etc/rc.d/S99tailscale" ;;
disable) rm -f "$S/etc/rc.d/S99tailscale" ;;
esac
I
	chmod 755 "$S/etc/init.d/tailscale"; }
# rule NAME WANT_RC on|off [WORD]: with WORD, one error message with it is expected. Sourced like the boot script does, in a subshell
rule() {
	: >"$S/dev/kmsg"; rc=0; PATH="$work/bin:$PATH" OSI_TAILSCALE_ROOT="$S" $sh_ -c "$own ( . '$files/etc/uci-defaults/99_tailscale_init' )" 2>"$S/err" || rc=$?
	got=off; [ -L "$S/etc/rc.d/S99tailscale" ] && got=on
	bad=0; [ "$rc" = "$2" ] && [ "$got" = "$3" ] && [ "$(grep -vc "${4:-^$}" "$S/err")" = 0 ] && ! grep -q "$KEY" "$S/dev/kmsg" || bad=1
	# One line, in the kernel log: the system log is not up yet.
	[ -n "${ENABLE_FAILS:-}" ] || [ "$(grep -c '^tailscale-init: .*Tailscale' "$S/dev/kmsg")" = 1 ] || bad=1
	[ ! -s "$S/logged" ] || bad=1
	result "$1" "$bad" "rc=$rc link=$got $(cat "$S/err" "$S/dev/kmsg" "$S/logged")"
}
state=etc/tailscale/tailscaled.state

new blank; rule "no state, no key: off" 0 off
new state; echo '{}' >"$S/$state"; rule "state: on" 0 on
new uci; mkdir "$S/srv"; echo '{}' >"$S/srv/ts"; UCI_STATE=/srv/ts rule "state at the uci path: on" 0 on
new key; printf ' %s\r\n' "$KEY" >"$S/etc/tailscale/authkey"; rule "auth key: on" 0 on
new empty; : >"$S/$state"; : >"$S/etc/tailscale/authkey"; rule "empty state, empty key: off" 0 off
new white; printf ' \t\r\n' >"$S/etc/tailscale/authkey"; rule "key of white space only: off" 0 off
new upgrade; echo '{}' >"$S/$state"; rm "$S/etc/rc.d/S99tailscale"; rule "upgrade, state kept, link lost: on" 0 on
new upgrade-none; rule "upgrade from an image that ran it without a login file: off" 0 off
new enable-fails; echo '{}' >"$S/$state"; ENABLE_FAILS=1 rule "enable fails: kept for the next boot" 1 on
# import NAME MANIFEST: a card with imported files, both holds and this name of the manifest
import() { new "$1"; mkdir -p "$S/data/osi-import" "$S/data/db"; : >"$S/etc/osi-import.hold"; : >"$S/data/db/farming.db.osi-recovery"
	: >"$S/data/osi-import/$2"; echo "osi.import=1 rootwait" >"$S/proc/cmdline"; }
import import manifest.checked; echo '{}' >"$S/$state"; rule "import, checked, state: on" 0 on
import import-started manifest.started; echo '{}' >"$S/$state"; rule "import, started, state: on" 0 on
import import-none manifest.checked; rule "import, checked, no state: off" 0 off
import import-confirmed manifest.started; rm "$S/etc/osi-import.hold" "$S/data/db/farming.db.osi-recovery"; echo '{}' >"$S/$state"
rule "import, confirmed, state: on" 0 on
import import-bad manifest; echo '{}' >"$S/$state"; echo "$KEY" >"$S/etc/tailscale/authkey"
rule "import, check failed: off and kept" 1 off
mv "$S/data/osi-import/manifest" "$S/data/osi-import/manifest.checked"; rule "the same card, check passes at the next boot: on" 0 on
import import-no-hold manifest.checked; rm "$S/etc/osi-import.hold"; echo '{}' >"$S/$state"; rule "import, checked, a hold is missing: off and kept" 1 off
import import-two manifest.checked; : >"$S/data/osi-import/manifest"; echo '{}' >"$S/$state"; rule "import, two manifests: off and kept" 1 off
new import-lost; echo "osi.import=1 rootwait" >"$S/proc/cmdline"; echo '{}' >"$S/$state"; rule "import, files lost: off and kept" 1 off
new no-library; rm "$S/usr/libexec/osi-import-state.sh"; echo '{}' >"$S/$state"
rule "no state library: off and kept" 1 off "osi-import-state.sh"
new word; echo "osi.import=10 xosi.import=1" >"$S/proc/cmdline"; echo '{}' >"$S/$state"; rule "another word on the command line is no import: on" 0 on

# login NAME WANT_RC yes|no|: does it call "tailscale up"
login() {
	printf '%s\n' "$KEY" >"$S/etc/tailscale/authkey"
	rc=0; PATH="$work/bin:$PATH" OSI_TAILSCALE_ROOT="$S" $sh_ -c "$own . '$files/usr/libexec/osi-tailscale-login.sh'" >"$S/out" 2>&1 || rc=$?
	got=no; [ ! -e "$S/up" ] || got=yes
	bad=0; [ "$rc" = "$2" ] && [ "$got" = "$3" ] && [ ! -e "$S/wrong" ] && ! grep -q "$KEY" "$S/logged" "$S/out" || bad=1
	[ "$got" = no ] || { grep -qx -- '--accept-dns=false' "$S/up" && grep -qx -- '--advertise-tags=tag:osi-device' "$S/up" &&
		grep -qx -- '--hostname=osi-test' "$S/up" && ! grep -q "$KEY" "$S/up"; } || bad=1
	# It logs every end but "nothing to do"; an empty log would also hide a key.
	[ "$2$3" = 0no ] || [ -s "$S/logged" ] || bad=1
	result "$1" "$bad" "rc=$rc up=$got $(cat "$S/logged" "$S/out")"
}
new l1; printf '\nNoState\nNeedsLogin\n' >"$S/states"; login "waits for tailscaled, then logs in; the key is in no output" 0 yes
new l2; echo Running >"$S/states"; login "already logged in: nothing to do" 0 no
new l3; echo Stopped >"$S/states"; login "stopped by an operator: left alone" 0 no
new l4; echo NeedsLogin >"$S/states"; UP_RC=1 login "refused key: error, next boot tries again" 1 yes
new l5; echo >"$S/states"; login "tailscaled never answers: gives up" 1 no

# init NAME WANT(started|none): start_service with the procd calls recorded
init() {
	sed "s#/etc/#$S/etc/#g" "$files/etc/init.d/osi-tailscale-login" >"$S/init"
	got=$($sh_ -c 'procd_open_instance() { :; }; procd_close_instance() { :; }; procd_set_param() { echo "$*"; }; . "$S/init"; start_service' 2>"$S/err") || got=error
	want=; [ "$2" = none ] || want="command /usr/libexec/osi-tailscale-login.sh"
	# Without USE_PROCD rc.common never opens the instance.
	bad=0; [ "$got" = "$want" ] && [ ! -s "$S/err" ] && grep -qx 'USE_PROCD=1' "$S/init" || bad=1; result "$1" "$bad" "$got $(cat "$S/err")"
}
enabled() { printf '#!/bin/sh\n[ "$1" = enabled ] && exit %s\nexit 9\n' "$1" >"$S/etc/init.d/tailscale"; }
new i1; enabled 0; echo "$KEY" >"$S/etc/tailscale/authkey"; init "boot with a key: login runs under procd, no respawn" started
new i2; enabled 0; init "boot without a key: no login process" none
new i3; enabled 1; echo "$KEY" >"$S/etc/tailscale/authkey"; init "key, but Tailscale off: no login process" none

[ "$failed" = 0 ] && echo "TAILSCALE_OFF_WITHOUT_LOGIN_OK ($cases cases)"
exit "$failed"
