#!/usr/bin/env bash
# Dependencies live entirely outside the tree. Target verified on Linux x86-64.
set -euo pipefail
B=${B:-$HOME/.cache/osi-twatch}
mkdir -p "$B/user/libraries"
export PATH="$B:$PATH" ARDUINO_DIRECTORIES_DATA="$B/data" ARDUINO_DIRECTORIES_USER="$B/user"
if [[ ! -x "$B/arduino-cli" ]]; then
  archive=$(mktemp "$B/arduino-cli.XXXXXX")
  trap 'rm -f "$archive"' EXIT
  curl -fsSL https://downloads.arduino.cc/arduino-cli/arduino-cli_1.6.0_Linux_64bit.tar.gz -o "$archive"
  echo "321ee249f44c78053234fec0f36101092bc6021bf24939e15e0cc2449c5ed250  $archive" | sha256sum --check
  tar -xzf "$archive" -C "$B" arduino-cli
fi
arduino-cli version | grep 'Version: 1.6.0 '
arduino-cli core update-index --additional-urls https://espressif.github.io/arduino-esp32/package_esp32_index.json
arduino-cli core install esp32:esp32@3.3.10
checkout_library() (
  local repo=$1 dest=$2 rev=$3 stage
  if [[ ! -d "$dest" ]]; then
    stage=$(mktemp -d "$dest.stage.XXXXXX")
    trap 'rm -rf -- "$stage"' EXIT
    git init -q "$stage"
    git -C "$stage" fetch --depth=1 "https://github.com/Xinyuan-LilyGO/$repo.git" "$rev"
    git -C "$stage" checkout -q --detach "$rev"
    mv -T -- "$stage" "$dest"
  fi
  [[ "$(git -C "$dest" rev-parse HEAD)" == "$rev" ]] || { echo "Unexpected revision in $dest" >&2; exit 1; }
)
checkout_library LilyGoLib "$B/user/libraries/LilyGoLib" 7d81fa3690783fb5f97ae11e1c11b052af63c486
checkout_library LilyGoLib-ThirdParty "$B/libs" 7279435d6ff92204596a93bfb60b4170ea6b738d
