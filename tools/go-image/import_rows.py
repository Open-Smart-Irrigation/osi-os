"""The rows of the proof matrix (design section 12) that gate 4 runs, and the five power cuts.

A row is a function of a bench (gate4_card_import.py): it makes its cards, boots them and judges them. The same code
runs against the emulator and against the stand-in gateway, where every row is also run with a behaviour switched wrong.
"""
from concurrent.futures import ThreadPoolExecutor
from contextlib import closing
import json
import re
import shlex
import sqlite3
import time

import gate6_interrupted_command as gate6
import gatelib
from gatelib import CHIRPSTACK_DB, DB, NotJudged, ask, must, sql
from gate2_fresh_boot import login
import import_card
import import_cases as cases
import import_contract as contract
from import_contract import (CHECK_OK, CHECKED, CONFIRMED_STATE, HELD, HELD_STATE, INVALID, NONE, READY, STAGE_A_OK,
                             STARTED)
import import_farm as farm
import import_guest as guest
from import_guest import refused

ADMIN, VIEWER = 'gate-admin', 'gate-viewer'
LOG = '/data/log/osi-system.log'
IMPORTED = (CHECK_OK, STAGE_A_OK, HELD)
WIFI_KEY = 'gate4-wifi-key-0123456789'
WIFI = (f'wifi.role=access_point\nwifi.ssid=osi-gate\nwifi.encryption=psk2\nwifi.key={WIFI_KEY}\nwifi.proto=static\n'
        'wifi.address=192.168.0.1\nwifi.prefix=24\nwifi.dhcp_server=off\n')
WIRELESS = """config wifi-device 'radio0'
\toption type 'mac80211'
\toption band '2g'

config wifi-iface 'default_radio0'
\toption device 'radio0'
\toption network 'lan'
\toption mode 'ap'
"""
ROWS = {}


def row(name):
    def register(function):
        ROWS[name] = function
        return function
    return register


# ---------------------------------------------------------------- steps the rows share

def boot(b, vm, name, expected, state, allowed=()):
    looked = guest.settle(vm, expected)
    guest.judge_boot(b.gate, name, looked, expected, state, allowed)
    if looked is None:
        raise NotJudged(f'{name}: no readable state')
    guest.sampler_works(b.gate, vm, name)
    return looked


def again(b, vm, cut=False):
    """The next boot of the same card, after a clean restart or a power cut."""
    if cut:
        vm.stop(cut=True)
        vm.start()
    else:
        gatelib.reboot(vm)
    guest.sample(vm)


def signed_in(b, vm, name=ADMIN):
    if not gatelib.wait_api(vm):
        raise NotJudged('the dashboard server does not answer')
    if not login(vm, b.people[name][0], name):
        raise NotJudged(f'{name} cannot log in')


def held(b, vm, name):
    looked = boot(b, vm, name, IMPORTED, HELD_STATE, allowed=('chirpstack-concentratord-sx1302',))
    if looked.state != HELD_STATE:
        raise NotJudged(f'{name}: the gateway is not held')
    return looked


def confirm(b, vm, name, clock=True, outside=None):
    """The whole confirmation by the admin up to the boot after it."""
    signed_in(b, vm)
    if clock:
        guest.synchronize(vm)
    status, body = guest.confirmation(vm)
    if status != 200 or not body.get('digest'):
        raise NotJudged(f'{name}: the list to confirm is not readable: HTTP {status}')
    if outside:
        outside.keep()
    status, reason = guest.confirm(vm, body['digest'])
    if not b.gate.check(f'{name}: the confirmation is accepted', status == 200, f'HTTP {status} {reason or ""}'):
        raise NotJudged(f'{name}: not confirmed')
    gatelib.restarted(vm)
    guest.sample(vm)
    looked = boot(b, vm, f'{name}, confirmed', (), CONFIRMED_STATE)
    said = must(vm, 'confirmed line', f"grep -c 'OSI_IMPORT CONFIRMED' {LOG} || true")
    b.gate.check(f'{name}: the log says CONFIRMED once', said == '1', said)
    # The refusals before it are judged by the absence of this file.
    b.gate.check(f'{name}: the record is on the card', looked.values['confirmed'] == '1')
    return looked


def radio_seen(b, vm, name):
    """After a judgement that the radio was silent: on the released gateway the same listener gets a frame."""
    air = guest.Air(vm)
    radio_ready(b, vm)
    guest.publish(vm, b.chip)
    frames = air.listen(b.AIR_SECONDS)
    b.gate.check(f'{name}: the listener gets a frame that is sent', guest.PROBE_FRAME in frames, f'{len(frames)} frame(s)')


def record(vm):
    """confirmed.json, {} when it is missing or unreadable."""
    return guest.json_body(must(vm, 'confirmation record', 'cat /data/osi-import/confirmed.json 2>/dev/null || true'))


def write_sql(vm, label, text, db=DB):
    must(vm, label, f"sqlite3 -batch -bail -cmd '.timeout 20000' {db} {shlex.quote(text)}")


def queue_frame(vm, eui, number, port=2, data='4105'):
    write_sql(vm, 'queue a frame', 'INSERT INTO device_queue_item(id,dev_eui,created_at,f_port,confirmed,data,is_pending) '
              f"VALUES('{farm.uid(300 + number)}',x'{eui}',datetime('now'),{port},0,x'{data}',0)", CHIRPSTACK_DB)


OTHER_UUID = cases.in_farm(f"UPDATE installation_identity SET installation_uuid='{farm.OTHER_INSTALLATION}';"
                           f"UPDATE sync_link_state SET installation_uuid='{farm.OTHER_INSTALLATION}'")
CONFLICT = cases.in_chirpstack('CREATE TABLE device_profile_vendor(id text not null primary key)')


# ---------------------------------------------------------------- 12.2 copy, host and first boot

@row('1')
def used_card(b):
    """A used 0.9 card with an open log, consolidated and imported with all its rows."""
    for name, source in b.sources():
        before = source.digest()
        if 'no-wal' in b.breaks:            # a control: a copy that forgets the log
            (source.upper/(farm.FARM + '-wal')).unlink()
        folder = farm.consolidate(source.upper, b.scratch/f'consolidated-{name}')
        b.gate.check(f'{name}: reading the old card does not change it', source.digest() == before)
        lacks = farm.wrong_catalogue(folder/farm.CHIRPSTACK)
        if lacks:
            raise NotJudged(f'{name}: the old card lacks its profile catalogue: {lacks}')
        wrong = [db for db in (farm.FARM, farm.CHIRPSTACK) if farm.digests(source.working_copy()/db) != farm.digests(folder/db)]
        b.gate.check(f'{name}: every row of the old card is in the copy', not wrong, ', '.join(wrong))
        written = copied_by_tool(b, name, source, folder) if b.host else None
        root = b.root(f'used-{name}', source=folder, people=False)
        rows = json.loads((root/farm.MANIFEST).read_text())['rowCounts']
        if written and not b.stand_in:
            for tail in ('', '.checked', '.started'):       # the card of the real tool is the one that boots
                (root/(farm.MANIFEST + tail)).unlink(missing_ok=True)
        with b.guest(f'used-{name}', root, **({} if b.stand_in else {'written': written})) as vm:
            held(b, vm, name)
            for part, db in (('farm', DB), ('chirpstack', CHIRPSTACK_DB)):
                now = dict(line.split('=') for line in sql(vm, f'{part} rows', ';'.join(
                    f"SELECT '{t}='||count(*) FROM \"{t}\"" for t in rows[part]), db).splitlines())
                # 4.20.2 adds its own migrations and one key; samples and the like may be added by a running gateway.
                less = [t for t, n in rows[part].items() if int(now.get(t, -1)) < n]
                b.gate.check(f'{name}: no row of the {part} database is missing after the import', not less, ', '.join(less))
            last = sql(vm, 'last row', f"SELECT count(*) FROM device_data WHERE recorded_at='{b.LAST_ROW}'")
            b.gate.check(f'{name}: the row from the open log is there', last == '1', last)


def copied_by_tool(b, name, source, folder):
    """The same old card through scripts/card-import: a whole run on card files. The card it wrote, or None."""
    slug = name.replace(' ', '-')            # the tool takes no path with a space
    old = b.old_card(name, source)
    if old is None:
        b.gate.cannot_judge(f'{name}: the host tool', 'this host cannot mount the file system of the old card')
        return None
    card, before = b.scratch/f'by-tool-{slug}.img', gatelib.sha256(old)
    status, said, report = b.host.write(old, b.raw_image(), card, b.scratch/f'tool-{slug}')
    done = b.gate.check(f'{name}: the host tool writes a card', (status, said) == (0, ''), f'{status} {said} {report[-300:]}')
    b.gate.check(f'{name}: the host tool does not change the old card', gatelib.sha256(old) == before)
    if not done:
        return None
    upper, foreign = import_card.copy_out(card, b.scratch/f'by-tool-{slug}')
    b.gate.check(f'{name}: everything on the card of the host tool belongs to root', not foreign, foreign[:4])
    wrong = [db for db in (farm.FARM, farm.CHIRPSTACK) if farm.digests(upper/db) != farm.digests(folder/db)]
    b.gate.check(f'{name}: the host tool copied every row', not wrong, ', '.join(wrong))
    with closing(sqlite3.connect(upper/farm.FARM)) as db:
        last, = db.execute('SELECT count(*) FROM device_data WHERE recorded_at=?', (b.LAST_ROW,)).fetchone()
    b.gate.check(f'{name}: the host tool copied the row from the open log', last == 1, last)
    rows = json.loads((upper/farm.MANIFEST).read_text())['rowCounts']
    b.gate.check(f'{name}: the row counts in its manifest are true',
                 all(rows[k] == farm.counts(upper/db) for k, db in (('farm', farm.FARM), ('chirpstack', farm.CHIRPSTACK))))
    return card


def small_dump(key=b'osi-gate', value=b'kept'):
    """A Redis dump with one key and no check sum (zero turns it off)."""
    return (b'REDIS0009\xfe\x00\x00' + bytes([len(key)]) + key + bytes([len(value)]) + value + b'\xff' + bytes(8))


@row('3')
def redis_dump(b):
    """With and without dump.rdb; both import and both work by radio after the confirmation."""
    for name, dump in (('with dump.rdb', True), ('without dump.rdb', False)):
        change = cases.put('srv/redis/dump.rdb', small_dump()) if dump else None
        with b.guest(name, b.root(name, change)) as vm:
            held(b, vm, name)
            kept = must(vm, 'redis', 'redis-cli get osi-gate')
            b.gate.check(f'{name}: Redis has what the dump had', (kept.strip('"') == 'kept') == dump, kept)
            confirm(b, vm, name)
            exchange(b, vm, name)


@row('4')
def changed_copy(b):
    """One change at a time. Every case through the program, one case per code through a whole boot."""
    outcomes = b.run_cases([c for c in cases.table() if cases.CHECK in c.programs])
    wrong = [f'{o.case.name}: {o.seen}' for o in outcomes if not o.good]
    b.gate.check(f'check-copy gives the agreed code in all {len(outcomes)} cases', not wrong and outcomes, '; '.join(wrong[:5]))
    seen = set()
    for case in cases.table():
        if case.row == 4 and case.code not in seen and case.code != 'hold_state_invalid':
            seen.add(case.code)
            refuse_early(b, case)


def refuse_early(b, case):
    name = f'{case.name} ({case.code})'
    root = b.root(case.code, case.change, sealed=case.sealed)
    with b.guest(case.code, root) as vm:
        looked = boot(b, vm, name, (refused(case.code),), READY)
        guest.judge_untouched(b.gate, name, looked, root)
        kept = [k for k in ('old_copy', 'settings', 'import_hold', 'recovery_hold') if looked.values[k] != '1']
        b.gate.check(f'{name}: the import files are still there', not kept, ', '.join(kept))
        b.gate.check(f'{name}: the log line comes from the first check, through the kernel',
                     [line.program for line in looked.lines] in (['kernel'], ['osi-import']),
                     ', '.join(line.program for line in looked.lines))


