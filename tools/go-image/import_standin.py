#!/usr/bin/env python3
"""STAND-IN for the two programs that check an import, until the real ones exist. No gate result that used it
says anything about the shipped programs.

  check-copy ROOT    osi-edge provision check-copy ROOT (section 10.3 of the import design)
  check-source ROOT  the checks of the host tool on a consolidated 0.9 copy (4.4), before the card is written

Written from the text of the design alone. Its purpose is that the fault table (import_cases.py) and the reader
(import_contract.py) meet a program that refuses for the right reason, and a broken one that does not:
--without NAME leaves one check out, which is the failing control of that check.
"""
import argparse
from contextlib import closing
import hashlib
import json
import os
from pathlib import Path
import re
import sqlite3
import stat
import sys

sys.dont_write_bytecode = True
sys.path.insert(0, str(Path(__file__).resolve().parent))
import import_farm as farm  # noqa: E402

EUI = re.compile(r'[0-9A-F]{16}')
SHA = re.compile(r'[0-9a-f]{64}')
UUID4 = re.compile(r'[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}')
UUID = re.compile(r'[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}')
UTC = re.compile(r'\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d+)?Z')
VALVE_PROFILES = ('strega', 'strega_gen2', 'uc512')


class Refused(Exception):
    pass


def need(ok, code):
    if not ok:
        raise Refused(code)


def database(path):
    return closing(sqlite3.connect(f'file:{path}?mode=ro', uri=True))


# ---------------------------------------------------------------- the manifest (10.2)

def pairs(items):
    out = {}
    for key, value in items:
        need(key not in out, 'manifest_invalid')
        out[key] = value
    return out


def text(value, pattern):
    return isinstance(value, str) and re.fullmatch(pattern, value) is not None


def fields(value, *names):
    need(isinstance(value, dict) and set(value) == set(names), 'manifest_invalid')


def read_manifest(path):
    raw = path.read_bytes()
    need(len(raw) <= 1 << 20 and not raw.startswith(b'\xef\xbb\xbf'), 'manifest_invalid')
    try:
        m = json.loads(raw.decode('utf-8', 'strict'), object_pairs_hook=pairs)
    except ValueError:
        raise Refused('manifest_invalid') from None
    fields(m, 'createdAt', 'installationUuid', 'gatewayEui', 'sourceImageSha256', 'sourceRelease', 'boardFact',
           'files', 'rowCounts', 'loraCloudAcknowledged', 'valveExceptions')
    fields(m['boardFact'], 'macSuffix', 'source')
    fields(m['rowCounts'], 'farm', 'radio', 'chirpstack')
    need(isinstance(m['files'], list) and isinstance(m['valveExceptions'], list), 'manifest_invalid')
    for entry in m['files']:
        fields(entry, 'path', 'sha256', 'size')
        need(isinstance(entry['path'], str) and entry['path'].startswith('/') and text(entry['sha256'], SHA)
             and type(entry['size']) is int and entry['size'] >= 0, 'manifest_invalid')
        need(not any(part in ('', '.', '..') for part in entry['path'][1:].split('/'))
             and not re.search(r'[\x00-\x1f\x7f]', entry['path']), 'manifest_invalid')
    names = [entry['path'] for entry in m['files']]
    clouds = m['loraCloudAcknowledged']
    need(names and names == sorted(set(names)) and isinstance(clouds, list)
         and all(text(c, UUID) for c in clouds) and clouds == sorted(set(clouds)), 'manifest_invalid')
    need(text(m['createdAt'], UTC) and (m['installationUuid'] is None or text(m['installationUuid'], UUID4))
         and text(m['gatewayEui'], EUI) and text(m['sourceImageSha256'], SHA)
         and text(m['sourceRelease'], r'[0-9a-f]{40}') and text(m['boardFact']['macSuffix'], r'[0-9A-F]{6}')
         and m['boardFact']['source'] in ('hostname', 'access_point', 'operator'), 'manifest_invalid')
    for name, table in m['rowCounts'].items():
        need(isinstance(table, dict) and all(type(n) is int and n >= 0 for n in table.values())
             or name == 'radio' and table is None, 'manifest_invalid')
    seen = set()
    for e in m['valveExceptions']:
        fields(e, 'deviceEui', 'kind', 'recordedBy', 'approvedBy', 'recordedAt')
        need(e['approvedBy'] != '', 'exception_unapproved')
        need(text(e['deviceEui'], EUI) and e['deviceEui'] not in seen and e['kind'] == 'water_shut'
             and all(text(e[k], r'[^\x00-\x1f\x7f]{1,80}') for k in ('recordedBy', 'approvedBy'))
             and text(e['recordedAt'], UTC) and e['recordedAt'] <= m['createdAt'], 'manifest_invalid')
        seen.add(e['deviceEui'])
    return m


