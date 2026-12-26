#!/bin/sh
# Checks a Go-only image: its source tree, and a built root filesystem against
# that tree. Every check counts, and most print one line. A group of paths that
# must be absent prints a line for each one that is present, and counts as one
# check that prints nothing when all are absent. The exit status is 1 when any
# check fails.
#
# Usage:
#   verify-go-image.sh --source REPO_ROOT
#       the source checks alone
#   verify-go-image.sh --source REPO_ROOT --rootfs ROOTFS_DIR --goarch arm|arm64
#       the source checks and the root filesystem
#
# ROOTFS_DIR is the root-bcm27xx directory OpenWrt leaves under build_dir. The
# osi-edge binary is checked with edge/package/verify-binary.sh, which needs a
# Go command: GO names it, default "go". The two digests the seed database and
# the migration manifest must have are read from the Go source's own pins.
set -u
LC_ALL=C
export LC_ALL

usage() {
	sed -n '/^# Usage:/,/^#$/p' "$0" | sed 's/^# \{0,1\}//' >&2
	exit 2
}

source=
rootfs=
goarch=
while [ "$#" -gt 0 ]; do
	case "$1" in
	--source)
		source=${2:?}
		shift 2 ;;
	--rootfs)
		rootfs=${2:?}
		shift 2 ;;
	--goarch)
		goarch=${2:?}
		shift 2 ;;
	*)
		usage ;;
	esac
done
[ -n "$source" ] || usage
GO=${GO:-go}
PROFILES='full_raspberrypi_bcm27xx_bcm2711 full_raspberrypi_bcm27xx_bcm2712'
OVERLAY=$source/conf/full_raspberrypi_bcm27xx_bcm2712/files
CHIRP=$source/feeds/chirpstack-openwrt-feed/chirpstack/chirpstack/Makefile
GUI_SOURCE=$source/feeds/chirpstack-openwrt-feed/apps/node-red/files/gui
NGINX_SOURCE=$source/feeds/chirpstack-openwrt-feed/apps/node-red/files/node-red.nginx
MANIFEST_SOURCE=$source/database/migrations/ordered/CHECKSUMS.json
PINS=$source/edge/go/cmd/osi-edge/farm_boot_production.go
SQLITE_LINE='Build/Compile/Cargo,chirpstack,--no-default-features --features sqlite)'
# The packages feed. Its lang/rust/rust-package.mk was read at this commit: it
# passes --locked to cargo unless a package says otherwise. Read it again
# before moving the pin.
PACKAGES_FEED='src-git packages https://git.openwrt.org/feed/packages.git^edfb777ba8f968e7b937bc887ec9016441145f1a'
RUST_RECIPE=$source/openwrt/feeds/packages/lang/rust/rust-package.mk
# The one feed patch: OpenWrt's own repair of the mosquitto recipe. It goes
# when the feed's pin has the repair.
MOSQUITTO_PATCH=5b4e1b7aa129094145e370553014e2f70be1a01f388aca9843337d26cc70987b
MOSQUITTO_HASH_LINE='PKG_HASH:=dc815cbd9f27db2fa7fcb06390f7ec1d65b5300827f4c1c7402e62ce9cfd5660'
# The Pi 5 device tree names its header's GPIO chip gpiochip0, and Concentratord
# opens /dev/gpiochip0. The kernel patch that reads the name must take it from
# here: gdev->dev has no device tree node yet when the number is given.
GPIO_PATCH=$source/openwrt/target/linux/bcm27xx/patches-6.12/950-0501-gpiolib-Override-gpiochip-numbers-with-DT-aliases.patch
GPIO_LINE='+	id = of_alias_get_id(to_of_node(gpiochip_choose_fwnode(gc)), "gpiochip");'
# How the base64 body of every uncompressed public key on prime256v1 begins.
EC_KEY_START=MFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAE
# OpenWrt's public key for the packages of 25.12, as the tree's own package
# openwrt-keyring installs it.
OPENWRT_KEY=27d61d827d64ccf2f46dce5f52aec6279404d4a00686dafb22f52f3b4ee675f8
# node_lines FILE...: prints "FILE:LINE:TEXT" for every line that starts node
# as a command, and for a node shebang on the first line. Comment lines are
# skipped, and leading NAME=value assignments are not part of the command.
# Each line is judged with plain matches: no alternation that a grep could
# resolve differently from the next one.
NODE_AWK='FNR == 1 && /^#!/ && /(\/|[[:space:]])node([[:space:]]|$)/ { print FNR ":" $0; next }
/^[[:space:]]*#/ { next }
{
	line = $0
	sub(/^[[:space:]]+/, "", line)
	while (line ~ /^[A-Za-z_][A-Za-z0-9_]*=[^[:space:]]*[[:space:]]/)
		sub(/^[A-Za-z_][A-Za-z0-9_]*=[^[:space:]]*[[:space:]]+/, "", line)
	if (line ~ /^(exec[[:space:]]+)?node([[:space:]]|$)/) { print FNR ":" $0; next }
	rest = $0
	for (;;) {
		pos = 0
		if (match(rest, /[;&|()]/))
			pos = RSTART
		p = index(rest, "{"); if (p && (!pos || p < pos)) pos = p
		p = index(rest, "`"); if (p && (!pos || p < pos)) pos = p
		p = index(rest, "$("); if (p && (!pos || p < pos)) pos = p
		if (!pos)
			next
		rest = substr(rest, pos + 1)
		if (rest ~ /^[[:space:]]*(exec[[:space:]]+)?node([[:space:]]|$)/) { print FNR ":" $0; next }
	}
}'
NO_FLASH=usr/share/luci/menu.d/zz-osi-no-flash-page.json
checks=0
failed=0

