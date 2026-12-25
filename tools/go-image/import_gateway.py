"""STAND-IN gateway for the tests of gate 4: the import side of a 1.0 gateway in a sandbox on this host.

It exists because neither the init scripts of the OS lead nor the held osi-edge exist yet, and because a check that has
never met a gateway is not a check. The sandbox has the user land of the 0.9 image (BusyBox, uci, sqlite3, Redis,
through qemu-aarch64), the official ChirpStack 4.20.2 and, for `provision ...`, a real osi-edge. STAND-INS are the boot
order, 00_osi_import_check, the state check of every init script, stage A, the radio programs and the held osi-edge.
They are written from the text of the design alone.

`breaks` switches one behaviour wrong; a check that stays green then is no check. Nothing here is proof of the image.
"""
from http.server import BaseHTTPRequestHandler
import json
import os
from pathlib import Path
import secrets
import select
import shutil
import socket
import socketserver
import sqlite3
import ssl
import subprocess
import sys
import threading
import time
import urllib.request

import gatelib
from gatelib import NotJudged
import import_card
import import_farm as farm
from import_guards import CLASSES as GUARDED

sys.path.insert(0, str(gatelib.RASPI5))
from run import RF_RECEIPT_CHANNEL  # noqa: E402
from suite_vm import Guest  # noqa: E402

CHIP, MAC = '020000FFFE000001', '52:54:00:12:34:56'      # as the Pi 5 emulator has them
CLASSES = dict(GUARDED)
IMAGE = gatelib.REPO/'conf/full_raspberrypi_bcm27xx_bcm2712/files'

LIB = r'''# STAND-IN for the shell function every init script asks (5.1), and for the log.
export PATH=/usr/sbin:/usr/bin:/sbin:/bin
broken() { grep -qx "$1" /air/breaks 2>/dev/null; }
say() { # program, text
    line="$(date '+%a %b %e %H:%M:%S %Y') user.notice $1: $2"
    [ -e /tmp/logd ] || return 0
    echo "$line" >>/tmp/log
    [ -z "$(uci -q get system.@system[0].log_file)" ] || echo "$line" >>/data/log/osi-system.log
}
osi_import_state() {
    h=0; r=0; c=0; n=
    [ -e /etc/osi-import.hold ] && h=1
    [ -e /data/db/farming.db.osi-recovery ] && r=1
    for f in /data/osi-import/manifest*; do [ -e "$f" ] && { n=${f##*/}; c=$((c+1)); }; done
    if [ "$h$c" = 00 ] && [ ! -d /data/osi-import ]; then
        if broken fresh || ! grep -qw osi.import=1 /proc/cmdline; then echo none; return; fi
    fi
    case "$c$h$r$n" in
        111manifest) echo ready ;;
        111manifest.checked) echo checked ;;
        111manifest.started) echo started ;;
        110manifest.started) if [ -f /etc/osi-bootstrap.done ] && [ -f /srv/node-red/.chirpstack.env ]; then echo held; else echo invalid; fi ;;
        100manifest.started) echo confirmed ;;
        *) echo invalid ;;
    esac
}
may_start() { # program, states in which it starts
    p=$1; shift
    s=$(osi_import_state)
    case " $* " in *" $s "*) return 0 ;; esac
    [ "$s" = started ] && [ "$OSI_IMPORT_STAGE_A" = 1 ] && return 0
    broken no-guard && return 0
    if [ "$s" = invalid ]; then say osi-import 'OSI_IMPORT REFUSED hold_state_invalid'
    else say osi-import "$class not started: imported card, state $s"; fi
    return 1
}
# Only a process that is the program, by itself or through a shell: a search for the same words is none.
running() { for q in $(pgrep -f "^([^ ]*(qemu|sh)[^ ]* )*(/rom)?/usr/bin/$1( |\$)"); do echo "$q"; done; }
halt() { for q in $(running "$1"); do kill -9 "$q" 2>/dev/null; done; }
'''

SERVICE = r'''#!/bin/sh
# STAND-IN init script
. /standin/lib
name=%(name)s class=%(wanted)s
case "$1" in
    enable) ln -sf ../init.d/$name /etc/rc.d/S99$name ;;
    disable) rm -f /etc/rc.d/S99$name ;;
    start|boot) may_start $name %(states)s || exit 0; %(start)s ;;
    stop) %(stop)s ;;
    restart|reload) $0 stop; $0 start ;;
esac
'''

CHIRPSTACK = r'''[ -n "$(running chirpstack)" ] && exit 0
mkdir -p /var/etc/chirpstack
cat >/var/etc/chirpstack/chirpstack.toml <<X
[logging]
level="info"
[sqlite]
path="/srv/chirpstack/chirpstack.sqlite"
pragmas=["busy_timeout = 5000","journal_mode = WAL","foreign_keys = ON"]
[network]
net_id="000000"
enabled_regions=["eu868"]
[api]
secret="$(uci -q get chirpstack.@api[0].secret)"
X
cp /etc/chirpstack/region_eu868.toml /var/etc/chirpstack/
/usr/bin/chirpstack -c /var/etc/chirpstack >/tmp/chirpstack.log 2>&1 </dev/null &'''

DAEMON = '''#!/bin/sh
# STAND-IN: a process with the right name
while :; do sleep 1; done
'''

CONCENTRATORD = '''#!/bin/sh
# STAND-IN: a process with the right name. As the real one it sends beacons once it has a GPS time and its region file
# names a frequency for them.
. /standin/lib
n=0
while :; do
    sleep 1; n=$((n+1)); [ $((n % 5)) = 4 ] || continue
    broken no-beacon && continue
    d=/var/etc/chirpstack-concentratord
    grep -q GNSS $d/concentratord.toml 2>/dev/null && { broken beacons || grep -q '^frequencies' $d/region.toml; } || continue
    echo BEACON >>/air/sent.log
done
'''.replace('BEACON', farm.field(5, farm.field(1, bytes.fromhex('0000000002cca27e'))).hex())

FORWARDER = r'''#!/bin/sh
# STAND-IN for the MQTT forwarder: between the real broker and the host's model of the air, while a concentratord runs
. /standin/lib
# The real one is a single process; this one takes its helpers with it when procd ends it.
trap 'for q in $(running chirpstack-mqtt-forwarder) $(pgrep -f "^.*mosquitto_sub -t .*command/down"); do [ $q = $$ ] || kill -9 $q; done; exit' TERM
mosquitto_sub -t '+/gateway/+/command/down' -F '%x' | while read -r hex; do
    [ -n "$(running chirpstack-concentratord-sx1302)" ] && echo "$hex" >>/air/sent.log
done &
while :; do
    usleep 200000 2>/dev/null || sleep 1
    for f in /air/up/*; do
        [ -e "$f" ] || continue
        t=${f##*.}; mosquitto_pub -t "eu868/gateway/$(cat /air/chip | tr 'ABCDEF' 'abcdef')/event/$t" -f "$f"; rm -f "$f"
    done
done
'''

