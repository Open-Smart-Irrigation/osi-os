#!/usr/bin/env bash
set -eu
cd "$(dirname "$0")"
B=${B:-$HOME/.cache/osi-twatch}
bash native.sh
node --test bench.test.js
node simulate.js >"$B/result.json"
node timing.js >"$B/timing.json"
bash radio.sh
bash layout.sh
bash build.sh
sha256sum "$B/out/Watch.ino.bin"
cd ../..
node --test scripts/test-radio-{flow,chirpstack}.js conf/*2712/files/usr/share/node-red/osi-valve-control/{api,workers}.test.js
node .claude/skills/anti-slop-writing/slop-check.js tools/twatch/README.md
node scripts/verify-doc-hygiene.js
