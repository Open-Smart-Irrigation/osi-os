#!/bin/sh
# Host-only acceptance fixture. Supplied gateway binaries are read, never run.
# Does not build Go, assemble an OpenWrt package, or activate a service.
set -eu
umask 077
export LC_ALL=C

if [ "$#" -ne 5 ]; then
    echo 'usage: staging-recipe.test.sh GNU_MAKE HOST_GO ARM64_BINARY EVENTTRACE_ARM64_BINARY NEW_OUTPUT_DIR' >&2
    exit 2
fi
for path in "$@"; do
    case "$path" in /*) ;; *) echo 'all fixture paths must be absolute' >&2; exit 2 ;; esac
done
make=$1
go=$2
normal=$3
trace=$4
out=$5
test -x "$make" && test -x "$go"
test -f "$normal" && test -f "$trace"
repo=$(CDPATH= cd "$(dirname "$0")/../../.." && pwd)
recipe=$repo/openwrt/package/utils/osi-edge/Makefile
canonical=$repo/edge/package
test -f "$recipe"
mkdir "$out" # Refuse a reused output root; findings belong to one invocation.
work=$out/work
mkdir -p "$work/openwrt/include" "$work/home" "$work/bin" "$work/no-go-bin"
trap 'rm -rf -- "$work"' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM HUP
ln -s "$repo/edge" "$work/edge"
# The recipe also reads the GUI, its nginx file and the migration manifest.
ln -s "$repo/feeds" "$work/feeds"
ln -s "$repo/database" "$work/database"
for tool in install awk chmod cp find; do
    tool_path=$(command -v "$tool")
    case "$tool_path" in /*) ;; *) echo "missing absolute host tool: $tool" >&2; exit 1 ;; esac
    ln -s "$tool_path" "$work/bin/$tool"
    ln -s "$tool_path" "$work/no-go-bin/$tool"
done
ln -s "$go" "$work/bin/go"

# Only the OpenWrt include machinery is inert. The recipe and its verifier
# are the repository files, with their ordinary TOPDIR-relative inputs.
cat > "$work/openwrt/rules.mk" <<'MAKE'
INCLUDE_DIR := $(TOPDIR)/include
PKG_BUILD_DIR := $(CASE_ROOT)/build
INSTALL_DIR := install -d -m0755
INSTALL_BIN := install -m0755
INSTALL_DATA := install -m0644
CP := cp -fpR
SHELL := /bin/sh
MAKE
printf '%s\n' 'BuildPackage =' > "$work/openwrt/include/package.mk"
cat > "$work/driver.mk" <<'MAKE'
include $(RECIPE)
.PHONY: prepare stage state
prepare:
	$(call Build/Prepare)
stage:
	$(call Package/osi-edge/install,$(CASE_ROOT)/stage)
state:
	@command printf '%s\n' 'RSTRIP=$(RSTRIP)' 'STRIP=$(STRIP)'
MAKE
printf '%s\n' 'not a Go executable' > "$work/no-metadata"

run_case() {
    name=$1 arch=$2 binary=$3 path=$4 want=$5
    case_root=$out/$name
    mkdir "$case_root"
    status=0
    env -i PATH="$path" HOME="$work/home" LC_ALL=C \
        GOENV=off GOTOOLCHAIN=local GOTELEMETRY=off \
        "$make" -rR --silent --no-print-directory -j1 -f "$work/driver.mk" \
        "TOPDIR=$work/openwrt" "RECIPE=$recipe" "CASE_ROOT=$case_root" \
        "ARCH=$arch" "OSI_EDGE_BINARY=$binary" prepare stage state \
        > "$case_root/make.log" 2>&1 || status=$?
    printf '%s\n' "$status" > "$case_root/exit.txt"
    if [ "$want" = accept ]; then
        test "$status" -eq 0
        grep -qx 'osi-edge gateway binary verified for linux/arm64' "$case_root/make.log"
        grep -qx 'RSTRIP=:' "$case_root/make.log"
        grep -qx 'STRIP=:' "$case_root/make.log"
        cmp "$binary" "$case_root/stage/usr/bin/osi-edge"
        cmp "$canonical/files/etc/init.d/osi-edge" "$case_root/stage/etc/init.d/osi-edge"
        cmp "$canonical/files/usr/sbin/osi-backend" "$case_root/stage/usr/sbin/osi-backend"
        cmp "$repo/feeds/chirpstack-openwrt-feed/apps/node-red/files/node-red.nginx" \
            "$case_root/stage/etc/nginx/conf.d/node-red.locations"
        cmp "$repo/database/migrations/ordered/CHECKSUMS.json" \
            "$case_root/stage/usr/share/osi-edge/CHECKSUMS.json"
        diff -r "$repo/feeds/chirpstack-openwrt-feed/apps/node-red/files/gui" \
            "$case_root/stage/usr/lib/node-red/gui"
        test "$(stat -c %a "$case_root/stage/srv/node-red")" = 700
        test -x "$case_root/stage/usr/bin/osi-edge"
        test -x "$case_root/stage/etc/init.d/osi-edge"
        test -x "$case_root/stage/usr/sbin/osi-backend"
        test ! -e "$case_root/stage/etc/osi-backend"
    else
        test "$status" -ne 0
        test ! -e "$case_root/stage/etc/init.d/osi-edge"
        test ! -e "$case_root/stage/usr/sbin/osi-backend"
        test ! -e "$case_root/stage/etc/osi-backend"
        if [ "$name" = missing-artifact ]; then
            test -d "$case_root/build"
            test ! -e "$case_root/stage"
            test ! -e "$case_root/build/osi-edge"
            test ! -e "$case_root/stage/usr/bin/osi-edge"
        else
            cmp "$binary" "$case_root/stage/usr/bin/osi-edge"
        fi
        case "$name" in
            eventtrace)
                grep -qx 'refusing an osi-edge binary built with the eventtrace tag' "$case_root/make.log" ;;
            wrong-arch)
                grep -qx 'missing osi-edge executable build metadata or wrong gateway target' "$case_root/make.log" ;;
            missing-metadata)
                grep -Eq '^(osi-edge binary build metadata is missing or unreadable|missing osi-edge executable build metadata or wrong gateway target)$' "$case_root/make.log" ;;
            missing-go)
                grep -qx 'osi-edge binary build metadata is missing or unreadable' "$case_root/make.log" ;;
            missing-artifact)
                test "$status" -eq 2
                grep -Eq '^.*: \*\*\* \[.*/driver\.mk:[0-9]+: prepare\] Error 1$' "$case_root/make.log"
                test "$(wc -l < "$case_root/make.log")" -eq 1 ;;
            *) echo "unknown refusal case: $name" >&2; exit 1 ;;
        esac
    fi
    echo "PASS $name ($want)"
}

run_case arm64 aarch64 "$normal" "$work/bin" accept
run_case eventtrace aarch64 "$trace" "$work/bin" refuse
run_case wrong-arch arm "$normal" "$work/bin" refuse
run_case missing-metadata aarch64 "$work/no-metadata" "$work/bin" refuse
run_case missing-artifact aarch64 "$work/absent" "$work/bin" refuse
run_case missing-go aarch64 "$normal" "$work/no-go-bin" refuse
echo 'STAGING_RECIPE_OK (6 cases)'
