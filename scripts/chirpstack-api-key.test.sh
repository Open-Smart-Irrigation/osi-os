#!/bin/sh
# Exercises the first-boot file that gives the ChirpStack API its secret, on a
# scratch root, under the lines boot runs such files with
# (package/base-files/files/etc/init.d/boot, uci_apply_defaults):
#
#     cd /etc/uci-defaults || return 0
#     files="$(ls)"
#     [ -z "$files" ] && return 0
#     for file in $files; do
#         ( . "./$(basename $file)" ) && rm -f "$file"
#     done
#     uci commit
#
# boot logs what a file prints. Each fixture builds a root with stand-ins for
# uci and openssl, and each run is one boot: what uci had staged in /tmp is
# dropped first, as a reboot drops it. The stand-in writes `-- boot` into its
# call list before the runner's own commit, so the file's calls can be told
# apart from it.
# Run: OSI_TEST_SCRATCH=<directory outside /tmp> sh scripts/chirpstack-api-key.test.sh
set -eu

HERE=$(cd "$(dirname "$0")" && pwd)
SCRIPT=${CHIRPSTACK_API_KEY_TEST_SCRIPT:-$HERE/../feeds/chirpstack-openwrt-feed/chirpstack/chirpstack/files/uci-defaults/90_set_random_api_key}
SCRATCH=${OSI_TEST_SCRATCH:?set OSI_TEST_SCRATCH to a scratch directory}
base=$(mktemp -d "$SCRATCH/chirpstack-api-key.XXXXXX")
trap 'rm -rf "$base"' EXIT
mkdir "$base/bin"
export PATH="$base/bin:$PATH"
passed=0
failed=0
roots=0

new=SYNTHETIC-NEW-SECRET-0123456789-abcdefghijklmnopqrstuvwxyz
existing=SYNTHETIC-EXISTING-SECRET-9876543210-zyxwvutsrqponmlkjihgfedcba
export SYNTHETIC="$new"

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

# is NAME DESCRIPTION ACTUAL EXPECTED
is() {
	if [ "$3" = "$4" ]; then
		passed=$((passed + 1))
	else
		fail "$1: $2: got '$3', wanted '$4'"
	fi
}

# Stand-in for uci, for one package and one section type. The saved
# configuration is $UCI_STATE/config. set and add change $UCI_STATE/working
# until a commit saves it, as uci keeps its changes in /tmp/.uci. A line `api`
# is a section without the option, `api|value` one with it, empty included.
# Every call is appended to $UCI_STATE/calls. With UCI_BROKEN set, nothing can
# be read and every call fails. With UCI_COMMIT_FAILS set, commit fails.
cat >"$base/bin/uci" <<'UCI'
#!/bin/sh
printf '%s\n' "$*" >>"$UCI_STATE/calls"
quiet=0
[ "${1:-}" = -q ] && { quiet=1; shift; }
says() {
	[ "$quiet" = 1 ] || echo "uci: $*" >&2
}
if [ "${UCI_BROKEN:-0}" = 1 ]; then
	says 'Parse error (conf file was not loaded)'
	exit 1
fi
[ -f "$UCI_STATE/config" ] || : >"$UCI_STATE/config"
if [ ! -f "$UCI_STATE/working" ]; then
	cp "$UCI_STATE/config" "$UCI_STATE/working"
fi
case "${1:-}" in
get)
	line=$(grep -m1 '^api' "$UCI_STATE/working" || true)
	if [ -z "$line" ] || [ "$line" = api ]; then
		says 'Entry not found'
		exit 1
	fi
	printf '%s\n' "${line#api|}"
	;;
set)
	if ! grep -q '^api' "$UCI_STATE/working"; then
		says 'Entry not found'
		exit 1
	fi
	awk -v v="${2#*=}" '!done && /^api/ { print "api|" v; done = 1; next } { print }' \
		"$UCI_STATE/working" >"$UCI_STATE/working.new"
	mv "$UCI_STATE/working.new" "$UCI_STATE/working"
	;;
