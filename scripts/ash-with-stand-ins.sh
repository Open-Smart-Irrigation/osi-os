#!/bin/sh
# busybox ash for scripts/test-import-startup.js (OSI_TEST_SH) on Ubuntu, whose
# busybox has sleep built into the shell and takes it before any file in PATH;
# the test's stand-in would not run, and a simulated hour would be a real one.
# A function comes first in every busybox, so each stand-in becomes one.
[ "$1" = -c ] && [ -d "$OSI_TEST_ROOT/bin" ] || exec busybox ash "$@"
shift
functions=
for file in "$OSI_TEST_ROOT"/bin/*; do
	case "${file##*/}" in *[!a-z0-9_]*) continue ;; esac
	functions="$functions${file##*/}() { '$file' \"\$@\"; }
"
done
script=$1
shift
exec busybox ash -c "$functions$script" "$@"
