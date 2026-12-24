"""The faults the import must refuse, as changes to a good copy, with the code each has to give.

Rows are those of section 12.2 of the import design. A case names the program that has to refuse, the change, the
expected code and the check of the stand-in whose absence is the failing control. `sealed` cases get a fresh
manifest after the change, so that the fault itself is found and not the changed hash.

The programs are called as in 10.3: one argument, the folder that stands for the card's root. They run in a user
namespace in which the caller is root, because the owner of each file is one of the checks.
"""
from collections import namedtuple
from concurrent.futures import ThreadPoolExecutor
from contextlib import closing
import json
from pathlib import Path
import shutil
import sqlite3
import subprocess
import sys

import import_contract as contract
import import_farm as farm

CHECK, HOST = 'check-copy', 'check-source'
OK = 'OK'
AS_ROOT = ('unshare', '--map-root-user', '--map-auto')
STAND_IN = (sys.executable, '-B', str(farm.HERE/'import_standin.py'))

Case = namedtuple('Case', 'row name programs change code control sealed arguments', defaults=(True, ()))


# ---------------------------------------------------------------- how a copy is changed

def sql(database, text, *values, foreign_keys=True):
    def change(root):
        with closing(sqlite3.connect(root/database, isolation_level=None)) as db:
            db.execute(f'PRAGMA foreign_keys={int(foreign_keys)}')
            if values:
                db.execute(text, values)
            else:
                db.executescript(text)
            if db.total_changes == 0 and not text.startswith(('DROP', 'CREATE', 'ALTER')):
                raise AssertionError(f'the change did nothing: {text[:80]}')
    return change


def in_farm(text, **options):
    return sql(farm.FARM, text, **options)


def in_chirpstack(text, **options):
    return sql(farm.CHIRPSTACK, text, **options)


def uci(package, kind, option, value):
    return lambda root: farm.change_uci(root, package, kind, option, value)


def manifest(change, raw=False):
    """Change the manifest itself: a function of its JSON object, or of its bytes."""
    def apply(root):
        path = root/farm.MANIFEST
        if raw:
            new = change(path.read_bytes())
        else:
            data = json.loads(path.read_text())
            change(data)
            new = json.dumps(data)
        farm.write(path, new)
    return apply


def fields(**values):
    return manifest(lambda data: data.update(values))


def seal_with(**values):
    return lambda root: farm.seal(root, **values)


def both(*changes):
    def apply(root):
        for change in changes:
            change(root)
    return apply


def append(name, data=b'\n'):
    def apply(root):
        with (root/name).open('ab') as f:
            f.write(data)
    return apply


def remove(name):
    return lambda root: (root/name).unlink()


def put(name, content=b'', mode=0o600):
    return lambda root: farm.write(root/name, content, mode)


def mode(name, bits):
    return lambda root: (root/name).chmod(bits)


def owner(name):
    return lambda root: subprocess.run([*AS_ROOT, 'chown', '1:1', root/name], check=True)


def rename(old, new):
    return lambda root: (root/old).rename(root/new)


def damage(root):
    """Overwrite the first page of a table that no other check reads."""
    with closing(sqlite3.connect(root/farm.FARM)) as db:
        size, = db.execute('PRAGMA page_size').fetchone()
        page, = db.execute("SELECT rootpage FROM sqlite_master WHERE name='gateway_health_samples'").fetchone()
    with (root/farm.FARM).open('r+b') as f:
        f.seek((page - 1) * size)
        f.write(b'\xa5' * size)


# ---------------------------------------------------------------- the table

