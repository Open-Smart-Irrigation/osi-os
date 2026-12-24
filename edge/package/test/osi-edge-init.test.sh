#!/bin/sh
# Run the init wrapper with stub UCI and procd against a scratch root.
set -eu

HERE=$(cd "$(dirname "$0")" && pwd)
INIT=${OSI_EDGE_TEST_INIT:-$HERE/../files/etc/init.d/osi-edge}
SCRATCH=${OSI_TEST_SCRATCH:?set OSI_TEST_SCRATCH to a scratch directory}
root=$(mktemp -d "$SCRATCH/osi-edge-init.XXXXXX")
trap 'rm -rf "$root"' EXIT
mkdir -p "$root/etc" "$root/srv/node-red" "$root/var/run" "$root/var/lock" "$root/data/db"
printf '%s\n' 'CHIRPSTACK_PROFILE_CLOVER = "legacy-clover"' > "$root/srv/node-red/.chirpstack.env"
sed -e "s|/var/|$root/var/|g" \
    -e "s|/srv/|$root/srv/|g" \
    -e "s|/data/db/|$root/data/db/|g" \
    -e "s|/usr/libexec/osi-gateway-identity.sh|$root/missing-identity-helper|g" \
    "$INIT" > "$root/init"

logger() {
    if [ "$2" = osi-edge ]; then printf '%s\n' "$3" >> "$root/edge-log"; fi
}
uci() {
    case "$*" in
        *osi-server.cloud.device_eui_confidence) [ -n "${test_device_confidence:-}" ] && printf '%s' "$test_device_confidence" ;;
        *osi-server.cloud.device_eui) printf '%s' "$test_device_eui" ;;
        *osi-server.cloud.link_gateway_device_eui) printf '%s' "$test_link_eui" ;;
        *osi-server.cloud.server_host) [ -n "$test_host" ] && printf '%s' "$test_host" ;;
        *) return 1 ;;
    esac
}
procd_open_instance() { : > "$root/procd-open"; }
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
test_device_confidence=persisted
test_link_eui=00:16:c0:00:00:01
test_host=
start_service
service_started
expect 'DEVICE_EUI=0016C001F1000001'
expect 'DEVICE_EUI_CONFIDENCE=persisted'
expect 'DEVICE_EUI_SOURCE=persisted'
expect 'DEVICE_EUI_LAST_VERIFIED_AT='
expect 'LINK_GATEWAY_DEVICE_EUI=0016C0FFFE000001'
expect 'OSI_CLOUD_BROKER_URL=wss://server.opensmartirrigation.org/mqtt'
expect 'DEVICE_MQTT_PASSWORD='
expect 'DEVICE_TYPE=GATEWAY'
expect 'ALLOW_PRIVATE_SERVER_URLS=0'
# Without a UCI version the init names none; osi-edge has the one default.
expect 'FIRMWARE_VERSION='
expect 'CHIRPSTACK_PROFILE_CLOVER=legacy-clover'
expect 'OSI_RADIO_CAPTURE_ENABLED='

[ -e "$root/procd-open" ]

GATEWAY_IDENTITY_DEVICE_EUI_CONFIDENCE=authoritative
GATEWAY_IDENTITY_DEVICE_EUI_SOURCE=concentratord
GATEWAY_IDENTITY_DEVICE_EUI_LAST_VERIFIED_AT=2026-01-02T00:00:00Z
rm "$root/procd-open"
start_service
expect 'DEVICE_EUI_CONFIDENCE=authoritative'
expect 'DEVICE_EUI_SOURCE=concentratord'
expect 'DEVICE_EUI_LAST_VERIFIED_AT=2026-01-02T00:00:00Z'
unset GATEWAY_IDENTITY_DEVICE_EUI_SOURCE GATEWAY_IDENTITY_DEVICE_EUI_LAST_VERIFIED_AT
unset GATEWAY_IDENTITY_DEVICE_EUI_CONFIDENCE
[ -e "$root/procd-open" ]

