#!/usr/bin/env bash
# Run one emulator check without a network, inside an osi-heavy slot you already hold.
# usage: osi-heavy wait --contain ... -- run.sh WORK_DIRECTORY COMMAND [ARGUMENT...]
#
# The command sees the host read-only, an empty network namespace (lo only) and
# a private /tmp. It can write to WORK_DIRECTORY alone. It is ended after
# CHECK_SECONDS, 1200 unless set.
set -euo pipefail
umask 077
[ "$#" -ge 2 ] || { sed -n '2,7s/^# \{0,1\}//p' "$0" >&2; exit 2; }
[ -n "${OSI_HEAVY_HOLDER:-}" ] || { echo 'run.sh: start it through osi-heavy wait --contain' >&2; exit 2; }
work=$(realpath -e -- "$1")
shift
case "$work/" in
/tmp/* | "$(realpath -m "$HOME")/") echo 'run.sh: use a work directory of its own, outside /tmp' >&2; exit 2 ;;
esac
mkdir -p "$work/tmp"
# QEMU dies with bwrap, so the time limit leaves no emulator behind.
exec timeout -k 30 "${CHECK_SECONDS:-1200}" \
    bwrap --unshare-net --unshare-pid --die-with-parent --new-session \
    --ro-bind / / --dev /dev --proc /proc --tmpfs /tmp --bind "$work" "$work" --chdir "$work" \
    --setenv TMPDIR "$work/tmp" --setenv PYTHONDONTWRITEBYTECODE 1 -- "$@"