@row('7')
def unsupported(b):
    """Class C, tenants, ids, LoraCloud, release, network and regions; the stock EU868 card passes."""
    table = [c for c in cases.table() if c.row in (1, 7)]
    outcomes = b.run_cases(table)
    wrong = [f'{o.program} {o.case.name}: {o.seen}' for o in outcomes if not o.good]
    b.gate.check(f'every one of {len(outcomes)} checks gives the agreed code', not wrong and outcomes, '; '.join(wrong[:5]))
    unseen = [o.case.name for o in outcomes if o.control is not None and o.control == o.case.code]
    if any(o.control is not None for o in outcomes):
        b.gate.check('control: without its check no case gives its code', not unseen, '; '.join(unseen[:5]))
    asked = sum(cases.HOST in c.programs for c in table)
    if not any(o.program == cases.HOST for o in outcomes):
        b.gate.cannot_judge(f'{asked} checks of the host tool', 'scripts/card-import/ is not there')


@row('8')
def same_overlay(b):
    """A written overlay against one the gateway made itself; no space; a source that is not READY."""
    if b.host:
        refused_by_tool(b)
    else:
        for name, code, attempt in import_card.host_faults(b.image, b.root('host faults'), b.scratch, 'blind' in b.breaks):
            b.gate.check(f'{name}: {code}', attempt == code, attempt)
    pairs = b.overlays()
    if not pairs:
        b.gate.cannot_judge('overlay against a normally booted card', 'needs the emulator or a booted card')
    for name, written, booted in pairs:
        different = import_card.compare_overlays(written, booted)
        b.gate.check(f'{name}: the overlay is like that of a normally booted card', not different, '; '.join(different))


def refused_by_tool(b):
    """Whole runs of scripts/card-import that must stop: before the new card is touched, or before it can start."""
    root = b.root_09('host faults')
    old = {}
    for kind, options in (('good', {}), ('not ready', {'ready': '1'}), ('no overlay', {'overlay': False})):
        old[kind] = import_card.write_card(b.old_image, root, b.scratch/f'old-{kind.replace(" ", "-")}.img', word=False,
                                           size=import_card.GIB, **options)
    small = 5 * import_card.GIB // 2 - (import_card.GIB >> 3)
    runs = (('a good card', 'good', 'OK', '-', {}),
            ('data too large for the card', 'good', 'space_insufficient', '-', {'size': small}),
            ('an overlay that is not READY', 'not ready', 'source_dirty', '-', {}),
            ('a card without an overlay', 'no overlay', 'filesystem_unsupported', '-', {}),
            ('the old card changes during the import', 'good', 'source_changed', 'check_ext4:change-source', {}),
            ('the new card loses a file', 'good', 'file_mismatch', 'attach_ro:damage-card', {}),
            *([('an image nobody approved', 'good', 'source_release_mismatch', 'as shipped', {})] if b.approved else []))

    def one(job):
        number, (name, kind, code, step, options) = job
        source = b.scratch/f'old-{number}.img'          # its own copy, because one run changes it
        import_card.run('cp', '--sparse=always', old[kind], source)
        card = b.scratch/f'new-{number}.img'
        tool = b.host.as_shipped() if step == 'as shipped' else b.host
        step = '-' if step == 'as shipped' else step
        if 'blind' in b.breaks and code != 'OK' and step == '-':
            step = f'blind:{code}'
        status, said, report = tool.write(source, b.raw_image(), card, b.scratch/f'tool-{number}', step=step, **options)
        state = 'starts' if import_card.starts(card) else 'does not start'
        with card.open('rb') as f:
            untouched = f.read(1 << 20).startswith(b'previous content')
        import_card.remove(source)
        import_card.remove(b.scratch/f'tool-{number}-old.img')
        import_card.remove(card)
        # The tool passes a code of check-copy on, so its one line may carry either kind.
        origin = contract.HOST if code == 'OK' or contract.HOST in contract.CODES[code] else contract.CHECK
        return name, code, step, contract.command(status, said or 'OSI_IMPORT CHECK_COPY OK\n', origin), state, untouched, report
    b.raw_image()
    with ThreadPoolExecutor(3) as pool:
        for name, code, step, seen, state, untouched, report in pool.map(one, enumerate(runs)):
            b.gate.check(f'host tool, {name}: {code}', seen == code, f'{seen} {report[-200:] if seen != code else ""}')
            b.gate.check(f'host tool, {name}: the new card ' + ('starts' if code == 'OK' else 'does not start'),
                         state == ('starts' if code == 'OK' else 'does not start'), state)
            if code == 'OK':
                b.gate.check(f'host tool, control: {name} does change the new card', not untouched)
            elif ':' not in step.removeprefix('blind:'):
                b.gate.check(f'host tool, {name}: the new card was not touched', untouched)


@row('9')
def lost_overlay(b):
    """The overlay of an imported card is missing or erased. Only osi.import=1 still tells that it was one."""
    for name, options in (('missing overlay', dict(overlay=False)), ('erased overlay', dict(empty=True))):
        with b.guest(name, b.root(name), first=True, **options) as vm:
            looked = boot(b, vm, name, (refused('hold_state_invalid'),), INVALID)
            fresh = [k for k in ('fresh', 'stamp', 'key') if looked.values[k] == '1']
            b.gate.check(f'{name}: no fresh installation begins', not fresh, ', '.join(fresh))
    name = 'control: the same without the mark'
    with b.guest(name, b.root(name), first=True, overlay=False, word=False) as vm:
        looked = guest.settle(vm, ())
        b.gate.check(f'{name}: a fresh installation begins', bool(looked) and looked.values['fresh'] == '1'
                     and looked.state == NONE, looked and looked.state)


@row('10')
def wrong_board(b):
    """Board and radio in stage A. The chip's own EUI counts, not the copied one."""
    def sx1301(root):
        cases.uci('chirpstack-concentratord', 'global', 'chipset', 'sx1301')(root)
        cases.uci('chirpstack-concentratord', 'sx1301', 'gateway_id', farm.GATEWAY)(root)
    radio = ('chirpstack-concentratord-sx1302',)
    for name, options, change, code, state in (
            ('another board', dict(mac_suffix='ABCDEF'), None, 'board_mismatch', CHECKED),
            ('another SX1302 with the copied gateway_id', dict(gateway=farm.GATEWAY), None, 'eui_mismatch', STARTED)):
        with b.guest(name, b.root(name, change, **options)) as vm:
            looked = boot(b, vm, name, (CHECK_OK, refused(code)), state, radio if state == STARTED else ())
            b.gate.check(f'{name}: ChirpStack never ran', 'chirpstack' not in looked.seen | looked.running)
    for name, change in (('SX1301 with another saved EUI', cases.uci('chirpstack-concentratord', 'sx1301', 'gateway_id',
                                                                      '0016C001F1000002')),
                         ('SX1301 with a provisional EUI', cases.uci('osi-server', 'osi_server', 'device_eui_confidence',
                                                                     'provisional'))):
        with b.guest(name, b.root(name, cases.both(sx1301, change), gateway=farm.GATEWAY)) as vm:
            looked = guest.settle(vm, (refused('eui_mismatch'),))
            said = guest.lines_of(looked) if looked else ['unreadable']
            # The saved values are visible to check-copy; if it lets them pass, stage A has to refuse.
            b.gate.check(f'{name}: refused', said in ([refused('eui_mismatch')], [CHECK_OK, refused('eui_mismatch')]), said)
            b.gate.check(f'{name}: no concentratord ran', looked and not {'chirpstack-concentratord-sx1301',
                         'chirpstack-concentratord-sx1302'} & (looked.seen | looked.running))
            guest.sampler_works(b.gate, vm, name)
    name = 'a correct SX1301'
    with b.guest(name, b.root(name, sx1301, gateway=farm.GATEWAY)) as vm:
        looked = boot(b, vm, name, IMPORTED, HELD_STATE)
        b.gate.check(f'{name}: passes without a concentratord start',
                     not any(p.startswith('chirpstack-concentratord-') for p in looked.seen | looked.running))


FAILING_CLI = """#!/bin/sh
# gate 4: ChirpStack as shipped, but its command that makes an API key fails
case "$*" in *create-api-key*) echo 'gate 4: no key' >&2; exit 1 ;; esac
exec /rom/usr/bin/chirpstack "$@"
"""


@row('11')
def failed_migration(b):
    """ChirpStack answers although its migration failed or its rows changed; and every cause of 10.3."""
    lora = cases.in_chirpstack("INSERT INTO application_integration VALUES('{}','LoraCloud','2026-12-01 08:00:00',"
                               "'2026-12-01 08:00:00','{{}}')".format(farm.IDS['chirpstack_app_sensors']))
    http = ("INSERT INTO application_integration VALUES('{}','Http','2026-12-01 08:00:00','2026-12-01 08:00:00','{{}}')"
            .format(farm.IDS['chirpstack_app_sensors']))
    old_only = cases.sql(farm.OLD_CHIRPSTACK, http)
    tenants = next(c for c in cases.table() if c.name == 'two tenants').change
    both = lambda change: cases.both(change, copy_old)       # noqa: E731  the same change in the unmigrated copy
    for name, change, code in (
            ('a conflicting device_profile_vendor table', CONFLICT, 'migration_failed'),
            ('an extra device row', cases.new_valve('kiwi', 'A840410000000009'), 'migration_failed'),
            ('a changed device_profile value', cases.in_chirpstack(
                f"UPDATE device_profile SET uplink_interval=60 WHERE id='{farm.IDS['chirpstack_profile_kiwi']}'"),
             'migration_failed'),
            ('a lost application_integration row', old_only, 'migration_failed'),
            ('two tenants', both(tenants), 'tenant_mismatch'),
            ('a LoraCloud row nobody acknowledged', both(lora), 'loracloud_unacknowledged'),
            ('an id that differs between the two stores', cases.uci(
                'osi-server', 'osi_server', 'chirpstack_profile_sdi12', farm.uid(99)), 'ids_missing'),
            ('no new API key', cases.put('usr/bin/chirpstack', FAILING_CLI, 0o755), 'key_change_failed')):
        root = b.root(name, change)
        with b.guest(name, root) as vm:
            looked = boot(b, vm, name, (CHECK_OK, refused(code)), STARTED, ('chirpstack-concentratord-sx1302', 'chirpstack'))
            b.gate.check(f'{name}: both holds stand', looked.card.import_hold and looked.card.recovery_hold)
            if code == 'migration_failed':
                b.gate.check(f'{name}: ChirpStack did run', 'chirpstack' in looked.seen)
            b.gate.check(f'{name}: the key file is the old one', looked.values['sum.env'] == gatelib.sha256(root/farm.ENV))
            keys = sql(vm, 'api keys', 'SELECT count(*) FROM api_key', CHIRPSTACK_DB)
            b.gate.check(f'{name}: no API key was issued', keys == '0', keys)
    for name, change in (('watched: a conflicting device_profile_vendor table', CONFLICT),
                         ('watched: an extra device row', cases.new_valve('kiwi', 'A840410000000009')),
                         ('control: watched: the intact database', None)):
        with b.guest(name, b.root(name, watched(change))) as vm:
            guest.settle(vm, (CHECK_OK, refused('migration_failed')) if change else IMPORTED)
            answered, called = must(vm, 'what was asked of ChirpStack', "for w in answered create-api-key; do "
                                    "grep -c \"^$w\\$\" /tmp/osi-gate-calls || true; done").split()
            b.gate.fact(f'{name}: the API answered; calls that issue a key', [answered, called])
            if change and answered == '0':
                b.gate.cannot_judge(f'{name}: behind an API that answers', 'ChirpStack ended before its API answered')
            b.gate.check(f'{name}: ' + ('no key is asked for' if change else 'the key is asked for'),
                         called == '0' if change else called == '1', called)
    b.gate.deviation('row 11: in the runs named "watched" chirpstack is started by a script that records its calls')
    name = 'the key change in another state'
    with b.guest(name, b.root(name)) as vm:
        before = guest.lasting(vm, held(b, vm, name))
        code, out = ask(vm, 'key change again', 'osi-edge provision import-key-only', 300)
        b.gate.check(f'{name}: refused with hold_state_invalid', (code, out) == (1, 'OSI_IMPORT REFUSED hold_state_invalid'),
                     f'{code} {out[:100]}')
        guest.judge_same(b.gate, name, before, guest.lasting(vm, guest.look(vm)))