EARLY = r'''#!/bin/sh
# STAND-IN for /etc/uci-defaults/00_osi_import_check
. /standin/lib
[ "$(osi_import_state)" = ready ] || exit 0
if broken no-check; then line='OSI_IMPORT CHECK_COPY OK'
else line=$(osi-edge-real provision check-copy / 2>/dev/null); fi
if broken logger || [ -e /etc/osi-gate-logger ]; then logger -t osi-import "$line"; else echo "$line" >>/tmp/kmsg; fi
broken twice && echo "$line" >>/tmp/kmsg
[ "$line" = 'OSI_IMPORT CHECK_COPY OK' ] || exit 0
mv /data/osi-import/manifest /data/osi-import/manifest.checked && sync
'''

SETTINGS = r'''#!/bin/sh
# STAND-IN for the import branch of 99_config_chirpstack_ap (4.5)
. /standin/lib
f=/data/osi-import/settings
[ -f $f ] || exit 0
broken settings-lost && exit 0
fail() { say osi-ap-defaults "$1; leaving the defaults for the next boot"; exit 1; }
get() { sed -n "s/^$1=//p" $f; }
[ "$(get lan.prefix)" = 24 ] || fail 'a prefix this stand-in does not know'
uci -q set network.lan.ipaddr="$(get lan.address)" && uci -q set network.lan.netmask=255.255.255.0 || fail 'uci set of the address failed'
for k in hostname timezone zonename; do [ -z "$(get system.$k)" ] || uci -q set system.@system[0].$k="$(get system.$k)" || fail "uci set $k failed"; done
uci -q commit network && uci -q commit system || fail 'uci commit failed'
get system.timezone >/tmp/TZ
grep -q '^wifi\.' $f || exit 0
[ -n "$(uci -q get wireless.radio0)" ] || fail 'no wireless.radio0 yet'
for k in ssid encryption key; do
    uci -q set wireless.default_radio0.$k="$(get wifi.$k)" || { broken password-log && echo "uci set $k=$(get wifi.$k) failed" >>/tmp/kmsg; fail "uci set $k failed"; }
done
uci -q commit wireless || fail 'uci commit wireless failed'
'''

STAGE_A = r'''#!/bin/sh
# STAND-IN for osi-bootstrap with its import branch (5.2)
. /standin/lib
out() { say osi-bootstrap "OSI_IMPORT $1"; }
end() { # refuse with a code
    halt chirpstack; halt chirpstack-concentratord-sx1302
    out "REFUSED $1"; exit 0
}
case "$1" in enable) ln -sf ../init.d/osi-bootstrap /etc/rc.d/S99osi-bootstrap; exit 0 ;; start|boot) ;; *) exit 0 ;; esac
state=$(osi_import_state)
case "$state" in
    started) if ! broken again; then out 'REFUSED stage_a_interrupted'; exit 0; fi ;;
    invalid) out 'REFUSED hold_state_invalid'; exit 0 ;;
    none) [ -f /etc/osi-bootstrap.fresh-install ] && { /etc/init.d/chirpstack start; say osi-bootstrap 'provisioning complete'
              echo 'CHIRPSTACK_API_KEY=fresh' >/srv/node-red/.chirpstack.env; }
          exit 0 ;;
    checked) ;;
    *) exit 0 ;;
esac
export OSI_IMPORT_STAGE_A=1
m=/data/osi-import/manifest.checked
[ -e $m ] || m=/data/osi-import/manifest.started        # only when `again` lets a spent card go on
[ -e /etc/uci-defaults/99_config_chirpstack_ap ] && end internal_error
value() { tr -d ' \n' <"$m" | sed -n "s/.*\"$1\":\"\([^\"]*\)\".*/\1/p"; }
mac=$(tr -d ':' </air/mac | tr 'abcdef' 'ABCDEF')
broken skip-board || [ "$(value macSuffix)" = "${mac#??????}" ] || end board_mismatch
[ $m = /data/osi-import/manifest.started ] || { mv $m /data/osi-import/manifest.started; sync; }
m=/data/osi-import/manifest.started
eui=$(value gatewayEui)
if [ "$(uci -q get chirpstack-concentratord.@global[0].chipset)" = sx1302 ]; then
    /etc/init.d/chirpstack-concentratord start
    chip=$(cat /air/chip); broken trust-config && chip=$(uci -q get chirpstack-concentratord.@sx1302[0].gateway_id)
    /etc/init.d/chirpstack-concentratord stop
else
    broken sx1301-starts && { /etc/init.d/chirpstack-concentratord start; sleep 2; /etc/init.d/chirpstack-concentratord stop; }
    chip=$(uci -q get chirpstack-concentratord.@sx1301[0].gateway_id)
    [ "$(uci -q get osi-server.cloud.device_eui_confidence)" = provisional ] && end eui_mismatch
    [ "$(uci -q get osi-server.cloud.device_eui)" = "$eui" ] || end eui_mismatch
fi
[ "$chip" = "$eui" ] || end eui_mismatch
[ -n "$(uci -q get chirpstack.@api[0].secret)" ] || end api_secret_missing
/etc/init.d/chirpstack start
i=0; until curl -sf -m 2 -o /dev/null http://localhost:8080; do i=$((i+1)); [ $i -lt 90 ] || end migration_failed; sleep 1; done
if broken no-migration-check; then line=; osi-edge provision import-key-only >/dev/null 2>&1 || cp /srv/node-red/.chirpstack.env /tmp/e
else line=$(osi-edge provision import-key-only 2>/dev/null) && [ -z "$line" ] || {
    case "$line" in 'OSI_IMPORT REFUSED '*) end "${line##* }" ;; *) end internal_error ;; esac; }; fi
# After the check of the migration, which would find it.
broken lost-session && sqlite3 -cmd '.timeout 5000' /srv/chirpstack/chirpstack.sqlite 'UPDATE device SET device_session=NULL'
rm -f /data/osi-import/chirpstack-0.9.sqlite /data/osi-import/settings
touch /etc/osi-bootstrap.done
sync
rm -f /data/db/farming.db.osi-recovery; sync
out 'STAGE_A OK'
'''