def check_files(root, m):
    listed = {entry['path'][1:]: entry for entry in m['files']}
    for name, entry in listed.items():
        path = root/name
        try:
            info = path.lstat()
        except OSError:
            raise Refused('file_mismatch') from None
        need(stat.S_ISREG(info.st_mode) and info.st_size == entry['size'] and info.st_uid == info.st_gid == 0
             and not info.st_mode & 0o022, 'file_mismatch')
        need(hashlib.sha256(path.read_bytes()).hexdigest() == entry['sha256'], 'file_mismatch')
    secrets = {farm.ENV, farm.OLD_CHIRPSTACK, farm.SETTINGS, 'data/db/osi_auth_token_secret'}
    need({farm.FARM, farm.CHIRPSTACK, farm.ENV} <= set(listed), 'file_mismatch')
    for name in secrets | farm.OWN:
        if (root/name).exists():
            info = (root/name).stat()
            need(info.st_mode & 0o777 == 0o600 and info.st_uid == info.st_gid == 0, 'file_mismatch')
    for folder, bad in (('data/db', 0o022), ('srv/chirpstack', 0o022), ('srv/node-red', 0o077)):
        info = (root/folder).stat()
        need(info.st_uid == 0 and not info.st_mode & bad, 'file_mismatch')
    known = set(listed) | farm.OWN | {farm.OLD_CHIRPSTACK, farm.SETTINGS}
    for path in (root/'data/osi-import').rglob('*'):
        need(str(path.relative_to(root)) in known, 'file_mismatch')


def check_state(root):
    need((root/farm.IMPORT_HOLD).is_file() and (root/farm.RECOVERY_HOLD).is_file() and (root/farm.MANIFEST).is_file()
         and not any((root/(farm.MANIFEST + end)).exists() for end in ('.checked', '.started'))
         and not (root/'data/osi-import/confirmed.json').exists(), 'hold_state_invalid')


# ---------------------------------------------------------------- the databases

def objects(db):
    return [(kind, name, table, re.sub(r'\s+', ' ', sql or '')) for kind, name, table, sql in
            db.execute("SELECT type,name,tbl_name,sql FROM sqlite_master WHERE name NOT LIKE 'sqlite_%' ORDER BY 1,2")]


def check_schema(path):
    """The farm database against the shipped seed: ledger, objects and stored fingerprints."""
    ledger = 'SELECT version,name,checksum,status FROM schema_migrations ORDER BY version'
    prints = 'SELECT * FROM schema_object_fingerprints ORDER BY 1,2'
    try:
        with database(path) as db, database(farm.SEED) as seed:
            if any(db.execute(q).fetchall() != seed.execute(q).fetchall() for q in (ledger, prints)) \
                    or objects(db) != objects(seed):
                raise Refused('schema_mismatch')
    except sqlite3.OperationalError:
        raise Refused('schema_mismatch') from None


def check_integrity(path):
    try:
        with database(path) as db:
            need(db.execute('PRAGMA integrity_check').fetchall() == [('ok',)]
                 and not db.execute('PRAGMA foreign_key_check').fetchall(), 'integrity_failed')
    except sqlite3.DatabaseError:
        raise Refused('integrity_failed') from None


