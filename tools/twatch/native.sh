#!/usr/bin/env bash
set -eu
cd "$(dirname "$0")"
B=${B:-$HOME/.cache/osi-twatch}
mkdir -p "$B"
args=(-Wall -Wextra -Werror -std=c++17 -O2 native.cpp)
if command -v g++ >/dev/null; then
  g++ "${args[@]}" -o "$B/client"
else
  podman run --rm --network none -v "$PWD:/src:ro,z" -w /src docker.io/library/node:22-bookworm \
    sh -ec 'g++ "$@" -o /tmp/client && cat /tmp/client' sh "${args[@]}" >"$B/client"
  chmod +x "$B/client"
fi