EDGE = r'''#!/bin/sh
# STAND-IN for osi-edge as a service in the held state (6.2, 6.3); the HTTP side is in import_gateway.py
. /standin/lib
[ "$1 $2" = 'provision import-key-only' ] && broken slow-stage && sleep 65
[ "$1" = provision ] && exec /usr/bin/osi-edge-real "$@"
if [ -e /air/old ]; then        # STAND-IN for the 0.9 program: it stores what the server sends, without an age rule
    echo 0 >/air/edge
    while :; do for f in /air/sql/*.sql; do [ -e "$f" ] && sqlite3 /data/db/farming.db <"$f" && rm -f "$f"; done; sleep 1; done
fi
FRAME="INSERT INTO device_queue_item(id,dev_eui,created_at,f_port,confirmed,data,is_pending) SELECT lower(hex(randomblob(4))||'-'||hex(randomblob(2))||'-4111-8111-'||hex(randomblob(6))),dev_eui,datetime('now'),2,0,x'4105',0 FROM device WHERE hex(dev_eui)='A840410000000001'"
held=0; [ -e /etc/osi-import.hold ] && { held=1; say osi-edge 'OSI_IMPORT HELD'; }
[ $held = 1 ] && broken held-queue && sqlite3 -cmd '.timeout 5000' /srv/chirpstack/chirpstack.sqlite "$FRAME"
echo $held >/air/edge
broken identity-write && uci set osi-server.cloud.device_eui_last_verified_at="$(date -u +%FT%TZ)" && uci commit osi-server
broken make-uuid && sqlite3 /data/db/farming.db "INSERT OR IGNORE INTO installation_identity(singleton_id,installation_uuid,current_gateway_device_eui,created_at,updated_at) VALUES(1,'88888888-8888-4888-8888-888888888888','gate','x','x')"
tz=$(uci -q get system.@system[0].timezone); broken utc && tz=UTC
store() { sqlite3 -cmd '.timeout 5000' /data/db/farming.db "$1"; }
heartbeat() { mosquitto_pub -h 127.0.0.1 -t "devices/$(cat /air/chip)/heartbeat" -m '{}'; }
reach_broker() { # what a linked gateway does: a connection to its broker, a heartbeat once it has one
    url=$(uci -q get osi-server.cloud.mqtt_broker_url)
    case "$url" in *127.0.0.1*) heartbeat ;; ?*) curl -s -m 5 -o /dev/null "http://${url#*://}/" </dev/null & ;; esac
}
ran= n=0
while :; do
    cat /var/run/osi-irrigation-clock.json >/air/clock.new 2>/dev/null; mv /air/clock.new /air/clock
    if [ -f /air/confirm ]; then
        if ! broken no-record; then
            cat /air/confirm >/data/osi-import/.confirmed.new && mv /data/osi-import/.confirmed.new /data/osi-import/confirmed.json; sync
        fi
        rm -f /air/confirm
        broken late-record && echo '{}' >/data/osi-import/confirmed.json
        if rm /etc/osi-import.hold 2>/dev/null; then
            sync; say osi-edge 'OSI_IMPORT CONFIRMED'; echo ok >/air/answer; sleep 2; reboot
        else echo failed >/air/answer; fi
    fi
    broken no-fan || store "INSERT INTO gateway_health_samples(gateway_device_eui,sampled_at,mem_percent) VALUES('gate',strftime('%Y-%m-%dT%H:%M:%fZ','now'),1)"
    now=$(TZ="$tz" date +%H:%M)
    if [ "$now" != "$ran" ] && { [ $held = 0 ] || broken held-timers; }; then
        ran=$now
        [ "$now" = 06:00 ] && store "INSERT INTO irrigation_events(user_id,irrigation_zone_id,action) VALUES(1,1,'SKIP')"
        store "INSERT INTO valve_actuation_expectations(expectation_id,device_eui,commanded_at,commanded_duration_seconds,expected_close_at,volume_source,created_at) SELECT 'gate-$$-$now',device_eui,'x',60,'x','none','x' FROM valve_schedules WHERE enabled=1 AND kind='WEEKLY' AND start_time='$now'"
        [ -z "$(sqlite3 -readonly /data/db/farming.db "SELECT 1 FROM valve_schedules WHERE enabled=1 AND kind='WEEKLY' AND start_time='$now'")" ] ||
            sqlite3 -cmd '.timeout 5000' /srv/chirpstack/chirpstack.sqlite "$FRAME"
    fi
    n=$((n+1)); [ $((n % 3)) = 1 ] && { [ $held = 0 ] || broken held-mqtt; } && reach_broker
    [ $n = 3 ] && [ $held = 1 ] && broken held-lookup && curl -s -m 6 -o /dev/null http://cloud.example/ </dev/null &
    [ $n = 3 ] && [ $held = 1 ] && broken held-tls && curl -s -m 6 -o /dev/null http://192.0.2.100:443/ </dev/null &
    [ $n = 3 ] && [ $held = 1 ] && broken held-message && heartbeat
    sleep 1
done
'''

INIT = r'''#!/bin/sh
# STAND-IN for the boot order
. /standin/lib
ip link set lo up
# STAND-IN for the network card: the host made it and captures it (Gateway.wire); 192.0.2.3 answers nobody
while [ ! -e /air/net ]; do sleep 1; done
echo 'nameserver 192.0.2.3' >/tmp/resolv.conf
lua /standin/bridge.lua 18080 /air/cloud </dev/null >/dev/null 2>&1 &
lua /standin/bridge.lua 18443 /air/cloud-raw </dev/null >/dev/null 2>&1 &
mkdir -p /var/run /var/lock /srv/redis /srv/chirpstack /srv/node-red /data/db
at_chirpstack() { [ ! -s /srv/chirpstack/chirpstack.sqlite ] || sqlite3 /srv/chirpstack/chirpstack.sqlite "$1"; }
if [ -e /air/old ]; then
    broken keep-queue && at_chirpstack 'UPDATE device_profile SET flush_queue_on_activate=0'
    broken join-shift && at_chirpstack 'UPDATE device_keys SET join_nonce=join_nonce+5'
fi
tailscale=; [ -e /etc/rc.d/S99tailscale ] && tailscale=1     # procd lists the start links before S10 runs
uci -q get system.@system[0].timezone >/tmp/TZ
[ -s /etc/config/network ] || printf "config interface 'lan'\n\toption ipaddr '192.168.1.1'\n\toption netmask '255.255.255.0'\n" >/etc/config/network
[ -s /etc/config/system ] || printf "config system\n\toption hostname 'OSI-OS'\n\toption timezone 'UTC'\n" >/etc/config/system
broken new-secret && uci -q delete chirpstack.@api[0]
[ -f /data/osi-import/settings ] && [ ! -e /etc/osi-gate-first ] && cp /standin/settings /etc/uci-defaults/99_config_chirpstack_ap
# S10
sh /standin/early
if [ -z "$(uci -q get chirpstack.@api[0].secret)" ]; then
    uci -q get chirpstack.@api[0] >/dev/null || uci add chirpstack api >/dev/null
    uci set chirpstack.@api[0].secret="$(head -c 32 /dev/urandom | hexdump -v -e '1/1 "%02x"')"; uci commit chirpstack
fi
mkdir -p /data/log; uci -q set system.@system[0].log_file=/data/log/osi-system.log; uci commit system
state=$(osi_import_state)
/etc/init.d/osi-bootstrap enable
[ "$state" = none ] && [ ! -e /data/db/farming.db ] && : >/etc/osi-bootstrap.fresh-install
if [ ! -e /air/old ] && { [ "$(uci -q get osi-server.cloud.firmware_version)" != 1.0.0 ] || broken defaults; }; then
    [ -e /etc/config/osi-server ] || : >/etc/config/osi-server
    uci -q get osi-server.cloud >/dev/null || uci set osi-server.cloud=osi_server
    uci set osi-server.cloud.firmware_version=1.0.0
    broken defaults && uci set osi-server.cloud.weather_provider_default=reset
    uci commit osi-server
fi
if [ -f /etc/uci-defaults/99_config_chirpstack_ap ]; then
    : >/etc/osi-gate-first
    sh /etc/uci-defaults/99_config_chirpstack_ap && rm -f /etc/uci-defaults/99_config_chirpstack_ap
fi
if [ -f /etc/uci-defaults/99_tailscale_init ] && [ ! -e /air/old ]; then
    if (. /etc/uci-defaults/99_tailscale_init) >/dev/null 2>&1 || broken ts-forget; then rm -f /etc/uci-defaults/99_tailscale_init; fi
fi
# S12: the log service starts here and takes over what is in the kernel's buffer
: >/tmp/logd
[ -f /tmp/kmsg ] && while read -r l; do say kernel "[    9.100000] $l"; done </tmp/kmsg
# S95
printf 'listener 1883 127.0.0.1\nallow_anonymous true\nuser root\n' >/tmp/mosquitto.conf; mosquitto -d -c /tmp/mosquitto.conf
broken no-dump && rm -f /srv/redis/dump.rdb         # after the first check, which knows the file
(cd /srv/redis && redis-server --port 6379 --daemonize yes --dir /srv/redis --save '' --ignore-warnings ARM64-COW-BUG --logfile /tmp/redis.log)
for s in osi-identityd chirpstack chirpstack-concentratord chirpstack-gateway-mesh chirpstack-mqtt-forwarder osi-bootstrap \
         osi-edge chirpstack-udp-forwarder zzz-chirpstack-device-profiles; do /etc/init.d/$s start </dev/null; done
[ -n "$tailscale" ] && [ -e /etc/rc.d/S99tailscale ] && /etc/init.d/tailscale start
broken importer && /standin/bin/chirpstack import-device-profiles >/dev/null 2>&1 </dev/null &
say procd '- init complete -'
'''