def was_linked(db):
    return any(db.execute(q).fetchone() for q in (
        'SELECT 1 FROM sync_link_state', "SELECT 1 FROM users WHERE server_linked_at IS NOT NULL OR auth_mode<>'local'",
        "SELECT 1 FROM applied_commands WHERE originator='cloud'", 'SELECT 1 FROM command_ack_outbox',
        'SELECT 1 FROM sync_outbox WHERE delivered_at IS NOT NULL'))


def check_identity(root, wanted=None):
    """4.4 step 5; wanted is the manifest on the card, None on the host."""
    cloud = section(root, 'osi-server', 'osi_server')
    with database(root/farm.FARM) as db:
        row = db.execute('SELECT installation_uuid,current_gateway_device_eui,recovery_state '
                         'FROM installation_identity').fetchone()
        links = db.execute('SELECT installation_uuid,gateway_device_eui FROM sync_link_state').fetchall()
        need(row is not None or not was_linked(db), 'uuid_missing')
    stored = row[0] if row else None
    need(all(uuid is None or uuid == stored for uuid, _ in links), 'uuid_mismatch')
    need(wanted is None or wanted['installationUuid'] == stored, 'uuid_mismatch')
    need(row is None or row[2] == 'ACTIVE', 'recovery_active')
    chipset = section(root, 'chirpstack-concentratord', 'global').get('chipset')
    radio = section(root, 'chirpstack-concentratord', chipset).get('gateway_id') if chipset in ('sx1301', 'sx1302') else None
    euis = {cloud.get('device_eui')} | {eui for _, eui in links} | ({row[1]} if row else set()) \
        | ({radio} if radio else set()) | ({wanted['gatewayEui']} if wanted else set())
    need(len(euis) == 1 and None not in euis and cloud.get('device_eui_confidence') != 'provisional', 'eui_mismatch')


def section(root, package, kind):
    try:
        return next((o for k, _, o in farm.read_uci(root/'etc/config'/package) if k == kind), {})
    except (OSError, ValueError):
        return {}


def check_region(root):
    radio = section(root, 'chirpstack-concentratord', 'global').get('chipset')
    need(radio in ('sx1301', 'sx1302'), 'region_unsupported')
    active = section(root, 'chirpstack-concentratord', radio)
    need((active.get('region'), active.get('channel_plan')) == ('EU868', 'eu868')
         and section(root, 'chirpstack', 'network').get('enabled_regions') == ['eu868']
         and section(root, 'chirpstack-mqtt-forwarder', 'mqtt').get('topic_prefix') == 'eu868', 'region_unsupported')
    with database(root/farm.CHIRPSTACK) as db:
        need(not db.execute("SELECT 1 FROM device_profile WHERE region<>'EU868' OR "
                            "coalesce(region_config_id,'') NOT IN ('','eu868')").fetchone(), 'region_unsupported')


UNSAFE = {
    'expectation': "SELECT 1 FROM valve_actuation_expectations WHERE reconciliation_state IN "
                   "('PENDING_OBSERVATION','OBSERVED_RUNNING')",
    'intent': "SELECT 1 FROM valve_once_dispatch_intents WHERE state IN ('PENDING','ATTEMPTED','UNKNOWN')",
    'occurrence': "SELECT 1 FROM irrigation_occurrences WHERE state IN ('PENDING','CLAIMED','RESERVED','ATTEMPTED',"
                  "'UNKNOWN')",
    'sent': "SELECT 1 FROM irrigation_occurrences o WHERE state='SENT' AND NOT EXISTS (SELECT 1 FROM "
            'valve_actuation_expectations e WHERE e.command_id=o.command_id AND e.observed_close_at IS NOT NULL)',
    'push': "SELECT 1 FROM valve_schedule_pushes WHERE state='QUEUED'",
    'snapshot': "SELECT 1 FROM app_settings WHERE key LIKE 'valve\\_snapshot\\_pending:%' ESCAPE '\\'",
    'weekly': "SELECT 1 FROM valve_schedules WHERE kind='WEEKLY' AND enabled<>0 AND deleted_at IS NULL",
    'once': "SELECT 1 FROM valve_schedules WHERE kind='ONCE' AND once_state='PENDING' AND deleted_at IS NULL",
    'trigger': 'SELECT 1 FROM irrigation_schedules WHERE enabled<>0 AND deleted_at IS NULL',
    'policy': 'SELECT 1 FROM irrigation_policies WHERE enabled<>0 AND deleted_at IS NULL',
}


