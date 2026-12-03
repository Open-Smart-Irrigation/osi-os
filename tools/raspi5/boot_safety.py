"""Guest boot and recovery probes for the #714 release gate."""
import hashlib
import json
import re
import secrets
import shlex
import sqlite3

from suite_vm import SLOW_BOOT_SECONDS, timed
from upgrade_suite import CANDIDATE_INSTALL, OFFLINE_DEPLOY_PORT, READ, checked, sql, wait_for_api, wait_for_login


FLOW_ROOT = '/srv/node-red'
BOOT_FILES = {
    '/srv/node-red/settings.js': ('feeds/chirpstack-openwrt-feed/apps/node-red/files/settings.js', '644'),
    '/etc/init.d/node-red': ('feeds/chirpstack-openwrt-feed/apps/node-red/files/node-red.init', '755'),
    '/srv/node-red/chirpstack-bootstrap.js': ('scripts/chirpstack-bootstrap.js', '644'),
    '/etc/init.d/osi-bootstrap': ('conf/full_raspberrypi_bcm27xx_bcm2712/files/etc/init.d/osi-bootstrap', '755'),
    '/usr/share/node-red/chirpstack-bootstrap.js': (None, None),
    '/srv/node-red/chirpstack-bootstrap.js.atomic-sha256': (None, None),
}
TRANSFER_TARGETS = {
    'settings': '/srv/node-red/settings.js',
    'init': '/etc/init.d/node-red',
    'bootstrap': '/srv/node-red/chirpstack-bootstrap.js',
}

PARTIAL_DOWNLOAD = rb'(?m:^flows-cut: partial download ([0-9a-f]+) ([0-9a-f-]+) ([1-9][0-9]*) (\S+) (\S+)\r?\n)'
PARTIAL_CURL = r"""#!/bin/sh
real_curl=/usr/bin/curl
if [ "$#" -eq 8 ] && [ "$1" = -q ] && [ "$2" = --proxy ] && [ -z "$3" ] &&
    [ "$4" = --noproxy ] && [ "$5" = '*' ] && [ "$6" = -fsSLo ] && [ "$8" = "$OSI_TEST_URL" ]; then
    # The installer creates a sibling with mktemp LIVE.osi-stage.XXXXXX.
    # Only that path and the exact asset on the verified server qualify.
    case "$7" in
        "$OSI_TEST_LIVE".osi-stage.[A-Za-z0-9][A-Za-z0-9][A-Za-z0-9][A-Za-z0-9][A-Za-z0-9][A-Za-z0-9])
            set -eu
            stage="$7"
            [ -f "$stage" ] && [ ! -L "$stage" ] && [ ! -s "$stage" ] || exit 96
            mkdir "$OSI_TEST_HIT" || exit 96
            # Take a prefix of the real, verified asset. The installer owns
            # the stage and remains blocked in this curl invocation.
            "$real_curl" "$1" "$2" "$3" "$4" "$5" "$6" "$OSI_TEST_HIT/asset" "$8"
            actual=$(sha256sum "$OSI_TEST_HIT/asset")
            [ "${actual%% *}" = "$OSI_TEST_DIGEST" ] || exit 96
            head -c "$OSI_TEST_BYTES" "$OSI_TEST_HIT/asset" > "$stage"
            [ "$(wc -c < "$stage")" -eq "$OSI_TEST_BYTES" ] || exit 96
            [ "$OSI_TEST_BYTES" -lt "$(wc -c < "$OSI_TEST_HIT/asset")" ] || exit 96
            sync
            pid=$$
            (
                while [ -r "/proc/$pid/status" ]; do
                    if grep -Eq '^State:[[:space:]]+T' "/proc/$pid/status"; then
                        printf '\nflows-cut: partial download %s %s %s %s %s\n' \
                            "$OSI_TEST_TOKEN" "$OSI_TEST_BOOT" "$pid" "$stage" "$OSI_TEST_URL" >/dev/console
                        break
                    fi
                    sleep 1
                done
            ) &
            kill -STOP "$pid"
            exit 97
            ;;
    esac
fi
exec "$real_curl" "$@"
"""

TRIGGER_MIGRATION = '0073__zone_env_rain_quality_sync.sql'
TRIGGER_QUERY = """SELECT name, sql FROM sqlite_schema WHERE type = 'trigger' AND name IN
    ('trg_dp_zone_env_outbox_ai','trg_dp_zone_env_outbox_au') ORDER BY name"""