ok() {
	checks=$((checks + 1))
	printf 'ok   %s\n' "$1"
}

fail() {
	checks=$((checks + 1))
	failed=$((failed + 1))
	printf 'FAIL %s: %s\n' "$1" "$2" >&2
}

pass() {
	checks=$((checks + 1))
}

sha256() {
	sha256sum "$1" | cut -c1-64
}

node_lines() {
	local f
	for f in "$@"; do
		if [ ! -f "$f" ]; then
			printf '%s: not a file\n' "$f"
			continue
		fi
		# A failure of the scan is reported like a finding: a check must not
		# pass because its tool broke.
		awk "$NODE_AWK" "$f" 2>&1 | cut -c1-160 | sed "s|^|$f:|"
	done
}

# public_key FILE: a regular file that holds one public prime256v1 key in PEM
# form and nothing else. OpenSSL writes such a key as 91 bytes, 124 in base64.
# The two numbers in it must also be a point of the curve.
public_key() {
	local body
	[ -f "$1" ] && [ ! -L "$1" ] || return 1
	case $1 in *.pem) ;; *) return 1 ;; esac
	[ "$(sed -n 1p "$1")" = '-----BEGIN PUBLIC KEY-----' ] && [ "$(sed -n '$p' "$1")" = '-----END PUBLIC KEY-----' ] || return 1
	body=$(sed '1d;$d' "$1" | tr -d '\n')
	case $body in *[!A-Za-z0-9+/=]*) return 1 ;; "$EC_KEY_START"*==) [ "${#body}" = 124 ] || return 1 ;; *) return 1 ;; esac
	openssl pkey -pubin -in "$1" -pubcheck -noout >/dev/null 2>&1
}

# feed_problems: what is wrong with the addresses the image takes later
# packages from. They follow from the release of the tree and the board.
feed_problems() {
	local release target arch want have path
	release=$(tree_release)
	target=$(sed -n "s/^DISTRIB_TARGET='\(.*\)'$/\1/p" "$rootfs/etc/openwrt_release" 2>/dev/null)
	case $target in
	bcm27xx/bcm2711) arch=aarch64_cortex-a72 ;;
	bcm27xx/bcm2712) arch=aarch64_cortex-a76 ;;
	*) echo "etc/openwrt_release names no board of this release: ${target:-none}"; return ;;
	esac
	[ "$(cat "$rootfs/etc/apk/arch" 2>/dev/null)" = "$arch" ] || echo "etc/apk/arch is not $arch"
	want=$(printf "https://downloads.openwrt.org/releases/${release:-unknown}/%s/packages.adb\n" "targets/$target/packages" \
		"packages/$arch/base" "packages/$arch/luci" "packages/$arch/packages" "packages/$arch/routing" | sort)
	have=$(active_lines "$rootfs/etc/apk/repositories.d/distfeeds.list" | sort)
	[ "$have" = "$want" ] || echo "distfeeds.list is not the five addresses of OpenWrt ${release:-unknown} for $target"
	path=$(active_lines "$rootfs/etc/apk/repositories.d/customfeeds.list")
	[ -z "$path" ] || echo "customfeeds.list names an address: $path"
	# apk reads every *.list file of three folders, and one file beside them.
	for path in $(cd "$rootfs" && ls -d etc/apk/repositories etc/apk/repositories.d/* lib/apk/repositories.d/* usr/lib/apk/repositories.d/* 2>/dev/null); do
		case $path in
		etc/apk/repositories.d/distfeeds.list | etc/apk/repositories.d/customfeeds.list)
			[ -f "$rootfs/$path" ] && [ ! -L "$rootfs/$path" ] || echo "$path is no regular file" ;;
		*) echo "$path is not part of the image" ;;
		esac
	done
}

# active_lines FILE: its lines without comments and empty ones.
active_lines() {
	sed 's/^[[:space:]]*//; s/[[:space:]]*$//; /^#/d; /^$/d' "$1" 2>&1
}

# tree_release: the OpenWrt release the source tree is.
tree_release() {
	sed -n 's/^VERSION_NUMBER:=$(if $(VERSION_NUMBER),$(VERSION_NUMBER),\([0-9.]*\))$/\1/p' "$source/openwrt/include/version.mk" 2>/dev/null
}

