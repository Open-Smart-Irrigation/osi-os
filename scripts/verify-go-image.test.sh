#!/bin/sh
# Runs verify-go-image.sh on a stand-in source tree and root filesystem, once
# whole and once per defect: every check must pass on the untouched stand-in
# and fail on the stand-in that holds what the check is there to catch.
# The Go command and the gateway binary are stand-ins; nothing is built.
# Run: OSI_TEST_SCRATCH=<directory outside /tmp> sh scripts/verify-go-image.test.sh
set -eu

HERE=$(cd "$(dirname "$0")" && pwd)
REPO=$(cd "$HERE/.." && pwd)
VERIFIER=$REPO/scripts/verify-go-image.sh
SCRATCH=${OSI_TEST_SCRATCH:?set OSI_TEST_SCRATCH to a scratch directory}
work=$(mktemp -d "$SCRATCH/verify-go-image.XXXXXX")
trap 'chmod -R u+rwX "$work" 2>/dev/null; rm -rf "$work"' EXIT
host_path=$PATH
passed=0
failed=0

fail() {
	failed=$((failed + 1))
	printf 'FAIL %s: %s\n' "$1" "$2" >&2
}

mkdir -p "$work/bin"
# Stand-in for `go version -m -- FILE`: prints the metadata a stand-in binary
# carries, one tab-separated line per field as the real command does.
cat >"$work/bin/go" <<'STUB'
#!/bin/sh
[ "$1" = version ] && [ "$2" = -m ] || exit 1
shift 2
[ "${1:-}" = -- ] && shift
awk '{sub(/^META-\t/, "\t"); print}' "$1"
STUB
chmod 755 "$work/bin/go"
export PATH="$work/bin:$host_path"

OVERLAY=conf/full_raspberrypi_bcm27xx_bcm2712/files
MENU=usr/share/luci/menu.d
GUI=feeds/chirpstack-openwrt-feed/apps/node-red/files/gui
SQLITE='	$(call Build/Compile/Cargo,chirpstack,--no-default-features --features sqlite)'

# The release both profiles and the OpenWrt tree name, and a later one.
RELEASE=25.12.6
KERNEL_PATCHES=openwrt/target/linux/bcm27xx/patches-6.12
MOVED=25.12.7
# Two public prime256v1 keys: one made for this test, whose private half was
# never kept, and the one OpenWrt signs 25.12 with.
KEY_START=MFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAE
pem() {
	printf '%s\n' '-----BEGIN PUBLIC KEY-----' "$(printf '%s' "$1" | cut -c1-64)" "$(printf '%s' "$1" | cut -c65-)" '-----END PUBLIC KEY-----'
}
OWN_KEY=$(pem "${KEY_START}A9nZiMifx3uSoY9q8iYh7E4g8zTJW5RArtF9Y1d/RGOtekQsTLODZX7NCIAzaoS2Pv6b2nQcRo0ijW8PytlsFg==")
OPENWRT_KEY=$(pem "${KEY_START}CqruC4JU7pfpnkQuueBaT29I1dFxXbc7xYsY5R2+r3Hg3SO3B2QLpMaghA9Uzx/E2PGaNkYe24uPPg/n7Q9Jeg==")

IPV6_RULE=usr/share/nftables.d/chain-pre/input_lan/10-osi-ipv6-tcp.nft
# make_source DIR: the files the verifier reads from a source tree.
make_source() {
	mkdir -p "$1/feeds/chirpstack-openwrt-feed/chirpstack/chirpstack" \
		"$1/$GUI/assets" "$1/$GUI/locales/en" \
		"$1/feeds/chirpstack-openwrt-feed/apps/node-red/files" \
		"$1/database/migrations/ordered" "$1/edge/package" \
		"$1/edge/go/cmd/osi-edge" "$1/$OVERLAY/usr/share/node-red/codecs" \
		"$1/$OVERLAY/etc/init.d" "$1/$OVERLAY/etc/uci-defaults" "$1/web/react-gui/src/pages"
	cp "$REPO/$OVERLAY/etc/banner" "$1/$OVERLAY/etc/"
	mkdir -p "$1/$OVERLAY/etc/nginx/conf.d"
	cp "$REPO/$OVERLAY/etc/nginx/conf.d/luci.locations" "$1/$OVERLAY/etc/nginx/conf.d/"
	cp "$REPO/$OVERLAY/etc/uci-defaults/96_osi_server_config" "$1/$OVERLAY/etc/uci-defaults/"
	mkdir -p "$1/$OVERLAY/etc/mosquitto"
	cp "$REPO/$OVERLAY/etc/mosquitto/mosquitto.conf" "$1/$OVERLAY/etc/mosquitto/"
	mkdir -p "$1/$OVERLAY/${IPV6_RULE%/*}"
	cp "$REPO/$OVERLAY/$IPV6_RULE" "$1/$OVERLAY/$IPV6_RULE"
	mkdir -p "$1/$OVERLAY/usr/libexec" "$1/$OVERLAY/etc/hotplug.d/ntp"
	for f in usr/libexec/osi-clock-floor etc/init.d/osi-clock-floor etc/hotplug.d/ntp/70-osi-irrigation-clock; do
		cp "$REPO/$OVERLAY/$f" "$1/$OVERLAY/$f"
	done
	cp "$REPO/web/react-gui/src/pages/Login.tsx" "$1/web/react-gui/src/pages/"
	printf 'define Build/Compile\n%s\nendef\n' "$SQLITE" >"$1/feeds/chirpstack-openwrt-feed/chirpstack/chirpstack/Makefile"
	mkdir -p "$1/openwrt/include"
	cp "$REPO/openwrt/include/version.mk" "$1/openwrt/include/"
	mkdir -p "$1/$KERNEL_PATCHES"
	cp "$REPO/$KERNEL_PATCHES"/950-0501-*.patch "$1/$KERNEL_PATCHES/"
	cp "$REPO/feeds.conf.default" "$1/"
	cp -R "$REPO/feed-patches" "$1/"
	for profile in bcm2711 bcm2712; do
		mkdir -p "$1/conf/full_raspberrypi_bcm27xx_$profile"
		cp -R "$REPO/conf/full_raspberrypi_bcm27xx_$profile/patches" "$1/conf/full_raspberrypi_bcm27xx_$profile/"
		printf '%s\n' 'CONFIG_TARGET_PROFILE="x"' 'CONFIG_PACKAGE_osi-edge=y' 'CONFIG_PACKAGE_busybox=y' \
			'CONFIG_USE_APK=y' '# CONFIG_PACKAGE_opkg is not set' \
			'CONFIG_VERSION_DIST="OSI OS"' 'CONFIG_VERSION_NUMBER="1.0.0"' \
			"CONFIG_VERSION_REPO=\"https://downloads.openwrt.org/releases/$RELEASE\"" \
			>"$1/conf/full_raspberrypi_bcm27xx_$profile/.config"
	done
	printf '%s\n' '<html>stand-in</html>' >"$1/$GUI/index.html"
	# A GUI asset may say node: its path is one of the two allowed names.
	printf '%s\n' '// node is not required to serve this' 'export const x = 1;' >"$1/$GUI/assets/app.js"
	printf '%s\n' '{"a": "b"}' >"$1/$GUI/locales/en/a.json"
	printf '%s\n' 'location /gui/ {' '    proxy_pass http://127.0.0.1:1880/gui/;' '}' \
		>"$1/feeds/chirpstack-openwrt-feed/apps/node-red/files/node-red.nginx"
	printf '%s\n' '{"ordered": ["one"]}' >"$1/database/migrations/ordered/CHECKSUMS.json"
	cp "$REPO/edge/package/verify-binary.sh" "$1/edge/package/verify-binary.sh"
	mkdir -p "$1/edge/package/files/etc/init.d"
	printf '%s\n' '#!/bin/sh /etc/rc.common' 'provision_fresh() { :; }' >"$1/edge/package/files/etc/init.d/osi-edge"
	printf '%s\n' 'export const decode = () => 1;' >"$1/$OVERLAY/usr/share/node-red/codecs/a_decoder.js"
	printf '%s\n' 'export const decode = () => 2;' >"$1/$OVERLAY/usr/share/node-red/codecs/b_decoder.js"
	mkdir -p "$1/$OVERLAY/$MENU"
	cp "$REPO/$OVERLAY/$MENU/zz-osi-no-flash-page.json" "$1/$OVERLAY/$MENU/"
	printf '%s\n' '#!/bin/sh /etc/rc.common' 'START=99' 'start() {' '	"$EDGE" provision_fresh' '}' \
		>"$1/$OVERLAY/etc/init.d/osi-bootstrap"
	printf '%s\n' '#!/bin/sh' '"$root/etc/init.d/osi-bootstrap" enable || exit 1' \
		>"$1/$OVERLAY/etc/uci-defaults/95_osi_bootstrap_enable"
}