HOLD_INSTRUCTION = 'You must re-run the deploy for this release before Node-RED can start.'


BOOTSTRAP_RESTART_FENCE = r"""set -eu
run=/var/run
sentinel="$run/osi-identity-restart.json"
service_pid() {
    services=$(ubus call service list "{\"name\":\"$1\"}") || return 1
    jsonfilter -s "$services" -e "@[\"$1\"].instances.*.pid" || true
}
drained() {
    for f in "$sentinel" "$run/osi-identity-restart-complete.json" "$run"/osi-node-red-restart-requests/*.json; do
        if [ -e "$f" ] || [ -L "$f" ]; then return 1; fi
    done
}
pending_bootstrap() {
    test -f /etc/osi-bootstrap.done &&
    logread | grep -Fq 'osi-bootstrap: bootstrap completed successfully' &&
    logread | grep -Fq 'osi-bootstrap: Node-RED restart requested after bootstrap' &&
    [ "$(jsonfilter -i "$sentinel" -e '@.phase' 2>/dev/null)" = restart_pending ] &&
    [ "$(jsonfilter -i "$sentinel" -e '@.reason' 2>/dev/null)" = chirpstack_bootstrap ]
}
budget="$1"
deadline=$(( $(cut -d. -f1 /proc/uptime) + budget ))
time_left() { [ "$(cut -d. -f1 /proc/uptime)" -lt "$deadline" ]; }
before=
while time_left; do
    pid=$(service_pid node-red)
    if [ -n "$pid" ] && pending_bootstrap; then before=$pid; break; fi
    sleep 1
done
test -n "$before"
after=
while time_left; do
    pid=$(service_pid node-red)
    if [ -n "$pid" ] && [ "$pid" != "$before" ] && ! kill -0 "$before" 2>/dev/null && drained &&
        [ "$(curl -s --max-time 2 -o /dev/null -w '%{http_code}' http://127.0.0.1:1880/api/me)" = 401 ] &&
        [ "$(service_pid node-red)" = "$pid" ] && drained; then
        after=$pid
        break
    fi
    sleep 1
done
test -n "$after"
# Quiesce restart dispatch before stopping the flows writer. The test edits
# only after these services are stopped and the restart state is still drained.
stop_service() {
    name=$1
    pid=$2
    "/etc/init.d/$name" stop
    while kill -0 "$pid" 2>/dev/null && time_left; do sleep 1; done
    if kill -0 "$pid" 2>/dev/null; then return 1; fi
    remaining=$(service_pid "$name") || return 1
    test -z "$remaining"
}
identity_pid=$(service_pid osi-identityd)
test -n "$identity_pid"
stop_service osi-identityd "$identity_pid"
drained
stop_service node-red "$after"
drained
printf '%s %s %s\n' "$(cat /proc/sys/kernel/random/boot_id)" "$before" "$after"
"""


def fence_bootstrap_restart(vm):
    with timed(vm, 'bootstrap restart and writer fence', SLOW_BOOT_SECONDS):
        result = checked(vm, f"sh -s {SLOW_BOOT_SECONDS - 10} <<'FENCE'\n{BOOTSTRAP_RESTART_FENCE}FENCE",
                         SLOW_BOOT_SECONDS)
        if not re.fullmatch(r'[0-9a-f-]{36} [1-9][0-9]* [1-9][0-9]*', result):
            raise RuntimeError('missing bootstrap restart and writer fence receipt')
        boot, before, after = result.split()
        if before == after:
            raise RuntimeError('bootstrap restart did not replace the serving instance')
    vm.note(f'chirpstack_bootstrap restart drained and fenced: kernel_boot={boot} replaced_pid={before} serving_pid={after}',
            name='later-boot.log')