# Each database recovery hold keeps the service from registering.
for suffix in .osi-recovery .legacy-device-fk-repair.lock .legacy-device-fk-writer-hold; do
    rm -f "$root/procd-open"
    : > "$root/data/db/farming.db$suffix"
    if start_service; then
        printf 'FAIL: the %s hold allowed edge to start\n' "$suffix" >&2
        exit 1
    fi
    # rc.common returns the status of this hook, not the one of start_service.
    if service_started; then
        printf 'FAIL: rc.common reports a start under the %s hold\n' "$suffix" >&2
        exit 1
    fi
    [ ! -e "$root/procd-open" ]
    grep -Fq "($suffix)" "$root/edge-log"
    rm "$root/data/db/farming.db$suffix"
done
ln -s "$root/absent" "$root/data/db/farming.db.osi-recovery"
if start_service; then echo 'FAIL: a dangling hold link allowed edge to start' >&2; exit 1; fi
rm "$root/data/db/farming.db.osi-recovery"

test_device_eui=01:01:01:01:01:01:01:01
unset test_device_confidence
test_link_eui=invalid
test_host=example.invalid:443
start_service
expect 'DEVICE_EUI='
expect 'DEVICE_EUI_CONFIDENCE=provisional'
expect 'LINK_GATEWAY_DEVICE_EUI='
expect 'OSI_CLOUD_BROKER_URL=wss://example.invalid:443/mqtt'

# Both inits on one stub UCI and one .chirpstack.env: every variable both
# export has the same value, every ChirpStack id Node-RED gets the edge gets,
# and the edge exports nothing Node-RED does not (TZ above all).
REPO=$(cd "$HERE/../../.." && pwd)
sed -e "s|/srv/|$root/srv/|g" \
    -e "s|/etc/osi-backend|$root/etc/osi-backend|g" \
    -e "s|/data/db/|$root/data/db/|g" \
    -e "s|/usr/libexec/osi-gateway-identity.sh|$root/missing-identity-helper|g" \
    "$REPO/feeds/chirpstack-openwrt-feed/apps/node-red/files/node-red.init" > "$root/node-red.init"
cat > "$root/uci" <<'UCI'
osi-server.cloud.device_eui=00:16:c0:01:f1:00:00:01
osi-server.cloud.link_gateway_device_eui=00:16:c0:01:f1:00:00:01
osi-server.cloud.device_eui_source=stored
osi-server.cloud.device_eui_last_verified_at=2026-01-01T00:00:00Z
osi-server.cloud.mqtt_password=synthetic-pw
osi-server.cloud.server_host=example.invalid:443
osi-server.cloud.scoped_access_enabled=1
osi-server.cloud.device_type=fixture-type
osi-server.cloud.allow_private_target=1
osi-server.cloud.firmware_version=fixture-release
osi-server.cloud.weather_provider_default=bogus
osi-server.cloud.chirpstack_app_sensors=uci-sensors
osi-server.cloud.radio_capture_enabled=1
osi-server.cloud.chirpstack_profile_kiwi=uci-kiwi
osi-server.cloud.chirpstack_profile_lsn50=11111111-1111-4111-8111-111111111113
osi-server.cloud.chirpstack_profile_sdi12=11111111-1111-4111-8111-111111111118
osi-server.cloud.chirpstack_profile_strega=11111111-1111-4111-8111-111111111112
UCI
cat > "$root/srv/node-red/.chirpstack.env" <<'ENVFILE'
# CHIRPSTACK_PROFILE_RAK10701=commented-out
  CHIRPSTACK_PROFILE_KIWI = "env-kiwi-loses-to-uci"