# make_rootfs DIR SOURCE: a root filesystem the verifier must accept. The seed
# and the manifest are copied from the source, and the pins are their digests.
make_rootfs() {
	local r="$1" s="$2" seed manifest
	mkdir -p "$r/usr/bin" "$r/lib/apk/db" "$r/usr/libexec" "$r/etc/uci-defaults" "$r/usr/share/db" "$r/usr/share/osi-edge" \
		"$r/usr/share/node-red/codecs" "$r/usr/lib/node-red/gui" "$r/etc/nginx/conf.d" "$r/srv/node-red" \
		"$r/etc/rc.d" "$r/etc/init.d" "$r/bin"
	# A stand-in gateway binary that carries the metadata the verifier reads.
	printf '%s\n' 'stand-in gateway binary' 'META-	path	osi-edge/cmd/osi-edge' 'META-	mod	osi-edge' \
		'META-	build	GOOS=linux' 'META-	build	GOARCH=arm64' 'OSI_EDGE_TEST_HOOKS' >"$r/usr/bin/osi-edge"
	chmod 755 "$r/usr/bin/osi-edge"
	printf '%s\n' 'C:Q1a=' 'P:busybox' 'V:1.37.0-r7' 'A:x' '' 'C:Q1b=' 'P:osi-edge' 'V:1.0.0-r1' 'A:x' '' \
		'C:Q1c=' 'P:chirpstack' 'V:4.20.2-r1' 'A:x' '' >"$r/lib/apk/db/installed"
	printf '%s\n' '#!/bin/sh' 'uci -q batch <<EOF' 'set osi-server.cloud.firmware_version=1.0.0' 'commit osi-server' 'EOF' \
		>"$r/etc/uci-defaults/96_osi_server_config"
	mkdir -p "$r/usr/lib"
	printf '%s\n' 'NAME="OSI OS"' 'PRETTY_NAME="OSI OS 1.0.0"' 'OPENWRT_BOARD="bcm27xx/bcm2712"' >"$r/usr/lib/os-release"
	cp "$s/$OVERLAY/etc/banner" "$r/etc/"
	printf 'stand-in seed database\n' >"$r/usr/share/db/farming.db"
	cp "$s/database/migrations/ordered/CHECKSUMS.json" "$r/usr/share/osi-edge/CHECKSUMS.json"
	cp "$s/$OVERLAY/usr/share/node-red/codecs/"* "$r/usr/share/node-red/codecs/"
	cp -R "$s/$GUI/." "$r/usr/lib/node-red/gui/"
	cp "$s/feeds/chirpstack-openwrt-feed/apps/node-red/files/node-red.nginx" "$r/etc/nginx/conf.d/node-red.locations"
	cp "$s/$OVERLAY/etc/nginx/conf.d/luci.locations" "$r/etc/nginx/conf.d/"
	ln -s tmp "$r/var" # as in the image; the next link leads there
	ln -s /var/lib/nginx/uci.conf "$r/etc/nginx/uci.conf"
	mkdir -p "$r/etc/mosquitto" "$r/etc/config"
	cp "$s/$OVERLAY/etc/mosquitto/mosquitto.conf" "$r/etc/mosquitto/"
	printf '%s\n' 'config owrt owrt' "	option use_uci 0" >"$r/etc/config/mosquitto"
	cp "$REPO/$OVERLAY/etc/config/watchcat" "$r/etc/config/"
	cp "$REPO/$OVERLAY/etc/init.d/redis" "$r/etc/init.d/"
	mkdir -p "$r/etc/hotplug.d/ntp"
	for f in usr/libexec/osi-clock-floor etc/init.d/osi-clock-floor etc/hotplug.d/ntp/70-osi-irrigation-clock; do
		cp "$s/$OVERLAY/$f" "$r/$f"
	done
	cp "$REPO/openwrt/package/base-files/files/etc/init.d/sysfixtime" "$r/etc/init.d/"
	: >"$r/bin/fsync"
	for f in S00sysfixtime K90sysfixtime K90umount S15osi-clock-floor K89osi-clock-floor; do : >"$r/etc/rc.d/$f"; done
	mkdir -p "$r/${IPV6_RULE%/*}"
	cp "$s/$OVERLAY/$IPV6_RULE" "$r/$IPV6_RULE"
	chmod 755 "$r/usr/lib/node-red" "$r/usr/lib/node-red/gui" "$r/usr/lib/node-red/gui/assets"
	chmod 644 "$r/usr/lib/node-red/gui/index.html" "$r/usr/lib/node-red/gui/assets/app.js"
	chmod 700 "$r/srv/node-red"
	mkdir -p "$r/$MENU"
	cp "$s/$OVERLAY/$MENU/zz-osi-no-flash-page.json" "$r/$MENU/"
	printf '%s\n' '{"admin/system/flash":{"action":{"type":"view","path":"system/flash"},"depends":{"acl":["luci-mod-system-flash"]}}}' \
		>"$r/$MENU/luci-mod-system.json"
	: >"$r/etc/rc.d/S99osi-bootstrap"
	: >"$r/etc/rc.d/S99osi-edge"
	cp "$s/$OVERLAY/etc/init.d/osi-bootstrap" "$r/etc/init.d/osi-bootstrap"
	printf '%s\n' '#!/bin/sh /etc/rc.common' 'START=99' >"$r/etc/init.d/osi-edge"
	printf '%s\n' '#!/bin/sh /etc/rc.common' 'START=99' >"$r/etc/init.d/osi-identityd"
	printf '%s\n' 'stand-in chirpstack' >"$r/usr/bin/chirpstack"
	chmod 755 "$r/usr/bin/chirpstack" "$r/etc/init.d/osi-bootstrap" "$r/etc/init.d/osi-edge" "$r/etc/init.d/osi-identityd"
	: >"$r/usr/bin/sqlite3"
	: >"$r/usr/bin/pgrep"
	: >"$r/usr/bin/apk"
	chmod 755 "$r/usr/bin/sqlite3" "$r/usr/bin/pgrep" "$r/usr/bin/apk"
	printf '%s\n' 'busybox stand-in listing pgrep and nothing of node' >"$r/bin/busybox"
	mkdir -p "$r/etc/apk/keys" "$r/etc/apk/repositories.d" "$r/tmp" "$r/sbin"
	printf '%s\n' "$OWN_KEY" >"$r/etc/apk/keys/public-key.pem"
	printf '%s\n' "$OPENWRT_KEY" >"$r/etc/apk/keys/openwrt-25.12.pem"
	printf '%s\n' "DISTRIB_TARGET='bcm27xx/bcm2712'" "DISTRIB_ARCH='aarch64_cortex-a76'" >"$r/etc/openwrt_release"
	echo aarch64_cortex-a76 >"$r/etc/apk/arch"
	printf '%s\n' '# add your custom package feeds here' '#' >"$r/etc/apk/repositories.d/customfeeds.list"
	printf "https://downloads.openwrt.org/releases/$RELEASE/%s/packages.adb\n" targets/bcm27xx/bcm2712/packages \
		packages/aarch64_cortex-a76/base packages/aarch64_cortex-a76/luci packages/aarch64_cortex-a76/packages \
		packages/aarch64_cortex-a76/routing >"$r/etc/apk/repositories.d/distfeeds.list"
	# Links as the image has them: relative, and into folders of the gateway.
	ln -s /tmp/resolv.conf "$r/etc/resolv.conf"
	ln -s ../bin/busybox "$r/sbin/reboot"
	seed=$(sha256sum "$r/usr/share/db/farming.db" | cut -c1-64)
	manifest=$(sha256sum "$r/usr/share/osi-edge/CHECKSUMS.json" | cut -c1-64)
	printf '%s\n' 'const (' "	farmReleaseSeedSHA     = \"$seed\"" "	farmReleaseManifestSHA = \"$manifest\"" ')' \
		>"$s/edge/go/cmd/osi-edge/farm_boot_production.go"
}