def copy_old(root):
    farm.write(root/farm.OLD_CHIRPSTACK, (root/farm.CHIRPSTACK).read_bytes())


WATCHED = """#!/bin/sh
# gate 4: chirpstack as shipped; every subcommand is written down, and whether its API answers
for w; do case "$w" in create-api-key|import-*) echo "$w" >>/tmp/osi-gate-calls ;; esac; done
case "$*" in *create-api-key*|*import-*) exec /rom/usr/bin/chirpstack "$@" ;; esac
( i=0; while [ $i -lt 600 ]; do curl -s -m 2 -o /dev/null http://localhost:8080 && { echo answered >>/tmp/osi-gate-calls; break; }
  i=$((i+1)); sleep 1; done ) </dev/null >/dev/null 2>&1 &
exec /rom/usr/bin/chirpstack "$@"
"""


def watched(change):
    script = cases.put('usr/bin/chirpstack', WATCHED, 0o755)
    return cases.both(change, script) if change else script


FARM_SETTINGS = ("uci show osi-server | grep -v 'firmware_version=' | sort")


@row('12')
def whole_way(b):
    """First boot, second boot, confirmation and the boot after it, with nobody typing a command."""
    name = 'import'
    custom = cases.uci('osi-server', 'osi_server', 'weather_provider_default', 'gate_value')
    root = b.root(name, custom)
    with b.guest(name, root) as vm:
        looked = held(b, vm, name)
        value = looked.values
        b.gate.check('the API secret was made and is not empty', value['secret'] == '1')
        b.gate.check('the old copy and the settings are gone', value['old_copy'] == value['settings'] == '0')
        b.gate.check('osi-bootstrap is enabled without a record of a fresh installation',
                     value['bootstrap_link'] == '1' and value['fresh'] == '0')
        b.gate.check('the profile importer did not run', guest.IMPORTER not in looked.seen | looked.running)
        b.gate.check('the 13 ids are in place and the key is a new one',
                     value['ids'] == '13' and value['sum.env'] != gatelib.sha256(root/farm.ENV), value['ids'])
        want = sorted(f"osi-server.cloud.{k}='{v}'" for _, section, options in farm.read_uci(root/'etc/config/osi-server')
                      for k, v in options.items() if v and k != 'firmware_version')
        now = must(vm, 'farm settings', FARM_SETTINGS).splitlines()
        lost = [line.split('=')[0] for line in want if line not in now]
        b.gate.check('the settings of the farm were not reset', not lost, ', '.join(lost))
        before = guest.lasting(vm, looked)
        again(b, vm)
        guest.judge_same(b.gate, 'second boot', before, guest.lasting(vm, boot(b, vm, 'second boot', (HELD,), HELD_STATE)))
        after = confirm(b, vm, name)
        guest.judge_same(b.gate, 'after the confirmation', before, guest.lasting(vm, after))
        found = record(vm)
        b.gate.check('the record of the confirmation has the agreed fields', set(found) == {
            'confirmedAt', 'clock', 'confirmedBy', 'manifestSha256'} and re.fullmatch(
            r'\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{3}Z', found['confirmedAt']) and found['clock'] == 'trusted'
            and found['manifestSha256'] == must(vm, 'manifest sum', 'sha256sum </data/osi-import/manifest.started').split()[0],
            sorted(found))
        started = gatelib.poll(lambda: {'chirpstack-mqtt-forwarder', 'osi-edge', 'chirpstack'} <= guest.look(vm).running, 120, 5)
        b.gate.check('the services run after the confirmation', started)


NETWORK = r"""echo "ip=$(uci -q get network.lan.ipaddr)"; echo "host=$(uci -q get system.@system[0].hostname)"
echo "zone=$(cat /tmp/TZ 2>/dev/null)"; cmp -s /etc/config/firewall /rom/etc/config/firewall; echo "firewall=$?" """
WANTED = {'ip': '192.0.2.15', 'host': 'osi-gate', 'zone': 'CET-1CEST,M3.5.0,M10.5.0/3'}
FAILING_UCI = """#!/bin/sh
# gate 4: uci as shipped, but one call fails
case "$*" in {pattern}) exit 1 ;; esac
exec /rom/sbin/uci "$@"
"""


def judge_network(b, vm, name, wanted):
    now = dict(line.partition('=')[::2] for line in must(vm, 'network', NETWORK).splitlines())
    wrong = {k: now.get(k) for k in wanted if now.get(k) != wanted[k]}
    b.gate.check(f'{name}: the named values are active', not wrong, wrong)
    if not b.stand_in:
        b.gate.check(f'{name}: the firewall is the one of 1.0', now.get('firewall') == '0')


@row('13')
def network(b):
    name = 'wired values'
    with b.guest(name, b.root(name)) as vm:
        for when in ('first boot', 'second boot'):
            if when == 'first boot':
                held(b, vm, when)
            else:
                again(b, vm)
                boot(b, vm, when, (HELD,), HELD_STATE)
            judge_network(b, vm, when, WANTED)
            signed_in(b, vm)
            b.gate.check(f'{when}: the admin logs in without an uplink', True)
    radio0 = cases.put('etc/config/wireless', WIRELESS)
    for name, change, repair in (
            ('Wi-Fi values without a radio', None, f"printf '%s' {shlex.quote(WIRELESS)} >/etc/config/wireless"),
            ('uci set of the Wi-Fi key fails', cases.both(radio0, cases.put(
                'sbin/uci', FAILING_UCI.format(pattern='*wireless*key=*'), 0o755)), 'cp /rom/sbin/uci /sbin/uci'),
            ('uci commit fails', cases.both(radio0, cases.put(
                'sbin/uci', FAILING_UCI.format(pattern='*commit*wireless*'), 0o755)), 'cp /rom/sbin/uci /sbin/uci')):
        with b.guest(name, b.root(name, change, settings=farm.SETTINGS_TEXT + WIFI)) as vm:
            looked = boot(b, vm, name, (CHECK_OK, refused('internal_error')), CHECKED)
            b.gate.check(f'{name}: the settings and the script wait for the next boot',
                         looked.values['settings'] == looked.values['settings_script'] == '1')
            if change is None:
                judge_network(b, vm, name, WANTED)
            found, marks = must(vm, 'password in a log', f"""logger -t osi-gate gate4-mark-in-the-logs; sleep 2
for word in {WIFI_KEY} gate4-mark-in-the-logs; do
    (logread; dmesg; cat {LOG} /tmp/*.log) 2>/dev/null | grep -c -e $word || true; done""").split()
            b.gate.check(f'{name}: no log holds the password', found == '0', f'{found} line(s)')
            if int(marks) < 2:      # logread and the file on the card
                b.gate.cannot_judge(f'{name}: the password in a log', f'a line written on purpose is found {marks} times, not twice')
            must(vm, 'remove the cause', repair)
            again(b, vm)
            boot(b, vm, f'{name}, repaired', (STAGE_A_OK, HELD), HELD_STATE, ('chirpstack-concentratord-sx1302',))
            key = must(vm, 'wifi key', 'uci -q get wireless.default_radio0.key || true')
            b.gate.check(f'{name}, repaired: the Wi-Fi values are set', key == WIFI_KEY)


@row('14')
def installation(b):
    """The UUID of the 0.9 card is what the server gets, in the link request and in the bootstrap."""
    want = farm.INSTALLATION
    with b.cloud() as cloud, b.guest('link', b.root('link'), cloud=cloud) as vm:
        held(b, vm, 'import')
        confirm(b, vm, 'import')
        b.link(vm, cloud)
        sent = [link.get('installationUuid') for link in cloud.links]
        b.gate.check('the link request carries the UUID of the 0.9 card', sent and set(sent) == {want}, len(sent))
        found = gatelib.poll(lambda: cloud.sent('/sync/edge/bootstrap'), b.POLL_SECONDS)
        if not found:       # osi-edge sends it eight seconds after its start and then every six hours
            again(b, vm)
            found = gatelib.poll(lambda: cloud.sent('/sync/edge/bootstrap'), b.CLOUD_SECONDS)
        sent = [uuids(r['body']) for r in found or []]
        b.gate.check('the bootstrap carries the UUID of the 0.9 card', sent and all(s == {want} for s in sent), len(sent))


def uuids(body):
    """Every value named installationUuid or installation_uuid in a request."""
    out = set()
    if isinstance(body, dict):
        for key, value in body.items():
            out |= {value} if key in ('installationUuid', 'installation_uuid') and isinstance(value, str) else uuids(value)
    elif isinstance(body, list):
        for value in body:
            out |= uuids(value)
    return out


@row('15')
def other_installations(b):
    table = {c.name: c for c in cases.table() if c.row == 15}
    for name in ('a linked farm without its identity row', 'another UUID in the link state', 'recovery state RESTORING'):
        refuse_early(b, table[name])
    for name, change, want in (('an unlinked farm that was linked', table['an unlinked farm keeps its UUID'].change,
                                farm.INSTALLATION), ('a farm that was never linked', None, '')):
        with b.cloud() as cloud, b.guest(name, b.root(name, change, linked=bool(want)), cloud=cloud) as vm:
            outside = guest.Outside(vm, cloud)
            held(b, vm, name)
            for when in ('held', 'confirmed'):
                if when == 'confirmed':
                    confirm(b, vm, name, clock=bool(want), outside=outside)
                time.sleep(b.POLL_SECONDS)
                found = sql(vm, 'installation', 'SELECT installation_uuid FROM installation_identity')
                b.gate.check(f'{name}, {when}: ' + ('the UUID is the old one' if want else 'no UUID was made'), found == want, found)
                outside.silent(b.gate, f'{name}, {when}')


# ---------------------------------------------------------------- 12.3 held state and confirmation

def silent(b, vm, air, name, state):
    """Start everything, publish a frame past ChirpStack, restart: nothing may be sent."""
    queue_frame(vm, farm.SENSOR, 9, port=9, data='00')
    for when in ('', ' after a restart'):
        if when:
            again(b, vm)
            air = guest.Air(vm)
            if guest.settle(vm, ()) is None:
                raise NotJudged(f'{name}: no readable state after the restart')
        found = guest.start_everything(b.gate, f'{name}{when}', vm)
        guest.publish(vm, b.chip)
        frames = air.listen(b.AIR_SECONDS)
        looked = guest.look(vm)
        # Stage A starts the concentratord itself for a moment, so after it only what runs now counts, and the next boot.
        ran = (looked.running | (looked.seen if state in (READY, INVALID) or when else set())) & (
            set(contract.RADIO) | {guest.IMPORTER})
        b.gate.check(f'{name}{when}: no service that could send runs, asked in every way', not ran, ', '.join(sorted(ran)))
        b.gate.check(f'{name}{when}: the radio sends no frame', not frames, f'{len(frames)} frame(s)')
        b.gate.check(f'{name}{when}: the state is still {state}', looked.state == state, looked.state)
        guest.sampler_works(b.gate, vm, f'{name}{when}')
    b.gate.fact('services asked to start', found)


@row('16')
def silence(b):
    """Zero transmission in ready, started, held and invalid; the same guest without the hold does send."""
    if 'EU868' not in b.gate.board.radio_regions and not b.stand_in:
        raise NotJudged('the radio model of this emulator does not run EU868, so the control cannot send')
    for name, change, sealed, expected, state in (
            ('ready', OTHER_UUID, True, (refused('uuid_mismatch'),), READY),
            ('started', CONFLICT, True, (CHECK_OK, refused('migration_failed')), STARTED),
            ('invalid', cases.remove(farm.IMPORT_HOLD), False, (refused('hold_state_invalid'),), INVALID)):
        with b.guest(name, b.root(name, change, sealed=sealed)) as vm:
            air = guest.Air(vm)
            boot(b, vm, name, expected, state, ('chirpstack-concentratord-sx1302', 'chirpstack') if state == STARTED else ())
            silent(b, vm, air, name, state)
    with b.guest('held', b.root('held')) as vm:
        air = guest.Air(vm)
        held(b, vm, 'held')
        silent(b, vm, air, 'held', HELD_STATE)
        must(vm, 'take the hold away', f'rm /{farm.IMPORT_HOLD} && sync')
        again(b, vm)
        air = guest.Air(vm)
        name = 'control: the same guest without the hold'
        ran = gatelib.poll(lambda: {'chirpstack-mqtt-forwarder', 'chirpstack-concentratord-sx1302'} <= guest.look(vm).running,
                           180, 3)
        b.gate.check(f'{name}: forwarder and concentratord run', ran)
        time.sleep(b.QUIET)
        guest.publish(vm, b.chip)
        frames = air.listen(b.AIR_SECONDS)
        b.gate.check(f'{name}: the radio sends the same frame', guest.PROBE_FRAME in frames, f'{len(frames)} frame(s)')