CHIRPSTACK_PROFILE_CLOVER = "legacy-clover"
OSI_RADIO_CAPTURE_ENABLED=0
CHIRPSTACK_PROFILE_S2120='env-s2120'
CHIRPSTACK_APP_ACTUATORS=env-actuators
CHIRPSTACK_APP_FIELD_TESTER=legacy-tester
ENVFILE
uci() {
    [ "$1" = -q ] && shift
    [ "$1" = get ] || return 1
    awk -v key="$2" 'index($0, key "=") == 1 { print substr($0, length(key) + 2); found = 1; exit } END { exit !found }' "$root/uci"
}
. "$REPO/conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/libexec/osi-gateway-identity.sh"
gateway_identity_resolve() { return 1; }
gateway_identity_heal() { return 1; }
start_service
mv "$root/env" "$root/edge-env"
(
    set +u
    . "$root/node-red.init"
    gateway_identity_resolve() { return 1; }
    gateway_identity_heal() { return 1; }
    payload_switch_repair() { :; }
    payload_schema_check() { :; }
    payload_hold_check() { :; }
    ensure_persistent_syslog_sink() { :; }
    validate_journal_media_settings() { printf '%s' "$3"; }
    node() { cat >/dev/null; }
    pgrep() { return 1; }
    logger() {
        if [ "$2" = node-red.init ]; then printf '%s\n' "$3" >> "$root/node-red-log"; fi
    }
    # No selection file exists on a Go-only root, so the 0.9 init starts
    # as it does on a 0.9 card and serves as the environment oracle.
    unset OSI_BACKEND_NODE_RED_OVERRIDE
    [ ! -e "$root/etc/osi-backend" ]
    rm -f "$root/procd-open"
    start_service
    [ -e "$root/procd-open" ]
    mv "$root/env" "$root/node-red-env"
)
while IFS= read -r line; do
    name=${line%%=*}
    # node-red.init writes the Agroscope credentials to flows_cred.json instead.
    case "$name" in OSI_EDGE_*|AGROSCOPE_MQTT_USERNAME|AGROSCOPE_MQTT_PASSWORD) continue ;; esac
    theirs=$(grep "^$name=" "$root/node-red-env" || true)
    [ -n "$theirs" ] || { printf 'FAIL: edge exports %s; node-red.init does not\n' "$name" >&2; exit 1; }
    [ "$theirs" = "$line" ] || { printf 'FAIL: %s differs: edge %s, node-red %s\n' "$name" "$line" "$theirs" >&2; exit 1; }
done < "$root/edge-env"
for name in $(sed -n 's/^\(CHIRPSTACK_[A-Z0-9_]*\)=.*/\1/p' "$root/node-red-env"); do
    grep -q "^$name=" "$root/edge-env" || { printf 'FAIL: edge does not export %s\n' "$name" >&2; exit 1; }
done
grep -Fxq 'OSI_RADIO_CAPTURE_ENABLED=1' "$root/edge-env" || { echo 'FAIL: radio capture UCI override' >&2; exit 1; }
grep -Fxq 'CHIRPSTACK_PROFILE_LSN50=11111111-1111-4111-8111-111111111113' "$root/edge-env" || { echo 'FAIL: LSN50 id' >&2; exit 1; }
grep -Fxq 'CHIRPSTACK_PROFILE_KIWI=uci-kiwi' "$root/edge-env" || { echo 'FAIL: UCI wins over the env file' >&2; exit 1; }
grep -Fxq 'CHIRPSTACK_PROFILE_CLOVER=legacy-clover' "$root/edge-env" || { echo 'FAIL: env-file fallback' >&2; exit 1; }
grep -Fxq 'CHIRPSTACK_PROFILE_RAK10701=' "$root/edge-env" || { echo 'FAIL: a commented key must stay unset' >&2; exit 1; }
grep -Fxq 'DEVICE_TYPE=fixture-type' "$root/edge-env"
grep -Fxq 'ALLOW_PRIVATE_SERVER_URLS=1' "$root/edge-env"
grep -Fxq 'FIRMWARE_VERSION=fixture-release' "$root/edge-env"
grep -Fxq 'OSI_WEATHER_PROVIDER_DEFAULT=open_meteo' "$root/edge-env" || { echo 'FAIL: weather provider normalisation' >&2; exit 1; }
if grep -q '^TZ=' "$root/edge-env"; then echo 'FAIL: edge exports TZ' >&2; exit 1; fi
# tls_check runs the binary's tls-check with the broker URL and database
# start_service gives the service.
cat > "$root/fake-edge" <<'FAKE'
#!/bin/sh
printf 'args=%s\n' "$*"
printf 'OSI_CLOUD_BROKER_URL=%s\n' "$OSI_CLOUD_BROKER_URL"
printf 'OSI_EDGE_DB=%s\n' "$OSI_EDGE_DB"
FAKE
chmod +x "$root/fake-edge"
PROG="$root/fake-edge"
(tls_check) > "$root/tls-check"
grep -Fxq 'args=tls-check' "$root/tls-check" || { echo 'FAIL: tls_check does not run tls-check' >&2; exit 1; }
for name in OSI_CLOUD_BROKER_URL OSI_EDGE_DB; do
    [ "$(grep "^$name=" "$root/tls-check")" = "$(grep "^$name=" "$root/edge-env")" ] ||
        { printf 'FAIL: tls_check %s differs from the service\n' "$name" >&2; exit 1; }