# run_verifier ROOTFS GOARCH [PATH]: the verifier's output and exit status.
run_verifier() {
	status=0
	PATH="${3:-$PATH}" sh "$VERIFIER" --source "$repo" --rootfs "$1" --goarch "$2" >"$work/out" 2>"$work/err" || status=$?
}

# case NAME EXPECT-STATUS WORD SHELL-BODY: a fresh stand-in, the change the
# body makes, then the verifier. With a status of 1 the word must name a
# failed check; with 0 no check may fail.
case_defect() {
	local name="$1" want="$2" word="$3"
	rootfs="$work/$name-rootfs"
	repo="$work/$name-repo"
	cp -R "$base_rootfs" "$rootfs"
	cp -R "$base_repo" "$repo"
	(cd "$work" && eval "$4")
	run_verifier "$rootfs" "${5:-arm64}" "${6:-$PATH}"
	if [ "$status" != "$want" ]; then
		fail "$name" "exit $status, expected $want: $(tail -1 "$work/err")"
	elif [ "$want" = 1 ] && ! grep -q "FAIL $word" "$work/out" "$work/err"; then
		fail "$name" "no failed check names '$word': $(grep '^FAIL' "$work/out" "$work/err" | cut -c1-120 | tr '\n' ';')"
	else
		passed=$((passed + 1))
	fi
}

# only WORD: the last case failed no other check.
only() {
	if grep -h '^FAIL' "$work/out" "$work/err" | grep -qv "^FAIL $1"; then
		fail "${repo##*/}" "another check failed too: $(grep -h '^FAIL' "$work/out" "$work/err" | cut -c1-120 | tr '\n' ';')"
	fi
}

base_repo="$work/base-repo"
base_rootfs="$work/base-rootfs"
make_source "$base_repo"
make_rootfs "$base_rootfs" "$base_repo"
repo="$base_repo"

# ---- the untouched stand-in passes
run_verifier "$base_rootfs" arm64
if [ "$status" = 0 ] && ! grep -q '^FAIL' "$work/out" "$work/err"; then
	passed=$((passed + 1))
else
	fail whole "exit $status: $(grep '^FAIL' "$work/out" "$work/err" | cut -c1-140 | tr '\n' ';')"
fi
grep -q '0 failed' "$work/err" || fail whole "summary: $(tail -1 "$work/err")"
checks_whole=$(grep -c '^ok ' "$work/out")