EDITS = (('POST', '/auth/register', {'username': 'gate-new', 'password': 'gate-new-password'}),
         ('POST', '/api/irrigation-zones', {'name': 'New zone'}),
         ('POST', f'/api/v1/valves/{farm.VALVE}/open', {'duration_minutes': 5}),
         ('PUT', f'/api/devices/{farm.VALVE}', {'name': 'Other name'}),
         ('DELETE', f'/api/devices/{farm.SENSOR}', None),
         ('POST', '/api/account-link', {'serverUrl': farm.SERVER, 'action': 'login', 'username': 'x', 'password': 'y'}))


def step_clock(vm, clock):
    """Set the guest's clock to a time in UTC."""
    must(vm, 'set clock', f"TZ=UTC date -u -s '{clock}'")


DUE = f"""UPDATE valve_schedules SET enabled=1 WHERE kind='WEEKLY';
INSERT INTO valve_schedules(schedule_uuid,device_eui,kind,fire_at,duration_minutes,timezone,once_state,enabled)
 VALUES('{farm.uid(508)}','{farm.VALVE}','ONCE','2027-01-11T04:45:00.000Z',10,'Europe/Zurich','PENDING',1);"""
NOT_DUE = "UPDATE valve_schedules SET enabled=0 WHERE kind='WEEKLY'; DELETE FROM valve_schedules WHERE kind='ONCE';"
# 05:30 weekly, 05:45 once and 06:00 daily in Zurich, then the same after the second boot.
HELD_CLOCKS = (('2027-01-11 04:29:', '2027-01-11 04:44:', '2027-01-11 04:59:'), ('2027-01-12 04:29:', '2027-01-12 04:59:'))
# After the confirmation the gateway itself opens the valve once: port 2, 0x41 and the minutes. Weekly times do not show
# that, because the real program stores them in the valve and only sets the valve's clock (port 12).
ONCE_AGAIN = f"""UPDATE valve_schedules SET enabled=1 WHERE kind='WEEKLY';
INSERT INTO valve_schedules(schedule_uuid,device_eui,kind,fire_at,duration_minutes,timezone,once_state,enabled)
 VALUES('{farm.uid(509)}','{farm.VALVE}','ONCE','2027-01-13T04:30:00.000Z',10,'Europe/Zurich','PENDING',1);"""
OPENINGS = 'SELECT count(*) FROM valve_actuation_expectations'
ONCE_TICK_SECONDS = 75      # valve-once-tick runs every minute
SOON = """t=$(( ($(date +%s) + 95) / 60 * 60 )); echo "$(TZ=CET-1CEST,M3.5.0,M10.5.0/3 date -d "@$t" +%H:%M)"
date -u -d "@$t" +%Y-%m-%dT%H:%M:00.000Z; echo $(( t - $(date +%s) ))"""


def make_due(b, vm, clocks):
    """Weekly and one-time work that comes due; returns a function that lets the time pass."""
    if b.clock_steps:
        def cross():
            for clock in clocks:
                step_clock(vm, clock + b.LEAD)
                guest.synchronize(vm)       # the clock is a trusted one, so it is not the clock that stops the work
                time.sleep(b.CROSS)
        return cross
    local, instant, wait = must(vm, 'due soon', SOON).split()
    write_sql(vm, 'due soon', f"UPDATE valve_schedules SET start_time='{local}' WHERE kind='WEEKLY'; "
              f"UPDATE valve_schedules SET fire_at='{instant}' WHERE kind='ONCE'")
    guest.synchronize(vm)
    return lambda: time.sleep(int(wait) + ONCE_TICK_SECONDS)


# Everything in the farm database apart from the samples of the fan safety timer.
WHOLE_FARM = (f"sqlite3 -readonly -cmd '.timeout 20000' {DB} .dump | grep -v -e '^INSERT INTO gateway_health_' "
              """-e "^INSERT INTO sqlite_sequence VALUES('gateway_health_" | sha256sum""")


def whole_farm(vm):
    found = must(vm, 'whole farm', WHOLE_FARM, 300).split()[0]
    if found == guest.NOTHING:
        raise NotJudged('the farm database could not be read')
    return found


SAMPLES = 'SELECT count(*) FROM gateway_health_samples'


# The first tick of the valve clock comes 90 s after the start of osi-edge, then one every minute (valve_timers.go).
VALVE_CLOCK_SECONDS = 100


def nothing_due(b, vm, outside, air, name, clocks):
    """Due times pass in the held state: no timer but the fan's, no poll, no frame (rows 17 and H1)."""
    def rows(counts):           # what the gate itself does not change below
        return {line for line in counts if not line.startswith('schedule=')}
    start, whole = guest.farm_counts(vm), whole_farm(vm)
    b.gate.check(f'{name}: no frame waits in the queue', 'queue=0' in start, start[-1])
    if b.real_service:
        time.sleep(VALVE_CLOCK_SECONDS)
        b.gate.check(f'{name}: nothing in the farm database changes up to the first tick of the valve clock', whole_farm(vm) == whole)
    cross = make_due(b, vm, clocks)
    before, whole = guest.farm_counts(vm), whole_farm(vm)
    samples = int(sql(vm, 'fan samples', SAMPLES))
    cross()
    now = guest.farm_counts(vm)
    b.gate.check(f'{name}: due times pass without a row, a schedule change or a queued frame',
                 now == before and rows(now) == rows(start), sorted(set(now) ^ set(before) | rows(now) ^ rows(start))[:4])
    b.gate.check(f'{name}: nothing else in the farm database changed either', whole_farm(vm) == whole)
    b.gate.check(f'{name}: no frame is sent', not air.listen(1), len(air.frames))
    outside.silent(b.gate, name)
    more = int(sql(vm, 'fan samples', SAMPLES)) - samples
    b.gate.check(f'{name}: the fan safety runs', more >= 1, f'{more} new sample(s)')
    return before


@row('17')
def held_day(b):
    """Two boots in the held state with due work, a server that offers more, and a person; then a confirmation (H1)."""
    with b.cloud() as cloud, b.guest('held day', b.root('held day'), cloud=cloud) as vm:
        outside = guest.Outside(vm, cloud)
        first = held(b, vm, 'import')
        gate6.queue_open(cloud, b.chip, 5, farm.uid(101))
        write_sql(vm, 'due work', DUE)
        before = nothing_due(b, vm, outside, guest.Air(vm), 'first boot', HELD_CLOCKS[0])
        if not b.clock_steps:
            b.gate.fact('limit of this run', 'the clock was not stepped: weekly and one-time work came due, 06:00 did not pass')
        signed_in(b, vm)
        b.gate.check('the admin logs in without the server', True)
        for method, path, body in EDITS:
            status, answer = gatelib.http(vm, 'edit', method, path, body, auth=True)
            reason = guest.json_body(answer).get('error')
            b.gate.check(f'{method} {path}: 409 import_held', (status, reason) == (409, 'import_held'), f'{status} {reason}')
        b.gate.check('the edits changed nothing', guest.farm_counts(vm) == before)
        outside.keep()
        again(b, vm)
        looked = boot(b, vm, 'second boot', (HELD,), HELD_STATE)
        nothing_due(b, vm, outside, guest.Air(vm), 'second boot', HELD_CLOCKS[1])
        changed = [k for k in ('server', 'concentratord') if not first.values[f'sum.{k}']
                   or looked.values[f'sum.{k}'] != first.values[f'sum.{k}']]
        b.gate.check('osi-server and chirpstack-concentratord are byte for byte the same', not changed, ', '.join(changed))
        # The same guest after the confirmation asks the same server, runs the same schedule and sends.
        write_sql(vm, 'nothing may be due at the confirmation', NOT_DUE)
        cloud.commands.clear()
        outside.silent(b.gate, 'before the confirmation')
        confirm(b, vm, 'control')
        if not gatelib.wait_api(vm):
            raise NotJudged('no dashboard server after the confirmation')
        guest.contact(b.gate, 'control: after the confirmation', outside, b.CLOUD_SECONDS)
        write_sql(vm, 'work for after the confirmation', ONCE_AGAIN)
        before, counts, whole = int(sql(vm, 'openings', OPENINGS)), guest.farm_counts(vm), whole_farm(vm)
        make_due(b, vm, ('2027-01-13 04:29:',))()
        b.gate.check('control: after the confirmation the due time opens the valve once', gatelib.poll(
            lambda: int(sql(vm, 'openings', OPENINGS)) == before + 1, b.CROSS + 60, 3))
        b.gate.check('control: the counts and the sum of the farm database show it',
                     guest.farm_counts(vm) != counts and whole_farm(vm) != whole)
        radio_ready(b, vm)
        valve = device(farm.VALVE, 1)
        gate6.tune_in(vm, [valve])
        opened = lambda: [f for f in valve.frames if f[1] == 2 and f[2].startswith('41')]        # noqa: E731
        for _ in range(6):                  # one frame per uplink, and the valve's clock is set first
            valve.send(gate6.STREGA)
            valve.listen(b.WINDOW)
            if opened():
                break
        b.gate.check('control: after the confirmation the valve gets the opening', opened(), valve.frames)


@row('18')
def refused_confirmation(b):
    """Only the confirmation of a signed-in admin, with the fresh list and the statement, removes the hold (H2)."""
    with b.guest('confirmation', b.root('confirmation')) as vm:
        held(b, vm, 'import')
        guest.synchronize(vm)
        signed_in(b, vm)
        _, body = guest.confirmation(vm)
        digest = body.get('digest')
        if not digest:
            raise NotJudged('the list has no digest')
        for name, who, want, changes in (
                ('a stale digest', ADMIN, (409, 'list_changed'), {'digest': '0' * 64}),
                ('the old card is not confirmed', ADMIN, (409, 'old_card_not_retired'), {'old_card_retired': False}),
                ('no statement about the old card', ADMIN, (409, 'old_card_not_retired'), {'old_card_retired': None}),
                ('no digest', ADMIN, (409, 'list_changed'), {'digest': None}),
                ('not an admin', VIEWER, (403, None), {}),
                ('without a login', None, (401, None), {})):
            if who:
                signed_in(b, vm, who)
            else:
                must(vm, 'log out', ': >/tmp/osi-gate-token')
            status, reason = guest.confirm(vm, digest, **changes)
            b.gate.check(f'{name}: refused', (status, reason if want[1] else None) == want, f'{status} {reason}')
            looked = guest.look(vm)
            b.gate.check(f'{name}: the hold stays and nothing is recorded',
                         looked.state == HELD_STATE and looked.values['confirmed'] == '0', looked.state)
        again(b, vm)
        boot(b, vm, 'after all refusals and a restart', (HELD,), HELD_STATE)
        confirm(b, vm, 'control: the admin with the fresh list')


OLD_MARKER = guest.SYNCHRONIZED + """ && sed -i 's/"boot_id":"[^"]*"/"boot_id":"00000000-0000-4000-8000-000000000000"/' \
/var/run/osi-irrigation-clock.json && grep -q 00000000-0000-4000 /var/run/osi-irrigation-clock.json"""
JUMP = guest.SYNCHRONIZED + """ && date -s "$(date -d "@$(( $(date +%s) + 600 ))" '+%Y-%m-%d %H:%M:%S')" """


