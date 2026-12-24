#!/bin/sh
# osi-edge init derives OSI_CLOUD_BROKER_URL from UCI for both start_service
# and tls_check, using the same cloud endpoint scheme policy as node-red.init
# (#775, #777).
#
# Precedence: osi-server.cloud.mqtt_broker_url, then
# wss://<osi-server.cloud.server_host>/mqtt, then the built-in default.
# A ws:// or mqtt:// address is used only for a loopback host. Any other
# stored value is ignored with a WARN that never prints the address. Without
# a usable server_host, a refused value for a host other than the default
# broker hands the gateway to wss://unlinked.invalid/mqtt.
#
# Run from the repository root with sh, dash or BusyBox ash:
#   sh edge/package/test/osi-edge-init-cloud-broker.test.sh

set -eu

HERE=$(cd "$(dirname "$0")" && pwd)
INIT=${OSI_EDGE_TEST_INIT:-$HERE/../files/etc/init.d/osi-edge}
DEFAULT_URL="wss://server.opensmartirrigation.org/mqtt"
UNLINKED_URL="wss://unlinked.invalid/mqtt"

fail() {
    printf 'FAIL: %s\n' "$1" >&2
    exit 1
}

# Collect every assertion miss in one pass so a run against an init without
# the policy shows all failing cases alongside passing controls.
failures=0
note_fail() {
    printf 'FAIL: %s\n' "$1" >&2
    failures=$((failures + 1))
}
check_eq() {
    [ "$2" = "$1" ] || note_fail "$3: expected '$1', got '$2'"
}
check_has() {
    grep -q "$1" "$SANDBOX/logger.log" 2>/dev/null || note_fail "$2 (log: $(cat "$SANDBOX/logger.log" 2>/dev/null))"
}
check_lacks() {
    if grep -q "$1" "$SANDBOX/logger.log" 2>/dev/null; then
        note_fail "$2 (log: $(cat "$SANDBOX/logger.log" 2>/dev/null))"
    fi
}

[ -f "$INIT" ] || fail "init script not found: $INIT"

SANDBOX="$(mktemp -d "${OSI_TEST_SCRATCH:-${TMPDIR:-/tmp}}/osi-edge-cloud-broker-test.XXXXXX")"
trap 'rm -rf "$SANDBOX"' EXIT INT TERM
mkdir -p "$SANDBOX/srv/node-red" "$SANDBOX/data/db" "$SANDBOX/var/run"

sed \
    -e "s#/srv/#$SANDBOX/srv/#g" \
    -e "s#/data/#$SANDBOX/data/#g" \
    -e "s#/var/run/#$SANDBOX/var/run/#g" \
    -e "s#/usr/libexec/osi-gateway-identity.sh#$SANDBOX/missing-identity-helper#g" \
    "$INIT" > "$SANDBOX/osi-edge"

cat > "$SANDBOX/fake-edge" <<'FAKE'
#!/bin/sh
printf 'args=%s\n' "$*"
printf 'OSI_CLOUD_BROKER_URL=%s\n' "$OSI_CLOUD_BROKER_URL"
FAKE
chmod +x "$SANDBOX/fake-edge"

# Source once for direct unit checks and start_service / tls_check runs.
. "$SANDBOX/osi-edge"

PROG="$SANDBOX/fake-edge"
TEST_MQTT_BROKER_URL=""
TEST_SERVER_HOST=""