# ---- the two allowed path names may name node; anywhere else may not
case_defect gui-asset-says-node 0 '' 'printf "%s\n" "node nothing.js" >"$repo/$GUI/assets/other.js"; cp "$repo/$GUI/assets/other.js" "$rootfs/usr/lib/node-red/gui/assets/other.js"; chmod 644 "$rootfs/usr/lib/node-red/gui/assets/other.js"'
case_defect node-executable 1 'rootfs: node executable' ': >"$rootfs/usr/bin/node"'
case_defect node-package 1 'rootfs: node packages' 'printf "P:node-red\nV:4.0-r1\n\n" >>"$rootfs/lib/apk/db/installed"'
only 'rootfs: node packages'
case_defect node-package-with-digits 1 'rootfs: node packages' 'printf "P:nodejs20\nV:20-r1\n\n" >>"$rootfs/lib/apk/db/installed"'
case_defect package-list-missing 1 'rootfs: package list' 'rm "$rootfs/lib/apk/db/installed"'
only 'rootfs: package list'
case_defect package-list-empty 1 'rootfs: package list' ': >"$rootfs/lib/apk/db/installed"'
case_defect package-list-of-something-else 1 'rootfs: package list' 'printf "P:musl\nV:1-r1\n\n" >"$rootfs/lib/apk/db/installed"'
case_defect package-list-without-versions 1 'rootfs: package list' 'sed -i "/^V:/d" "$rootfs/lib/apk/db/installed"'
case_defect package-list-is-a-link 1 'rootfs: package list' 'mv "$rootfs/lib/apk/db/installed" "$rootfs/lib/apk/db/list"; ln -s list "$rootfs/lib/apk/db/installed"'
case_defect package-list-in-opkg-form 1 'rootfs: package list' 'sed -i "s/^P:/Package: /; s/^V:/Version: /" "$rootfs/lib/apk/db/installed"'
# One package's name must not be read with the version of another.
case_defect package-list-name-without-version 1 'rootfs: package list' 'printf "P:osi-edge\nA:x\n\nV:1.0.0-r1\nA:x\n\nP:busybox\nV:1-r1\n\n" >"$rootfs/lib/apk/db/installed"'
only 'rootfs: package list'
case_defect package-list-two-names 1 'rootfs: package list' 'printf "P:osi-extra\nP:osi-other\nV:1-r1\n\n" >>"$rootfs/lib/apk/db/installed"'
case_defect package-list-two-versions 1 'rootfs: package list' 'sed -i "s/^V:1.0.0-r1$/&\nV:1.0.0-r2/" "$rootfs/lib/apk/db/installed"'
case_defect package-list-name-twice 1 'rootfs: package list' 'printf "P:osi-edge\nV:1.0.0-r2\n\n" >>"$rootfs/lib/apk/db/installed"'
case_defect package-list-without-last-empty-line 0 '' 'sed -i "\$d" "$rootfs/lib/apk/db/installed"'
case_defect apk-missing 1 'rootfs: package manager: usr/bin/apk' 'rm "$rootfs/usr/bin/apk"'
only 'rootfs: package manager'
case_defect opkg-program 1 'rootfs: package manager: bin/opkg' ': >"$rootfs/bin/opkg"'
case_defect opkg-program-in-usr 1 'rootfs: package manager: usr/bin/opkg' 'ln -s /nowhere "$rootfs/usr/bin/opkg"'
case_defect opkg-list 1 'rootfs: package manager: usr/lib/opkg' 'mkdir -p "$rootfs/usr/lib/opkg"; printf "Package: busybox\n" >"$rootfs/usr/lib/opkg/status"'
only 'rootfs: package manager'
case_defect opkg-keys 1 'rootfs: package manager: etc/opkg' 'mkdir -p "$rootfs/etc/opkg/keys"; printf "untrusted comment: x\nRWQ=\n" >"$rootfs/etc/opkg/keys/0123456789abcdef"'
case_defect opkg-settings 1 'rootfs: package manager: etc/opkg.conf' ': >"$rootfs/etc/opkg.conf"'
case_defect script-calls-node 1 'rootfs: scripts calling node' 'printf "#!/bin/sh\nnode /usr/lib/x.js\n" >"$rootfs/etc/init.d/x"; chmod 755 "$rootfs/etc/init.d/x"'
case_defect script-shebang-node 1 'rootfs: scripts calling node' 'printf "#!/usr/bin/env node\nx\n" >"$rootfs/usr/libexec/y"; chmod 755 "$rootfs/usr/libexec/y"'
case_defect script-with-assignments 1 'rootfs: scripts calling node' 'printf "#!/bin/sh\nPATH=/a/b node w\n# node in a comment\n" >"$rootfs/usr/bin/z"; chmod 755 "$rootfs/usr/bin/z"'
case_defect empty-assignment-ends 0 '' 'printf "dir= x\n" >"$rootfs/etc/openssl.cnf"'
case_defect empty-assignment-then-node 1 'rootfs: scripts calling node' 'printf "#!/bin/sh\nA= node w\n" >"$rootfs/usr/bin/v"; chmod 755 "$rootfs/usr/bin/v"'
case_defect prose-is-not-a-call 0 '' 'printf "#!/bin/sh\ncommand -v node >/dev/null\n# then node c.js\n[ -x /usr/bin/node ]\n" >"$rootfs/usr/bin/w"; chmod 755 "$rootfs/usr/bin/w"'
case_defect binary-tagged 1 'rootfs: osi-edge binary' 'printf "META-\tbuild\t-tags=eventtrace\n" >>"$rootfs/usr/bin/osi-edge"'
case_defect go-missing 1 'rootfs: osi-edge binary' ':' arm64 "$host_path"
case_defect gui-changed 1 'rootfs: GUI' 'printf "changed\n" >"$rootfs/usr/lib/node-red/gui/index.html"'
case_defect gui-file-missing 1 'rootfs: GUI' 'rm "$rootfs/usr/lib/node-red/gui/assets/app.js"'
case_defect nginx-changed 1 'rootfs: nginx locations' 'printf "location /x {}\n" >>"$rootfs/etc/nginx/conf.d/node-red.locations"'
case_defect luci-locations-of-package 1 'rootfs: nginx /ubus' 'printf "location /cgi-bin/luci {}\n" >"$rootfs/etc/nginx/conf.d/luci.locations"'
case_defect ubus-open 1 'rootfs: nginx /ubus' 'printf "location /ubus {\n\tubus_interpreter;\n}\n" >"$rootfs/etc/nginx/conf.d/other.locations"'
case_defect ubus-open-on-one-line 1 'rootfs: nginx /ubus' 'printf "server { listen 80; location /ubus { ubus_interpreter; } }\n" >"$rootfs/etc/nginx/conf.d/other.conf"'
only 'rootfs: nginx /ubus'
case_defect ubus-open-over-two-lines 1 'rootfs: nginx /ubus' 'printf "location\n\t/ubus\n{ return 200; }\n" >"$rootfs/etc/nginx/conf.d/other.conf"'
case_defect ubus-under-another-address 1 'rootfs: nginx /ubus' 'printf "location /calls { ubus_socket_path /var/run/ubus.sock; }\n" >"$rootfs/etc/nginx/conf.d/other.conf"'
case_defect nginx-file-is-a-link 1 'rootfs: nginx /ubus' 'ln -s /usr/share/other.conf "$rootfs/etc/nginx/conf.d/other.conf"'
case_defect ubus-in-a-comment 0 '' 'printf "# location /ubus { ubus_interpreter; }\nserver { listen 80; } # no location /ubus {\n" >"$rootfs/etc/nginx/conf.d/other.conf"'
case_defect broker-without-address 1 'rootfs: broker' 'sed -i "s/^listener 1883.*/listener 1883 /" "$repo/$OVERLAY/etc/mosquitto/mosquitto.conf"; cp "$repo/$OVERLAY/etc/mosquitto/mosquitto.conf" "$rootfs/etc/mosquitto/"'
only 'rootfs: broker'
case_defect broker-second-listener 1 'rootfs: broker' 'printf "listener 1884\n" >>"$repo/$OVERLAY/etc/mosquitto/mosquitto.conf"; cp "$repo/$OVERLAY/etc/mosquitto/mosquitto.conf" "$rootfs/etc/mosquitto/"'
case_defect broker-other-folder 1 'rootfs: broker' 'printf "include_dir /etc/mosquitto/conf.d\n" >>"$repo/$OVERLAY/etc/mosquitto/mosquitto.conf"; cp "$repo/$OVERLAY/etc/mosquitto/mosquitto.conf" "$rootfs/etc/mosquitto/"'
case_defect broker-of-package 1 'rootfs: broker' 'printf "listener 1883\n" >"$rootfs/etc/mosquitto/mosquitto.conf"'
case_defect broker-other-config 1 'rootfs: broker' 'sed -i "s/0/1/" "$rootfs/etc/config/mosquitto"'
case_defect broker-no-config 1 'rootfs: broker' 'rm "$rootfs/etc/config/mosquitto"'
case_defect ipv6-rule-missing 1 'rootfs: IPv6 rule' 'rm "$rootfs/$IPV6_RULE"'
only 'rootfs: IPv6 rule'
case_defect ipv6-rule-open 1 'rootfs: IPv6 rule' 'sed -i "s/fe80/2000/" "$rootfs/$IPV6_RULE"'
case_defect watchcat-of-package 1 'rootfs: watchcat' 'printf "\nconfig watchcat\n\toption period '\''6h'\''\n\toption mode '\''ping_reboot'\''\n" >"$rootfs/etc/config/watchcat"'
only 'rootfs: watchcat'
case_defect watchcat-rule-added 1 'rootfs: watchcat' 'printf "  config watchcat\n" >>"$rootfs/etc/config/watchcat"'
case_defect watchcat-missing 1 'rootfs: watchcat' 'rm "$rootfs/etc/config/watchcat"'
case_defect clock-program-changed 1 'rootfs: clock floor' 'printf "#\n" >>"$rootfs/usr/libexec/osi-clock-floor"'
only 'rootfs: clock floor'
case_defect clock-program-mode 1 'rootfs: clock floor' 'chmod 644 "$rootfs/usr/libexec/osi-clock-floor"'
case_defect clock-hook-old 1 'rootfs: clock floor' 'sed -i "/osi-clock-floor/d" "$rootfs/etc/hotplug.d/ntp/70-osi-irrigation-clock"'
case_defect clock-saved-after-umount 1 'rootfs: clock floor' 'mv "$rootfs/etc/rc.d/K89osi-clock-floor" "$rootfs/etc/rc.d/K91osi-clock-floor"'
case_defect clock-not-started 1 'rootfs: clock floor' 'rm "$rootfs/etc/rc.d/S15osi-clock-floor"'
case_defect clock-sysfixtime-other 1 'rootfs: clock floor' 'sed -i "s/-type f/-name x/" "$rootfs/etc/init.d/sysfixtime"'
case_defect clock-fsync-missing 1 'rootfs: clock floor' 'rm "$rootfs/bin/fsync"'
case_defect clock-file-ships 1 'rootfs: clock floor' ': >"$rootfs/etc/osi-clock-floor"'
case_defect redis-once 1 'rootfs: Redis' 'sed -i "/respawn/d" "$rootfs/etc/init.d/redis"'
only 'rootfs: Redis'
case_defect redis-gives-up 1 'rootfs: Redis' 'sed -i "s/ 3600 5 -1//" "$rootfs/etc/init.d/redis"'
case_defect redis-in-a-comment 1 'rootfs: Redis' 'sed -i "s/procd_set_param respawn/# &/" "$rootfs/etc/init.d/redis"'
case_defect firmware-old 1 'rootfs: firmware_version' 'sed -i "s/1.0.0/0.9.0/" "$rootfs/etc/uci-defaults/96_osi_server_config"'
case_defect seed-changed 1 'rootfs: seed database' 'printf "changed\n" >>"$rootfs/usr/share/db/farming.db"'
case_defect manifest-changed 1 'rootfs: migration manifest' 'printf "{}\n" >"$rootfs/usr/share/osi-edge/CHECKSUMS.json"'
case_defect pins-missing 1 'rootfs: release pins' ': >"$repo/edge/go/cmd/osi-edge/farm_boot_production.go"'
case_defect codec-changed 1 'rootfs: codecs' 'printf "changed\n" >>"$rootfs/usr/share/node-red/codecs/a_decoder.js"'
case_defect codec-against-source 1 'rootfs: codecs' 'printf "changed\n" >>"$repo/$OVERLAY/usr/share/node-red/codecs/a_decoder.js"'
case_defect node-red-dir-extra 1 'rootfs: usr/share/node-red:' 'mkdir -p "$rootfs/usr/share/node-red/nodes"; : >"$rootfs/usr/share/node-red/nodes/n.js"'
case_defect sqlite-missing 1 'rootfs: sqlite3' 'rm "$rootfs/usr/bin/sqlite3"'
case_defect pgrep-missing 1 'rootfs: pgrep' 'rm "$rootfs/usr/bin/pgrep"; printf "no applet here\n" >"$rootfs/bin/busybox"'
case_defect srv-mode 1 'rootfs: srv/node-red' 'chmod 755 "$rootfs/srv/node-red"'
case_defect srv-symlink 1 'rootfs: srv/node-red' 'rm -r "$rootfs/srv/node-red"; ln -s /elsewhere "$rootfs/srv/node-red"'
case_defect edge-link-missing 1 'rootfs: etc/rc.d/S99osi-edge' 'rm "$rootfs/etc/rc.d/S99osi-edge"'
case_defect fresh-record-ships 1 'rootfs: file that must not ship' ': >"$rootfs/etc/osi-bootstrap.fresh-install"'
case_defect stamp-ships 1 'rootfs: file that must not ship' ': >"$rootfs/etc/osi-bootstrap.done"'
case_defect node-red-link 1 'rootfs: node-red start link' ': >"$rootfs/etc/rc.d/S99node-red"'
case_defect caller-without-provision 1 'rootfs: first-boot caller' 'printf "#!/bin/sh\n" >"$rootfs/etc/init.d/osi-bootstrap"'
case_defect test-switch-in-init 1 'rootfs: test switches: ./etc/init.d/osi-edge' 'printf "export OSI_EDGE_TEST_HOOKS=1\n" >>"$rootfs/etc/init.d/osi-edge"'
case_defect test-switch-in-binary 1 'rootfs: test switches: ./usr/sbin/x' 'mkdir -p "$rootfs/usr/sbin"; printf "\0\1OSI_EDGE_TEST_HOOKS\0" >"$rootfs/usr/sbin/x"'
case_defect test-switch-second-program 1 'rootfs: test switches: ./opt/osi-edge' 'mkdir -p "$rootfs/opt"; cp "$rootfs/usr/bin/osi-edge" "$rootfs/opt/osi-edge"'
[ "$(id -u)" = 0 ] || case_defect test-switch-unreadable 1 'rootfs: test switches: grep: ./etc/secret' ': >"$rootfs/etc/secret"; chmod 000 "$rootfs/etc/secret"'
case_defect key-is-a-build-link 1 'rootfs: package keys: no regular file with a public prime256v1 key: public-key.pem' 'ln -sf /work/openwrt/public-key.pem "$rootfs/etc/apk/keys/public-key.pem"'
case_defect link-to-the-build-machine 1 'rootfs: foreign link: ./usr/share/x y -> /work/' 'ln -s /work/openwrt/x "$rootfs/usr/share/x y"'
only 'rootfs: foreign link'
case_defect link-to-the-root 1 'rootfs: foreign link' 'ln -s / "$rootfs/usr/share/x"'
case_defect link-with-two-slashes 1 'rootfs: foreign link: ./usr/share/x -> //work/' 'ln -s //work/openwrt/x "$rootfs/usr/share/x"'
[ "$(id -u)" = 0 ] || case_defect links-unreadable 1 'rootfs: foreign link' 'mkdir "$rootfs/etc/locked"; chmod 000 "$rootfs/etc/locked"'
[ "$(id -u)" = 0 ] || case_defect rootfs-unenterable 1 'rootfs: foreign link' 'chmod 000 "$rootfs"'
case_defect key-is-a-link-in-the-image 1 'rootfs: package keys' 'mv "$rootfs/etc/apk/keys/public-key.pem" "$rootfs/etc/key"; ln -s ../../key "$rootfs/etc/apk/keys/public-key.pem"'
only 'rootfs: package keys'
case_defect key-is-no-key 1 'rootfs: package keys' 'printf "not a key\n" >"$rootfs/etc/apk/keys/public-key.pem"'
case_defect key-of-opkg 1 'rootfs: package keys' 'printf "untrusted comment: x\nRWQ=\n" >"$rootfs/etc/apk/keys/0123456789abcdef"'
# Real keys of the wrong kind, made here and gone with the stand-in.
case_defect key-on-another-curve 1 'rootfs: package keys: .*openwrt-25.12.pem' 'openssl ecparam -name secp384r1 -genkey -noout | openssl ec -pubout -out "$rootfs/etc/apk/keys/openwrt-25.12.pem"'
case_defect key-on-another-curve-of-that-size 1 'rootfs: package keys: .*openwrt-25.12.pem' 'openssl ecparam -name secp256k1 -genkey -noout | openssl ec -pubout -out "$rootfs/etc/apk/keys/openwrt-25.12.pem"'
case_defect key-of-rsa 1 'rootfs: package keys: .*public-key.pem' 'openssl genrsa 2048 | openssl rsa -pubout -out "$rootfs/etc/apk/keys/public-key.pem"'
case_defect key-is-private 1 'rootfs: package keys: .*public-key.pem' 'openssl ecparam -name prime256v1 -genkey -noout -out "$rootfs/etc/apk/keys/public-key.pem"'
case_defect key-with-the-private-one 1 'rootfs: package keys: .*public-key.pem' 'openssl ecparam -name prime256v1 -genkey -noout >>"$rootfs/etc/apk/keys/public-key.pem"'
case_defect key-private-beside-it 1 'rootfs: package keys: .*private-key.pem' 'openssl ecparam -name prime256v1 -genkey -noout -out "$rootfs/etc/apk/keys/private-key.pem"'
# The right form and length, but no point of the curve; and a good key that is not OpenWrt's.
case_defect key-off-the-curve 1 'rootfs: package keys: .*public-key.pem' 'pem "${KEY_START}EREREREREREREREREREREREREREREREREREREREREREiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIg==" >"$rootfs/etc/apk/keys/public-key.pem"'
only 'rootfs: package keys'
case_defect key-in-the-place-of-openwrts 1 'rootfs: package keys: .*not OpenWrt' 'cp "$rootfs/etc/apk/keys/public-key.pem" "$rootfs/etc/apk/keys/openwrt-25.12.pem"'
only 'rootfs: package keys'
case_defect key-made-as-the-build-does 0 '' 'openssl ecparam -name prime256v1 -genkey -noout | openssl ec -pubout >"$rootfs/etc/apk/keys/public-key.pem"'
case_defect key-cut-short 1 'rootfs: package keys' 'sed -i "3d" "$rootfs/etc/apk/keys/public-key.pem"'
case_defect key-under-another-name 1 'rootfs: package keys: .*public-key.pub' 'cp "$rootfs/etc/apk/keys/public-key.pem" "$rootfs/etc/apk/keys/public-key.pub"'
case_defect key-of-somebody-else 1 'rootfs: package keys: .*other.pem' 'openssl ecparam -name prime256v1 -genkey -noout | openssl ec -pubout >"$rootfs/etc/apk/keys/other.pem"'
only 'rootfs: package keys'
case_defect key-of-the-build-missing 1 'rootfs: package keys: etc/apk/keys/public-key.pem is missing' 'rm "$rootfs/etc/apk/keys/public-key.pem"'
only 'rootfs: package keys'
case_defect keys-missing 1 'rootfs: package keys' 'rm "$rootfs/etc/apk/keys/"*'
case_defect keys-folder-is-a-link 1 'rootfs: package keys: etc/apk/keys is missing or a link' 'mv "$rootfs/etc/apk/keys" "$rootfs/etc/realkeys"; ln -s ../realkeys "$rootfs/etc/apk/keys"'
case_defect apk-folder-is-a-link 1 'rootfs: package keys: etc/apk is missing or a link' 'mv "$rootfs/etc/apk" "$rootfs/etc/realapk"; ln -s realapk "$rootfs/etc/apk"'
case_defect second-key-folder 1 'rootfs: package trust: present: lib/apk/keys' 'mkdir "$rootfs/lib/apk/keys"'
only 'rootfs: package trust'
case_defect apk-told-to-trust-all 1 'rootfs: package trust: present: etc/apk/config' 'echo allow-untrusted >"$rootfs/etc/apk/config"'
# ---- where the gateway takes later packages from
FEEDS=etc/apk/repositories.d
case_defect feeds-of-another-release 1 'rootfs: package addresses: distfeeds.list' 'sed -i "s/$RELEASE/$MOVED/" "$rootfs/$FEEDS/distfeeds.list"'
only 'rootfs: package addresses'
case_defect feeds-of-the-other-board 1 'rootfs: package addresses: distfeeds.list' 'sed -i "s/a76/a72/; s/bcm2712/bcm2711/" "$rootfs/$FEEDS/distfeeds.list"'
case_defect feeds-from-elsewhere 1 'rootfs: package addresses: distfeeds.list' 'sed -i "s/downloads.openwrt.org/mirror.example/" "$rootfs/$FEEDS/distfeeds.list"'
case_defect feeds-one-more 1 'rootfs: package addresses: distfeeds.list' 'echo https://mirror.example/packages.adb >>"$rootfs/$FEEDS/distfeeds.list"'
case_defect feeds-one-missing 1 'rootfs: package addresses: distfeeds.list' 'sed -i "/luci/d" "$rootfs/$FEEDS/distfeeds.list"'
case_defect feeds-missing 1 'rootfs: package addresses: distfeeds.list' 'rm "$rootfs/$FEEDS/distfeeds.list"'
case_defect feeds-custom 1 'rootfs: package addresses: customfeeds.list' 'echo https://mirror.example/packages.adb >>"$rootfs/$FEEDS/customfeeds.list"'
case_defect feeds-another-file 1 'rootfs: package addresses: etc/apk/repositories.d/x.list' 'echo https://mirror.example/packages.adb >"$rootfs/$FEEDS/x.list"'
case_defect feeds-old-file 1 'rootfs: package addresses: etc/apk/repositories is' ': >"$rootfs/etc/apk/repositories"'
case_defect feeds-of-another-cpu 1 'rootfs: package addresses: etc/apk/arch' 'echo aarch64_generic >"$rootfs/etc/apk/arch"'
case_defect feeds-for-no-board-of-ours 1 'rootfs: package addresses: etc/openwrt_release' 'sed -i "s/bcm2712/bcm2709/" "$rootfs/etc/openwrt_release"'
case_defect feeds-of-the-pi4 0 '' 'sed -i "s/a76/a72/; s/bcm2712/bcm2711/" "$rootfs/$FEEDS/distfeeds.list" "$rootfs/etc/apk/arch" "$rootfs/etc/openwrt_release" "$rootfs/usr/lib/os-release"'
case_defect board-of-the-other-file 1 'rootfs: board' 'sed -i "s/bcm2712/bcm2711/" "$rootfs/usr/lib/os-release"'
only 'rootfs: board'
case_defect chirpstack-missing 1 'rootfs: chirpstack' 'rm "$rootfs/usr/bin/chirpstack"'
case_defect wrong-goarch 1 'usage' ':' mips