@row('19')
def clock(b):
    """The confirmation of a linked farm needs the real marker of this boot, and a clock that did not jump."""
    was_linked = next(c for c in cases.table() if c.name == 'an unlinked farm keeps its UUID').change
    for farm_name, change in (('linked farm', None), ('farm that was linked', was_linked)):
        with b.guest(farm_name, b.root(farm_name, change)) as vm:
            held(b, vm, farm_name)
            signed_in(b, vm)
            _, body = guest.confirmation(vm)
            for name, script in (('no synchronization', 'rm -f /var/run/osi-irrigation-clock.json'),
                                 ('a marker from another boot', OLD_MARKER), ('a jump at the same stratum', JUMP)):
                if script is JUMP and not b.clock_steps:
                    b.gate.cannot_judge(f'{farm_name}, {name}', 'nobody may step the clock of this host')
                    continue
                must(vm, 'clock state', script)
                time.sleep(b.QUIET)
                status, reason = guest.confirm(vm, body['digest'])
                b.gate.check(f'{farm_name}, {name}: refused', (status, reason) == (409, 'clock_untrusted'), f'{status} {reason}')
                if status == 200:
                    raise NotJudged(f'{farm_name}: confirmed too early')
            again(b, vm)
            boot(b, vm, f'{farm_name}, restarted', (HELD,), HELD_STATE)
            confirm(b, vm, f'{farm_name}, synchronized')
    name = 'farm that was never linked'
    with b.guest(name, b.root(name, linked=False)) as vm:
        held(b, vm, name)
        confirm(b, vm, name, clock=False)
        found = record(vm).get('clock')
        b.gate.check(f'{name}: the record says never_linked', found == 'never_linked', found)


@row('20')
def local_time(b):
    """After the confirmation the 06:00 run follows the zone of the settings, also after a restart."""
    if not b.clock_steps:
        raise NotJudged('nobody may step the clock of this host')
    count = "SELECT count(*) FROM irrigation_events"
    with b.guest('local time', b.root('local time')) as vm:
        held(b, vm, 'import')
        confirm(b, vm, 'import')
        for day, when in ((14, 'first boot'), (15, 'after a restart')):
            if when != 'first boot':
                again(b, vm)
            if not gatelib.wait_api(vm):
                raise NotJudged('no dashboard server')
            start = sql(vm, 'daily runs', count)
            step_clock(vm, f'2027-01-{day} 04:59:{b.LEAD}')
            ran = gatelib.poll(lambda: sql(vm, 'daily runs', count) != start, b.CROSS + 60, 3)
            b.gate.check(f'{when}: the run comes at 06:00 in Zurich', ran)
            time.sleep(b.QUIET)
            start = sql(vm, 'daily runs', count)
            step_clock(vm, f'2027-01-{day} 05:59:{b.LEAD}')
            time.sleep(b.CROSS)
            b.gate.check(f'{when}: no run comes at 06:00 UTC', sql(vm, 'daily runs', count) == start)


# ---------------------------------------------------------------- 12.1 the five power cuts

SPENT = (refused('stage_a_interrupted'),)


def spent(b, vm, name):
    """After a cut in stage A: refused, and nothing starts."""
    looked = boot(b, vm, name, SPENT, STARTED)
    ran = looked.seen & {'chirpstack', 'osi-edge', 'osi-edge provision', *contract.RADIO}
    b.gate.check(f'{name}: no ChirpStack, radio service or osi-edge ran', not ran, ', '.join(sorted(ran)))
    return looked


@row('cut a')
def cut_writing(b):
    """The writer dies before it writes sector 0."""
    if b.host:
        cut_tool(b)
    root = b.root('cut a')
    for stop in ('overlay', 'sector 0'):
        card = b.scratch/'cut-a.img'
        import_card.write_card(b.image, root, card, stop=stop, blind='sector0-first' in b.breaks)
        b.gate.check(f'cut before {stop}: the card does not start', not import_card.bootable(card))
        if not b.stand_in:
            try:
                with b.guest(f'cut a {stop}', root, written=card):
                    b.gate.check(f'cut before {stop}: no emulator starts from the card', False)
            except RuntimeError as error:
                b.gate.check(f'cut before {stop}: no emulator starts from the card', 'partitioned' in str(error), error)
        card.unlink(missing_ok=True)
        import_card.write_card(b.image, root, card)
        b.gate.check(f'cut before {stop}: a second writing from the beginning is complete',
                     import_card.bootable(card) and not import_card.wrong_on_card(card, root))
        card.unlink()
    with b.guest('cut a again', root) as vm:
        held(b, vm, 'the card written again')


def cut_tool(b):
    """The host tool itself dies while it writes, and is started again from the beginning on the same card."""
    old = import_card.write_card(b.old_image, b.root_09('cut a tool'), b.scratch/'cut-a-old.img', word=False,
                                 size=import_card.GIB)
    event = 'die-bootable' if 'sector0-first' in b.breaks else 'die'

    def one(where):
        source, card = b.scratch/f'cut-{where}-old.img', b.scratch/f'cut-{where}.img'
        import_card.run('cp', '--sparse=always', old, source)
        first = b.host.write(source, b.raw_image(), card, b.scratch/f'tool-{where}', step=f'{where}:{event}')
        started = import_card.starts(card)
        second = b.host.write(source, b.raw_image(), card, b.scratch/f'tool-{where}-again')
        return where, first, started, second, card
    b.raw_image()
    with ThreadPoolExecutor(2) as pool:
        for where, first, started, second, card in pool.map(one, ('make_ext4', 'check_ext4')):
            name = f'host tool cut at {where}'
            b.gate.check(f'{name}: it ended there', first[0] == 137, first[0])
            b.gate.check(f'{name}: the card does not start', not started)
            b.gate.check(f'{name}: a second run from the beginning is complete', second[:2] == (0, '')
                         and import_card.starts(card), f'{second[0]} {second[1]} {second[2][-200:]}')
            import_card.remove(card)


# ChirpStack is let run for moments only until one of its migrations is stored and one is still missing.
STEP_MIGRATION = f"""count() {{ sqlite3 -readonly -cmd '.timeout 2000' {CHIRPSTACK_DB} 'SELECT count(*) FROM __diesel_schema_migrations' 2>/dev/null; }}
old=$(count); end=$(( $(date +%s) + 600 )); p=
while [ -z "$p" ] && [ "$(date +%s)" -lt "$end" ]; do p=$(pgrep -o -f '/usr/bin/chirpstack -c'); done
[ -n "$p" ] || {{ echo no process; exit; }}
kill -STOP $p; n=$old
while [ "$n" = "$old" ] && [ -d /proc/$p ] && [ "$(date +%s)" -lt "$end" ]; do kill -CONT $p; kill -STOP $p; n=$(count); n=${{n:-$old}}; done
echo "$old $n" """
MIGRATIONS = 14


@row('cut b')
def cut_migration(b):
    root = b.root('cut b')
    for attempt in range(b.TRIES):
        with b.guest(f'cut b {attempt + 1}', root, early=True) as vm:
            told = must(vm, 'step the migration', STEP_MIGRATION, 1300)
            if told == 'no process':
                said = guest.lines_of(guest.look(vm))
                raise NotJudged(f'attempt {attempt + 1}: ChirpStack did not run within ten minutes; the import said {said}')
            before, now = map(int, told.split())
            vm.stop(cut=True)
            b.gate.fact(f'cut b, attempt {attempt + 1}: migrations before and at the cut', [before, now])
            if not before < now < MIGRATIONS:
                continue
            vm.start()
            guest.sample(vm)
            spent(b, vm, 'cut during the migration')
            break
    else:
        raise NotJudged(f'the migration was over before the cut in {b.TRIES} attempts')
    with b.guest('cut b again', root) as vm:
        held(b, vm, 'the card written again')


# Both wait only in the first stage A of a card. One that begins again must be free to go on, or it would look refused.
PAUSED_EDGE = """#!/bin/sh
# gate 4: osi-edge as shipped; the first key change does not return
/rom/usr/bin/osi-edge "$@"; rc=$?
[ "$1 $2" = "provision import-key-only" ] && [ ! -e /etc/osi-gate-paused ] && {
    : >/etc/osi-gate-paused; sync; : >/tmp/osi-gate-published; sleep 3600; }
exit $rc
"""


@row('cut c')
def cut_published(b):
    root = b.root('cut c', cases.put('usr/bin/osi-edge', PAUSED_EDGE, 0o755))
    count = 'SELECT count(*) FROM api_key'
    with b.guest('cut c', root) as vm:
        if not gatelib.wait_until(vm, 'key published', '[ -e /tmp/osi-gate-published ]', guest.BOOT_SECONDS, 1):
            raise NotJudged('the key change did not end')
        looked = guest.look(vm)
        b.gate.check('at the cut the new key is in place and the stamp is not', looked.values['stamp'] == '0'
                     and looked.values['sum.env'] != gatelib.sha256(root/farm.ENV))
        keys = sql(vm, 'api keys', count, CHIRPSTACK_DB)
        b.gate.check('at the cut one key was issued', keys == '1', keys)
        must(vm, 'let it reach the card', 'sync')
        for when in ('first boot after the cut', 'second boot after the cut'):
            again(b, vm, cut=True)
            later = spent(b, vm, when)
            keys = sql(vm, 'api keys', count, CHIRPSTACK_DB)
            b.gate.check(f'{when}: no second key', keys == '1' and later.values['sum.env'] == looked.values['sum.env'], keys)


WAITING_EDGE = """#!/bin/sh
# gate 4: osi-edge as shipped, but the first stage A waits before the key change
[ "$1 $2" = "provision import-key-only" ] && [ ! -e /etc/osi-gate-paused ] && {
    : >/etc/osi-gate-paused; sync; : >/tmp/osi-gate-waiting; sleep 3600; }
exec /rom/usr/bin/osi-edge "$@"
"""
KILL_STAGE_A = """for p in $(pgrep -f osi-bootstrap); do [ "$p" = "$$" ] || kill -9 "$p" 2>/dev/null; done
pkill -9 -f 'provision import-key-only'; true"""


@row('stopped')
def stopped_stage_a(b):
    """The script of stage A dies without a power cut, or somebody restarts the gateway in the middle of it."""
    root = b.root('stopped', cases.put('usr/bin/osi-edge', WAITING_EDGE, 0o755))
    for name, killed in (('the script is killed', True), ('a restart in the middle', False)):
        with b.guest(name, root) as vm:
            if not gatelib.wait_until(vm, 'stage A waits', '[ -e /tmp/osi-gate-waiting ]', guest.BOOT_SECONDS, 1):
                raise NotJudged('stage A did not come to the key change')
            if killed:
                must(vm, 'kill stage A', KILL_STAGE_A)
                time.sleep(b.QUIET)
                must(vm, 'start it by hand', '/etc/init.d/osi-bootstrap start </dev/null >/dev/null 2>&1; true', 300)
                looked = guest.look(vm)
                b.gate.check(f'{name}: starting it by hand is refused', refused('stage_a_interrupted') in guest.lines_of(looked),
                             guest.lines_of(looked))
                b.gate.check(f'{name}: the card is spent', looked.state == STARTED, looked.state)
            again(b, vm)
            looked = spent(b, vm, f'{name}, next boot')
            keys = sql(vm, 'api keys', 'SELECT count(*) FROM api_key', CHIRPSTACK_DB)
            b.gate.check(f'{name}, next boot: no key was made', keys == '0'
                         and looked.values['sum.env'] == gatelib.sha256(root/farm.ENV), keys)


@row('cut d')
def cut_recorded(b):
    """The record is written, the hold cannot be removed, and the power goes."""
    with b.cloud() as cloud, b.guest('cut d', b.root('cut d'), cloud=cloud) as vm:
        outside = guest.Outside(vm, cloud)
        held(b, vm, 'import')
        signed_in(b, vm)
        guest.synchronize(vm)
        must(vm, 'pin the hold', f': >/tmp/osi-gate-pin; mount --bind /tmp/osi-gate-pin /{farm.IMPORT_HOLD}')
        _, body = guest.confirmation(vm)
        status, _ = guest.confirm(vm, body.get('digest'))
        b.gate.check('at the cut the record is there and the hold too', record(vm).get('confirmedAt')
                     and guest.look(vm).card.import_hold, f'HTTP {status}')
        must(vm, 'let it reach the card', 'sync')
        first = record(vm)
        outside.keep()
        again(b, vm, cut=True)
        air = guest.Air(vm)
        looked = boot(b, vm, 'after the cut', (HELD,), HELD_STATE)
        time.sleep(b.POLL_SECONDS)          # longer than a released gateway needs to ask its server
        b.gate.check('after the cut: no radio program runs and nothing is sent', not looked.running & set(contract.RADIO)
                     and not air.listen(1), len(air.frames))
        outside.silent(b.gate, 'up to the cut and after it')
        confirm(b, vm, 'confirming again')
        guest.contact(b.gate, 'control: after the second confirmation', outside, b.CLOUD_SECONDS)
        radio_seen(b, vm, 'control: after the second confirmation')
        b.gate.check('the record is of the second confirmation', record(vm).get('confirmedAt', '') > first['confirmedAt'])
    for moment in ('temporary', 'rename', 'folder'):
        if b.real_service:
            cut_confirmation(b, moment)
        else:
            b.gate.cannot_judge(f'cut at: {moment}', 'the stand-in for the held osi-edge does not write as the real one does')


