#!/usr/bin/env bash
# Run one emulator check: its own systemd user unit, one osi-heavy slot, no network.
# usage: run.sh NAME WORK_DIRECTORY COMMAND [ARGUMENT...]
#
# The command sees the host read-only, an empty network namespace (lo only) and
# a private /tmp. It can write to WORK_DIRECTORY alone. Exit 75 means that the
# slot is taken or others wait for it; the command did not start.
set -euo pipefail
umask 077
[ "$#" -ge 3 ] || { sed -n '2,7s/^# \{0,1\}//p' "$0" >&2; exit 2; }
name=$1 work=$(realpath -e -- "$2")
shift 2
case "$work/" in
/tmp/* | "$(realpath -m "$HOME")/") echo "run.sh: use a work directory of its own, outside /tmp" >&2; exit 2 ;;
esac
heavy=${OSI_HEAVY:-osi-heavy}
heavy=$(command -v "$heavy")
"$heavy" status | python3 -c '
import json, sys
status = json.load(sys.stdin)
if status["lock"] == "held" or status["queue"] or status["hold"]:
    raise SystemExit(75)' || { echo "run.sh: osi-heavy is busy or on hold; nothing started" >&2; exit 75; }
mkdir -p "$work/tmp"
# 15 minutes for the check itself; QEMU dies with bwrap.
exec systemd-run --user --quiet --collect --wait --pipe --unit="$name-$(date -u +%Y%m%dT%H%M%SZ)" \
    --working-directory="$work" --setenv=PATH="$PATH" --setenv=HOME="$HOME" -- \
    "$heavy" run --contain --priority background --need-gib "${NEED_GIB:-4}" --label "$name" -- \
    timeout -k 30 "${CHECK_SECONDS:-900}" \
    bwrap --unshare-net --unshare-pid --die-with-parent --new-session \
    --ro-bind / / --dev /dev --proc /proc --tmpfs /tmp --bind "$work" "$work" --chdir "$work" \
    --setenv TMPDIR "$work/tmp" --setenv PYTHONDONTWRITEBYTECODE 1 -- "$@"
