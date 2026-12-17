#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")"
B=${B:-$HOME/.cache/osi-twatch}
podman run --rm --network none -v "$PWD:/src:ro,z" -v "$B/libs/RadioLib:/radio:ro,z" \
  docker.io/library/node:22-bookworm sh -ec '
    cd /radio/src
    g++ -std=c++20 -I. /src/radio.cpp *.cpp modules/SX126x/*.cpp protocols/PhysicalLayer/*.cpp utils/*.cpp -o /tmp/check
    /tmp/check' | node -e '
  const assert=require("node:assert/strict");
  const {airtime}=require("./simulate");
  const rows=require("node:fs").readFileSync(0,"utf8").trim().split("\n");
  assert.equal(rows.length,612);
  for(const row of rows){
    const [sf,up,n,us]=row.split(" ").map(Number);
    assert.equal(Math.round(1000*airtime(n,sf,up)),us,row);
  }
  console.log("612 airtimes match RadioLib to the microsecond");'