REAL_INIT = r'''#!/bin/sh
# STAND-IN for the boot order alone: the image's own ubusd, procd and rpcd run the real start-up and init scripts
. /standin/lib
ip link set lo up
# STAND-IN for the network card: the host made it and captures it (Gateway.wire); 192.0.2.3 answers nobody
while [ ! -e /air/net ]; do sleep 1; done
echo 'nameserver 192.0.2.3' >/tmp/resolv.conf
lua /standin/bridge.lua 18080 /air/cloud </dev/null >/dev/null 2>&1 &
lua /standin/bridge.lua 18443 /air/cloud-raw </dev/null >/dev/null 2>&1 &
mkdir -p /var/run/ubus /var/lock /tmp/run /tmp/.uci /srv/redis /srv/chirpstack /srv/node-red /data/db
: >/dev/kmsg
tailscale=; [ -e /etc/rc.d/S99tailscale ] && tailscale=1     # procd lists the start links before S10 runs
uci -q get system.@system[0].timezone >/tmp/TZ
[ -s /etc/config/network ] || printf "config interface 'lan'\n\toption ipaddr '192.168.1.1'\n\toption netmask '255.255.255.0'\n" >/etc/config/network
[ -s /etc/config/system ] || printf "config system\n\toption hostname 'OSI-OS'\n\toption timezone 'UTC'\n" >/etc/config/system
/sbin/ubusd >/tmp/ubusd.log 2>&1 &
until [ -S /var/run/ubus/ubus.sock ]; do usleep 100000; done
/sbin/procd >/tmp/procd.log 2>&1 &
until ubus list service >/dev/null 2>&1; do usleep 100000; done
/sbin/rpcd >/tmp/rpcd.log 2>&1 &
for link in /etc/rc.d/S0*osi-gate*; do [ -e "$link" ] && "$link" boot; done
# S10, as uci_apply_defaults in /etc/init.d/boot does it, with the files the import is about
cd /etc/uci-defaults
for file in $(ls); do
    case "$file" in 00_osi*|94_*|95_*|96_osi_server*|99_config*|99_set_sx1301*|99_tailscale*) ;; *) continue ;; esac
    echo "== $file"; ( . "./$file" ) && rm -f "$file"
    [ "$file" = 00_osi_import_check ] || continue
    if [ -z "$(uci -q get chirpstack.@api[0].secret)" ]; then      # 90_set_random_api_key
        uci -q get chirpstack.@api[0] >/dev/null || uci add chirpstack api >/dev/null
        uci set chirpstack.@api[0].secret="$(head -c 32 /dev/urandom | hexdump -v -e '1/1 "%02x"')"; uci commit chirpstack
    fi
    mkdir -p /data/log; uci -q set system.@system[0].log_file=/data/log/osi-system.log; uci commit system
done
uci commit
cd /
/etc/init.d/system boot; date -u >/dev/null
# S12
for link in /etc/rc.d/S1*osi-gate*; do [ -e "$link" ] && "$link" boot; done
: >/tmp/logd
while read -r l; do say kernel "[    9.100000] $l"; done </dev/kmsg
if [ -e /standin/log.lua ]; then
    lua /standin/log.lua & while [ ! -S /dev/log ]; do sleep 1; done
fi
# S95
printf 'listener 1883 127.0.0.1\nallow_anonymous true\nuser root\n' >/tmp/mosquitto.conf; mosquitto -d -c /tmp/mosquitto.conf
(cd /srv/redis && redis-server --port 6379 --daemonize yes --dir /srv/redis --save '' --ignore-warnings ARM64-COW-BUG --logfile /tmp/redis.log)
[ -e /etc/rc.d/S99osi-edge ] || ln -s ../init.d/osi-edge /etc/rc.d/S99osi-edge
[ -e /etc/rc.d/S99zzz-chirpstack-device-profiles ] || ln -s ../init.d/zzz-chirpstack-device-profiles /etc/rc.d/S99zzz-chirpstack-device-profiles
# procd lists the links before S10 runs, and runs them one at a time
for link in /etc/rc.d/S9[89]*; do
    case "$link" in *osi-identityd|*chirpstack*|*osi-bootstrap|*osi-edge|*osi-gate*) ;; *) continue ;; esac
    echo "== $link"; "$link" boot </dev/null
done
[ -n "$tailscale" ] && [ -e /etc/rc.d/S99tailscale ] && /etc/init.d/tailscale start
say procd '- init complete -'
'''

UBUS = r'''#!/bin/sh
# STAND-IN: the three calls the gate makes
. /standin/lib
case "$2 $3" in 'rc init') broken deaf-rc && exit 0 ;; 'uci commit') broken deaf-uci && exit 0 ;; esac
case "$2 $3" in
    'luci setInitAction'|'rc init') n=$(echo "$4" | sed 's/.*"name":"\([^"]*\)".*/\1/'); /etc/init.d/$n start ;;
    'uci commit') n=$(echo "$4" | sed 's/.*"config":"\([^"]*\)".*/\1/'); [ -x /etc/init.d/$n ] && /etc/init.d/$n reload ;;
esac
'''