def table():
    cases = [Case(1, 'a good copy', (CHECK, HOST), lambda root: None, OK, None)]
    add = cases.append

    # Row 4: the copy was changed.
    for name, change in (
            ('a table is missing', in_farm('DROP TABLE farms')),
            ('one ledger row is missing', in_farm('DELETE FROM schema_migrations WHERE version=40')),
            ('one ledger row differs', in_farm("UPDATE schema_migrations SET checksum='0' WHERE version=40")),
            ('one trigger is missing', in_farm('DROP TRIGGER trg_sync_device_data_dirty_au')),
            ('one stored fingerprint differs', in_farm(
                "UPDATE schema_object_fingerprints SET fingerprint='0' WHERE rowid=1"))):
        add(Case(4, name, (CHECK, HOST), change, 'schema_mismatch', 'schema'))
    add(Case(4, 'the farm has another installation UUID than the manifest', (CHECK,), in_farm(
        f"UPDATE installation_identity SET installation_uuid='{farm.OTHER_INSTALLATION}';"
        f"UPDATE sync_link_state SET installation_uuid='{farm.OTHER_INSTALLATION}'"), 'uuid_mismatch', 'identity'))
    add(Case(4, 'the manifest has another gateway EUI', (CHECK,), fields(gatewayEui='0016C001F1000002'),
             'eui_mismatch', 'identity', False))
    for name, change in (
            ('one byte of a file is added', append(farm.ENV)),
            ('one byte of a file differs', put('srv/node-red/flows.json', '{}\n')),
            ('a listed file is missing', remove('srv/node-red/flows_cred.json')),
            ('a file has another owner', owner(farm.CHIRPSTACK)),
            ('the farm database is writable by others', mode(farm.FARM, 0o666)),
            ('a secret is readable by others', mode(farm.ENV, 0o644)),
            ('the database folder is writable by others', mode('data/db', 0o777)),
            ('the credential folder is open to others', mode('srv/node-red', 0o755)),
            ('a file nobody listed', put('data/osi-import/extra')),
            ('a listed file is a link', both(remove('srv/node-red/flows.json'), lambda root: (
                root/'srv/node-red/flows.json').symlink_to('flows_cred.json')))):
        add(Case(4, name, (CHECK,), change, 'file_mismatch', 'files', False))
    for name, change in manifest_faults():
        add(Case(4, f'manifest: {name}', (CHECK,), change, 'manifest_invalid', 'manifest', False))
    for name, change in (
            ('no import hold', remove(farm.IMPORT_HOLD)),
            ('no recovery hold', remove(farm.RECOVERY_HOLD)),
            ('the manifest was checked before', rename(farm.MANIFEST, farm.MANIFEST + '.checked')),
            ('stage A was started before', rename(farm.MANIFEST, farm.MANIFEST + '.started')),
            ('two manifest names', put(farm.MANIFEST + '.checked')),
            ('confirmed before', put('data/osi-import/confirmed.json', '{}'))):
        add(Case(4, f'holds: {name}', (CHECK,), change, 'hold_state_invalid', 'state', False))
    add(Case(4, 'a damaged page', (CHECK, HOST), damage, 'integrity_failed', 'integrity'))
    add(Case(4, 'a row that points nowhere', (CHECK, HOST), in_farm(
        "INSERT INTO device_data(deveui,swt_1) VALUES('A840410000000099',1)", foreign_keys=False),
        'integrity_failed', 'integrity'))

    # Row 5: watering that could still happen, one at a time.
    for name, change, control in water_faults():
        add(Case(5, name, (CHECK, HOST), change, 'water_pending', f'water:{control}'))
    for name, change in (
            ('a valve without any answer', in_farm('DELETE FROM valve_schedule_pushes')),
            ('one weekday without an answer', in_farm('DELETE FROM valve_schedule_pushes WHERE weekday=3')),
            ('a negative answer', in_farm('UPDATE valve_schedule_pushes SET ack_status=1 WHERE weekday=3')),
            ('a program that is not empty', in_farm(
                f"UPDATE valve_schedule_pushes SET payload_hex='05301420{'FF'*20}' WHERE weekday=3")),
            ('an older clear, then a failed push', in_farm(
                'INSERT INTO valve_schedule_pushes(push_id,device_eui,purpose,weekday,fport,payload_hex,state,queued_at) '
                f"VALUES('gate-late','{farm.VALVE}','WEEKDAY_PLAN',3,17,'00','FAILED','2026-12-20 09:30:00')")),
            ('a valve that only ChirpStack knows', new_valve('uc512'))):
        add(Case(5, name, (CHECK, HOST), change, 'valve_uncertain', 'water:cleared'))
    exception = dict(deviceEui=farm.VALVE, kind='water_shut', recordedBy='Test Person', approvedBy='Test Approver',
                     recordedAt='2026-12-20T09:00:00Z')
    clear_nothing = in_farm('DELETE FROM valve_schedule_pushes')
    add(Case(5, 'an uncertain valve with an approved exception', (CHECK,),
             both(clear_nothing, seal_with(valveExceptions=[exception])), OK, None, False))
    add(Case(5, 'an uncertain valve with an unapproved exception', (CHECK,),
             both(clear_nothing, seal_with(valveExceptions=[exception | {'approvedBy': ''}])),
             'exception_unapproved', 'manifest', False))
    add(Case(5, 'a queued frame for a sensor is no watering', (CHECK, HOST), queued(farm.SENSOR), OK, None))

    # Row 7: what the host refuses.
    lora = ("INSERT INTO application_integration VALUES('{}','LoraCloud','2026-12-01 08:00:00','2026-12-01 08:00:00','{{}}')")
    first, second = sorted(list(farm.IDS.values())[:2])
    two = in_chirpstack(lora.format(first) + ';' + lora.format(second))
    profile = farm.IDS['chirpstack_profile_kiwi']
    foreign = foreign_profile()
    for name, change, code, control, *arguments in (
            ('a Class C profile', in_chirpstack('UPDATE device_profile SET supports_class_c=1 WHERE id='
                                                f"'{profile}'"), 'class_c_present', 'profiles'),
            ('a Class B profile', in_chirpstack('UPDATE device_profile SET supports_class_b=1 WHERE id='
                                                f"'{profile}'"), 'profile_unsafe', 'profiles'),
            ('a profile without queue flush on join', in_chirpstack(
                f"UPDATE device_profile SET flush_queue_on_activate=0 WHERE id='{profile}'"), 'profile_unsafe', 'profiles'),
            ('a profile without OTAA', in_chirpstack(
                f"UPDATE device_profile SET supports_otaa=0 WHERE id='{profile}'"), 'profile_unsafe', 'profiles'),
            ('two tenants', both(in_chirpstack(
                'INSERT INTO tenant(id,created_at,updated_at,name,description,can_have_gateways,max_device_count,'
                "max_gateway_count,private_gateways_up) SELECT '{0}',created_at,updated_at,'Other','',1,0,0,0 FROM tenant;"
                "UPDATE application SET tenant_id='{0}' WHERE id='{1}'".format(farm.uid(501), first))),
             'tenant_mismatch', 'tenant'),
            ('an application is missing', in_chirpstack(
                f"DELETE FROM application WHERE id='{farm.IDS['chirpstack_app_field_tester']}'"), 'tenant_mismatch', 'tenant'),
            ('an empty tenant', in_chirpstack(
                'INSERT INTO tenant(id,created_at,updated_at,name,description,can_have_gateways,max_device_count,'
                "max_gateway_count,private_gateways_up) SELECT '',created_at,updated_at,'Empty','',1,0,0,0 FROM tenant;"
                "UPDATE application SET tenant_id=''"), 'tenant_mismatch', 'tenant'),
            ('a saved id is missing', uci('osi-server', 'osi_server', 'chirpstack_profile_sdi12', None), 'ids_missing', 'ids'),
            ('a saved id differs between the two stores', uci('osi-server', 'osi_server', 'chirpstack_profile_sdi12',
                                                              farm.uid(99)), 'ids_missing', 'ids'),
            ('an older release', uci('osi-server', 'osi_server', 'firmware_version', '0.8.1'),
             'source_release_mismatch', 'release'),
            ('a ChirpStack that is newer than 4.12.1', in_chirpstack(
                "INSERT INTO __diesel_schema_migrations(version) VALUES('20250605110620')"),
             'source_release_mismatch', 'release'),
            ('a VPN interface', network("config interface 'vpn'\n\toption proto 'wireguard'\n"), 'network_unsupported', 'network'),
            ('an extra route', network("config route\n\toption target '10.0.0.0/8'\n"), 'network_unsupported', 'network'),
            ('a LoraCloud row that nobody acknowledged', two, 'loracloud_unacknowledged', 'loracloud'),
            ('one acknowledged application too few', two, 'loracloud_unacknowledged', 'loracloud', first),
            ('one acknowledged application too many', two, 'loracloud_unacknowledged', 'loracloud', first, second,
             farm.IDS['chirpstack_app_field_tester']),
            ('LoraCloud rows with the exact list', two, OK, None, first, second)):
        words = [w for a in arguments for w in ('--acknowledged', a)]
        add(Case(7, name, (HOST,), change, code, control, True, words))
    add(Case(7, 'an empty overlay', (HOST,), remove(farm.CHIRPSTACK), 'source_dirty', 'dirty', False))
    add(Case(7, 'a write-ahead log beside the consolidated copy', (HOST,), put(farm.FARM + '-wal'), 'source_dirty',
             'dirty', False))

    # Row 7, region: every value of 4.4 alone, in both programs.
    places = [('chirpstack-concentratord', 'sx1302', 'region', 'US915'),
              ('chirpstack-concentratord', 'sx1302', 'channel_plan', 'us915_0'),
              ('chirpstack', 'network', 'enabled_regions', ['us915_0']),
              ('chirpstack-mqtt-forwarder', 'mqtt', 'topic_prefix', 'us915_0')]
    regions = [(f'{kind}.{option} {word}', uci(package, kind, option, value))
               for package, kind, option, other in places
               for word, value in (('is another region', other), ('is missing', None))]
    regions += [('two enabled regions', uci('chirpstack', 'network', 'enabled_regions', ['eu868', 'us915_0'])),
                ('the region in lower case', uci('chirpstack-concentratord', 'sx1302', 'region', 'eu868')),
                ('no chipset', uci('chirpstack-concentratord', 'global', 'chipset', '')),
                ('the 2g4 chipset', uci('chirpstack-concentratord', 'global', 'chipset', '2g4')),
                ('an OSI profile', in_chirpstack(f"UPDATE device_profile SET region='US915' WHERE id='{profile}'")),
                ('a profile OSI did not make', both(foreign, in_chirpstack(
                    f"UPDATE device_profile SET region='US915' WHERE id='{farm.uid(502)}'"))),
                ('region_config_id us915_0 in such a profile', both(foreign, in_chirpstack(
                    f"UPDATE device_profile SET region_config_id='us915_0' WHERE id='{farm.uid(502)}'")))]
    for name, change in regions:
        add(Case(7, f'region: {name}', (CHECK, HOST), change, 'region_unsupported', 'region'))
    add(Case(7, 'region: an EU868 profile OSI did not make', (CHECK, HOST), foreign, OK, None))

    # Row 10, the part a file check can see: an SX1301 has no EUI of its own.
    def sx1301(eui):
        return both(uci('chirpstack-concentratord', 'global', 'chipset', 'sx1301'),
                    uci('chirpstack-concentratord', 'sx1301', 'gateway_id', eui))
    add(Case(10, 'a correct SX1301', (CHECK, HOST), sx1301(farm.GATEWAY), OK, None))
    add(Case(10, 'an SX1301 with another saved EUI', (CHECK, HOST), sx1301('0016C001F1000002'), 'eui_mismatch', 'identity'))
    add(Case(10, 'a provisional EUI', (CHECK, HOST), uci('osi-server', 'osi_server', 'device_eui_confidence',
                                                        'provisional'), 'eui_mismatch', 'identity'))

    # Row 15: the installation UUID.
    no_row = in_farm('DELETE FROM installation_identity')
    # 0.9 removes the MQTT account when it unlinks (MQTT_KEYS in osi-installation-helper); osi-edge judges the link by it.
    unlinked = both(*(uci('osi-server', 'osi_server', key, None) for key in ('server_host', 'mqtt_password', 'mqtt_broker_url')),
                    in_farm("UPDATE sync_link_state SET linked=0,server_url=NULL; UPDATE users SET auth_mode='local'"))
    add(Case(15, 'a linked farm without its identity row', (CHECK, HOST), both(no_row, seal_with(installationUuid=None)),
             'uuid_missing', 'identity', False))
    add(Case(15, 'an unlinked farm without its identity row', (CHECK, HOST),
             both(no_row, unlinked, seal_with(installationUuid=None)), 'uuid_missing', 'identity', False))
    add(Case(15, 'another UUID in the link state', (CHECK, HOST), in_farm(
        f"UPDATE sync_link_state SET installation_uuid='{farm.OTHER_INSTALLATION}'"), 'uuid_mismatch', 'identity'))
    for state in ('RESTORING', 'RECONCILING', 'BLOCKED'):
        add(Case(15, f'recovery state {state}', (CHECK, HOST), in_farm(
            f"UPDATE installation_identity SET recovery_state='{state}',recovery_operation_uuid='{farm.uid(503)}'"),
            'recovery_active', 'identity'))
    add(Case(15, 'an unlinked farm keeps its UUID', (CHECK, HOST), unlinked, OK, None))
    add(Case(15, 'a farm that was never linked', (CHECK, HOST), never_linked, OK, None, False))
    add(Case(15, 'a manifest without the UUID the farm has', (CHECK,), fields(installationUuid=None), 'uuid_mismatch',
             'identity', False))
    return cases