uci() {
    if [ "$1" = "-q" ] && [ "$2" = "get" ]; then
        case "$3" in
            osi-server.cloud.mqtt_broker_url)
                [ -n "$TEST_MQTT_BROKER_URL" ] || return 1
                printf '%s\n' "$TEST_MQTT_BROKER_URL"; return 0 ;;
            osi-server.cloud.server_host)
                [ -n "$TEST_SERVER_HOST" ] || return 1
                printf '%s\n' "$TEST_SERVER_HOST"; return 0 ;;
            osi-server.cloud.device_eui)
                printf '%s\n' "00:16:c0:01:f1:00:00:01"; return 0 ;;
            osi-server.cloud.mqtt_password)
                printf '%s\n' "linked-secret"; return 0 ;;
            *) return 1 ;;
        esac
    fi
    return 1
}
logger() {
    if [ "$1" = "-t" ]; then
        printf '%s: %s\n' "$2" "$3" >> "$SANDBOX/logger.log"
    else
        printf '%s\n' "$*" >> "$SANDBOX/logger.log"
    fi
}
procd_open_instance() { :; }
procd_close_instance() { :; }
procd_set_param() {
    if [ "$1" = "env" ]; then
        shift
        : > "$SANDBOX/env.log"
        for kv in "$@"; do printf '%s\n' "$kv" >> "$SANDBOX/env.log"; done
    fi
}

shown() {
    printf '%s' "$1" | tr -c '[:print:]' '?'
}

run_start_and_tls_check() {
    TEST_MQTT_BROKER_URL="$1"
    TEST_SERVER_HOST="$2"
    : > "$SANDBOX/env.log"
    : > "$SANDBOX/logger.log"
    start_service
    EXPORTED_URL="$(sed -n 's/^OSI_CLOUD_BROKER_URL=//p' "$SANDBOX/env.log")"
    cp "$SANDBOX/logger.log" "$SANDBOX/start-logger.log"
    TLS_CHECK_OUT="$( (tls_check_exec) )"
    TLS_CHECK_URL="$(printf '%s\n' "$TLS_CHECK_OUT" | sed -n 's/^OSI_CLOUD_BROKER_URL=//p')"
    mv "$SANDBOX/start-logger.log" "$SANDBOX/logger.log"
    check_eq "$EXPORTED_URL" "$TLS_CHECK_URL" "tls_check matches start_service for mqtt_broker_url='$(shown "$1")' server_host='$2'"
}

# ---------------------------------------------------------------------------
# Part 1: controls and policy through start_service() and tls_check_exec().
# ---------------------------------------------------------------------------

# Controls: empty value without and with server_host, TLS URLs, loopback URLs.
run_start_and_tls_check "" ""
check_eq "$DEFAULT_URL" "$EXPORTED_URL" "control: empty values -> default broker"
check_has "osi-edge: cloud MQTT broker $DEFAULT_URL source=default" "start log names default broker"

run_start_and_tls_check "" "server.opensmartirrigation.org"
check_eq "$DEFAULT_URL" "$EXPORTED_URL" "control: default server_host -> default broker"
check_has "osi-edge: cloud MQTT broker $DEFAULT_URL source=server_host" "start log names server_host"

run_start_and_tls_check "" "cloud.example.org"
check_eq "wss://cloud.example.org/mqtt" "$EXPORTED_URL" "control: server_host derives wss://<host>/mqtt"

run_start_and_tls_check "" "cloud.example.org:8443"
check_eq "wss://cloud.example.org:8443/mqtt" "$EXPORTED_URL" "control: server_host with port keeps port"

run_start_and_tls_check "wss://broker.example.net/mqtt" "cloud.example.org"
check_eq "wss://broker.example.net/mqtt" "$EXPORTED_URL" "control: wss:// wins over server_host"
check_lacks "WARN" "control: wss:// logs no WARN"

run_start_and_tls_check "mqtts://broker.example.net:8883" "cloud.example.org"
check_eq "mqtts://broker.example.net:8883" "$EXPORTED_URL" "control: mqtts:// wins over server_host"
check_lacks "WARN" "control: mqtts:// logs no WARN"

for url in \
    "mqtt://127.0.0.1:1883" \
    "ws://127.8.8.8:8081/mqtt" \
    "mqtt://localhost:1883" \
    "ws://LOCALHOST:8081/mqtt" \
    "mqtt://[::1]:1883" \
    "ws://gwuser:s3cret@127.0.0.1:8081/mqtt"; do
    run_start_and_tls_check "$url" "cloud.example.org"
    check_eq "$url" "$EXPORTED_URL" "control: plain loopback $url is exported"
    check_lacks "WARN" "control: plain loopback $url logs no WARN"