def check_water(root, exceptions, skip=()):
    profiles = [farm.IDS[f'chirpstack_profile_{name}'] for name in VALVE_PROFILES]
    cloud = section(root, 'osi-server', 'osi_server')
    profiles = [cloud.get(f'chirpstack_profile_{name}', p) for name, p in zip(VALVE_PROFILES, profiles)]
    marks = ','.join('?'*len(profiles))
    with database(root/farm.CHIRPSTACK) as db:
        need('queue' in skip or not db.execute('SELECT 1 FROM device_queue_item q JOIN device d USING(dev_eui) WHERE '
                                               f'd.device_profile_id IN ({marks})', profiles).fetchone(),
             'water_pending')
        valves = {eui.hex().upper() for eui, in
                  db.execute(f'SELECT dev_eui FROM device WHERE device_profile_id IN ({marks})', profiles)}
    with database(root/farm.FARM) as db:
        for name, query in UNSAFE.items():
            need(name in skip or not db.execute(query).fetchone(), 'water_pending')
        valves |= {eui.upper() for eui, in db.execute("SELECT deveui FROM devices WHERE type_id IN "
                                                      "('STREGA_VALVE','MILESIGHT_UC512') AND deleted_at IS NULL")}
        for eui in valves - set(exceptions):
            need('cleared' in skip or cleared(db, eui), 'valve_uncertain')


def cleared(db, eui):
    """3.2: the newest row of every slot is a positive answer to an empty plan."""
    generation = (db.execute('SELECT strega_generation FROM valve_settings WHERE device_eui=?', (eui,)).fetchone()
                  or ('GEN1',))[0]
    purpose, slots, payload, answer = (('DAYMASK_PLAN', [None], '80', 1) if generation == 'GEN2'
                                       else ('WEEKDAY_PLAN', range(7), 'FF'*24, 0))
    for slot in slots:
        row = db.execute('SELECT payload_hex,state,ack_status,acked_at>queued_at FROM valve_schedule_pushes WHERE '
                         'upper(device_eui)=? AND purpose=? AND weekday IS ? ORDER BY queued_at DESC, rowid DESC',
                         (eui, purpose, slot)).fetchone()
        if row is None or (row[0].upper(), row[1], row[2], row[3]) != (payload, 'ACKED', answer, 1):
            return False
    return True


# ---------------------------------------------------------------- the two programs

def check_copy(root, without):
    def step(name, function, *args):
        if name not in without:
            return function(*args)
    step('state', check_state, root)
    m = read_manifest(root/farm.MANIFEST) if 'manifest' not in without else json.loads((root/farm.MANIFEST).read_text())
    step('files', check_files, root, m)
    step('integrity', check_integrity, root/farm.FARM)
    step('schema', check_schema, root/farm.FARM)
    step('integrity', check_integrity, root/farm.CHIRPSTACK)
    step('identity', check_identity, root, m)
    step('water', check_water, root, [e['deviceEui'] for e in m['valveExceptions']],
         [name[6:] for name in without if name.startswith('water:')])
    step('region', check_region, root)