def manifest_faults():
    def entry(change):
        return manifest(lambda data: change(data['files']))
    exception = dict(deviceEui=farm.VALVE, kind='water_shut', recordedBy='Test Person', approvedBy='Test Approver',
                     recordedAt='2026-12-20T09:00:00Z')
    yield 'a key twice', manifest(lambda b: b.replace(b'{', b'{"createdAt":"2026-12-20T10:00:00Z",', 1), raw=True)
    yield 'a key twice in a nested object', manifest(
        lambda b: b.replace(b'"macSuffix"', b'"macSuffix":"123456","macSuffix"', 1), raw=True)
    yield 'an unknown key', fields(note='x')
    yield 'an unknown key in a file entry', entry(lambda files: files[0].update(mode='0600'))
    yield 'a missing key', manifest(lambda data: data.pop('rowCounts'))
    yield 'a wrong type', fields(createdAt=20261220)
    yield 'a byte-order mark', manifest(lambda b: b'\xef\xbb\xbf' + b, raw=True)
    yield 'a second object', manifest(lambda b: b + b'{}', raw=True)
    yield 'no JSON', manifest(lambda b: b'manifest', raw=True)
    yield 'invalid UTF-8', manifest(lambda b: b.replace(b'hostname', b'host\xffname'), raw=True)
    yield 'more than 1 MiB', manifest(lambda b: b + b' ' * (1 << 20), raw=True)
    yield 'a time with another zone', fields(createdAt='2026-12-20T11:00:00+01:00')
    yield 'an upper-case UUID', fields(installationUuid=farm.INSTALLATION.upper())
    yield 'a UUID of version 1', fields(installationUuid='3f0a1c52-7d44-1b1e-9a35-0c5d1e2f3a4b')
    yield 'a lower-case EUI', fields(gatewayEui=farm.GATEWAY.lower())
    yield 'an unknown board source', fields(boardFact={'macSuffix': farm.MAC_SUFFIX, 'source': 'guess'})
    yield 'no files', fields(files=[])
    yield 'files out of order', entry(lambda files: files.reverse())
    yield 'a path twice', entry(lambda files: files.insert(0, files[0]))
    yield 'a path that leaves the folder', entry(lambda files: files[0].update(path='/data/../etc/shadow'))
    yield 'a negative size', entry(lambda files: files[0].update(size=-1))
    yield 'an unsorted LoraCloud list', fields(loraCloudAcknowledged=[farm.uid(2), farm.uid(1)])
    yield 'an exception recorded after the copy', fields(
        valveExceptions=[exception | {'recordedAt': '2026-12-20T10:00:01Z'}])
    yield 'an exception for the same valve twice', fields(valveExceptions=[exception, exception])
    yield 'an unknown kind of exception', fields(valveExceptions=[exception | {'kind': 'bluetooth'}])