done

# Userinfo masking in start logs.
run_start_and_tls_check "wss://gwuser:s3cret@broker.example.net/mqtt" ""
check_eq "wss://gwuser:s3cret@broker.example.net/mqtt" "$EXPORTED_URL" "control: URL with userinfo exported unchanged"
check_lacks "s3cret\|gwuser" "start log must not print URL credentials"
check_has "osi-edge: cloud MQTT broker wss://\*\*\*@broker.example.net/mqtt source=mqtt_broker_url" "start log masks userinfo"

# Invalid server_host shapes log without printing the value.
run_start_and_tls_check "" "https://custom.example.org/api"
check_eq "$DEFAULT_URL" "$EXPORTED_URL" "unusable server_host falls back to default"
check_has "WARN.*server_host.*has a URL scheme" "unusable server_host logs its shape"
check_lacks "custom.example.org" "WARN must not print rejected server_host"

run_start_and_tls_check "" "cloud example.org"
check_eq "$DEFAULT_URL" "$EXPORTED_URL" "server_host with space falls back to default"
check_has "WARN.*server_host.*contains whitespace" "server_host with space logs its shape"

# Cloud endpoint scheme policy: ws:// and mqtt:// outside loopback.
run_start_and_tls_check "ws://broker.example.net/mqtt" "cloud.example.org"
check_eq "wss://cloud.example.org/mqtt" "$EXPORTED_URL" "ws:// outside loopback falls through to server_host"
check_has "WARN: ignoring osi-server.cloud.mqtt_broker_url (ws:// or mqtt:// outside loopback" "ws:// outside loopback logs WARN"
check_eq "1" "$(grep -c "WARN: ignoring osi-server.cloud.mqtt_broker_url" "$SANDBOX/logger.log" || true)" "one WARN per start for ignored broker address"
check_has "osi-edge: cloud MQTT broker wss://cloud.example.org/mqtt source=server_host" "start log names server_host fallback"

run_start_and_tls_check "mqtt://broker.example.net:1883" "cloud.example.org:8443"
check_eq "wss://cloud.example.org:8443/mqtt" "$EXPORTED_URL" "mqtt:// outside loopback falls through to server_host"

run_start_and_tls_check "ws://broker.example.net/mqtt" ""
check_eq "$UNLINKED_URL" "$EXPORTED_URL" "ws:// outside loopback without server_host -> unlinked.invalid"
check_has "osi-edge: cloud MQTT broker $UNLINKED_URL source=refused" "ws:// refused logs source=refused"

run_start_and_tls_check "mqtt://broker.example.net:1883" ""
check_eq "$UNLINKED_URL" "$EXPORTED_URL" "mqtt:// outside loopback without server_host -> unlinked.invalid"
check_has "osi-edge: cloud MQTT broker $UNLINKED_URL source=refused" "mqtt:// refused logs source=refused"

run_start_and_tls_check "mqtt://broker.example.net/mqtt" "https://cloud.example.org/api"
check_eq "$UNLINKED_URL" "$EXPORTED_URL" "mqtt:// outside loopback with unusable server_host -> unlinked.invalid"

run_start_and_tls_check "ws://gwuser:s3cret@broker.example.net/mqtt" ""
check_lacks "s3cret\|gwuser\|broker.example.net" "WARN must not print ignored broker address or credentials"

# Refused address on default broker host falls back to default broker (case-insensitive).
for url in \
    "ws://server.opensmartirrigation.org/mqtt" \
    "mqtt://server.opensmartirrigation.org:1883" \
    "WS://SERVER.OPENSMARTIRRIGATION.ORG/mqtt" \
    "mqtt://Server.OpenSmartIrrigation.Org:1883" \
    "TCP://SERVER.OPENSMARTIRRIGATION.ORG:1883" \
    "server.opensmartirrigation.org:1883" \
    "mqtt://server.opensmartirrigation.org:1883 "; do
    run_start_and_tls_check "$url" ""
    check_eq "$DEFAULT_URL" "$EXPORTED_URL" "refused value on default broker host '$url' -> default broker"
    check_has "osi-edge: cloud MQTT broker $DEFAULT_URL source=default" "refused default host logs source=default"