STALE_BROKER = 'device_emulator_stale'
LATER_FLOWS_JS = r"""
const fs = require('node:fs');
const { createHash } = require('node:crypto');
const [root, rom, mode, eui] = process.argv.slice(2);
const digest = bytes => createHash('sha256').update(bytes).digest('hex');
const read = file => fs.readFileSync(file, 'utf8');
const live = root + '/flows.json';
const active = root + '/payloads/active';
const exists = file => fs.lstatSync(file, { throwIfNoEntry: false });
if (!exists(live)?.isFile() || exists(active)) throw new Error('expected factory flows topology');
const origin = read(root + '/.image-flows-origin').trim();
if (digest(fs.readFileSync(rom)) !== origin) throw new Error('factory origin differs from ROM');
const bytes = read(live);
const nodes = JSON.parse(bytes);
if (!Array.isArray(nodes) || nodes.some(node => !node || typeof node.id !== 'string' || typeof node.type !== 'string')) {
    throw new Error('invalid flows JSON shape');
}
const brokers = nodes.filter(node => node.type === 'mqtt-broker' && node.name === 'OSI Cloud Broker');
if (brokers.length !== 1 || !/^[0-9A-F]{16}$/.test(eui)) throw new Error('invalid broker or gateway identity');
const broker = brokers[0];
const state = { digest: digest(bytes), origin, active: 'image', broker: broker.clientid, eui, nodes: nodes.length };
const good = 'device_' + eui;
if (mode === 'stale') {
    if (broker.clientid !== good) throw new Error('live broker differs from gateway identity');
    const encode = () => JSON.stringify(nodes, null, 2) + '\n';
    if (encode() !== bytes) throw new Error('known-good flows do not match publication format');
    broker.clientid = 'device_emulator_stale';
    const edited = encode();
    if (edited === bytes) throw new Error('stale flows edit was a no-op');
    fs.writeFileSync(live, edited);
    console.log(JSON.stringify([state, { ...state, digest: digest(edited), broker: broker.clientid }]));
} else {
    console.log(JSON.stringify(state));
}
"""


def later_flows_state(vm, *, stale=False):
    mode = 'stale' if stale else 'inspect'
    return json.loads(checked(vm, f"""set -e
eui=$(uci -q get osi-server.cloud.device_eui)
node - /srv/node-red /rom/usr/share/flows.json {mode} "$eui" <<'JS'
{LATER_FLOWS_JS}
JS"""))


def migrated_triggers(release):
    directory = release/'database/migrations/ordered'
    script = (directory/TRIGGER_MIGRATION).read_bytes()
    digest = hashlib.sha256(script).hexdigest()
    if digest != json.loads((directory/'CHECKSUMS.json').read_text())[TRIGGER_MIGRATION]:
        raise RuntimeError('migration 0073 failed its release checksum')
    db = sqlite3.connect(':memory:')
    try:
        db.executescript('CREATE TABLE zone_daily_environment (sync_version INTEGER);')
        db.executescript(script.decode())
        triggers = dict(db.execute(TRIGGER_QUERY))
    finally:
        db.close()
    if len(triggers) != 2:
        raise RuntimeError('migration 0073 did not create both zone-env outbox triggers')
    return digest, triggers


def assert_migrated_triggers(vm, expected, phase):
    checksum, bodies = expected
    applied = sql(vm, "SELECT checksum FROM schema_migrations WHERE version=73 AND status='applied';", readonly=True)
    if applied != checksum:
        raise RuntimeError(f'{phase}: database lacks the pinned 0073 ledger entry')
    query = f'SELECT json_group_object(name, sql) FROM ({TRIGGER_QUERY});'
    actual = json.loads(sql(vm, query, readonly=True))
    for name, text in bodies.items():
        if actual.get(name) != text:
            raise RuntimeError(f'{phase}: {name} differs from the migrated 0073 body')
    receipt = vm.receipts/'trigger-0073-receipts.jsonl'
    with receipt.open('a') as log:
        print(json.dumps({'phase': phase, 'migration': checksum,
              'triggers': {name: hashlib.sha256(text.encode()).hexdigest()
                           for name, text in actual.items()}}), file=log)


def wait_for_schema_init(vm):
    with timed(vm, 'schema init', 300):
        checked(vm, """for i in $(seq 1 100); do
    logread | grep -Fq 'sync-init: schema init complete' && exit 0
    sleep 2
done
exit 1""", 300)


def zero_live_flows(vm, stamp):
    size = int(checked(vm, 'wc -c < /srv/node-red/flows.json'))
    if size <= 0:
        raise RuntimeError('live flow file is empty before zeroing')
    checked(vm, """set -e
/etc/init.d/node-red stop
node - <<'JS'
const fs = require('fs');
const live = fs.realpathSync('/srv/node-red/flows.json');
fs.writeFileSync(live, Buffer.alloc(fs.statSync(live).size));
JS
sync""")
    return hashlib.sha256(bytes(size)).hexdigest().encode(), stamp


