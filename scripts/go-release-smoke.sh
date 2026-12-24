#!/bin/sh
# The 1.0 release smoke: builds osi-edge for one architecture with the release
# flags (docs/build/building-firmware.md) and runs cmd/osi-release-smoke on it.
#
# Usage: go-release-smoke.sh amd64|arm64
#
# Needs go, bwrap and a filled module cache (go mod download). Everything runs
# in a namespace with a loopback interface only and the repository read-only,
# as uid 0 of that namespace, which the farm boot's ownership check requires.
# The host must be able to execute the chosen architecture.
set -eu
umask 022
case "${1:-}" in
amd64 | arm64) arch=$1 ;;
*)
	sed -n 's/^# \(Usage:.*\)/\1/p' "$0" >&2
	exit 2
	;;
esac
repo=$(cd "$(dirname "$0")/.." && pwd)
goroot=$(cd "$repo/edge/go" && go env GOROOT)
modules=$(cd "$repo/edge/go" && go env GOMODCACHE)
work=$(mktemp -d "${RUNNER_TEMP:-${TMPDIR:-/tmp}}/go-release-smoke.XXXXXXXX")
trap 'rm -rf "$work"' EXIT
mkdir "$work/tmp" "$work/cache" "$work/cards"

bwrap --unshare-user --uid 0 --gid 0 --unshare-net --unshare-pid --die-with-parent \
	--ro-bind /usr /usr --ro-bind /etc /etc --symlink usr/bin /bin --symlink usr/lib /lib --symlink usr/lib64 /lib64 \
	--ro-bind "$goroot" /go --ro-bind "$modules" /modules --ro-bind "$repo" /repo \
	--bind "$work" /work --bind "$work/tmp" /tmp --proc /proc --dev /dev --remount-ro / --chdir /repo/edge/go \
	-- /usr/bin/env -i PATH=/go/bin:/usr/bin HOME=/work TMPDIR=/work/tmp SMOKE_ARCH="$arch" \
	GOROOT=/go GOMODCACHE=/modules GOCACHE=/work/cache GOMAXPROCS=2 GOMEMLIMIT=3GiB GOFLAGS=-p=2 GOPROXY=off GOWORK=off \
	GOTOOLCHAIN=local GOENV=off GOTELEMETRY=off CGO_ENABLED=0 /bin/sh -euc '
	# Loopback only: no uplink, no DNS, no cloud.
	awk "NR > 2 && \$1 != \"lo:\" { bad = 1 } END { exit bad }" /proc/net/dev
	go vet -mod=readonly ./cmd/osi-release-smoke
	go build -buildvcs=false -mod=readonly -o /work/smoke ./cmd/osi-release-smoke
	GOARCH=$SMOKE_ARCH go build -buildvcs=false -mod=readonly -trimpath -ldflags="-s -w" -o /work/osi-edge ./cmd/osi-edge
	if [ "$SMOKE_ARCH" = arm64 ]; then
		sh /repo/edge/package/verify-binary.sh /work/osi-edge arm64
	fi
	GOARCH=$SMOKE_ARCH /work/smoke -binary /work/osi-edge -repo /repo -work /work/cards
'