done

# Look-alike default broker hosts and backslashes never fall back to default broker.
for url in \
    "ws://server.opensmartirrigation.org.example.net/mqtt" \
    "ws://SERVER.OPENSMARTIRRIGATION.ORG.EXAMPLE.NET/mqtt" \
    "ws://server.opensmartirrigation.org.example/mqtt" \
    "ws://server.opensmartirrigation.org./mqtt" \
    "ws://SERVER.OPENSMARTIRRIGATION.ORGX/mqtt" \
    'ws://other.example.test\@server.opensmartirrigation.org/mqtt' \
    'ws://other.example.test\@127.0.0.1/'; do
    run_start_and_tls_check "$url" ""
    check_eq "$UNLINKED_URL" "$EXPORTED_URL" "look-alike or backslash '$url' without server_host -> unlinked.invalid"
done

# Look-alike loopback hosts are ignored.
for url in \
    "ws://127.0.0.1.example.net/mqtt" \
    "ws://localhost.example.net/mqtt" \
    "ws://1270.0.0.1/mqtt" \
    "mqtt://127.0.0.999:1883" \
    "mqtt://128.0.0.1:1883" \
    "mqtt://127.00.0.1:1883" \
    'mqtt://other.example.test\@127.0.0.1:1883' \
    'ws://other.example.test\@127.0.0.1/' \
    'mqtt://127.0.0.1\@127.0.0.1:1883/'; do
    run_start_and_tls_check "$url" "cloud.example.org"
    check_eq "wss://cloud.example.org/mqtt" "$EXPORTED_URL" "loopback look-alike '$url' falls through to server_host"
done

# Case-insensitive schemes.
for url in \
    "WSS://cloud.example.org/mqtt" \
    "MQTTS://broker.example.net:8883" \
    "wSs://cloud.example.org:8443/mqtt" \
    "Ws://127.0.0.1:8081/mqtt" \
    "MQTT://localhost:1883" \
    "Mqtt://[::1]:1883"; do
    run_start_and_tls_check "$url" "other.example.org"
    check_eq "$url" "$EXPORTED_URL" "mixed-case allowed URL '$url' exported as given"
    check_lacks "WARN" "mixed-case allowed URL '$url' logs no WARN"
done

for url in \
    "WS://broker.example.net/mqtt" \
    "Mqtt://broker.example.net:1883" \
    "tcp://broker.example.net:1883" \
    "FTP://broker.example.net/mqtt"; do
    run_start_and_tls_check "$url" "cloud.example.org"
    check_eq "wss://cloud.example.org/mqtt" "$EXPORTED_URL" "non-TLS scheme '$url' with server_host -> server_host"
    run_start_and_tls_check "$url" ""
    check_eq "$UNLINKED_URL" "$EXPORTED_URL" "non-TLS scheme '$url' without server_host -> unlinked.invalid"
done

# Missing scheme, whitespace, and control characters.
TAB=$(printf '\t')
CTL_LOW=$(printf '\001')
CTL_DEL=$(printf '\177')
for url in \
    "broker.example.net" \
    "broker.example.net:1883" \
    "ws://broker.example.net/mqtt " \
    "mqtt://broker.example.net${TAB}/mqtt" \
    "wss://broker.example${TAB}net/mqtt" \
    "mqtt://127.0.0.1:1883 " \
    "wss://broker.example${CTL_LOW}net/mqtt" \
    "mqtt://127.0.0.1:1883${CTL_DEL}" \
    "ws${CTL_LOW}://broker.example.net/mqtt"; do
    run_start_and_tls_check "$url" ""
    check_eq "$UNLINKED_URL" "$EXPORTED_URL" "refused malformed value without server_host -> unlinked.invalid"
    run_start_and_tls_check "$url" "cloud.example.org"
    check_eq "wss://cloud.example.org/mqtt" "$EXPORTED_URL" "refused malformed value with server_host -> server_host"
