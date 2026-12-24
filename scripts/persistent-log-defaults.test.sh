#!/bin/sh
# Runs 93_osi_persistent_log with a stand-in for uci. Usage: [OSI_TEST_SCRATCH=DIR] persistent-log-defaults.test.sh
# Not covered: the image's own uci and log service; the emulator gates do that.
set -eu
repo=$(CDPATH= cd "$(dirname "$0")/.." && pwd)
script=$repo/conf/full_raspberrypi_bcm27xx_bcm2712/files/etc/uci-defaults/93_osi_persistent_log
work=$(mktemp -d "${OSI_TEST_SCRATCH:-${TMPDIR:-/tmp}}/persistent-log.XXXXXX")
trap 'rm -rf "$work"' EXIT
mkdir "$work/bin"; : >"$work/passed"
# uci: staged and committed values are files; UCI_FAIL names a call that fails.
cat >"$work/bin/uci" <<'U'
#!/bin/sh
[ "$1" = -q ] && shift
[ "$1 ${2%%=*}" = "${UCI_FAIL:-}" ] && exit 1
case "$1" in
get) sed -n "s/^$(printf %s "$2" | sed 's/[][@.]/\\&/g')=//p" "$S/committed" | grep . ;;
set) echo "$2" >>"$S/staged" ;;
commit) cat "$S/staged" >>"$S/committed"; : >"$S/staged" ;;
revert) : >"$S/staged" ;;
esac
U
printf '#!/bin/sh\necho "$*" >>"$S/logged"\n' >"$work/bin/logger"
chmod 755 "$work/bin/uci" "$work/bin/logger"
# The checks read a pipe, so they run in a subshell: what they count has to be in files.
check() { # check NAME WANT_RC WANT_COMMITTED WANT_LOGGED_LINES (initial committed text on stdin; UCI_FAIL and DATA_FILE from the caller)
	S=$work/$1; export S; mkdir -p "$S/root"; cat >"$S/committed"; : >"$S/staged"; : >"$S/logged"
	[ -z "${DATA_FILE:-}" ] || : >"$S/root/data"
	rc=0; PATH="$work/bin:$PATH" OSI_LOG_ROOT="$S/root" sh "$script" 2>/dev/null || rc=$?
	got=$(tr '\n' ' ' <"$S/committed")
	if [ "$rc" = "$2" ] && [ "$got" = "$3" ] && [ "$(wc -l <"$S/logged")" = "$4" ] && [ ! -s "$S/staged" ] &&
		{ [ "$rc" != 0 ] || [ -n "${NO_DIR:-}" ] || [ -d "$S/root/data/log" ]; }; then echo "ok   $1"; echo "$1" >>"$work/passed"
	else echo "FAIL $1: rc=$rc committed='$got' logged=$(wc -l <"$S/logged")"; echo "$1" >>"$work/failed"; fi
}
p='system.@system[0]'
full="$p.log_size=128 $p.log_buffer_size=128 $p.log_size=2048 $p.log_file=/data/log/osi-system.log "
echo "$p.log_size=128" | check fresh 0 "$full" 0
echo "$p.log_file=/mnt/usb/log" | NO_DIR=1 check operator-choice-kept 0 "$p.log_file=/mnt/usb/log " 0
echo "$p.log_size=128" | UCI_FAIL="commit system" check commit-fails-retries 1 "$p.log_size=128 " 1
echo "$p.log_size=128" | UCI_FAIL="set $p.log_file" check no-half-settings 1 "$p.log_size=128 " 1
echo "$p.log_size=128" | DATA_FILE=1 check folder-fails-retries 1 "$p.log_size=128 " 1
[ ! -e "$work/failed" ] || exit 1
echo "PERSISTENT_LOG_DEFAULTS_OK ($(wc -l <"$work/passed" | tr -d ' ') cases)"