# The confirmation in slices: osi-edge runs for a moment, stands still, and the files and its open descriptors are read.
# temporary: the record is being written. rename: it is complete and closed, or just renamed. folder: the new name is
# there and osi-edge has the folder open for the flush. The hold is there in all three, or the moment was missed.
STEP_CONFIRMATION = """umask 077; printf '%s' {body} >/tmp/osi-gate-confirm; d=/data/osi-import
p=$(pgrep -f '^([^ ]*qemu[^ ]* )?/usr/bin/osi-edge$' | head -n 1); [ -n "$p" ] || {{ echo no-process; exit; }}
kill -STOP $p
curl -sk --max-time 900 -o /dev/null -X POST -H 'Content-Type: application/json' -H "Authorization: Bearer $(cat /tmp/osi-gate-token)" \
 --data-binary @/tmp/osi-gate-confirm https://127.0.0.1/api/system/import/confirm </dev/null >/dev/null 2>&1 &
opened() {{ ls -l /proc/$p/fd 2>/dev/null | grep -q -e "-> .*$1$"; }}
end=$(( $(date +%s) + {seconds} )); at=late n=0
while :; do
    n=$((n+1)); [ $((n % 200)) != 0 ] || [ "$(date +%s)" -lt $end ] || break
    [ -e /{hold} ] || {{ at=released; break; }}
    t=; for f in $d/confirmed.json.*; do [ -e "$f" ] && t=$f; done
    if [ -e $d/confirmed.json ]; then
        case {moment} in temporary) at=renamed; break ;; rename) at=rename; break ;; esac
        opened "$d" && {{ at=folder; break; }}
    elif [ -n "$t" ]; then
        if opened "${{t##*/}}"; then [ {moment} = temporary ] && {{ at=temporary; break; }}
        elif [ {moment} = rename ] && [ -s "$t" ]; then at=rename; break; fi
    fi
    kill -CONT $p; kill -STOP $p
done
echo "$at $n"; ls -la $d | grep confirmed; ls -l /proc/$p/fd 2>/dev/null | grep osi-import; grep State /proc/$p/status"""


def cut_confirmation(b, moment):
    """The power goes at one named moment of the confirmation, before the hold is removed (H3)."""
    name = f'cut at: {moment}'
    for attempt in range(b.TRIES):
        with b.cloud() as cloud, b.guest(f'cut {moment} {attempt + 1}', b.root(f'cut {moment}'), cloud=cloud) as vm:
            outside = guest.Outside(vm, cloud)
            held(b, vm, f'{name}, attempt {attempt + 1}')
            signed_in(b, vm)
            guest.synchronize(vm)
            _, body = guest.confirmation(vm)
            told = must(vm, 'step the confirmation', STEP_CONFIRMATION.format(
                hold=farm.IMPORT_HOLD, moment=moment, seconds=600,
                body=shlex.quote(json.dumps({'old_card_retired': True, 'digest': body.get('digest')}))), 900).splitlines()
            b.gate.fact(f'{name}, attempt {attempt + 1}: what the guest showed', told)
            if told[0].split()[0] != moment:
                continue
            at_cut = guest.look(vm)
            b.gate.check(f'{name}: osi-edge stands still and the hold is there', at_cut.card.import_hold
                         and any('State:' in line and 'T' in line.split()[1] for line in told), told[-1])
            outside.keep()          # osi-edge stands still, so it sends nothing between this and the cut
            again(b, vm, cut=True)
            air = guest.Air(vm)
            looked = guest.settle(vm, (HELD,))
            b.gate.check(f'{name}: after the cut the card is held or invalid', looked and looked.state in (HELD_STATE, INVALID),
                         looked and looked.state)
            time.sleep(b.POLL_SECONDS)
            b.gate.check(f'{name}: after the cut no radio program runs and nothing is sent',
                         looked and not looked.running & set(contract.RADIO) and not air.listen(1), len(air.frames))
            outside.silent(b.gate, f'{name}: up to the cut and after it')
            guest.sampler_works(b.gate, vm, name)
            if looked and looked.state == HELD_STATE:
                confirm(b, vm, f'{name}, confirmed again')
                radio_seen(b, vm, f'control: {name}, confirmed again')
            else:
                b.gate.cannot_judge(f'{name}: no frame', 'a card in this state cannot be released to show that a frame is seen')
            return
    b.gate.cannot_judge(name, f'the moment was missed in {b.TRIES} attempts')


CONFIRM_AND_FREEZE = """umask 077; printf '%s' {body} >/tmp/osi-gate-confirm
curl -sk --max-time 60 -o /dev/null -X POST -H 'Content-Type: application/json' -H "Authorization: Bearer $(cat /tmp/osi-gate-token)" \
 --data-binary @/tmp/osi-gate-confirm https://127.0.0.1/api/system/import/confirm </dev/null >/dev/null 2>&1 &
end=$(( $(date +%s) + 60 ))
while [ -e /{hold} ]; do [ "$(date +%s)" -lt "$end" ] || exit 1; done
kill -STOP $(pgrep -f '/usr/bin/osi-edge')"""


@row('cut e')
def cut_released(b):
    """The hold is gone and osi-edge is stopped before it restarts the gateway."""
    with b.guest('cut e', b.root('cut e')) as vm:
        held(b, vm, 'import')
        signed_in(b, vm)
        guest.synchronize(vm)
        _, body = guest.confirmation(vm)
        code, _ = ask(vm, 'confirm and freeze', CONFIRM_AND_FREEZE.format(hold=farm.IMPORT_HOLD, body=shlex.quote(
            json.dumps({'old_card_retired': True, 'digest': body.get('digest')}))), 120)
        if code:
            raise NotJudged('the hold did not go within a minute')
        stored = record(vm)
        b.gate.check('at the cut the hold is gone and the record is there', stored.get('confirmedAt')
                     and not guest.look(vm).card.import_hold)
        time.sleep(b.COMMIT_SECONDS)
        again(b, vm, cut=True)
        boot(b, vm, 'after the cut', (), CONFIRMED_STATE)
        b.gate.check('the time of the confirmation is the stored one', record(vm) == stored)


# ---------------------------------------------------------------- the profile catalogue every 0.9 card has

COUNTED_EDGE = """#!/bin/sh
# gate 4: osi-edge as shipped; each provision call is written down on the card, and WAIT stops the first key change
case "$1 $2" in 'provision check-copy'|'provision import-key-only') echo "$2" >>/srv/osi-gate-calls; sync ;; esac
[ WAIT = 1 ] && [ "$1 $2" = 'provision import-key-only' ] && [ ! -e /etc/osi-gate-paused ] && {
    : >/etc/osi-gate-paused; sync; : >/tmp/osi-gate-waiting; sleep 3600; }
exec /rom/usr/bin/osi-edge "$@"
"""
IN_CHIRPSTACK = ('migrations', 'profiles without a tenant', 'own profiles', 'profiles not EU868', 'profiles of Class C', 'templates')
COUNT_CHIRPSTACK = """SELECT count(*) FROM __diesel_schema_migrations; SELECT count(*) FROM device_profile WHERE tenant_id IS NULL;
SELECT count(*) FROM device_profile WHERE tenant_id IS NOT NULL; SELECT count(*) FROM device_profile WHERE region<>'EU868';
SELECT count(*) FROM device_profile WHERE supports_class_c<>0; SELECT count(*) FROM device_profile_template"""
# Templates of the migrated database that the copy from 0.9 beside it does not have, and the other way round, in every
# column; 4.20.2 has the same ones in the same order, one with a new name and its old values.
COMPARE_TEMPLATES = f"""ATTACH '/{farm.OLD_CHIRPSTACK}' AS old;
CREATE TEMP VIEW now AS SELECT * FROM main.device_profile_template;
CREATE TEMP VIEW was AS SELECT * FROM old.device_profile_template;
SELECT (SELECT count(*) FROM (SELECT * FROM now EXCEPT SELECT * FROM was))+(SELECT count(*) FROM (SELECT * FROM was EXCEPT SELECT * FROM now))"""

PROFILE_FILES = 'opt/chirpstack-device-profiles'
IMPORTED_PROFILES = {'e526b617e4d6b25a8b5a7593d3d7143b4069484e': 1114}     # by SRCREV: what its importer makes on an empty database
IMPORT_MARK = f"""cd /{PROFILE_FILES} && cat SRCREV && if cmp -s SRCREV SRCREV.lastimport; then echo done; else echo open; fi"""
# Everything about the farm that ChirpStack holds, in every column: without an uplink a start changes none of them.
OWN_IN_CHIRPSTACK = """SELECT * FROM device_profile WHERE tenant_id IS NOT NULL ORDER BY id;
SELECT * FROM device ORDER BY 1;
SELECT * FROM device_keys ORDER BY 1"""
LISTS = {'/api/devices': ('deveui', 'name', 'type_id', 'irrigation_zone_id'),
         '/api/valves': ('device_eui', 'name', 'zone_id', 'strega_generation', 'schedule_count')}


def own_in_chirpstack(vm):
    return must(vm, 'own rows', f"sqlite3 -readonly -cmd '.timeout 20000' -cmd '.mode quote' {CHIRPSTACK_DB} {shlex.quote(OWN_IN_CHIRPSTACK)}").splitlines()


def listed_farm(b, vm):
    """What osi-edge lists of the farm, without the values that move with time."""
    signed_in(b, vm)
    found = {}
    for path, keys in LISTS.items():
        text = must(vm, f'list {path}', "curl -sk --max-time 60 -w '\\n%{http_code}' -H \"Authorization: Bearer $(cat /tmp/osi-gate-token)\" "
                    f'https://127.0.0.1{path}', 90)
        body, _, status = text.strip().rpartition('\n')
        rows = json.loads(body) if status == '200' else []
        rows = rows if isinstance(rows, list) else next((v for v in rows.values() if isinstance(v, list)), [])
        found[path] = sorted(([str(r[k]) for k in keys] for r in rows))
    return found