# ---- the source checks
case_defect source-line-twice 1 'source: chirpstack sqlite line' 'printf "%s\n%s\n" "$SQLITE" "$SQLITE" >"$repo/feeds/chirpstack-openwrt-feed/chirpstack/chirpstack/Makefile"'
case_defect source-line-no-sqlite 1 'source: chirpstack sqlite line' 'sed -i "s/ --features sqlite//" "$repo/feeds/chirpstack-openwrt-feed/chirpstack/chirpstack/Makefile"'
case_defect source-lock-off 1 'source: ChirpStack --locked' 'printf "RUST_PKG_LOCKED:=0\n" >>"$repo/feeds/chirpstack-openwrt-feed/chirpstack/chirpstack/Makefile"'
case_defect source-locked-twice 1 'source: ChirpStack --locked' 'mkdir -p "$repo/feeds/chirpstack-openwrt-feed/chirpstack/chirpstack-concentratord"; printf "%s\n" "(call Build/Compile/Cargo,gateway-id,--locked)" >"$repo/feeds/chirpstack-openwrt-feed/chirpstack/chirpstack-concentratord/Makefile"'
case_defect source-lock-off-other-package 1 'source: ChirpStack --locked' 'mkdir -p "$repo/feeds/chirpstack-openwrt-feed/chirpstack/chirpstack-concentratord"; printf "%s\n" "RUST_PKG_LOCKED:=0" >"$repo/feeds/chirpstack-openwrt-feed/chirpstack/chirpstack-concentratord/Makefile"'
case_defect source-cargo-arguments-replaced 1 'source: ChirpStack --locked' 'mkdir -p "$repo/feeds/chirpstack-openwrt-feed/chirpstack/chirpstack-concentratord"; printf "%s\n" "CARGO_PKG_ARGS:=" >"$repo/feeds/chirpstack-openwrt-feed/chirpstack/chirpstack-concentratord/Makefile"'
case_defect source-feed-moved 1 'source: Rust recipe' 'sed -i "s/^\(src-git packages .*\)1a$/\11b/" "$repo/feeds.conf.default"'
only 'source: Rust recipe'
case_defect source-feed-second-line 1 'source: Rust recipe' 'echo "src-git-full packages https://example.org/packages.git" >>"$repo/feeds.conf.default"'
case_defect source-feed-forced 1 'source: Rust recipe' 'sed -i "s/^src-git packages/src-git --force packages/" "$repo/feeds.conf.default"'
case_defect source-feed-unpinned 1 'source: Rust recipe' 'rm "$repo/feeds.conf.default"'
# rust_recipe EXPRESSION: the feed as the build checks it out, its Rust recipe changed and mosquitto patched.
rust_recipe() {
	mkdir -p "$repo/openwrt/feeds/packages/lang/rust"
	printf '%s\n' 'RUST_PKG_LOCKED ?= 1' 'ifeq ($(strip $(RUST_PKG_LOCKED)),1)' '  CARGO_PKG_ARGS+= --locked' 'endif' |
		sed "$1" >"$repo/openwrt/feeds/packages/lang/rust/rust-package.mk"
	mkdir -p "$repo/openwrt/feeds/packages/net/mosquitto"
	sed -n "s/^+PKG_/PKG_/p" "$repo/feed-patches/packages/mosquitto-source.patch" >"$repo/openwrt/feeds/packages/net/mosquitto/Makefile"
}
case_defect source-recipe-as-pinned 0 '' 'rust_recipe ""'
case_defect source-recipe-unlocked 1 'source: Rust recipe' 'rust_recipe "s/^RUST_PKG_LOCKED ?= 1/RUST_PKG_LOCKED ?= 0/"'
only 'source: Rust recipe'
case_defect source-recipe-without-option 1 'source: Rust recipe' 'rust_recipe "/--locked/d"'
case_defect source-recipe-missing 1 'source: Rust recipe' 'mkdir -p "$repo/openwrt/feeds/packages"'
case_defect source-feed-patch 1 'source: feed patches' 'echo x >"$repo/feed-patches/packages/rust.patch"'
only 'source: feed patches'
case_defect source-feed-patch-missing 1 'source: feed patches' 'rm "$repo/feed-patches/packages/mosquitto-source.patch"'
case_defect source-feed-patch-changed 1 'source: feed patches' 'sed -i "s/dc815cbd/dc815cbe/" "$repo/feed-patches/packages/mosquitto-source.patch"'
case_defect source-feed-not-patched 1 'source: feed patches' 'rust_recipe ""; sed -n "s/^-PKG_/PKG_/p" "$repo/feed-patches/packages/mosquitto-source.patch" >"$repo/openwrt/feeds/packages/net/mosquitto/Makefile"'
only 'source: feed patches'
case_defect source-gpio-old-line 1 'source: GPIO numbers' 'sed -i "s/to_of_node(gpiochip_choose_fwnode(gc))/gdev->dev.of_node/" "$repo/$KERNEL_PATCHES"/950-0501-*.patch'
only 'source: GPIO numbers'
case_defect source-gpio-patch-missing 1 'source: GPIO numbers' 'rm "$repo/$KERNEL_PATCHES"/950-0501-*.patch'
case_defect source-opkg-selected 1 'source: bcm2711 package manager' 'echo CONFIG_PACKAGE_opkg=y >>"$repo/conf/full_raspberrypi_bcm27xx_bcm2711/.config"'
only 'source: bcm2711 package manager'
case_defect source-without-apk 1 'source: bcm2712 package manager' 'sed -i "s/^CONFIG_USE_APK=y/# CONFIG_USE_APK is not set/" "$repo/conf/full_raspberrypi_bcm27xx_bcm2712/.config"'
case_defect source-profile-node 1 'source: bcm2711 node packages' 'printf "CONFIG_PACKAGE_node=y\n" >>"$repo/conf/full_raspberrypi_bcm27xx_bcm2711/.config"'
case_defect source-old-package-address 1 'source: bcm2712 package address' 'sed -i "s#releases/$RELEASE#releases/24.10.7#" "$repo/conf/full_raspberrypi_bcm27xx_bcm2712/.config"'
only 'source: bcm2712 package address'
case_defect source-no-package-address 1 'source: bcm2711 package address' 'sed -i "/CONFIG_VERSION_REPO/d" "$repo/conf/full_raspberrypi_bcm27xx_bcm2711/.config"'
case_defect source-second-package-address 1 'source: bcm2712 package address' 'echo "CONFIG_VERSION_REPO=\"https://downloads.openwrt.org/releases/24.10.7\"" >>"$repo/conf/full_raspberrypi_bcm27xx_bcm2712/.config"'
case_defect source-old-name 1 'source: bcm2711 image name' 'sed -i "s/OSI OS/ChirpStack Gateway OS/" "$repo/conf/full_raspberrypi_bcm27xx_bcm2711/.config"'
only 'source: bcm2711 image name'
case_defect source-old-number 1 'source: bcm2712 image name' 'sed -i "s/^\(CONFIG_VERSION_NUMBER=\).*/\1\"4.9.0\"/" "$repo/conf/full_raspberrypi_bcm27xx_bcm2712/.config"'
case_defect source-banner-behind 1 'source: shown version' 'sed -i "s/OSI OS 1.0.0/OSI OS 0.9.0/" "$repo/$OVERLAY/etc/banner"'
only 'source: shown version'
case_defect source-login-page-behind 1 'source: shown version' 'sed -i "s/OSI OS v1.0.0/OSI OS v0.9.0/" "$repo/web/react-gui/src/pages/Login.tsx"'
case_defect rootfs-old-name 1 'rootfs: image name' 'sed -i "s/OSI OS 1.0.0/ChirpStack Gateway OS 4.9.0/" "$rootfs/usr/lib/os-release"'
case_defect rootfs-old-banner 1 'rootfs: image name' 'rm "$rootfs/etc/banner"'
case_defect source-openwrt-moved 1 'source: bcm2711 package address' 'sed -i "s/$RELEASE/$MOVED/" "$repo/openwrt/include/version.mk"'
case_defect source-openwrt-release-unknown 1 'source: bcm2712 package address' 'rm "$repo/openwrt/include/version.mk"'
case_defect source-overlay-without-ext4 1 'source: bcm2712 overlay' 'sed -i "s/ fstools_overlay_fstype=ext4$//" "$repo/conf/full_raspberrypi_bcm27xx_bcm2712/patches/kernel-command-line.patch"'
only 'source: bcm2712 overlay'
case_defect source-overlay-patch-not-applied 1 'source: bcm2711 overlay' 'sed -i "/kernel-command-line/d" "$repo/conf/full_raspberrypi_bcm27xx_bcm2711/patches/series"'
case_defect source-profile-no-edge 1 'source: bcm2712 osi-edge' 'sed -i "/CONFIG_PACKAGE_osi-edge=y/d" "$repo/conf/full_raspberrypi_bcm27xx_bcm2712/.config"'
case_defect flash-page-shown 1 'rootfs: LuCI flash page' 'rm "$rootfs/$MENU/zz-osi-no-flash-page.json"'
case_defect flash-page-shown-later 1 'rootfs: LuCI flash page' 'cp "$rootfs/$MENU/luci-mod-system.json" "$rootfs/$MENU/zzz-other.json"'
case_defect flash-page-by-another-entry 1 'rootfs: LuCI flash page' 'sed "s#admin/system/flash#admin/system/firmware#" "$rootfs/$MENU/luci-mod-system.json" >"$rootfs/$MENU/luci-app-x.json"'
case_defect flash-page-lua 1 'rootfs: LuCI flash page' 'mkdir -p "$rootfs/usr/lib/lua/luci/controller"; echo flash >"$rootfs/usr/lib/lua/luci/controller/x.lua"'
case_defect source-flash-page-condition 1 'source: LuCI flash page' 'for f in "$repo/$OVERLAY/$MENU" "$rootfs/$MENU"; do sed -i "s/absent/directory/" "$f/zz-osi-no-flash-page.json"; done'
case_defect source-overlay-keeps-node 1 'source: overlay' ': >"$repo/$OVERLAY/usr/share/flows.json"'
case_defect source-overlay-node-red-extra 1 'source: overlay node-red' 'mkdir -p "$repo/$OVERLAY/usr/share/node-red/nodes"; : >"$repo/$OVERLAY/usr/share/node-red/nodes/n.js"'
case_defect source-caller-runs-node 1 'source: first-boot caller' 'printf "node /a.js\n" >>"$repo/$OVERLAY/etc/uci-defaults/95_osi_bootstrap_enable"'
case_defect source-init-without-provision 1 'source: osi-edge init' 'sed -i "/^provision_fresh()/d" "$repo/edge/package/files/etc/init.d/osi-edge"'

# ---- a scan that cannot run is a finding, not a pass
broken="$work/verifier-broken.sh"
# The whole scan program gives way to a complete string that no awk can run,
# in a script the shell still parses: the failure must come from the scan,
# not from the verifier itself. The apostrophe is written as character 39 so
# that this program needs none.
awk '
	index($0, "NODE_AWK=" sprintf("%c", 39)) == 1 { printf "NODE_AWK=%c(%c\n", 39, 39; skip = 1; next }
	skip && $0 == "}" sprintf("%c", 39) { skip = 0; next }
	skip { next }
	{ print }' "$VERIFIER" >"$broken"
cmp -s "$VERIFIER" "$broken" && fail broken-scan "the broken copy is the verifier"
status=0
sh "$broken" --source "$base_repo" >"$work/out" 2>"$work/err" || status=$?
if [ "$status" = 1 ] && grep -q 'FAIL source: first-boot caller' "$work/out" "$work/err"; then
	passed=$((passed + 1))
else
	fail broken-scan "a verifier whose scan cannot run must fail the caller check (exit $status)"
fi

printf 'verify-go-image test: %d checks in the whole stand-in, %d cases passed, %d failed\n' "$checks_whole" "$passed" "$failed"
[ "$failed" = 0 ]