def verify_zero_recovery(vm, release, before):
    expected_triggers = migrated_triggers(release)
    wait_for_schema_init(vm)
    wait_for_api(vm)
    assert_migrated_triggers(vm, expected_triggers, 'first post-upgrade start')
    _, stamp = vm.flows_receipt()
    if stamp == b'image':
        raise RuntimeError('upgrade left the firmware flows active')
    zeros = zero_live_flows(vm, stamp)
    vm.stop(cut=True)
    vm.verify_cut_disk('zeroed deployed flows before recovery', zeros,
                       inspect=lambda guest: assert_migrated_triggers(guest, expected_triggers, 'disk before recovery'))
    vm.start()
    wait_for_schema_init(vm)
    wait_for_api(vm)
    if vm.flows_receipt()[1] != stamp:
        raise RuntimeError('recovery left the candidate payload')
    checked(vm, """set -e
logread | grep -F 'restored flows.json (zeroed)' | grep -Fq '/flows.pristine.json'
node - <<'JS'
const fs = require('fs');
const path = require('path');
const live = fs.realpathSync('/srv/node-red/flows.json');
const pristine = path.join(path.dirname(live), 'flows.pristine.json');
const boot = file => JSON.parse(fs.readFileSync(file, 'utf8')).find(node => node.id === 'sync-init-fn')?.func;
if (!boot(live) || boot(live) !== boot(pristine) || boot(live) === boot('/usr/share/flows.json')) process.exit(1);
JS""")
    assert_migrated_triggers(vm, expected_triggers, 'after pristine recovery')
    if sql(vm, READ) != before or sql(vm, 'PRAGMA integrity_check;') != 'ok':
        raise RuntimeError('fixture changed during flow recovery on the older image')


def verify_missing_pristine_hold(vm):
    wait_for_schema_init(vm)
    wait_for_api(vm)
    prior = vm.flows_receipt()
    checked(vm, """set -e
active=$(readlink -f /srv/node-red/payloads/active)
test -s "$active/flows.pristine.json"
test -s "$active/flows-seed.json"
/etc/init.d/node-red stop
rm "$active/flows.pristine.json"
sync""")

    def missing_on_disk(guest):
        checked(guest, """set -e
active=$(readlink -f /srv/node-red/payloads/active)
test ! -e "$active/flows.pristine.json"
test -s "$active/flows-seed.json"
test -s "$active/compatibility.json"
test ! -e /srv/node-red/DEPLOY-HELD""")

    # A working farm stays online when only its recovery source is missing.
    vm.stop(cut=True)
    vm.verify_cut_disk('missing pristine copy with healthy live flows', prior, inspect=missing_on_disk)
    vm.start()
    wait_for_schema_init(vm)
    wait_for_api(vm)
    checked(vm, """set -e
logread | grep -F 'WARN: Pristine flow recovery unavailable' | grep -Fq 'pristine flows file or its seal is missing'
test ! -e /srv/node-red/DEPLOY-HELD
node - <<'JS'
const fs = require('fs');
const root = '/srv/node-red';
const state = JSON.parse(fs.readFileSync(root + '/payload-state.json', 'utf8'));
const stamp = require('path').basename(fs.realpathSync(root + '/payloads/active'));
if (state.state === 'held' || state.active !== stamp ||
    !state.flow_recovery_warning?.includes('pristine flows file or its seal is missing')) process.exit(1);
JS""")
    if vm.flows_receipt() != prior:
        raise RuntimeError('warning boot changed healthy live flows')

    zeros = zero_live_flows(vm, prior[1])
    vm.stop(cut=True)
    vm.verify_cut_disk('missing pristine copy with zeroed live flows', zeros, inspect=missing_on_disk)
    vm.start()
    # Only the call's first line moves: the guest script keeps its bytes.
    with timed(vm, 'held boot marker', 300):
        checked(vm, rf"""set -e
for i in $(seq 1 100); do
    if logread | grep -F 'HELD: Node-RED stopped.' | grep -Fq '{HOLD_INSTRUCTION}'; then
        break
    fi
    sleep 2
done
logread | grep -F 'HELD: Node-RED stopped.' | grep -Fq 'pristine flows file or its seal is missing'
grep -Fq '{HOLD_INSTRUCTION}' /srv/node-red/DEPLOY-HELD
node - <<'JS'
const fs = require('fs');
const path = require('path');
const root = '{FLOW_ROOT}';
const state = JSON.parse(fs.readFileSync(path.join(root, 'payload-state.json'), 'utf8'));
const note = fs.readFileSync(path.join(root, 'DEPLOY-HELD'), 'utf8').trim();
const stamp = path.basename(fs.realpathSync(path.join(root, 'payloads/active')));
if (state.state !== 'held' || state.active !== stamp || state.writer !== 'flow-recovery' ||
    state.reason !== note || !note.includes('pristine flows file or its seal is missing') ||
    !note.includes('{HOLD_INSTRUCTION}')) process.exit(1);
const live = fs.readdirSync('/proc').filter(pid => /^\d+$/.test(pid)).some(pid => {{
    try {{
        return fs.readFileSync('/proc/' + pid + '/cmdline', 'utf8').split(String.fromCharCode(0))
            .includes('/usr/lib/node/node-red/red.js');
    }} catch (error) {{
        if (error.code !== 'ENOENT' && error.code !== 'ESRCH') throw error;
        return false;
    }}
}});
if (live) process.exit(1);
JS
code=$(curl -s --max-time 2 -o /dev/null -w '%{{http_code}}' http://127.0.0.1:1880/api/me || true)
[ "$code" = 000 ]""", 300)
    if vm.flows_receipt() != zeros:
        raise RuntimeError('held boot changed the rejected live flows')
    hold = checked(vm, 'cat /srv/node-red/DEPLOY-HELD')
    (vm.receipts/'deploy-held.log').write_text(hold + '\n')