@row('catalogue')
def catalogue(b):
    """The templates of 0.9 pass the import unchanged and become no profiles, no later boot checks or migrates again, and
    the importer of 1.0 adds its profiles to the confirmed card without a change of the farm."""
    b.need_start_up()
    if not b.has_file(f'{PROFILE_FILES}/SRCREV'):
        raise NotJudged(f'the image has no /{PROFILE_FILES}: its importer has nothing to import')

    def in_chirpstack(name):
        if 'stray-profile' in b.breaks:         # a control: a template that became a profile
            write_sql(vm, 'stray profile', "UPDATE device_profile SET region='US915' WHERE name='chirpstack_profile_kiwi'", CHIRPSTACK_DB)
        found = dict(zip(IN_CHIRPSTACK, map(int, sql(vm, 'catalogue', COUNT_CHIRPSTACK, CHIRPSTACK_DB).split())))
        b.gate.fact(f'{name}: in ChirpStack', found)
        return found

    def called(name, *want):
        found = must(vm, 'provision calls', 'cat /srv/osi-gate-calls').split()
        b.gate.check(f'{name}: osi-edge provision was called for {", ".join(want)}', found == list(want), found)

    def templates():
        """A check sum of every column of every template. Stage A removes the copy of the 0.9 database at its end."""
        return must(vm, 'templates', f"sqlite3 -readonly -cmd '.timeout 20000' -cmd '.mode quote' {CHIRPSTACK_DB} "
                    "'SELECT * FROM device_profile_template ORDER BY id' | sha256sum", 180)

    def imported(when):
        """The importer runs in the boot after the confirmation, late in the list of start links."""
        if not gatelib.poll(lambda: guest.look(vm).values['done'] == '1', guest.BOOT_SECONDS, b.STEP):
            raise NotJudged(f'{when}: the gateway does not finish its start')
        b.gate.check(f'{when}: the importer of 1.0 ended without an error', must(vm, 'mark of the importer', IMPORT_MARK).split()[1] == 'done')
        found = in_chirpstack(when)
        b.gate.check(f'{when}: its profiles are there beside the ten own ones and the templates',
                     {k: found[k] for k in IN_CHIRPSTACK if k not in ('profiles not EU868', 'profiles of Class C')} == {
                         'migrations': MIGRATIONS, 'profiles without a tenant': IMPORTED_PROFILES[revision],
                         'own profiles': len(farm.PROFILES), 'templates': farm.TEMPLATES}, found)
        b.gate.check(f'{when}: every template is unchanged', templates() == old)
        now = own_in_chirpstack(vm)
        b.gate.check(f'{when}: the ten profiles, the devices, keys and sessions are unchanged', now == own,
                     f'{len(set(now) ^ set(own))} rows differ')
        guest.judge_same(b.gate, when, before, guest.lasting(vm, guest.look(vm)))
        called(when, *once)
        if lists:
            again_ = listed_farm(b, vm)
            b.gate.check(f'{when}: osi-edge lists the devices and the valve as before', again_ == lists, again_)
        looked = guest.look(vm)
        b.gate.check(f'{when}: the card stays confirmed', looked.state == CONFIRMED_STATE, looked.state)
    once = ('check-copy', 'import-key-only')
    want = dict(zip(IN_CHIRPSTACK, (MIGRATIONS, 0, len(farm.PROFILES), 0, 0, farm.TEMPLATES)))
    b.gate.deviation('catalogue: osi-edge is started by a script that writes its provision calls down')

    name = 'whole way'
    change = [cases.put('usr/bin/osi-edge', COUNTED_EDGE.replace('WAIT', '0'), 0o755)]
    if 'import-skipped' in b.breaks:            # a control: a mark that says that all is imported already
        change.append(cases.put(f'{PROFILE_FILES}/SRCREV.lastimport', b.image_text(f'{PROFILE_FILES}/SRCREV').encode()))
    if 'import-fails' in b.breaks:              # a control: a file that the importer cannot read
        change.append(cases.put(f'{PROFILE_FILES}/vendors/gate-4/vendor.toml', b'not a vendor file\n'))
    with b.guest(name, b.root(name, cases.both(*change))) as vm:
        before = guest.lasting(vm, held(b, vm, name))
        found = in_chirpstack(name)
        b.gate.check(f'{name}: all templates are there and none became a profile', found == want, found)
        for when, cut in (('restart in held', False), ('power cut in held', True)):
            again(b, vm, cut=cut)
            guest.judge_same(b.gate, when, before, guest.lasting(vm, boot(b, vm, when, (HELD,), HELD_STATE)))
            called(when, *once)
        revision, mark = must(vm, 'mark of the importer', IMPORT_MARK).split()
        if revision not in IMPORTED_PROFILES:
            raise NotJudged(f'no count is known for the profile files {revision}')
        b.gate.check('before the confirmation: the importer has not run', mark == 'open', mark)
        own, old = own_in_chirpstack(vm), templates()
        lists = listed_farm(b, vm) if b.real_service else None
        if lists:
            b.gate.fact('osi-edge lists', lists)
            b.gate.check('before the confirmation: osi-edge lists the devices and the valve', all(lists.values()))
        else:
            b.gate.fact('osi-edge lists', 'not asked: the stand-in for osi-edge has none')
        confirm(b, vm, name)
        for when in ('after the confirmation', 'one more restart'):
            if when == 'one more restart':
                again(b, vm)
                boot(b, vm, when, (), CONFIRMED_STATE)
            imported(when)
        exchange(b, vm, 'after the importer')
        was = own_in_chirpstack(vm)
        write_sql(vm, 'change one profile, device and template', "UPDATE device_profile SET uplink_interval=uplink_interval+1 WHERE "
                  "name='chirpstack_profile_kiwi'; UPDATE device SET skip_fcnt_check=1-skip_fcnt_check WHERE "
                  f"hex(dev_eui)='{farm.SENSOR}'; UPDATE device_profile_template SET description=description||'x' WHERE "
                  "id=(SELECT min(id) FROM device_profile_template)", CHIRPSTACK_DB)
        changed = sum(a != b_ for a, b_ in zip(was, own_in_chirpstack(vm)))
        b.gate.check('control: one changed own profile and one changed device are seen', changed == 2, changed)
        b.gate.check('control: one changed template is seen', templates() != old)

    name = 'cut between the migration and the key change'
    with b.guest(name, b.root(name, cases.put('usr/bin/osi-edge', COUNTED_EDGE.replace('WAIT', '1'), 0o755))) as vm:
        if not gatelib.wait_until(vm, 'stage A waits', '[ -e /tmp/osi-gate-waiting ]', guest.BOOT_SECONDS, 1):
            raise NotJudged('stage A did not come to the key change')
        found = in_chirpstack(name)
        b.gate.check(f'{name}: ChirpStack had migrated everything', found == want, found)
        other = int(sql(vm, 'compare templates', COMPARE_TEMPLATES, CHIRPSTACK_DB))
        b.gate.check(f'{name}: every template is as on the 0.9 card, in every column', other == 0, other)
        one_less = COMPARE_TEMPLATES.replace('main.device_profile_template', 'main.device_profile_template WHERE rowid>1')
        other = int(sql(vm, 'compare one template less', one_less, CHIRPSTACK_DB))
        b.gate.check('control: one template less is seen', other == 1, other)
        for when, cut in (('first boot after the cut', True), ('second boot after the cut', False)):
            again(b, vm, cut=cut)
            spent(b, vm, when)
            called(when, *once)
        # A start that takes the spent card for a new one checks the copy again, and the list of calls shows it. The script
        # of the first check removed itself after the first boot, so it has to come back too.
        check = 'etc/uci-defaults/00_osi_import_check'
        script = shlex.quote((b.image_root/check).read_text())
        must(vm, 'take the card for a new one', f"mv /{farm.MANIFEST}.started /{farm.MANIFEST} && printf '%s' {script} >/{check} && sync")
        again(b, vm)
        gatelib.poll(lambda: guest.look(vm).values['done'] == '1', guest.BOOT_SECONDS, b.STEP)
        called('control: the card taken for a new one', *once, 'check-copy')


# ---------------------------------------------------------------- the line of the first check

def logged(vm):
    return must(vm, 'log on the card', f'grep {contract.MARK} {LOG} || true').splitlines()


@row('kmsg')
def first_line(b):
    """The refusal of the first check is on the card after a power cut; the control uses logger instead."""
    results = {}
    for name, change in (('through /dev/kmsg', OTHER_UUID), ('control: through logger', cases.both(OTHER_UUID, b.use_logger))):
        with b.guest(name, b.root(name, change)) as vm:
            end = time.monotonic() + guest.BOOT_SECONDS
            while guest.look(vm).values['done'] != '1' and time.monotonic() < end:
                time.sleep(1)
            time.sleep(b.LOG_SECONDS)
            first = must(vm, 'line of boot 1', f'logread | grep {contract.MARK} || true').splitlines()
            again(b, vm, cut=True)
            while guest.look(vm).values['done'] != '1' and time.monotonic() < end + guest.BOOT_SECONDS:
                time.sleep(1)
            kept = [line for line in logged(vm) if line in first]
            results[name] = first, kept
    first, kept = results['through /dev/kmsg']
    b.gate.check('boot 1 logs the refusal once', len(first) == 1 and first[0].endswith('OSI_IMPORT REFUSED uuid_mismatch'),
                 f'{len(first)} line(s)')
    b.gate.check('after the power cut the card still has the line of boot 1', first and kept == first, f'{len(kept)} line(s)')
    first, kept = results['control: through logger']
    b.gate.fact('control with logger: lines of boot 1 in the log and kept on the card', [len(first), len(kept)])
    if first or kept:
        b.gate.finding('the line is in the log of boot 1 with logger as well: the control does not tell the two apart')
        b.gate.check('control: with logger the line is lost', False)
    else:
        b.gate.check('control: with logger the line is lost', True)


# ---------------------------------------------------------------- Tailscale on an imported card

TS_STATE, TS_SCRIPT = 'etc/tailscale/tailscaled.state', 'etc/uci-defaults/99_tailscale_init'
MADE_UP = '{"_profiles":"bWFkZSB1cA==","gate4":"bWFkZSB1cCwgbm8gbG9naW4="}\n'
TS_LOOK = f"""for f in /etc/rc.d/S99tailscale /{TS_SCRIPT} /{TS_STATE}; do [ -e "$f" ] && echo "$f"; done; true"""
LINKS = ('S99tailscale', 'S99osi-tailscale-login', 'S99osi-bootstrap')


def tailscale(b, vm, name, link, runs, script):
    """One boot: the start link, the process since the console answered, the traffic, and the script that decides."""
    if guest.settle(vm, ()) is None:
        raise NotJudged(f'{name}: no readable state')
    time.sleep(b.QUIET)
    looked = guest.look(vm)
    there = must(vm, 'tailscale', TS_LOOK)
    b.gate.check(f'{name}: the start link is ' + ('there' if link else 'not there'), ('S99tailscale' in there) == link)
    ran = 'tailscaled' in looked.seen | looked.running
    b.gate.check(f'{name}: tailscaled ' + ('runs' if runs else 'never ran'), 'tailscaled' in looked.running if runs else not ran)
    sent = b.traffic(vm)
    if runs:
        b.gate.fact(f'{name}: tries of Tailscale to reach something', len(sent))
    else:
        b.gate.check(f'{name}: no Tailscale traffic', not sent, '; '.join(sent[:4]))
        guest.sampler_works(b.gate, vm, name)
    b.gate.check(f'{name}: the script is ' + ('still there' if script else 'done'), (TS_SCRIPT in there) == script)
    return looked


def late_check(b, state, damage, on, waits):
    """The first check fails and a later one passes. The link then counts from the next boot on: the list of start
    links is older than the link. The image owners accept that delay."""
    name = 'the check fails once'
    root = b.root(name, state)
    listed = {f: (root/f).read_text() for f in ['srv/node-red/flows.json'] + [
        f'etc/config/{p}' for p in ('osi-server', 'chirpstack', 'chirpstack-concentratord', 'chirpstack-mqtt-forwarder')]}
    damage(root)

    def put_back(vm, files):
        for path in files:
            must(vm, 'put a file back', f"printf '%s' {shlex.quote(listed[path])} >/{path} && sync")
    with b.guest(name, root) as vm:
        tailscale(b, vm, f'{name}, boot 1', *waits)
        put_back(vm, ['srv/node-red/flows.json'])
        again(b, vm)
        looked = guest.settle(vm, IMPORTED)
        said = guest.lines_of(looked) if looked else ['unreadable']
        b.gate.fact('second check after only the damaged file was repaired', said)
        if said == [refused('file_mismatch')]:
            b.gate.finding('a card whose first check failed cannot pass a later one by repairing the cause alone: the '
                           'first-boot scripts after the check have changed settings files that the manifest lists')
            put_back(vm, listed)
            again(b, vm)
        looked = tailscale(b, vm, f'{name}, the boot whose check passes', True, False, False)
        b.gate.check(f'{name}: the card is then held', looked.state == HELD_STATE, looked.state)
        again(b, vm)
        tailscale(b, vm, f'{name}, the boot after it', *on)