def queued(eui):
    def change(root):
        with closing(sqlite3.connect(root/farm.CHIRPSTACK)) as db, db:
            farm.queue_item(db, eui)
    return change


def new_valve(profile, eui='A840410000000003'):
    """A valve ChirpStack has and the farm database does not."""
    def change(root):
        with closing(sqlite3.connect(root/farm.CHIRPSTACK)) as db, db:
            farm.add_device(db, eui, farm.IDS['chirpstack_app_actuators'], farm.IDS[f'chirpstack_profile_{profile}'])
    return change


def foreign_profile():
    def change(root):
        with closing(sqlite3.connect(root/farm.CHIRPSTACK)) as db, db:
            farm.add_profile(db, farm.uid(502), 'not from OSI')
    return change


def network(extra):
    def change(root):
        path = root/'etc/config/network'
        farm.write(path, (path.read_text() if path.is_file() else "config interface 'lan'\n\toption proto 'static'\n\n") + extra)
    return change


def never_linked(root):
    farm.make_farm(root/farm.FARM, linked=False)
    farm.seal(root, installationUuid=None)


def water_faults():
    yield 'a queued frame for a valve', queued(farm.VALVE), 'queue'
    yield 'a queued frame for a valve the farm does not know', both(
        new_valve('strega_gen2'), queued('A840410000000003')), 'queue'
    for state in ('PENDING_OBSERVATION', 'OBSERVED_RUNNING'):
        yield f'an opening in {state}', in_farm(
            f"UPDATE valve_actuation_expectations SET reconciliation_state='{state}'"), 'expectation'
    for state in ('PENDING', 'ATTEMPTED', 'UNKNOWN'):
        yield f'a one-time open in {state}', in_farm(
            f"INSERT INTO valve_once_dispatch_intents(schedule_uuid,device_eui,command_id,state) VALUES('{farm.uid(504)}',"
            f"'{farm.VALVE}','9002','{state}')"), 'intent'
    occurrence = ("INSERT INTO irrigation_occurrences(schedule_uuid,local_date,local_time,device_eui,due_at,command_id,state)"
                  " VALUES('{}','2026-12-20','05:30','{}','2026-12-20T04:30:00.000Z','9003','{}')")
    for state in ('PENDING', 'CLAIMED', 'RESERVED', 'ATTEMPTED', 'UNKNOWN'):
        yield f'a conditional opening in {state}', in_farm(occurrence.format(farm.uid(505), farm.VALVE, state)), 'occurrence'
    yield 'a sent conditional opening without a close', in_farm(
        occurrence.format(farm.uid(505), farm.VALVE, 'SENT')), 'sent'
    yield 'a queued schedule push', in_farm(
        'INSERT INTO valve_schedule_pushes(push_id,device_eui,purpose,fport,payload_hex,state) '
        f"VALUES('gate-clock','{farm.VALVE}','CLOCK_SYNC',22,'00','QUEUED')"), 'push'
    yield 'a pending valve snapshot', in_farm(
        f"INSERT INTO app_settings(key,value) VALUES('valve_snapshot_pending:{farm.VALVE}','1')"), 'snapshot'
    yield 'an enabled weekly schedule', in_farm('UPDATE valve_schedules SET enabled=1'), 'weekly'
    yield 'a pending one-time open in the schedule list', in_farm(
        'INSERT INTO valve_schedules(schedule_uuid,device_eui,kind,fire_at,duration_minutes,timezone,once_state,enabled) '
        f"VALUES('{farm.uid(506)}','{farm.VALVE}','ONCE','2026-12-24T05:00:00.000Z',10,'UTC','PENDING',0)"), 'once'
    yield 'an enabled trigger-based schedule', in_farm(
        "INSERT INTO irrigation_schedules(irrigation_zone_id,trigger_metric,threshold_kpa,enabled) VALUES(1,'SWT_1',30,1)"), 'trigger'
    yield 'an enabled conditional policy', in_farm(
        'INSERT INTO irrigation_policies(policy_uuid,zone_uuid,condition_json,timezone,enabled) '
        f"VALUES('{farm.uid(507)}','{farm.uid(102)}','{{}}','UTC',1)"), 'policy'