TAILSCALE = r'''#!/bin/sh
# STAND-IN for the init script of the package, with the links rc.common makes
. /standin/lib
case "$1" in
    enable) broken ts-off || ln -sf ../init.d/tailscale /etc/rc.d/S99tailscale ;;
    disable) broken ts-link || rm -f /etc/rc.d/S99tailscale ;;
    enabled) [ -e /etc/rc.d/S99tailscale ] ;;
    start) broken ts-off || /usr/sbin/tailscaled >/dev/null 2>&1 </dev/null & ;;
esac
'''

TAILSCALED = '''#!/bin/sh
# STAND-IN: tries to reach its log server, as the real one does without a login
echo 'DNS log.tailscale.com' >>/air/traffic
while :; do sleep 1; done
'''

SMALL = {
    'sbin/logread': '#!/bin/sh\ncat /tmp/log 2>/dev/null\n',
    'usr/bin/logger': '#!/bin/sh\n. /standin/lib\n[ "$1" = -t ] && { t=$2; shift 2; }\nsay "${t:-root}" "$*"\n',
    'sbin/reboot': '#!/bin/sh\n: >/air/restart\nkill -9 -1; kill -9 1\n',
    'bin/date': '''#!/bin/sh
[ "$1" = -u ] && { export TZ=UTC; shift; }
o=$(cat /air/offset 2>/dev/null); o=${o:-0}; now=$(($(busybox date +%s) + o))
if [ "$1" = -s ]; then t=$(busybox date -d "$2" +%s) && echo $((t - now + o)) >/air/offset; exit; fi
exec busybox date -d "@$now" "$@"
''',
    'usr/bin/curl': '''#!/bin/sh
for a; do case "$a" in
    https://127.0.0.1*|http://127.0.0.1:1880*|https://192.0.2.15*) p=${a#*://}; p=/${p#*/}
        g=gateway; [ -e /standin/log.lua ] && g=127.0.0.1:1880; set -- "$@" "http://$g$p" ;;
    http://192.0.2.100:443/) set -- "$@" http://127.0.0.1:18443/ ;;
    *) set -- "$@" "$a" ;;
esac; shift; done
case "$*" in *http://gateway/*) exec /usr/bin/curl-real --unix-socket /air/http "$@" ;; esac
exec /usr/bin/curl-real "$@"
''',
    'bin/ubus': UBUS, 'standin/lib': LIB, 'standin/early': EARLY, 'standin/settings': SETTINGS, 'standin/init': INIT,
    'etc/init.d/osi-bootstrap': STAGE_A, 'usr/bin/osi-edge': EDGE, 'usr/bin/chirpstack-mqtt-forwarder': FORWARDER,
    'usr/bin/chirpstack-udp-forwarder': DAEMON, 'usr/bin/chirpstack-gateway-mesh': DAEMON,
    'usr/bin/chirpstack-concentratord-sx1302': CONCENTRATORD, 'usr/bin/osi-identityd': DAEMON,
    'standin/bin/chirpstack': DAEMON, 'etc/init.d/tailscale': TAILSCALE, 'usr/sbin/tailscaled': TAILSCALED,
}


def fields(data):
    """The fields of a protobuf message, the last of each number."""
    out, i = {}, 0
    def varint():
        nonlocal i
        value = shift = 0
        while True:
            byte = data[i]
            i += 1
            value |= (byte & 127) << shift
            shift += 7
            if byte < 128:
                return value
    while i < len(data):
        key = varint()
        if key & 7 == 0:
            out[key >> 3] = varint()
        elif key & 7 == 2:
            size = varint()
            out[key >> 3] = data[i:i+size]
            i += size
        elif key & 7 in (1, 5):
            i += 8 if key & 7 == 1 else 4
        else:
            raise ValueError('unknown wire type')
    return out


def background(program):
    return (f'[ -n "$(running {program})" ] || /usr/bin/{program} >/dev/null 2>&1 </dev/null &', f'halt {program}')


# The stand-ins that give way when the real start-up scripts run under the image's own procd.
# What a program in the sandbox asks of the server at 127.0.0.1:18080 goes to the host, as nginx does it in the emulator's
# guest. A second one carries raw bytes to the TLS port. A connection is one process; the host closes it without an uplink.
# STAND-IN for logd, which gives its rights up to a group this sandbox does not have: /dev/log into the two log files.
LOG_SERVICE = r'''local nixio = require "nixio"
os.remove("/dev/log")
local log = nixio.socket("unix", "dgram")
assert(log:bind("/dev/log"))
while true do
    local text = log:recv(8192)
    text = text and text:gsub("^<%d+>", ""):gsub("^%a%a%a [ %d]%d %d%d:%d%d:%d%d ", ""):gsub("%s+$", "")
    if text then
        local line = os.date("%a %b %e %H:%M:%S %Y") .. " daemon.info " .. text .. "\n"
        for _, path in ipairs({"/tmp/log", "/data/log/osi-system.log"}) do
            local file = io.open(path, "a")
            if file then file:write(line) file:close() end
        end
    end
end
'''
BRIDGE = r'''local nixio = require "nixio"
require "nixio.util"
local listener = assert(nixio.bind("127.0.0.1", tonumber(arg[1]), "inet", "stream"))
assert(listener:listen(32))
nixio.signal(nixio.const.SIGCHLD, "ign")
while true do
    local client = listener:accept()
    if client and nixio.fork() == 0 then
        local host = nixio.socket("unix", "stream")
        if host:connect(arg[2]) then
            local function open(a, b)
                local data = a:recv(16384)
                if not data or #data == 0 then return false end
                return b:sendall(data)
            end
            local watch = {{fd = client, events = nixio.poll_flags("in")}, {fd = host, events = nixio.poll_flags("in")}}
            while nixio.poll(watch, 60000) do
                if watch[1].revents ~= 0 and not open(client, host) then break end
                if watch[2].revents ~= 0 and not open(host, client) then break end
            end
        end
        os.exit(0)
    end
    if client then client:close() end
end
'''

REPLACED = ('bin/ubus', 'standin/early', 'standin/settings', 'etc/init.d/osi-bootstrap')