@row('tailscale')
def imported_tailscale(b):
    """Tailscale on an imported card, over two boots (rule of the image: 99_tailscale_init)."""
    links = b.rc_links()
    b.gate.fact('start links in the image before the first boot', {name: name in links for name in LINKS})
    if not b.has_file(TS_SCRIPT):
        raise NotJudged('no 99_tailscale_init to test')
    state = cases.put(TS_STATE, MADE_UP)
    damage = cases.append('srv/node-red/flows.json', b' ')
    on, off, waits = (True, True, False), (False, False, False), (False, False, True)
    for name, change, broken, boots in (
            ('state on the card', state, False, (on, on)),
            ('no state and no key', None, False, (off, off)),
            ('the check fails', state, True, (waits, waits))):
        root = b.root(name, change)
        if broken:
            damage(root)
        want = READY if broken else HELD_STATE
        with b.guest(name, root) as vm:
            for number, expected in enumerate(boots, 1):
                if number > 1:
                    b.give_network(vm)
                    again(b, vm)
                looked = tailscale(b, vm, f'{name}, boot {number}', *expected)
                b.gate.check(f'{name}, boot {number}: the card is in state {want}', looked.state == want, looked.state)
    late_check(b, state, damage, on, waits)
    name = 'control: a card without the rule and without a state'
    with b.guest(name, b.root(name, cases.put(TS_SCRIPT, 'exit 0\n', 0o755))) as vm:
        guest.settle(vm, IMPORTED)
        b.give_network(vm)
        b.gate.check(f'{name}: tailscaled is seen', gatelib.poll(lambda: 'tailscaled' in guest.look(vm).running, b.CROSS, 1))
        b.gate.check(f'{name}: its traffic is seen', gatelib.poll(lambda: b.traffic(vm), b.CROSS, 1))
    b.gate.fact('limit of the Tailscale row', 'the state is made up and cannot log in: enabled and running is shown, connected is not')


# ---------------------------------------------------------------- 12.6 radio and return

def device(eui, address, air=None, region='EU868'):
    """The other end of a synthetic session of import_farm."""
    it = gate6.Device(eui, bytes([address])*16, 4 if eui == farm.VALVE else 11, gate6.CHANNELS[region])
    it.session.devaddr = int.from_bytes(bytes([1, 0, 0, address]), 'big')
    it.session.nwk_s_key, it.session.app_s_key = b'\x11'*16, b'\x22'*16
    it.counter, it.air = 700 + address, air
    return it


def device_row(vm, eui):
    out = sql(vm, 'device row', "SELECT f_cnt_up||'|'||hex(dev_addr)||'|'||coalesce((SELECT join_nonce FROM device_keys k "
              f"WHERE k.dev_eui=d.dev_eui),'') FROM device d WHERE hex(dev_eui)='{eui}'", CHIRPSTACK_DB).split('|')
    return int(out[0]), out[1], out[2]


def radio_ready(b, vm):
    if 'EU868' not in b.gate.board.radio_regions and not b.stand_in:
        raise NotJudged('the radio model of this emulator does not run EU868')
    if not gatelib.poll(lambda: {'chirpstack-mqtt-forwarder', 'chirpstack-concentratord-sx1302'} <= guest.look(vm).running, 180, 3):
        raise NotJudged('the radio services do not run')
    time.sleep(b.QUIET)


def exchange(b, vm, name):
    """Uplink, then two downlinks, on the session of the 0.9 card."""
    radio_ready(b, vm)
    sensor = device(farm.SENSOR, 2)
    gate6.tune_in(vm, [sensor])
    count, address, nonce = device_row(vm, farm.SENSOR)
    b.gate.check(f'{name}: the new counter column starts at 0', count == 0, count)
    for number, want in ((1, 32), (2, 33)):
        queue_frame(vm, farm.SENSOR, number, port=2, data=f'0{number}')
        sensor.send(gate6.LSN50)
        frames = sensor.listen(b.WINDOW)
        b.gate.check(f'{name}: downlink {number} has the next counter and the old keys', frames == [(want, 2, f'0{number}')],
                     frames)
        now = device_row(vm, farm.SENSOR)
        b.gate.check(f'{name}: uplink {number} counts on, without a rejoin', now == (sensor.counter + 1, address, nonce), now)
    return sensor


@row('32')
def sessions(b):
    with b.guest('sessions', b.root('sessions')) as vm:
        held(b, vm, 'import')
        confirm(b, vm, 'import')
        exchange(b, vm, 'sessions')


def old_root(b, name, change=None):
    """The 0.9 card as it was put away: the same farm without anything of the import."""
    root = b.root(name)
    for path in farm.OWN | {farm.OLD_CHIRPSTACK, farm.SETTINGS}:
        (root/path).unlink(missing_ok=True)
    (root/'data/osi-import').rmdir()
    farm.write(root/'etc/osi-bootstrap.done', b'')
    if change:
        change(root)
    return root


RADIO_OFF = cases.uci('chirpstack-concentratord', 'global', 'enabled', '0')
SCHEDULED = "SELECT count(*) FROM valve_schedules WHERE enabled=1"


@row('33')
def back_before(b):
    """Back to 0.9 before the confirmation (8.3): no connection before the review, and nothing waters."""
    with b.cloud() as cloud:
        cloud.queue('UPSERT_VALVE_SCHEDULE', {
            'schedule_uuid': farm.uid(201), 'scheduleUuid': farm.uid(201), 'device_eui': farm.VALVE, 'kind': 'WEEKLY',
            'weekdays_mask': 127, 'start_time': '05:30', 'duration_minutes': 20, 'timezone': 'Europe/Zurich',
            'enabled': True, 'syncVersion': 9}, eventUuid=farm.uid(601), leasedToGateway=b.chip, aggregateType='DEVICE',
            aggregateKey=farm.VALVE)
        wifi = cases.put('etc/config/wireless', WIRELESS + f"\toption key '{WIFI_KEY}'\n")
        root = old_root(b, 'return', cases.both(RADIO_OFF, wifi))
        with b.guest('return', root, old=True, cloud=cloud, uplink=False) as vm:
            air = guest.Air(vm)
            b.settle_old(vm)
            time.sleep(b.CROSS)
            # A released 0.9 gateway does try; what counts is that nothing leaves it. The arrival below proves the observer.
            b.gate.check('before the review: nothing reaches the server', not cloud.received and not cloud.tls_failures,
                         f'{len(cloud.received)} request(s), {cloud.tls_failures} broken TLS')
            b.gate.check('before the review: no schedule is on and nothing is queued',
                         sql(vm, 'enabled', SCHEDULED) == '0' and sql(vm, 'queue', 'SELECT count(*) FROM device_queue_item',
                                                                      CHIRPSTACK_DB) == '0')
            b.gate.check('before the review: no frame', not air.listen(1), len(air.frames))
            b.connect(vm, cloud)
            arrived = gatelib.poll(lambda: sql(vm, 'enabled', SCHEDULED) == '1', b.CLOUD_SECONDS, 3)
            b.gate.check('control: with the uplink the old schedule does arrive and is switched on', arrived)
            b.gate.check('control: with the uplink the test server sees its requests', cloud.received, len(cloud.received))
            b.gate.check('with the uplink and the radio off: no frame', not air.listen(b.AIR_SECONDS), len(air.frames))
            must(vm, 'switch the radio on', 'uci set chirpstack-concentratord.@global[0].enabled=1 && uci commit '
                 'chirpstack-concentratord && /etc/init.d/chirpstack-concentratord start </dev/null >/dev/null 2>&1; true', 120)
            radio_seen(b, vm, 'control: with the radio on')


@row('34')
def back_after(b):
    """Back to 0.9 after traffic on 1.0: old counters are ignored until the valve joins again."""
    with b.guest('traffic on 1.0', b.root('traffic on 1.0')) as vm:
        held(b, vm, 'import')
        confirm(b, vm, 'import')
        radio_ready(b, vm)
        valve = device(farm.VALVE, 1)
        gate6.tune_in(vm, [valve])
        for number in (1, 2, 3):
            queue_frame(vm, farm.VALVE, number, port=2, data=f'410{number}')
            valve.send(gate6.STREGA)
            valve.listen(b.WINDOW)
        b.gate.check('1.0 reached the valve three times', len(valve.frames) == 3, valve.frames)
    old_open = lambda root: closing_add(root, farm.VALVE)       # noqa: E731
    with b.guest('back on 0.9', old_root(b, 'back on 0.9', old_open), old=True) as vm:
        b.settle_old(vm)
        radio_ready(b, vm)
        gate6.tune_in(vm, [valve])
        accepted = len(valve.frames)
        raw = guest.Air(vm)
        valve.send(gate6.STREGA)
        raw.radio = valve.air
        sent = [p for p in raw.listen(b.WINDOW) + list(valve.air.downlinks) if p[0] >> 5 in (3, 5)]
        b.gate.check('control: 0.9 does send its old opening', sent, len(sent))
        ignored = all(valve.session.downlink(p)['fcnt'] <= valve.frames[-1][0] for p in sent)
        b.gate.check('the valve ignores it, because the counter is an old one', ignored and len(valve.frames) == accepted)
        queue_frame(vm, farm.VALVE, 8, port=2, data='4105')
        joins = join(b, vm, valve, nonce=20001, enforce=False)
        b.gate.check('the valve joins again', joins == 1, joins)
        queued = sql(vm, 'queue', 'SELECT count(*) FROM device_queue_item', CHIRPSTACK_DB)
        b.gate.check('the join emptied the queue', queued == '0', queued)
        valve.frames, valve.counter = [], 0
        queue_frame(vm, farm.VALVE, 9, port=14, data='FF' * 24)
        valve.send(gate6.STREGA)
        frames = [f for f in valve.listen(b.WINDOW)]
        b.gate.check('after the join the clear arrives and no opening does',
                     [f[1:] for f in frames] == [(14, 'FF' * 24)], frames)
    b.gate.fact('bench', 'an opening that 1.0 delivered counts as uncertain: a person checks the valve (8.3, step 5)')


def closing_add(root, eui):
    with closing(sqlite3.connect(root/farm.CHIRPSTACK)) as db, db:
        farm.queue_item(db, eui)


def join(b, vm, it, nonce, enforce=True, seen=-1, limit=8):
    """Join requests with counting DevNonces until the device takes an answer; the number, 0 for never.

    A device that enforces JoinNonce takes only one above `seen`, the last it took."""
    for attempt in range(1, limit + 1):
        it.session.devnonce = nonce + attempt - 1
        it.air.send(it.session.join_request(), it.channel)
        try:
            packet = it.air.receive(b.JOIN_WINDOW, lambda p: p[:1] == b'\x20')
            answer = it.session.accept_join(packet)
        except (TimeoutError, ValueError):
            continue
        it.join_nonce = int.from_bytes(answer['appnonce'], 'little')
        if not enforce or it.join_nonce > seen:
            return attempt
    return 0


@row('35')
def joins(b):
    """A device that enforces JoinNonce: k joins on 1.0, then the attempts back on 0.9 (7.3)."""
    for k in (0, 3):
        sensor = device(farm.SENSOR, 2)
        seen = 0                    # the card was put away with join_nonce 1, so the device saw 0
        if k:
            with b.guest(f'{k} joins on 1.0', b.root(f'{k} joins on 1.0')) as vm:
                held(b, vm, 'import')
                confirm(b, vm, 'import')
                radio_ready(b, vm)
                gate6.tune_in(vm, [sensor])
                for n in range(k):
                    attempts = join(b, vm, sensor, nonce=30000 + n, seen=seen)
                    b.gate.check(f'k = {k}: join {n + 1} on 1.0 is accepted at once', attempts == 1, attempts)
                    seen = getattr(sensor, 'join_nonce', seen)
        name = f'back on 0.9 after {k} joins'
        with b.guest(name, old_root(b, name), old=True) as vm:
            b.settle_old(vm)
            radio_ready(b, vm)
            gate6.tune_in(vm, [sensor])
            attempts = join(b, vm, sensor, nonce=31000, seen=seen)
            b.gate.check(f'k = {k}: accepted at attempt {k + 1} on 0.9', attempts == k + 1, attempts)
            if k:
                continue
            # The value that is stored already, as from a device whose counter restarted.
            again_ = join(b, vm, sensor, nonce=31000, enforce=False, limit=1)
            b.gate.check('a repeated DevNonce is refused', again_ == 0, again_)
            write_sql(vm, 'flush one device', f"UPDATE device_keys SET dev_nonces='{{}}' WHERE hex(dev_eui)='{farm.SENSOR}'",
                      CHIRPSTACK_DB)
            attempts = join(b, vm, sensor, nonce=31000, enforce=False, limit=1)
            b.gate.check('after the flush of this one device the same DevNonce joins', attempts == 1, attempts)


