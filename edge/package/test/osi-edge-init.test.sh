#!/bin/sh
# Run the init wrapper with stub UCI and procd against a scratch root.
set -eu

HERE=$(cd "$(dirname "$0")" && pwd)
INIT=${OSI_EDGE_TEST_INIT:-$HERE/../files/etc/init.d/osi-edge}
SCRATCH=${OSI_TEST_SCRATCH:?set OSI_TEST_SCRATCH to a scratch directory}
root=$(mktemp -d "$SCRATCH/osi-edge-init.XXXXXX")
trap 'rm -rf "$root"' EXIT
mkdir -p "$root/etc" "$root/srv/node-red"
printf '%s\n' edge > "$root/etc/osi-backend"
printf '%s\n' 'CHIRPSTACK_PROFILE_CLOVER = "legacy-clover"' > "$root/srv/node-red/.chirpstack.env"
sed -e "s|/etc/osi-backend|$root/etc/osi-backend|g" \
    -e "s|/srv/|$root/srv/|g" \
    -e "s|/data/db/|$root/data/db/|g" \
    -e "s|/usr/libexec/osi-gateway-identity.sh|$root/missing-identity-helper|g" \
    "$INIT" > "$root/init"

logger() { :; }
pgrep() { [ "${node_red_running:-}" = "$*" ]; }
uci() {
    case "$*" in
        *osi-server.cloud.device_eui) printf '%s' "$test_device_eui" ;;
        *osi-server.cloud.link_gateway_device_eui) printf '%s' "$test_link_eui" ;;
        *osi-server.cloud.server_host) [ -n "$test_host" ] && printf '%s' "$test_host" ;;
        *) return 1 ;;
    esac
}
procd_open_instance() { :; }
procd_close_instance() { :; }
procd_set_param() {
    if [ "$1" = env ]; then
        shift
        printf '%s\n' "$@" > "$root/env"
    fi
}

expect() {
    if ! grep -Fxq "$1" "$root/env"; then
        printf 'FAIL: expected %s\n' "$1" >&2
        exit 1
    fi
}

# An older image may have the UCI keys but lack the identity helper.
. "$root/init"
test_device_eui=00:16:c0:01:f1:00:00:01
test_link_eui=00:16:c0:00:00:01
test_host=
start_service
expect 'DEVICE_EUI=0016C001F1000001'
expect 'LINK_GATEWAY_DEVICE_EUI=0016C0FFFE000001'
expect 'OSI_CLOUD_BROKER_URL=wss://server.opensmartirrigation.org/mqtt'
expect 'DEVICE_MQTT_PASSWORD='
expect 'CHIRPSTACK_PROFILE_CLOVER=legacy-clover'

test_device_eui=01:01:01:01:01:01:01:01
test_link_eui=invalid
test_host=example.invalid:443
start_service
expect 'DEVICE_EUI='
expect 'LINK_GATEWAY_DEVICE_EUI='
expect 'OSI_CLOUD_BROKER_URL=wss://example.invalid:443/mqtt'

node_red_running='-f /usr/lib/node/node-red/red.js'
if start_service; then
    printf 'FAIL: Node-RED entrypoint allowed edge to start\n' >&2
    exit 1
fi
node_red_running='-x node-red'
if start_service; then
    printf 'FAIL: Node-RED process title allowed edge to start\n' >&2
    exit 1
fi
echo 'osi-edge init tests: PASS'