# nginx_ubus: every nginx file with a directive that serves /ubus, wherever in
# a line it stands. Comments go first, then each directive gets a line.
# 173 and 175 are the braces: find takes a second pair of them for its own.
nginx_ubus() {
	# uci.conf is written at the start of nginx from /etc/config/nginx.
	find "$rootfs/etc/nginx" -type l ! -path "$rootfs/etc/nginx/uci.conf"
	find "$rootfs/etc/nginx" -type f -exec sh -c 'for f; do
		sed "s/^#.*//; s/[[:space:]]#.*//" "$f" | tr "\n\t;\173\175" "  \n\n\n" |
			grep -qE "^ *(location .*ubus|ubus_)" && echo "$f"
	done' sh {} + 2>&1
}

# pin NAME: the digest the Go source pins under NAME.
pin() {
	sed -n "s/^[[:space:]]*$1[[:space:]]*=[[:space:]]*\"\([0-9a-f]\{64\}\)\".*/\1/p" "$PINS" | head -1
}

check_source() {
	local n profile release version
	if [ -f "$CHIRP" ]; then
		n=$(grep -cF "$SQLITE_LINE" "$CHIRP")
		if [ "$n" = 1 ]; then
			ok 'source: chirpstack compiles with --no-default-features --features sqlite, once'
		else
			fail 'source: chirpstack sqlite line' "found $n times in $CHIRP, expected 1"
		fi
		n=$(grep -c 'Build/Compile/Cargo,chirpstack,' "$CHIRP")
		[ "$n" = 1 ] || fail 'source: chirpstack cargo rule' "$n Cargo calls for chirpstack, expected 1"
	else
		fail 'source: chirpstack package' "$CHIRP is missing"
	fi
	# The Rust recipe passes --locked to cargo unless a package says otherwise,
	# and cargo refuses the option twice. The feed's own file is judged too
	# where it is checked out.
	n=$(grep -E '^src-[a-z-]+ (--[a-z=]+ )*packages ' "$source/feeds.conf.default" 2>/dev/null)
	if [ "$n" != "$PACKAGES_FEED" ]; then
		fail 'source: Rust recipe' "the packages feed is not the commit whose recipe was read: $(printf '%s' "${n:-no line}" | tr '\n' ';')"
	elif [ -e "$source/openwrt/feeds/packages" ] &&
		! { grep -qxF 'RUST_PKG_LOCKED ?= 1' "$RUST_RECIPE" && grep -qxF '  CARGO_PKG_ARGS+= --locked' "$RUST_RECIPE"; } 2>/dev/null; then
		fail 'source: Rust recipe' "$RUST_RECIPE does not make --locked the default"
	else
		ok 'source: the pinned Rust recipe builds with --locked by default'
	fi
	# One feed patch and no other. Where the feed is checked out, it must be applied.
	n=$(find "$source/feed-patches" ! -type d 2>/dev/null)
	if [ "$n" != "$source/feed-patches/packages/mosquitto-source.patch" ] ||
		[ "$(sha256sum <"$n" | cut -c1-64)" != "$MOSQUITTO_PATCH" ]; then
		fail 'source: feed patches' "not the recorded mosquitto patch alone: $(printf '%s' "${n:-none}" | head -3 | tr '\n' ';')"
	elif [ -e "$source/openwrt/feeds/packages" ] &&
		! grep -qxF "$MOSQUITTO_HASH_LINE" "$source/openwrt/feeds/packages/net/mosquitto/Makefile" 2>/dev/null; then
		fail 'source: feed patches' 'openwrt/feeds/packages/net/mosquitto/Makefile is not patched'
	else
		ok 'source: the mosquitto patch is the only feed patch, and applied where the feed is checked out'
	fi
	n=$(grep -nE 'RUST_PKG_LOCKED|CARGO_PKG_ARGS|--locked' "$source"/feeds/chirpstack-openwrt-feed/chirpstack/*/Makefile 2>&1)
	[ -z "$n" ] && ok 'source: no ChirpStack package changes the recipe'\''s --locked' ||
		fail 'source: ChirpStack --locked' "$(printf '%s' "$n" | head -3 | tr '\n' ';')"
	[ "$(grep -F 'of_alias_get_id(' "$GPIO_PATCH" 2>/dev/null)" = "$GPIO_LINE" ] &&
		ok 'source: the kernel numbers GPIO chips by their device tree names' ||
		fail 'source: GPIO numbers' "$GPIO_PATCH does not read the gpiochip alias from the chip's own node"
	# One number: the init that reports it, the image's name, the login banner and the GUI's login page.
	version=$(sed -n 's/^set osi-server\.cloud\.firmware_version=//p' "$OVERLAY/etc/uci-defaults/96_osi_server_config" 2>/dev/null)
	grep -qxF " OSI OS ${version:-unknown}" "$OVERLAY/etc/banner" 2>/dev/null &&
		[ "$(sed -n 's/^ *OSI OS v//p' "$source/web/react-gui/src/pages/Login.tsx" 2>/dev/null)" = "${version:-unknown}" ] &&
		ok "source: the banner and the login page say OSI OS $version" ||
		fail 'source: shown version' "the banner or the login page does not say OSI OS ${version:-unknown}, the version the gateway reports"
	release=$(tree_release)
	for profile in $PROFILES; do
		local config=$source/conf/$profile/.config name
		name=${profile##*bcm27xx_}
		if [ -f "$config" ]; then
			n=$(grep -cE '^CONFIG_PACKAGE_node[a-z-]*=(y|m)$' "$config")
			if [ "$n" = 0 ]; then
				ok "source: $name selects no node package"
			else
				fail "source: $name node packages" "$n selected"
			fi
			# The gateway's package list gets this address. Packages of another
			# release, kernel modules above all, do not fit the image.
			# Of two lines defconfig takes the last, so there may be only one.
			[ "$(grep '^CONFIG_VERSION_REPO=' "$config")" = "CONFIG_VERSION_REPO=\"https://downloads.openwrt.org/releases/${release:-unknown}\"" ] &&
				ok "source: $name takes later packages from OpenWrt $release" ||
				fail "source: $name package address" "$(grep '^CONFIG_VERSION_REPO=' "$config" | tr '\n' ' '), but the tree is OpenWrt ${release:-unknown}"
			[ "$(sed -n 's/^CONFIG_VERSION_DIST=//p;s/^CONFIG_VERSION_NUMBER=//p' "$config" | tr '\n' ' ')" = "\"OSI OS\" \"${version:-unknown}\" " ] &&
				ok "source: $name is called OSI OS $version" ||
				fail "source: $name image name" "$(grep -E '^CONFIG_VERSION_(DIST|NUMBER)=' "$config" | tr '\n' ' '), expected OSI OS ${version:-unknown}"
			n=$(grep -cE '^CONFIG_PACKAGE_opkg=(y|m)$' "$config")
			grep -qx 'CONFIG_USE_APK=y' "$config" && [ "$n" = 0 ] &&
				ok "source: $name installs with apk, and opkg is not selected" ||
				fail "source: $name package manager" "$(grep -E '^(# )?CONFIG_(USE_APK|PACKAGE_opkg)[ =]' "$config" | tr '\n' ' ')"
			grep -qx 'CONFIG_PACKAGE_osi-edge=y' "$config" && ok "source: $name selects osi-edge" ||
				fail "source: $name osi-edge" "not selected"
			# Without this word fstools makes a blank card's overlay F2FS, which the
			# first-boot growth leaves alone. scripts/test-image-boot-growth.js runs
			# the fstools code on the finished line.
			grep -qx 'kernel-command-line.patch' "$source/conf/$profile/patches/series" 2>/dev/null &&
				grep -qE '^\+console=.* fstools_overlay_fstype=ext4$' "$source/conf/$profile/patches/kernel-command-line.patch" 2>/dev/null &&
				ok "source: $name formats a blank overlay as ext4" ||
				fail "source: $name overlay" 'no fstools_overlay_fstype=ext4 at the end of the kernel command line'
		else
			fail "source: $name configuration" "$config is missing"
		fi
	done
	for path in usr/share/flows.json etc/uci-defaults/97_osi_db_seed etc/uci-defaults/98_osi_node_red_seed \
		etc/init.d/osi-db-integrity usr/libexec/osi-sync-protocol-capability-cli.js; do
		[ ! -e "$OVERLAY/$path" ] || fail "source: overlay" "$path is back in the bcm2712 overlay"
	done
	pass
	if [ -d "$OVERLAY/usr/share/node-red" ]; then
		n=$(ls "$OVERLAY/usr/share/node-red" | grep -vc '^codecs$')
		[ "$n" = 0 ] && ok 'source: the overlay keeps only codecs under usr/share/node-red' ||
			fail 'source: overlay node-red' "$(ls "$OVERLAY/usr/share/node-red" | grep -v '^codecs$' | tr '\n' ' ')"
	else
		fail 'source: overlay codecs' "$OVERLAY/usr/share/node-red is missing"
	fi
	# LuCI shows a page only when its condition holds, and "/" is never absent.
	[ "$(tr -d ' \t\n' <"$OVERLAY/$NO_FLASH" 2>/dev/null)" = '{"admin/system/flash":{"depends":{"fs":{"/":"absent"}}}}' ] &&
		ok 'source: the LuCI flash and reset page has a condition that never holds' ||
		fail 'source: LuCI flash page' "$NO_FLASH is missing or says something else"
	n=$(node_lines "$OVERLAY/etc/init.d/osi-bootstrap" "$OVERLAY/etc/uci-defaults/95_osi_bootstrap_enable" | wc -l)
	[ "$n" = 0 ] && ok 'source: the first-boot caller and its one-shot do not run node' ||
		fail 'source: first-boot caller' "$(node_lines "$OVERLAY/etc/init.d/osi-bootstrap" "$OVERLAY/etc/uci-defaults/95_osi_bootstrap_enable" | head -3 | tr '\n' ';')"
	# The caller runs `osi-edge provision_fresh`, which the Go init script
	# offers only once edge/rewrite is merged forward.
	if grep -q '^provision_fresh()' "$source/edge/package/files/etc/init.d/osi-edge" 2>/dev/null; then
		ok 'source: the osi-edge init offers provision_fresh'
	else
		fail 'source: osi-edge init' 'no provision_fresh: merge edge/rewrite forward before the build'
	fi
}

# node_calls: lines of the root filesystem that invoke node, outside the two
# path names that carry the GUI and its nginx file.
node_calls() {
	(
		cd "$rootfs" || exit 1
		find etc usr/bin usr/sbin usr/libexec usr/share -type f 2>/dev/null |
			grep -vE '^usr/lib/node-red/gui/|^etc/nginx/conf.d/node-red\.locations$' |
			while read -r f; do
				if ! head -c 2 "$f" | grep -q '#!'; then
					case "$f" in
					etc/* | usr/bin/* | usr/sbin/* | usr/libexec/*) ;;
					*) continue ;;
					esac
				fi
				grep -Iq . "$f" 2>/dev/null || continue
				node_lines "$f"
			done
	)
}

check_rootfs() {
	local n calls pinseed pinmanifest
	[ -d "$rootfs" ] || {
		fail 'rootfs' "$rootfs is not a directory"
		return
	}
	case "$goarch" in
	arm | arm64) ;;
	*)
		fail 'usage' '--goarch must be arm or arm64 with --rootfs'
		return ;;
	esac
	# Packages and executables
	# apk's list of installed packages: an empty line ends a package, and each
	# has one "P:name" and one "V:version". A list that is missing, empty,
	# damaged or without this image's own package proves nothing.
	local database=$rootfs/lib/apk/db/installed
	if [ ! -f "$database" ] || [ -L "$database" ]; then
		fail 'rootfs: package list' 'lib/apk/db/installed is missing or no regular file'
	elif ! awk 'function done_with() {
			if (lines && (names != 1 || versions != 1 || seen[name]++)) bad = 1
			lines = names = versions = 0; name = ""
		}
		/^$/ { done_with(); next } { lines++ } /^P:./ { names++; name = substr($0, 3) } /^V:./ { versions++ }
		END { done_with(); exit !(!bad && ("osi-edge" in seen) && ("busybox" in seen)) }' "$database"; then
		fail 'rootfs: package list' "lib/apk/db/installed is not a list with one name and one version for each package, osi-edge and busybox among them ($(grep -c '^P:' "$database") names)"
	else
		ok "rootfs: apk lists $(grep -c '^P:' "$database") installed packages, osi-edge among them"
		n=$(grep -E '^P:node[a-z0-9._-]*$' "$database")
		[ -z "$n" ] && ok 'rootfs: no node package installed' || fail 'rootfs: node packages' "$(printf '%s' "$n" | tr '\n' ' ')"
	fi
	# One package manager. With opkg beside it, two lists would disagree about
	# what is installed. base-files creates none of opkg's folders with apk.
	[ -f "$rootfs/usr/bin/apk" ] && [ -x "$rootfs/usr/bin/apk" ] && ok 'rootfs: apk is installed' ||
		fail 'rootfs: package manager' 'usr/bin/apk is missing'
	for path in bin/opkg usr/bin/opkg etc/opkg.conf etc/opkg usr/lib/opkg; do
		[ ! -e "$rootfs/$path" ] && [ ! -L "$rootfs/$path" ] || fail 'rootfs: package manager' "$path of opkg is present"
	done
	pass
	for path in usr/bin/node usr/bin/npm usr/bin/corepack usr/lib/node usr/lib/node_modules; do
		[ ! -e "$rootfs/$path" ] || fail 'rootfs: node executable' "$path is present"
	done
	pass
	calls=$(node_calls)
	if [ -z "$calls" ]; then
		ok 'rootfs: no script calls node'
	else
		fail 'rootfs: scripts calling node' "$(printf '%s\n' "$calls" | head -5 | tr '\n' ';')"
	fi
	# The service. verify-binary.sh calls the Go command by name.
	local gobin
	gobin=$(command -v "$GO" 2>/dev/null)
	[ -z "$gobin" ] || PATH=$(dirname "$gobin"):$PATH
	if [ -f "$rootfs/usr/bin/osi-edge" ]; then
		if sh "$source/edge/package/verify-binary.sh" "$rootfs/usr/bin/osi-edge" "$goarch" >/dev/null 2>&1; then
			ok "rootfs: usr/bin/osi-edge is a verified $goarch gateway binary"
		else
			fail 'rootfs: osi-edge binary' "verify-binary.sh refused it (is the Go command $GO available?)"
		fi
	else
		fail 'rootfs: osi-edge binary' 'usr/bin/osi-edge is missing'
	fi
	# osi-edge has switches for its own tests (a false clock among them), read
	# from one environment variable. Nothing else in the image may name it. The
	# scan does not follow links; when it cannot read a file, that is a finding.
	n=$(cd "$rootfs" && find . -type f ! -path ./usr/bin/osi-edge -exec grep -lF OSI_EDGE_TEST_HOOKS -- {} + 2>&1)
	[ -z "$n" ] && ok 'rootfs: no file besides osi-edge names its test switches' ||
		fail 'rootfs: test switches' "$(printf '%s\n' "$n" | head -5 | tr '\n' ';')"
	# A link that names a folder of the build machine is dead on the gateway.
	# One of the gateway's own begins with a top folder of the image. Relative
	# links are not judged, nor a build folder below a name the image has too.
	n=$( { cd "$rootfs" && find . -type l -exec sh -c 'for link; do
		to=$(readlink "$link") || { echo "$link is not readable"; continue; }
		case $to in /*) top=${to#/}; [ -d "./${top%%/*}" ] && [ -n "${top%%/*}" ] || echo "$link -> $to" ;; esac
	done' sh {} +; } 2>&1)
	[ -z "$n" ] && ok 'rootfs: every absolute link begins with a top folder of the image' ||
		fail 'rootfs: foreign link' "$(printf '%s\n' "$n" | head -5 | tr '\n' ';')"
	# apk trusts every key file it finds here. The build copies its own public
	# key as it finds it, a link included.
	n=$(for d in etc/apk etc/apk/keys; do
		[ -d "$rootfs/$d" ] && [ ! -L "$rootfs/$d" ] || echo "$d is missing or a link"
	done)
	[ -z "$n" ] && ok 'rootfs: etc/apk and its keys folder are real folders' ||
		fail 'rootfs: package keys' "$(printf '%s\n' "$n" | tr '\n' ';')"
	n=$(ls -A "$rootfs/etc/apk/keys" 2>&1 | while IFS= read -r path; do
		case $path in public-key.pem | openwrt-25.12.pem) ;; *) echo "$path"; continue ;; esac
		public_key "$rootfs/etc/apk/keys/$path" || echo "$path"
	done)
	[ -z "$n" ] && ok 'rootfs: the package keys are the two of this image, public prime256v1 keys in regular files' ||
		fail 'rootfs: package keys' "no regular file with a public prime256v1 key: $(printf '%s' "$n" | tr '\n' ' ')"
	[ -f "$rootfs/etc/apk/keys/public-key.pem" ] && ok 'rootfs: the key of this build is among them' ||
		fail 'rootfs: package keys' 'etc/apk/keys/public-key.pem is missing'
	[ "$(sha256 "$rootfs/etc/apk/keys/openwrt-25.12.pem" 2>/dev/null)" = "$OPENWRT_KEY" ] && ok "rootfs: OpenWrt's own key is the one of 25.12" ||
		fail 'rootfs: package keys' "etc/apk/keys/openwrt-25.12.pem is not OpenWrt's key for 25.12"
	n=$(feed_problems)
	[ -z "$n" ] && ok 'rootfs: later packages come from the matching OpenWrt release alone' ||
		fail 'rootfs: package addresses' "$(printf '%s' "$n" | tr '\n' ';')"
	# apk reads trusted keys from a second folder, and options such as
	# allow-untrusted from two files. The build writes none of them.
	n=$(for path in lib/apk/keys etc/apk/config lib/apk/config; do
		[ ! -e "$rootfs/$path" ] && [ ! -L "$rootfs/$path" ] || echo "$path"
	done)
	[ -z "$n" ] && ok 'rootfs: nothing else tells apk what to trust' ||
		fail 'rootfs: package trust' "present: $(printf '%s' "$n" | tr '\n' ' ')"
	# The GUI and its nginx file
	if [ -d "$rootfs/usr/lib/node-red/gui" ]; then
		n=$(diff -r "$GUI_SOURCE" "$rootfs/usr/lib/node-red/gui" 2>&1 | wc -l)
		[ "$n" = 0 ] && ok 'rootfs: the GUI is byte-identical to its source' ||
			fail 'rootfs: GUI' "$(diff -r "$GUI_SOURCE" "$rootfs/usr/lib/node-red/gui" 2>&1 | head -3 | tr '\n' ';')"
	else
		fail 'rootfs: GUI' 'usr/lib/node-red/gui is missing'
	fi
	cmp -s "$NGINX_SOURCE" "$rootfs/etc/nginx/conf.d/node-red.locations" &&
		ok 'rootfs: the nginx locations are byte-identical to their source' ||
		fail 'rootfs: nginx locations' 'etc/nginx/conf.d/node-red.locations differs or is missing'
	# LuCI uses admin/ubus. The package's first-boot script adds /ubus unless this file is ours
	if cmp -s "$OVERLAY/etc/nginx/conf.d/luci.locations" "$rootfs/etc/nginx/conf.d/luci.locations" &&
		grep -q ubus "$rootfs/etc/nginx/conf.d/luci.locations" && [ -z "$(nginx_ubus)" ]; then
		ok 'rootfs: nginx does not serve /ubus'
	else
		fail 'rootfs: nginx /ubus' 'etc/nginx/conf.d/luci.locations is not ours, or a file serves /ubus'
	fi
	# One listener, for the programs of this gateway.
	n=$(active_lines "$rootfs/etc/mosquitto/mosquitto.conf" | grep -vE '^(log_dest|persistence|max_queued_messages|max_queued_bytes|allow_anonymous) ')
	if cmp -s "$OVERLAY/etc/mosquitto/mosquitto.conf" "$rootfs/etc/mosquitto/mosquitto.conf" && [ "$n" = 'listener 1883 127.0.0.1' ] &&
		grep -q "^[[:space:]]*option[[:space:]]*use_uci[[:space:]]*'\{0,1\}0'\{0,1\}[[:space:]]*$" "$rootfs/etc/config/mosquitto" 2>/dev/null; then
		ok 'rootfs: the broker listens for local clients'
	else
		fail 'rootfs: broker' "etc/mosquitto/mosquitto.conf is not ours or not used, or has other settings: $(printf '%s' "$n" | tr '\n' ';')"
	fi
	n=usr/share/nftables.d/chain-pre/input_lan/10-osi-ipv6-tcp.nft
	cmp -s "$OVERLAY/$n" "$rootfs/$n" && ok 'rootfs: the IPv6 rule is byte-identical to its source' ||
		fail 'rootfs: IPv6 rule' "$n differs or is missing"
	# The package brings a rule that restarts a gateway without internet.
	n=$(active_lines "$rootfs/etc/config/watchcat")
	[ -z "$n" ] && ok 'rootfs: no rule restarts a gateway without internet' ||
		fail 'rootfs: watchcat' "etc/config/watchcat is missing or has a rule: $(printf '%s' "$n" | tr '\n' ';')"
	# Without network the clock goes on from the newest file under /etc, which sysfixtime finds at start.
	n=
	for path in usr/libexec/osi-clock-floor etc/init.d/osi-clock-floor etc/hotplug.d/ntp/70-osi-irrigation-clock; do
		cmp -s "$OVERLAY/$path" "$rootfs/$path" && [ -x "$rootfs/$path" ] || n="$n $path"
	done
	for path in etc/rc.d/S00sysfixtime etc/rc.d/K90sysfixtime etc/rc.d/K90umount etc/rc.d/S15osi-clock-floor \
		etc/rc.d/K89osi-clock-floor bin/fsync; do
		[ -e "$rootfs/$path" ] || n="$n $path"
	done
	grep -qF 'find /etc -type f' "$rootfs/etc/init.d/sysfixtime" 2>/dev/null || n="$n etc/init.d/sysfixtime"
	[ ! -e "$rootfs/etc/osi-clock-floor" ] && [ ! -L "$rootfs/etc/osi-clock-floor" ] || n="$n etc/osi-clock-floor"
	[ -z "$n" ] && ok 'rootfs: the time is saved for a start without network' ||
		fail 'rootfs: clock floor' "missing, not ours, or must not ship:$n"
	# ChirpStack needs Redis, and procd starts a service again only when it is told to.
	n=$(active_lines "$rootfs/etc/init.d/redis" | grep -x 'procd_set_param respawn .*')
	[ "$n" = 'procd_set_param respawn 3600 5 -1' ] && ok 'rootfs: Redis is started again whenever it ends' ||
		fail 'rootfs: Redis' "etc/init.d/redis has no unlimited respawn: ${n:-none}"
	# The inputs the Go farm boot reads
	pinseed=$(pin farmReleaseSeedSHA)
	pinmanifest=$(pin farmReleaseManifestSHA)
	if [ -n "$pinseed" ] && [ -n "$pinmanifest" ]; then
		ok 'rootfs: the Go source pins both release digests'
	else
		fail 'rootfs: release pins' "not both found in $PINS"
	fi
	[ "$(sha256 "$rootfs/usr/share/db/farming.db" 2>/dev/null)" = "$pinseed" ] &&
		ok 'rootfs: the seed database has its pinned digest' ||
		fail 'rootfs: seed database' "usr/share/db/farming.db is missing or not $pinseed"
	[ "$(sha256 "$rootfs/usr/share/osi-edge/CHECKSUMS.json" 2>/dev/null)" = "$pinmanifest" ] &&
		ok 'rootfs: the migration manifest has its pinned digest' ||
		fail 'rootfs: migration manifest' "usr/share/osi-edge/CHECKSUMS.json is missing or not $pinmanifest"
	# What stays for the codecs and for manual recovery
	n=$(diff -r "$OVERLAY/usr/share/node-red/codecs" "$rootfs/usr/share/node-red/codecs" 2>&1 | wc -l)
	[ "$n" = 0 ] && ok 'rootfs: the codecs are byte-identical to the overlay' ||
		fail 'rootfs: codecs' "$(diff -r "$OVERLAY/usr/share/node-red/codecs" "$rootfs/usr/share/node-red/codecs" 2>&1 | head -3 | tr '\n' ';')"
	[ "$(ls "$rootfs/usr/share/node-red" 2>/dev/null | grep -vc '^codecs$')" = 0 ] &&
		ok 'rootfs: usr/share/node-red holds only codecs' ||
		fail 'rootfs: usr/share/node-red' "$(ls "$rootfs/usr/share/node-red" | grep -v '^codecs$' | tr '\n' ' ')"
	[ -x "$rootfs/usr/bin/sqlite3" ] && ok 'rootfs: sqlite3 is installed' || fail 'rootfs: sqlite3' 'usr/bin/sqlite3 is missing'
	if [ -x "$rootfs/usr/bin/pgrep" ] || grep -q pgrep "$rootfs/bin/busybox" 2>/dev/null; then
		ok 'rootfs: pgrep is available'
	else
		fail 'rootfs: pgrep' 'neither usr/bin/pgrep nor a BusyBox applet'
	fi
	# The directory the service reads its ChirpStack ids from
	if [ -d "$rootfs/srv/node-red" ] && [ ! -L "$rootfs/srv/node-red" ]; then
		[ "$(stat -c %a "$rootfs/srv/node-red")" = 700 ] &&
			ok 'rootfs: srv/node-red is a directory with mode 0700' ||
			fail 'rootfs: srv/node-red' "mode $(stat -c %a "$rootfs/srv/node-red")"
	else
		fail 'rootfs: srv/node-red' 'not a real directory'
	fi
	# The first-boot caller
	for link in etc/rc.d/S99osi-bootstrap etc/rc.d/S99osi-edge; do
		[ -e "$rootfs/$link" ] && ok "rootfs: $link exists" || fail "rootfs: $link" 'missing'
	done
	pass
	[ -z "$(ls "$rootfs/etc/rc.d" 2>/dev/null | grep -i 'node-red')" ] &&
		ok 'rootfs: no node-red start link' || fail 'rootfs: node-red start link' 'present'
	grep -q 'provision_fresh' "$rootfs/etc/init.d/osi-bootstrap" 2>/dev/null &&
		ok 'rootfs: the first-boot caller runs provision_fresh' ||
		fail 'rootfs: first-boot caller' 'etc/init.d/osi-bootstrap does not name provision_fresh'
	for path in etc/osi-bootstrap.fresh-install etc/osi-bootstrap.done etc/init.d/osi-db-integrity \
		etc/uci-defaults/97_osi_db_seed etc/uci-defaults/98_osi_node_red_seed \
		usr/libexec/osi-sync-protocol-capability-cli.js usr/share/flows.json; do
		[ ! -e "$rootfs/$path" ] || fail 'rootfs: file that must not ship' "$path is present"
	done
	pass
	# The LuCI page that flashes or resets the gateway would lose the farm data.
	# LuCI reads the menu files in name order, and the last one to name a page
	# decides whether it is shown. Lua controllers come after all of them.
	cmp -s "$OVERLAY/$NO_FLASH" "$rootfs/$NO_FLASH" &&
		ok 'rootfs: the file that hides the LuCI flash page is there' ||
		fail 'rootfs: LuCI flash page' "$NO_FLASH differs or is missing"
	n=$(cd "$rootfs/${NO_FLASH%/*}" 2>/dev/null && grep -l 'admin/system/flash' -- *.json | tail -1)
	[ "$n" = "${NO_FLASH##*/}" ] && ok 'rootfs: no later menu file shows the LuCI flash page again' ||
		fail 'rootfs: LuCI flash page' "${n:-no menu file} decides about it"
	n=$(grep -rlE 'system/flash"' "$rootfs/usr/share/luci/menu.d" 2>/dev/null | sed 's|.*/||' | grep -vxE 'luci-mod-system\.json|zz-osi-no-flash-page\.json')
	[ -z "$n" ] && [ -z "$(grep -rl 'flash' "$rootfs/usr/lib/lua/luci/controller" 2>/dev/null)" ] &&
		ok 'rootfs: no other LuCI menu entry leads to the flash page' ||
		fail 'rootfs: LuCI flash page' "another entry leads to it: $n"
	# Both release files name one board: gate 1 goes by the first, the package addresses by the second.
	n=$(sed -n 's/^OPENWRT_BOARD="\(.*\)"$/\1/p' "$rootfs/usr/lib/os-release" 2>/dev/null)
	[ -n "$n" ] && grep -qxF "DISTRIB_TARGET='$n'" "$rootfs/etc/openwrt_release" 2>/dev/null &&
		ok "rootfs: both release files name $n" || fail 'rootfs: board' "usr/lib/os-release names ${n:-none}, etc/openwrt_release does not"
	# The version, and ChirpStack itself
	grep -qx 'set osi-server.cloud.firmware_version=1.0.0' "$rootfs/etc/uci-defaults/96_osi_server_config" 2>/dev/null &&
		ok 'rootfs: firmware_version is 1.0.0' || fail 'rootfs: firmware_version' 'not 1.0.0 in 96_osi_server_config'
	grep -qx 'PRETTY_NAME="OSI OS 1.0.0"' "$rootfs/usr/lib/os-release" 2>/dev/null && grep -qx ' OSI OS 1.0.0' "$rootfs/etc/banner" 2>/dev/null &&
		ok 'rootfs: the image is called OSI OS 1.0.0' || fail 'rootfs: image name' 'usr/lib/os-release or etc/banner does not say OSI OS 1.0.0'
	[ -x "$rootfs/usr/bin/chirpstack" ] && ok 'rootfs: chirpstack is installed' || fail 'rootfs: chirpstack' 'usr/bin/chirpstack is missing'
}

check_source
[ -z "$rootfs" ] || check_rootfs
printf 'verify-go-image: %d checks, %d failed\n' "$checks" "$failed" >&2
[ "$failed" = 0 ]