# ---------------------------------------------------------------- running a case

# What the real check-copy reads from the image under the copy: the reference for the farm's schema.
IMAGE_FILES = ('usr/share/db/farming.db', 'usr/share/osi-edge/CHECKSUMS.json')


def lay_under(image, folder):
    """Put the image's own files under a copy, as the mounted card shows them. They are not in the manifest."""
    for name in IMAGE_FILES if image else ():
        if not (Path(image)/name).is_file():
            raise FileNotFoundError(f'the image has no {name}')
        (folder/name).parent.mkdir(parents=True, exist_ok=True)
        shutil.copyfile(Path(image)/name, folder/name)


def apply(case, good, folder, image=None):
    """A copy of the good folder with the case's change."""
    shutil.copytree(good, folder, symlinks=True)
    case.change(folder)
    if case.sealed and (folder/farm.MANIFEST).is_file():
        farm.seal(folder)
    lay_under(image, folder)
    return folder


def call(program, folder, extra=(), command=STAND_IN, timeout=300):
    """(exit status, standard output, standard error) of one check of the folder."""
    done = subprocess.run([*AS_ROOT, *command, program, folder, *extra], capture_output=True, text=True, timeout=timeout)
    return done.returncode, done.stdout, done.stderr


def judge(case, program, status, output):
    """(good, what was seen)."""
    try:
        seen = contract.command(status, output, contract.CHECK if program == CHECK else contract.HOST)
    except contract.Unreadable as error:
        return False, str(error)
    return seen == case.code, seen


Outcome = namedtuple('Outcome', 'case program good seen folder errors control')


def run(cases, good, scratch, command=STAND_IN, controls=False, workers=4, image=None):
    """Every case against its programs, side by side; one Outcome per call.

    image: a folder with the image's own files, which the real program needs under the copy.
    controls: ask the stand-in a second time without the check the case is about. Outcome.control is then what a
    program without that check answers, None when the case has no such check; it must not be the expected code.
    """
    def one(job):
        number, case = job
        folder = apply(case, good, scratch/f'case-{number}', image)
        out = []
        try:
            for program in case.programs:
                status, output, errors = call(program, folder, case.arguments, command)
                control = None
                if controls and case.control:
                    left_out = [*case.arguments, '--without', case.control]
                    control = judge(case, program, *call(program, folder, left_out, command)[:2])
                out.append(Outcome(case, program, *judge(case, program, status, output), folder.name, errors, control))
        finally:
            shutil.rmtree(folder)
        return out
    with ThreadPoolExecutor(workers) as pool:
        return [outcome for outcomes in pool.map(one, enumerate(cases)) for outcome in outcomes]
