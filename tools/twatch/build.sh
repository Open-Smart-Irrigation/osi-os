#!/usr/bin/env bash
set -eu
cd "$(dirname "$0")"
B=${B:-$HOME/.cache/osi-twatch}
export PATH="$B:$PATH" ARDUINO_DIRECTORIES_DATA="$B/data" ARDUINO_DIRECTORIES_USER="$B/user"
arduino-cli compile -j 10 --fqbn 'esp32:esp32:twatch_ultra:USBMode=hwcdc,CDCOnBoot=cdc,PartitionScheme=app3M_fat9M_16MB,Revision=Radio_SX1262' --libraries "$B/libs" --output-dir "$B/out" Watch