done

run_start_and_tls_check "broker.example.net" ""
check_has "WARN: ignoring osi-server.cloud.mqtt_broker_url (not a ws/wss/mqtt/mqtts URL)" "schemeless value logs WARN"

run_start_and_tls_check "ws://broker.example.net/mqtt " "cloud.example.org"
check_has "WARN: ignoring osi-server.cloud.mqtt_broker_url (contains whitespace or control characters)" "whitespace logs WARN"

run_start_and_tls_check "broker.example${CTL_LOW}net" ""
check_has "WARN: ignoring osi-server.cloud.mqtt_broker_url (contains whitespace or control characters)" "control char logs WARN"

# ---------------------------------------------------------------------------
# Part 2: direct checks on resolve_cloud_broker_url and cloud_broker_url_is_loopback.
# ---------------------------------------------------------------------------

if command -v resolve_cloud_broker_url >/dev/null 2>&1; then
    resolve_cloud_broker_url "" ""
    check_eq "$DEFAULT_URL" "$CLOUD_BROKER_URL" "resolver: empty -> default"
    check_eq "default" "$CLOUD_BROKER_URL_SOURCE" "resolver: empty source"
    check_eq "0" "$CLOUD_BROKER_URL_REFUSED" "resolver: empty refused=0"

    resolve_cloud_broker_url "ws://broker.example.net/mqtt" ""
    check_eq "$UNLINKED_URL" "$CLOUD_BROKER_URL" "resolver: ws foreign -> unlinked.invalid"
    check_eq "refused" "$CLOUD_BROKER_URL_SOURCE" "resolver: ws foreign source=refused"
    check_eq "1" "$CLOUD_BROKER_URL_REFUSED" "resolver: ws foreign refused=1"

    resolve_cloud_broker_url "ftp://broker.example.net/mqtt" "cloud.example.org"
    check_eq "wss://cloud.example.org/mqtt" "$CLOUD_BROKER_URL" "resolver: ftp -> server_host"
    check_eq "server_host" "$CLOUD_BROKER_URL_SOURCE" "resolver: ftp source=server_host"
    check_eq "1" "$CLOUD_BROKER_URL_REFUSED" "resolver: ftp refused=1"
else
    note_fail "resolve_cloud_broker_url is not defined in $INIT"
fi

if command -v cloud_broker_url_is_loopback >/dev/null 2>&1; then
    for url in \
        "ws://[::1]" \
        "mqtt://127.0.0.1" \
        "ws://127.0.0.2:8081/mqtt?x=1" \
        "Ws://[::1]:8081/mqtt" \
        "MQTT://127.0.0.1:1883"; do
        cloud_broker_url_is_loopback "$url" || note_fail "loopback: $(shown "$url")"
    done
    for url in \
        "wss://broker.example.net/mqtt" \
        "mqtt://[::1.5]:1883" \
        "mqtt://::1:1883" \
        "ws://localhost.:1883" \
        "mqtt://127.0.0.1.5:1883" \
        "WS://broker.example.net/mqtt" \
        'mqtt://other.example.test\@127.0.0.1:1883/' \
        'ws://other.example.test\@127.0.0.1/' \
        'mqtt://127.0.0.1\@127.0.0.1:1883/' \
        'mqtt://127.0.0.1\@other.example.test:1883/' \
        "mqtt://127.0.0.1:1883 " \
        "ws://127.0.0.1${TAB}/mqtt" \
        "ws${CTL_LOW}://127.0.0.1/mqtt" \
        "mqtt://127.0.0.1:1883${CTL_DEL}"; do
        if cloud_broker_url_is_loopback "$url"; then
            note_fail "not loopback: $(shown "$url")"
        fi
    done
else
    note_fail "cloud_broker_url_is_loopback is not defined in $INIT"
fi

[ "$failures" -eq 0 ] || fail "$failures cloud broker policy assertion(s) failed"
printf 'PASS: osi-edge init cloud broker URL resolution\n'