def boot_files_receipt(vm):
    output = checked(vm, "node - " + ' '.join(BOOT_FILES) + """ <<'JS'
const fs = require('node:fs');
const crypto = require('node:crypto');
for (const filename of process.argv.slice(2)) {
    const entry = fs.lstatSync(filename, { throwIfNoEntry: false });
    if (!entry) {
        console.log(filename + ' absent');
        continue;
    }
    if (!entry.isFile()) throw new Error('expected a regular boot file: ' + filename);
    const digest = crypto.createHash('sha256').update(fs.readFileSync(filename)).digest('hex');
    console.log(filename + ' ' + digest + ' ' + (entry.mode & 0o777).toString(8));
}
JS""")
    result = {}
    for line in output.splitlines():
        filename, *info = line.split()
        if info != ['absent'] and (len(info) != 2 or not re.fullmatch(r'[0-9a-f]{64}', info[0])):
            raise RuntimeError('could not read boot entry point digests')
        result[filename] = tuple(info)
    if set(result) != set(BOOT_FILES):
        raise RuntimeError('incomplete boot entry point receipt')
    return result


def verify_boot_files(vm, old, new, interrupted):
    observed = boot_files_receipt(vm)
    for filename, state in observed.items():
        acceptable = (old[filename],) if filename == interrupted or filename not in new else (old[filename], new[filename])
        if state not in acceptable:
            raise RuntimeError(f'{filename}: cut left bytes or mode outside the complete old/new versions')
    with (vm.receipts/'boot-file-receipts.jsonl').open('a') as log:
        print(json.dumps({'phase': 'disk before startup', 'interrupted': interrupted,
                          'previous': old, 'candidate': new, 'files': observed}), file=log)


def transfer_cut_command(live, url, digest, size, token, boot_id):
    settings = {
        'LIVE': live, 'URL': url, 'DIGEST': digest, 'BYTES': size, 'TOKEN': token, 'BOOT': boot_id,
        'HIT': '/tmp/flows-cut-bin/hit',
    }
    exports = '\n'.join(f'export OSI_TEST_{key}={shlex.quote(str(value))}' for key, value in settings.items())
    return f"""set -e
{exports}
test "$(cat /proc/sys/kernel/random/boot_id)" = "$OSI_TEST_BOOT"
mkdir -m 700 /tmp/flows-cut-bin
cat >/tmp/flows-cut-bin/curl <<'PARTIAL_CURL'
{PARTIAL_CURL}PARTIAL_CURL
chmod 755 /tmp/flows-cut-bin/curl
export PATH="/tmp/flows-cut-bin:$PATH"
trap 'printf "\\nflows-cut: installer completed %s\\n" "$OSI_TEST_TOKEN" >/dev/console' EXIT
{CANDIDATE_INSTALL}"""


def bootstrap_selection(vm, selector):
    # Run the release's eligibility predicate without running bootstrap.
    return checked(vm, f"""set -e
BOOTSTRAP_UPDATED=/srv/node-red/chirpstack-bootstrap.js
BOOTSTRAP_ROM=/usr/share/node-red/chirpstack-bootstrap.js
{selector}
if updated_bootstrap_verified; then
    sha256sum "$BOOTSTRAP_UPDATED"
else
    sha256sum "$BOOTSTRAP_ROM"
fi""")


