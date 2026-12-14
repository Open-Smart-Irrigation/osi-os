#!/usr/bin/env bash
set -eu
cd "$(dirname "$0")"
B=${B:-$HOME/.cache/osi-twatch}
podman run --rm --network none -v "$PWD:/src:ro,z" -v "$B/libs/lvgl:/lv:ro,z" \
  docker.io/library/node:22-bookworm bash -ec '
    mkdir /tmp/ui && cd /tmp/ui
    export FLAGS="-I/lv -DLV_CONF_SKIP=1 -DLV_FONT_MONTSERRAT_22=1 -DLV_MEM_SIZE=524288"
    find /lv/src -name "*.c" | xargs -P10 -n1 sh -ec '\''gcc -w $FLAGS -c "$0" -o "$(echo "$0" | tr / _).o"'\''
    g++ -std=c++17 $FLAGS /src/layout.cpp ./*.o -o /tmp/ui/test
    /tmp/ui/test'