def parts(folder, root09, osi_edge, chirpstack, files=None, mac=None, service=None):
    """The layer between the 0.9 image and the card: real programs and stand-ins. With mac, the layer over a root that
    has the real start-up scripts; the scripts read the address of the network card in /sys."""
    def put(name, content):
        path = folder/name
        path.parent.mkdir(parents=True, exist_ok=True)
        if isinstance(content, str):
            path.write_text(content)
        else:
            shutil.copyfile(content, path)
        path.chmod(0o755)
    for name, text in SMALL.items():
        if mac is None or name not in REPLACED:
            put(name, text)
    if mac:
        put('standin/init', REAL_INIT)
        put('sys/class/net/eth0/address', mac + '\n')
        put('usr/bin/gateway-id.sh', '#!/bin/sh\n# STAND-IN\n. /standin/lib\n'
            '[ -n "$(running chirpstack-concentratord-sx1302)" ] || { echo "Could not read Gateway ID"; exit 0; }\n'
            "tr 'ABCDEF' 'abcdef' </air/chip\n")
        # BusyBox setsid starts an applet through /proc/self/exe, where the user-mode emulation loses the applet's name.
        # With a full path it does not; `exec` keeps the process id, so the real setsid still does the work.
        put('usr/bin/setsid', '#!/bin/sh\n# STAND-IN\np=$(command -v "$1"); shift; exec /standin/bb/setsid "$p" "$@"\n')
        (folder/'standin/bb').mkdir()
        (folder/'standin/bb/setsid').symlink_to('/bin/busybox')
    services = {
        'chirpstack': ('none held confirmed', CHIRPSTACK, 'halt chirpstack'),
        'chirpstack-concentratord': ('none confirmed', '[ "$(uci -q get chirpstack-concentratord.@global[0].enabled)" = 1 ] || exit 0; '
                                     + background('chirpstack-concentratord-sx1302')[0], 'halt chirpstack-concentratord-sx1302'),
        'chirpstack-mqtt-forwarder': ('none confirmed', *background('chirpstack-mqtt-forwarder')),
        # The image has the mesh forwarder's script; here it is the same service under another name, and off as shipped.
        'chirpstack-mqtt-forwarder-mesh': ('none confirmed', ':', ':'),
        'chirpstack-udp-forwarder': ('none confirmed', *background('chirpstack-udp-forwarder')),
        'chirpstack-gateway-mesh': ('none confirmed', *background('chirpstack-gateway-mesh')),
        'osi-identityd': ('none confirmed', *background('osi-identityd')),
        'osi-edge': ('none held confirmed', *background('osi-edge')),
        'zzz-chirpstack-device-profiles': ('none confirmed', ':', ':')}
    for name, (states, start, stop) in ({} if mac else services).items():
        if name == 'zzz-chirpstack-device-profiles':
            start = 'sleep 0'
        put(f'etc/init.d/{name}', SERVICE % {'name': name, 'wanted': CLASSES[name], 'states': states, 'start': start, 'stop': stop})
    # A gateway starts only what is configured: UDP and mesh are off in the image.
    put('usr/bin/osi-edge-real', osi_edge)
    put('usr/bin/curl-real', root09/'usr/bin/curl')
    put('standin/bridge.lua', BRIDGE)
    # What /rom shows on a gateway: the image's own programs, for a test that puts its own in front.
    put('rom/sbin/uci', root09/'sbin/uci')
    if chirpstack:              # without one the layer below shows the 4.12.1 of 0.9
        put('usr/bin/chirpstack', chirpstack)
        put('rom/usr/bin/chirpstack', chirpstack)
    put('rom/usr/bin/osi-edge', service or EDGE)
    if service:                 # the real program is the service too, and logs through procd
        put('usr/bin/osi-edge', service)
        put('usr/bin/osi-edge-real', service)
        put('standin/log.lua', LOG_SERVICE)     # its presence also tells curl and the boot order about it
    put('usr/share/db/farming.db', farm.SEED)
    put('usr/share/osi-edge/CHECKSUMS.json', gatelib.REPO/'database/migrations/ordered/CHECKSUMS.json')
    put('etc/hotplug.d/ntp/70-osi-irrigation-clock', IMAGE/'etc/hotplug.d/ntp/70-osi-irrigation-clock')
    if files:
        for path in Path(files).rglob('*'):
            if path.is_file():
                put(str(path.relative_to(files)), path)
    (folder/'air').mkdir()
    for path in folder.rglob('*'):
        if path.is_dir():
            path.chmod(0o755)
    return folder