def check_source(root, without, acknowledged=()):
    """4.4 on the host: what check-copy does not look at, then what both look at."""
    def step(name, function, *args):
        if name not in without:
            function(*args)

    def release():
        cloud = section(root, 'osi-server', 'osi_server')
        with database(root/farm.FARM) as db, database(farm.SEED) as seed:
            last = 'SELECT max(version) FROM schema_migrations'
            need(cloud.get('firmware_version') == '0.9.0' and db.execute(last).fetchone() == seed.execute(last).fetchone(),
                 'source_release_mismatch')
        with database(root/farm.CHIRPSTACK) as db:
            need(db.execute('SELECT count(*),max(version) FROM __diesel_schema_migrations').fetchone()
                 == (5, '20250127100007'), 'source_release_mismatch')

    def ids():
        cloud = section(root, 'osi-server', 'osi_server')
        env = dict(line.split('=', 1) for line in (root/farm.ENV).read_text().splitlines() if '=' in line)
        need(all(cloud.get(k) and cloud[k] == env.get(k.upper()) for k in farm.IDS), 'ids_missing')

    def tenants():
        with database(root/farm.CHIRPSTACK) as db:
            cloud = section(root, 'osi-server', 'osi_server')
            rows = [db.execute('SELECT tenant_id FROM application WHERE id=?', (cloud[k],)).fetchone()
                    for k in list(farm.IDS)[:3]]
        need(None not in rows and len(set(rows)) == 1 and rows[0][0], 'tenant_mismatch')

    def profiles():
        with database(root/farm.CHIRPSTACK) as db:
            need(not db.execute('SELECT 1 FROM device_profile WHERE supports_class_c<>0').fetchone(), 'class_c_present')
            need(not db.execute('SELECT 1 FROM device_profile WHERE supports_class_b<>0').fetchone(), 'profile_unsafe')
            used = list(farm.IDS.values())[3:]
            need(not db.execute('SELECT 1 FROM device_profile WHERE (supports_otaa<>1 OR flush_queue_on_activate<>1) '
                                f'AND id IN ({",".join("?"*len(used))})', used).fetchone(), 'profile_unsafe')

    def lora_cloud():
        with database(root/farm.CHIRPSTACK) as db:
            rows = [r for r, in db.execute("SELECT application_id FROM application_integration WHERE kind='LoraCloud' "
                                           'ORDER BY application_id')]
        need(rows == list(acknowledged), 'loracloud_unacknowledged')

    def network():
        allowed = {'loopback', 'lan', 'wan', 'wan6', 'wwan'}
        for kind, name, options in farm.read_uci(root/'etc/config/network') if (root/'etc/config/network').exists() else ():
            need(kind in ('globals', 'device', 'interface') and (kind != 'interface' or name in allowed)
                 and options.get('proto', 'static') in ('static', 'dhcp', 'dhcpv6')
                 and options.get('type') not in ('8021q', '8021ad'), 'network_unsupported')

    def dirty():
        need(all((root/name).is_file() for name in (farm.FARM, farm.CHIRPSTACK, farm.ENV))
             and not any((root/(name + end)).exists() for name in (farm.FARM, farm.CHIRPSTACK)
                         for end in ('-wal', '-shm', '-journal')), 'source_dirty')

    step('dirty', dirty)
    for name in (farm.FARM, farm.CHIRPSTACK):
        step('integrity', check_integrity, root/name)
    step('release', release)
    step('schema', check_schema, root/farm.FARM)
    step('identity', check_identity, root)
    step('ids', ids)
    step('tenant', tenants)
    step('profiles', profiles)
    step('region', check_region, root)
    step('loracloud', lora_cloud)
    step('network', network)
    step('water', check_water, root, (), [name[6:] for name in without if name.startswith('water:')])


def main(argv=None):
    p = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    p.add_argument('command', choices=('check-copy', 'check-source'))
    p.add_argument('root', type=Path)
    p.add_argument('--acknowledged', action='append', default=[], help='application of a LoraCloud row (check-source)')
    p.add_argument('--without', action='append', default=[], help='leave this check out: a control that must fail')
    a = p.parse_args(argv)
    if not a.root.is_dir():
        p.error('no such folder')
    try:
        if a.command == 'check-copy':
            check_copy(a.root, a.without)
        else:
            check_source(a.root, a.without, sorted(a.acknowledged))
    except Refused as refusal:
        print(f'OSI_IMPORT REFUSED {refusal}')
        return 1
    except (OSError, sqlite3.Error, KeyError, TypeError, ValueError) as error:
        print(f'{type(error).__name__}: {error}', file=sys.stderr)
        print('OSI_IMPORT REFUSED internal_error')
        return 1
    print('OSI_IMPORT CHECK_COPY OK')
    return 0


if __name__ == '__main__':
    os.umask(0o077)
    sys.exit(main())