add)
	echo api >>"$UCI_STATE/working"
	echo cfg0standin
	;;
commit)
	if [ "${UCI_COMMIT_FAILS:-0}" = 1 ]; then
		says 'Permission denied'
		exit 1
	fi
	cp "$UCI_STATE/working" "$UCI_STATE/config"
	rm -f "$UCI_STATE/working"
	;;
*)
	says 'Unknown command'
	exit 2
	;;
esac
UCI

# Stand-in for openssl. `rand -base64 32` prints the synthetic secret, or fails,
# or prints nothing: OSI_TEST_OPENSSL is ok, fail or empty.
cat >"$base/bin/openssl" <<'OPENSSL'
#!/bin/sh
if [ "${1:-} ${2:-}" != 'rand -base64' ]; then
	echo 'openssl: unknown command' >&2
	exit 2
fi
case "${OSI_TEST_OPENSSL:-ok}" in
fail)
	echo 'openssl: error:03000000:system library::stand-in failure' >&2
	exit 1
	;;
empty) exit 0 ;;
*) printf '%s\n' "$SYNTHETIC" ;;
esac
OPENSSL

# The lines of boot's uci_apply_defaults, on $1/etc/uci-defaults. boot's own
# commit is marked in the call list.
cat >"$base/bin/boot" <<'BOOT'
#!/bin/sh
cd "$1/etc/uci-defaults" || exit 0
files="$(ls)"
[ -z "$files" ] && exit 0
for file in $files; do
	( . "./$(basename $file)" ) && rm -f "$file"
done
echo '-- boot: uci commit' >>"$UCI_STATE/calls"
uci commit
BOOT
chmod 755 "$base/bin/uci" "$base/bin/openssl" "$base/bin/boot"

# make_root [SAVED-LINE]: a root whose uci-defaults hold the file under test.
make_root() {
	root="$base/root$((roots = roots + 1))"
	mkdir -p "$root/etc/uci-defaults" "$root/state"
	cp "$SCRIPT" "$root/etc/uci-defaults/90_set_random_api_key"
	chmod 644 "$root/etc/uci-defaults/90_set_random_api_key"
	file="$root/etc/uci-defaults/90_set_random_api_key"
	: >"$root/state/calls"
	if [ "$#" = 0 ]; then
		: >"$root/state/config"
	else
		printf '%s\n' "$1" >"$root/state/config"
	fi
}

# run_boot [VARIABLE=VALUE...]: one boot. Everything printed goes to one file.
run_boot() {
	rm -f "$root/state/working"
	env UCI_STATE="$root/state" "$@" sh "$base/bin/boot" "$root" >"$root/output" 2>&1 || true
}

saved() {
	cat "$root/state/config"
}

kept() {
	test -f "$file"
}

removed() {
	test ! -f "$file"
}

# the_file_calls N: the file made N calls to uci, the runner's commit aside.
the_file_calls() {
	[ "$(sed '/^-- boot/,$d' "$root/state/calls" | grep -c .)" = "$1" ]
}

# call_is NUMBER TEXT
call_is() {
	[ "$(sed '/^-- boot/,$d' "$root/state/calls" | sed -n "${1}p")" = "$2" ]
}

never_called() {
	! grep -q -- "$1" "$root/state/calls"
}

runner_committed() {
	[ "$(tail -1 "$root/state/calls")" = commit ]
}

prints_nothing() {
	[ ! -s "$root/output" ]
}

says() {
	grep -q -- "$1" "$root/output"
}

never_prints() {
	! grep -q -- "$1" "$root/output"
}

stages_nothing() {
	[ ! -e "$root/state/working" ]
}