done
# provision_fresh and provision_import run the binary's provision commands
# with the identity start_service gives the service, and nothing else of it.
cat > "$root/fake-edge" <<'FAKE'
#!/bin/sh
printf 'args=%s\n' "$*"
printf 'DEVICE_EUI=%s\n' "$DEVICE_EUI"
printf 'DEVICE_EUI_CONFIDENCE=%s\n' "$DEVICE_EUI_CONFIDENCE"
printf 'CHIRPSTACK_APP_SENSORS=%s\n' "${CHIRPSTACK_APP_SENSORS:-}"
FAKE
chmod +x "$root/fake-edge"
for command in fresh import; do
    # provision_import runs only while stage A of an import is under way.
    if [ "$command" = import ]; then
        osi_import_state() { echo started; }
        export OSI_IMPORT_STAGE_A=1
    fi
    (provision_$command) > "$root/provision-$command"
    case "$command" in fresh) want=fresh ;; import) want=import-key-only ;; esac
    grep -Fxq "args=provision $want" "$root/provision-$command" ||
        { printf 'FAIL: provision_%s does not run provision %s\n' "$command" "$want" >&2; exit 1; }
    for name in DEVICE_EUI DEVICE_EUI_CONFIDENCE; do
        [ "$(grep "^$name=" "$root/provision-$command")" = "$(grep "^$name=" "$root/edge-env")" ] ||
            { printf 'FAIL: provision_%s %s differs from the service\n' "$command" "$name" >&2; exit 1; }
    done
    grep -Fxq 'CHIRPSTACK_APP_SENSORS=' "$root/provision-$command" ||
        { printf 'FAIL: provision_%s exports a ChirpStack id\n' "$command" >&2; exit 1; }
done
# procd restarts the Go runtime without limit, five seconds apart, with 0.9's
# values. The init has one instance and reacts to no procd event.
respawns=$(awk '/^[[:space:]]+procd_open_instance / { instance = $2 }
    /^[[:space:]]+procd_set_param respawn / { print instance, $3, $4, $5 }' "$INIT")
[ "$respawns" = 'runtime 3600 5 -1' ] || { printf 'FAIL: unexpected Go respawn settings:\n%s\n' "$respawns" >&2; exit 1; }
if grep -Eq 'instance\.fail|procd_add_.*trigger|service_triggers' "$INIT"; then
    echo 'FAIL: the init script reacts to procd events' >&2
    exit 1
fi
if grep -Eq 'osi-backend|run-sync-init|osi-boot|pgrep|fallback-monitor' "$INIT"; then
    echo 'FAIL: the init script still carries the backend selector, the Node boot runner or the fallback' >&2
    exit 1
fi
[ ! -e "$HERE/../files/usr/sbin/osi-backend" ] || { echo 'FAIL: the backend selector is still a package file' >&2; exit 1; }
OSI_EDGE_TEST_INIT="$INIT" OSI_TEST_SCRATCH="$SCRATCH" sh "$HERE/osi-edge-init-cloud-broker.test.sh"
echo 'osi-edge init tests: PASS'