def bootstrap_selector(release):
    bootstrap_init = BOOT_FILES['/etc/init.d/osi-bootstrap'][0]
    predicate = re.search(r'^updated_bootstrap_verified\(\) \{\n.*?^\}', (release/bootstrap_init).read_text(),
                          re.MULTILINE | re.DOTALL)
    if not predicate:
        raise RuntimeError('release is missing the bootstrap publication predicate')
    return predicate[0]


def check_transfer_cut(vm, release, transfer, before, credentials):
    from radio_suite import _api

    interrupted = TRANSFER_TARGETS[transfer]
    checked(vm, 'sync')
    old_flows = vm.flows_receipt()
    old_boot_files = boot_files_receipt(vm)
    candidate_boot_files = {
        filename: (hashlib.sha256((release/source).read_bytes()).hexdigest(), mode)
        for filename, (source, mode) in BOOT_FILES.items() if source is not None
    }
    selector = None
    if transfer == 'bootstrap':
        selector = bootstrap_selector(release)
        old_selection = bootstrap_selection(vm, selector)
    asset = BOOT_FILES[interrupted][0]
    prefix = (release/asset).read_bytes()[:64]
    if not prefix or (release/asset).stat().st_size <= len(prefix):
        raise RuntimeError(f'release asset cannot supply a partial {transfer} stage')
    url = f'http://127.0.0.1:{OFFLINE_DEPLOY_PORT}/{asset}'
    token = secrets.token_hex(16)
    boot_id = checked(vm, 'cat /proc/sys/kernel/random/boot_id')
    if not re.fullmatch(r'[0-9a-f-]{36}', boot_id):
        raise RuntimeError('missing transfer setup boot ID')
    command = transfer_cut_command(interrupted, url, candidate_boot_files[interrupted][0], len(prefix), token, boot_id)
    code, receipt = vm.command(command, 2400, until=PARTIAL_DOWNLOAD)
    if code is not None:
        raise RuntimeError(f'offline installer exited {code} before the {transfer} transfer cut')
    seen_token, seen_boot, pid, stage, seen_url = (field.decode() for field in receipt)
    if ((seen_token, seen_boot, seen_url) != (token, boot_id, url)
            or not re.fullmatch(re.escape(interrupted) + r'\.osi-stage\.[A-Za-z0-9]{6}', stage)):
        raise RuntimeError('cut reached the wrong boot-file transfer')
    vm.stop(cut=True)
    vm.require_qemu_exit(-9)
    serial = (vm.receipts/f'qemu-{vm.boots}.serial').read_bytes()
    if (re.findall(PARTIAL_DOWNLOAD, serial) != [receipt]
            or f'flows-cut: installer completed {token}'.encode() in serial):
        raise RuntimeError('transfer cut requires one blocked invocation before installer completion')
    vm.note(f'{transfer}: kernel_boot={boot_id} token={token} curl_pid={pid} url={url} stage={stage} exit=-9',
            name='transfer-cut.log')

    def inspect(guest):
        verify_boot_files(guest, old_boot_files, candidate_boot_files, interrupted)
        actual = checked(guest, f'test -f {stage} && test ! -L {stage} && sha256sum {stage} && wc -c < {stage}')
        fields = actual.split()
        if fields != [hashlib.sha256(prefix).hexdigest(), stage, str(len(prefix))]:
            raise RuntimeError('cut did not leave the expected nonempty partial stage')
        guest.note(f'{transfer}: persisted partial stage {len(prefix)} bytes sha256={fields[0]}',
                   name='transfer-cut.log')
        if selector is not None:
            selection = bootstrap_selection(guest, selector)
            if selection != old_selection:
                raise RuntimeError('the interrupted bootstrap changed the eligible script')
            guest.note(f'eligible bootstrap: {selection}', name='transfer-cut.log')

    vm.verify_cut_disk(f'partial {transfer} transfer', old_flows, inspect=inspect)
    vm.start()
    wait_for_login(vm)
    checked(vm, 'ip addr add 192.0.2.15/24 dev br-lan 2>/dev/null || ip addr add 192.0.2.15/24 dev eth0')
    if not _api(vm, 'POST', '/auth/login', credentials).get('token'):
        raise RuntimeError('fixture login failed after transfer cut')
    if (sql(vm, READ) != before or vm.flows_receipt() != old_flows
            or sql(vm, 'PRAGMA integrity_check;') != 'ok'):
        raise RuntimeError('retained payload or fixture changed after the transfer cut')