class Gateway(Guest):
    """One stand-in gateway on a card, with the interface of the emulator's guest."""

    API_WAIT_SECONDS, QUIET, STEP = 90, 2, 0.5

    def __init__(self, work, card, layers, breaks=(), chip=CHIP, mac=MAC, users=None, cloud=None, *,
                 old=False, online=True):
        self.work = self.receipts = Path(work)
        self.air = self.work/'air'
        (self.air/'up').mkdir(parents=True)
        self.card, self.layers = Path(card), layers
        self.process = self.bridge = self.radio = self.watcher = None
        self.carried = 0        # connections to the way to the server
        self.private, self.boots, self.waits = False, 0, ()
        self.users = users or {}
        self.cloud, self.old, self.online = cloud, old, online or 'early-uplink' in breaks
        (self.air/'sql').mkdir()
        if old:
            (self.air/'old').touch()
        (self.air/'breaks').write_text('\n'.join(breaks) + '\n')
        self.breaks = set(breaks)
        (self.air/'chip').write_text(chip)
        (self.air/'mac').write_text(mac)
        self.server, self.chip, self.events, self.uplinks = None, chip, 0, []
        self.sent = self.heard = None

    def launch(self, **_):
        if self.process is not None:
            raise RuntimeError('previous guest has not been reaped')
        self.boots += 1
        self.unwire()
        for name in ('net', 'edge', 'clock', 'offset', 'traffic', 'restart'):      # of the last boot; the shell answers before init runs
            (self.air/name).unlink(missing_ok=True)
        self.buf, self.started = b'', time.monotonic()
        upper, work = self.card/'upper', self.card/'work'
        if work.exists():
            discard(work)
        work.mkdir()
        cmdline = self.work/'cmdline'
        cmdline.write_text((self.card/'cmdline').read_text())
        self.radio, self.host_air = socket.socketpair()
        (self.air/'sent.log').unlink(missing_ok=True)
        for path in (self.air/'up').iterdir():
            path.unlink()
        self.sent, self.heard = 0, b''
        self.serve()
        if self.cloud is not None and self.online:
            self.carry()
        layers = [x for layer in self.layers for x in ('--overlay-src', str(layer))]
        self.process = subprocess.Popen(
            ['bwrap', '--unshare-all', '--uid', '0', '--gid', '0', '--cap-add', 'CAP_NET_ADMIN', '--cap-add', 'CAP_SYS_ADMIN', *layers,
             '--overlay', str(upper), str(work), '/', '--proc', '/proc', '--ro-bind', str(cmdline), '/proc/cmdline',
             '--dev', '/dev', '--tmpfs', '/tmp', '--bind', str(self.air), '/air', '--die-with-parent', '--clearenv',
             '--setenv', 'PATH', '/usr/sbin:/usr/bin:/sbin:/bin', '--setenv', 'HOME', '/root',
             '/bin/sh', '-c', 'umask 022; /standin/init >/tmp/init.out 2>&1 </dev/null & exec /bin/sh'],
            stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL)
        self.wire()

    def net_capture(self, boot=None):
        return self.work/f'net-{boot or self.boots}.pcap'

    def wire(self):
        """Give the sandbox a network card with a route and a resolver, as a farm has, and write down every frame it sends.

        Nobody is at the other end. The sandbox starts its programs only when the capture runs."""
        inside = gatelib.poll(lambda: Path(f'/proc/{self.process.pid}/task/{self.process.pid}/children').read_text().split(), 20, 0.05)
        if not inside:
            raise NotJudged('the sandbox does not start')
        enter = ['nsenter', '-t', inside[0], '-U', '-n', '--preserve-credentials']
        def ready():        # bwrap makes the user namespace first
            return subprocess.run([*enter, 'ip', 'link', 'show', 'lo'], capture_output=True).returncode == 0
        if not gatelib.poll(ready, 20, 0.05):
            raise NotJudged('the network of the sandbox is out of reach')
        ends = ''.join(f'neigh add {address} lladdr {mac} dev eth0 nud permanent\n' for address, mac in (
            ('192.0.2.2', '52:55:c0:00:02:02'), ('192.0.2.3', '52:55:c0:00:02:03'), ('192.0.2.100', '52:55:c0:00:02:64')))
        subprocess.run([*enter, 'ip', '-batch', '-'], check=True, capture_output=True, text=True, input=(
            f'link add eth0 address {MAC} type veth peer name osiwire\nlink set osiwire up\nlink set eth0 up\n'
            f'addr add 192.0.2.15/24 dev eth0\nroute add default via 192.0.2.2\n{ends}'))
        self.watcher = subprocess.Popen([*enter, 'tcpdump', '-Z', 'root', '--immediate-mode', '-Q', 'out', '-i', 'eth0', '-U', '-w',
                                         self.net_capture()], stdin=subprocess.DEVNULL, stderr=subprocess.PIPE, text=True)
        if not any('listening on' in line for line in self.watcher.stderr):      # stops at the first such line
            raise NotJudged('the network card of the sandbox is not captured')
        (self.air/'net').touch()

    def unwire(self):
        if self.watcher is not None:
            self.watcher.kill()
            self.watcher.communicate()
            self.watcher = None

    def start(self, **_):
        self.launch()

    def wait_for_reboot(self):
        self.process.wait(timeout=60)

    def require_restart(self):
        """No kernel writes a last line here: the stand-in's reboot leaves a file."""
        if not (self.air/'restart').exists():
            raise RuntimeError(f'boot {self.boots}: missing guest restart receipt')

    def stop(self, cut=False):
        if self.server is not None:
            self.ended.set()
            self.poller.join()
            self.server.shutdown()
            self.server.server_close()
            self.server = None
        for uplink in self.uplinks:
            uplink.shutdown()
            uplink.server_close()
        self.uplinks = []
        self.unwire()
        if self.process is not None:
            self.host_air.close()
        super().stop(cut=True)

    # ------------------------------------------------------------ the HTTP side of the stand-in osi-edge

    def forward(self):
        """Both directions of the air: the packets of the emulator's radio model against what the forwarder handles."""
        log = self.air/'sent.log'
        lines = log.read_text().split('\n')[:-1] if log.exists() else []
        for line in lines[self.sent:]:
            frame = fields(bytes.fromhex(line))
            payload = fields(frame[5])[1]
            self.host_air.sendall(bytes([len(payload), 0, 7]) + payload)
            self.event('ack', farm.field(2, frame.get(3, 0)) + farm.field(5, farm.field(1, 1)))
        self.sent = len(lines)
        self.host_air.setblocking(False)
        try:
            self.heard += self.host_air.recv(4096)
        except BlockingIOError:
            pass
        finally:
            self.host_air.setblocking(True)
        while len(self.heard) >= 8 and len(self.heard) >= 16 + self.heard[0]:
            size, request, phy = self.heard[0], self.heard[8:16], self.heard[16:16+self.heard[0]]
            self.heard = self.heard[16+size:]
            f = farm.field
            lora = f(3, f(1, 125000) + f(2, 7) + f(5, 1))
            self.event('up', f(1, phy) + f(4, f(1, 868100000) + f(2, lora))
                       + f(5, f(1, self.chip.lower().encode()) + f(2, secrets.randbits(31)) + f(13, b'\0\0\0\1') + f(16, 2)))
            self.host_air.sendall(bytes([13, RF_RECEIPT_CHANNEL, 0]) + request + b'\1' + bytes(4))

    def event(self, kind, body):
        if kind == 'ack':
            body += farm.field(6, self.chip.lower().encode())
        self.events += 1
        temporary = self.air/f'event.{kind}'
        temporary.write_bytes(body)
        temporary.rename(self.air/'up'/f'{self.events:06d}.{kind}')

    def serve(self):
        gateway, path = self, self.air/'http'
        path.unlink(missing_ok=True)

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, *_):
                pass

            def address_string(self):
                return ''

            def do(self):
                raw = self.rfile.read(int(self.headers.get('Content-Length') or 0))
                try:
                    body = json.loads(raw) if raw else {}
                except ValueError:
                    body = {}
                answer = gateway.answer(self.command, self.path, body, self.headers.get('Authorization') or '')
                if answer is None:
                    self.close_connection = True
                    return
                data = json.dumps(answer[1]).encode()
                self.send_response(answer[0])
                self.send_header('Content-Length', str(len(data)))
                self.end_headers()
                self.wfile.write(data)
            do_GET = do_POST = do_HEAD = do_PUT = do_DELETE = do

        class Server(socketserver.ThreadingUnixStreamServer):
            daemon_threads = True

            def handle_error(self, *_):
                pass

            def service_actions(self):
                try:
                    gateway.forward()
                except OSError:
                    pass
        # A unix socket name has at most 107 bytes; the folder of a run can be longer.
        here = os.open(self.air, os.O_PATH)
        try:
            self.server = Server(f'/proc/self/fd/{here}/http', Handler)
        finally:
            os.close(here)
        threading.Thread(target=self.server.serve_forever, kwargs={'poll_interval': 0.1}, daemon=True).start()
        self.ended = threading.Event()
        self.poller = threading.Thread(target=self.poll_cloud, args=(self.ended,), daemon=True)
        self.poller.start()

    def carry(self):
        """The host's ends of the two bridges: plain on the gateway's side and TLS on the server's, and the bytes as they are."""
        for name, tls in (('cloud', True), ('cloud-raw', False)):
            (self.air/name).unlink(missing_ok=True)
            self.uplinks.append(self.pipe(name, tls))

    def pipe(self, name, tls):
        gateway, port = self, self.cloud.port

        class Pipe(socketserver.BaseRequestHandler):
            def handle(self):
                gateway.carried += tls
                try:
                    with socket.create_connection(('127.0.0.1', port), 10) as plain, \
                            (ssl._create_unverified_context().wrap_socket(plain) if tls else plain) as server:
                        # One thread for both directions: two of them in one TLS connection lose data or crash.
                        while ready := [server] if tls and server.pending() else select.select([self.request, server], [], [], 60)[0]:
                            for one, other in (self.request, server), (server, self.request):
                                if one not in ready:
                                    continue
                                one.settimeout(0)
                                try:
                                    data = one.recv(16384)
                                except (BlockingIOError, ssl.SSLWantReadError):     # a TLS record without data
                                    continue
                                if not data:
                                    return
                                other.settimeout(60)
                                other.sendall(data)
                except OSError:
                    pass

        class Server(socketserver.ThreadingUnixStreamServer):
            daemon_threads = True
        here = os.open(self.air, os.O_PATH)
        try:
            uplink = Server(f'/proc/self/fd/{here}/{name}', Pipe)
        finally:
            os.close(here)
        threading.Thread(target=uplink.serve_forever, kwargs={'poll_interval': 0.1}, daemon=True).start()
        return uplink

    def ask_cloud(self, method, path, body=None):
        request = urllib.request.Request(f'https://127.0.0.1:{self.cloud.port}{path}', method=method, headers={
            'Content-Type': 'application/json', 'Authorization': f'Bearer {self.cloud.token}'},
            data=None if body is None else json.dumps(body).encode())
        with urllib.request.urlopen(request, context=ssl._create_unverified_context(), timeout=20) as answer:
            return json.loads(answer.read())

    def poll_cloud(self, ended):
        """What a linked gateway does every 30 s, here every second; a held one does not."""
        number = 0
        while self.cloud is not None and not ended.wait(1):
            flag = self.air/'edge'
            if not self.online or not flag.exists() or (flag.read_text().strip() != '0' and 'held-cloud' not in self.breaks):
                continue
            try:
                if not self.query('SELECT count(*) FROM sync_link_state WHERE linked=1')[0][0] and 'always-cloud' not in self.breaks:
                    continue
                commands = self.ask_cloud('GET', f'/api/v1/sync/gateways/{self.chip}/pending-commands')['commands']
            except (OSError, sqlite3.Error):
                continue
            for command in commands if self.old else ():
                payload, number = command['payload'], number + 1
                temporary = self.air/'sql'/f'{number}.new'
                temporary.write_text(f"UPDATE valve_schedules SET enabled={int(payload['enabled'])} "
                                     f"WHERE schedule_uuid='{payload['schedule_uuid']}';\n")
                temporary.rename(temporary.with_suffix('.sql'))

    def query(self, sql, tries=20):
        """Read the farm database from the host. Locks do not reach through the overlay, so a read can meet a write."""
        for left in reversed(range(tries)):
            db = sqlite3.connect(f'file:{self.card/"upper"/farm.FARM}?mode=ro', uri=True)
            try:
                return db.execute(sql).fetchall()
            except sqlite3.Error:
                if not left:
                    raise
                time.sleep(0.1)
            finally:
                db.close()

    def digest(self):
        return gatelib.hashlib.sha256(repr(self.query('SELECT schedule_uuid,enabled,once_state FROM valve_schedules')).encode()).hexdigest()

    def answer(self, method, path, body, authorization):
        flag = self.air/'edge'
        if not flag.exists():
            return None
        held = flag.read_text().strip() == '1'
        who = authorization.removeprefix('Bearer token-')
        role = self.users.get(who, (None, None))[1]
        if (method, path) == ('POST', '/auth/login'):
            password, _ = self.users.get(body.get('username'), (None, None))
            return (200, {'token': f'token-{body["username"]}'}) if password and password == body.get('password') else (401, {})
        if held and method not in ('GET', 'HEAD') and path != '/api/system/import/confirm' and 'edits' not in self.breaks:
            return 409, {'error': 'import_held'}
        if role is None:
            return (401, {}) if path != '/gui/' else (200, {})
        if path == '/api/system/import':
            return 200, {'held': held and 'no-held-page' not in self.breaks, 'digest': self.digest()}
        if path == '/api/system/import/confirm':
            return self.confirm(body, role)
        if path == '/api/account-link':
            return self.link(body)
        return 200, {}

    def trusted(self):
        """The marker of this boot, made when wall clock and uptime agreed (the real rule: within five seconds)."""
        try:
            # osi-edge reads the marker itself; here the program in the sandbox passes on a fresh copy.
            (self.air/'clock').unlink(missing_ok=True)
            gatelib.poll((self.air/'clock').exists, 15, 0.1)
            marker = json.loads((self.air/'clock').read_text())
            offset = self.air/'offset'
            now = time.time() + (int(offset.read_text()) if offset.exists() else 0)
            up = float(Path('/proc/uptime').read_text().split()[0])
            return (marker['boot_id'] == Path('/proc/sys/kernel/random/boot_id').read_text().strip()
                    and 1 <= marker['stratum'] <= 15
                    and abs((now - marker['epoch_ms']/1000) - (up - marker['uptime_ms']/1000)) < 5)
        except (OSError, ValueError, KeyError):
            return False

    def confirm(self, body, role):
        manifest = self.card/'upper/data/osi-import/manifest.started'
        linked = json.loads(manifest.read_text())['installationUuid'] is not None
        if 'confirm-any' not in self.breaks:
            if role != 'admin':
                return 403, {'error': 'forbidden'}
            if body.get('old_card_retired') is not True:
                return 409, {'error': 'old_card_not_retired'}
            if body.get('digest') != self.digest():
                return 409, {'error': 'list_changed'}
        if linked and 'confirm-clock' not in self.breaks and not self.trusted():
            return 409, {'error': 'clock_untrusted'}
        record = {'confirmedAt': gatelib.now().replace('Z', '.000Z'), 'clock': 'trusted' if linked else 'never_linked',
                  'confirmedBy': farm.uid(101), 'manifestSha256': gatelib.sha256(manifest)}
        (self.air/'answer').unlink(missing_ok=True)
        temporary = self.air/'confirm.new'
        temporary.write_text(json.dumps(record))
        temporary.rename(self.air/'confirm')
        said = gatelib.poll(lambda: (self.air/'answer').exists() and (self.air/'answer').read_text(), 15, 0.1)
        return (200, {'success': True}) if said == 'ok\n' else (500, {'error': 'internal_error'})

    def link(self, body):
        """POST /auth/local-sync as account_link_peer.go sends it, with the UUID of the farm."""
        rows = self.query('SELECT installation_uuid FROM installation_identity')
        if not rows or self.cloud is None:
            return 409, {'error': 'no installation'}
        uuid = rows[0][0] if 'new-uuid' not in self.breaks else farm.OTHER_INSTALLATION
        for path, extra in (('/auth/local-sync', {'username': body.get('username'), 'password': body.get('password')}),
                            ('/api/v1/sync/edge/bootstrap', {})):
            self.ask_cloud('POST', path, {'installationUuid': uuid, **extra})
        return 200, {'success': True}


def discard(folder):
    """Remove a folder an overlay was mounted from; the kernel leaves one in it that nobody may enter."""
    subprocess.run(['chmod', '-R', 'u+rwx', folder], check=True)
    shutil.rmtree(folder)


def make_card(folder, root, *, word=True, overlay=True):
    """The stand-in's card: a folder for the overlay and the kernel command line of the boot partition."""
    folder.mkdir()
    if overlay:
        import_card.run('cp', '-a', root, folder/'upper')
    else:
        (folder/'upper').mkdir()
    (folder/'upper').chmod(0o755)
    (folder/'cmdline').write_text('root=/dev/mmcblk0p2 rootwait' + (f' {import_card.WORD}' if word else '') + '\n')
    return folder
