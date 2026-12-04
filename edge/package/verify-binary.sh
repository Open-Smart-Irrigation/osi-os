#!/bin/sh
# Host-side check for the binary staged as /usr/bin/osi-edge in a gateway image.
set -eu

if [ "$#" -ne 2 ]; then
  echo 'usage: verify-binary.sh STAGED_OSI_EDGE arm|arm64' >&2
  exit 2
fi
binary=$1
arch=$2
case "$arch" in
  arm|arm64) ;;
  *) echo 'expected gateway Go architecture arm or arm64' >&2; exit 2 ;;
esac
if [ ! -f "$binary" ] || ! metadata=$(go version -m -- "$binary"); then
  echo 'osi-edge binary build metadata is missing or unreadable' >&2
  exit 1
fi

printf '%s\n' "$metadata" | awk -F '\t' -v arch="$arch" '
  $2 == "path" && $3 == "osi-edge/cmd/osi-edge" { have_path++ }
  $2 == "mod" && $3 == "osi-edge" { have_module++ }
  $2 == "build" && $3 == "GOOS=linux" { have_os++ }
  $2 == "build" && $3 == "GOARCH=" arch { have_arch++ }
  $2 == "build" && $3 ~ /^-tags=/ {
    tags = substr($3, 7)
    n = split(tags, names, /[,[:space:]"\047]+/)
    for (i = 1; i <= n; i++) if (names[i] == "eventtrace") tagged = 1
  }
  END {
    if (tagged) {
      print "refusing an osi-edge binary built with the eventtrace tag" > "/dev/stderr"
      exit 1
    }
    if (have_path != 1 || have_module != 1 || have_os != 1 || have_arch != 1) {
      print "missing osi-edge executable build metadata or wrong gateway target" > "/dev/stderr"
      exit 1
    }
    print "osi-edge gateway binary verified for linux/" arch
  }
'