# ---- f1: no api section, as on a fresh image
make_root
run_boot
check f1 removes-the-file removed
is f1 saves-the-secret "$(saved)" "api|$new"
check f1 prints-nothing prints_nothing
check f1 five-calls the_file_calls 5
check f1 reads-first call_is 1 '-q get chirpstack.@api[0].secret'
check f1 tries-the-existing-section-second call_is 2 "set chirpstack.@api[0].secret=$new"
check f1 adds-a-section-third call_is 3 'add chirpstack api'
check f1 sets-the-new-section-fourth call_is 4 "set chirpstack.@api[0].secret=$new"
check f1 commits-fifth call_is 5 'commit chirpstack'
check f1 runner-commits-last runner_committed

# ---- f2: a secret is already set
make_root "api|$existing"
run_boot
check f2 removes-the-file removed
is f2 leaves-the-secret "$(saved)" "api|$existing"
check f2 prints-nothing prints_nothing
check f2 never-prints-the-secret never_prints "$existing"
check f2 only-reads the_file_calls 1
check f2 reads-once call_is 1 '-q get chirpstack.@api[0].secret'
check f2 writes-nothing never_called 'set chirpstack'
check f2 adds-nothing never_called 'add chirpstack'
check f2 stages-nothing stages_nothing

# ---- f3: a section without the option
make_root api
run_boot
check f3 removes-the-file removed
is f3 saves-the-secret "$(saved)" "api|$new"
check f3 prints-nothing prints_nothing
check f3 three-calls the_file_calls 3
check f3 sets-the-existing-section call_is 2 "set chirpstack.@api[0].secret=$new"
check f3 adds-no-second-section never_called 'add chirpstack'

# ---- f4: the option is there and empty
make_root 'api|'
run_boot
check f4 removes-the-file removed
is f4 gives-the-option-its-secret "$(saved)" "api|$new"
check f4 prints-nothing prints_nothing
check f4 three-calls the_file_calls 3
check f4 sets-the-existing-section call_is 2 "set chirpstack.@api[0].secret=$new"
check f4 adds-no-second-section never_called 'add chirpstack'

# ---- f5: the generation fails
make_root
run_boot OSI_TEST_OPENSSL=fail
check f5 keeps-the-file kept
is f5 writes-nothing "$(saved)" ''
check f5 prints-the-failure says 'openssl:'
check f5 never-prints-a-secret never_prints "$new"
check f5 only-reads the_file_calls 1
check f5 writes-nothing never_called 'set chirpstack'
check f5 never-commits never_called 'commit chirpstack'
run_boot
check f5 removes-the-file-on-the-next-boot removed
is f5 saves-the-secret-then "$(saved)" "api|$new"

# ---- f6: the generation prints nothing
make_root
run_boot OSI_TEST_OPENSSL=empty
check f6 keeps-the-file kept
is f6 writes-nothing "$(saved)" ''
check f6 says-why says 'nothing is written'
check f6 only-reads the_file_calls 1
check f6 never-commits never_called 'commit chirpstack'
run_boot
check f6 removes-the-file-on-the-next-boot removed
is f6 saves-the-secret-then "$(saved)" "api|$new"

# ---- f7: the configuration cannot be read
make_root
run_boot UCI_BROKEN=1
check f7 keeps-the-file kept
is f7 writes-nothing "$(saved)" ''
check f7 prints-the-failure says 'Parse error'
check f7 never-prints-a-secret never_prints "$new"
check f7 never-commits never_called 'commit chirpstack'
check f7 stages-nothing stages_nothing

# ---- f8: the commit fails
make_root
run_boot UCI_COMMIT_FAILS=1
check f8 keeps-the-file kept
is f8 saves-nothing "$(saved)" ''
check f8 commits-and-fails call_is 5 'commit chirpstack'
: >"$root/state/calls"
run_boot
check f8 removes-the-file-on-the-next-boot removed
is f8 saves-the-secret-then "$(saved)" "api|$new"

printf 'chirpstack-api-key: %d passed, %d failed\n' "$passed" "$failed"
[ "$failed" = 0 ]
