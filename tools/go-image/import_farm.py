"""A synthetic 0.9 farm for the card import gate. Every id, name and value here is invented.

build() makes the folder a finished copy has under the new card's root: databases, ChirpStack settings, holds and
the manifest of section 10.2 of the import design. seal() writes the manifest again after a deliberate change, so
that a fault is found by the check it belongs to and not by the file hash. The same SQL fills a booted 0.9 guest
(make_source_card.py).
"""
from contextlib import closing
import hashlib
import json
from pathlib import Path
import re
import shutil
import sqlite3

HERE = Path(__file__).resolve().parent
SEED = HERE.parents[1]/'database/farming.db'
CHIRPSTACK_SQL = HERE/'chirpstack-ref/4.12.1.sql'
TEMPLATES = 4695          # of the profile catalogue in the 0.9.0 image, /opt/lorawan-devices at SRCREV 277e69a7

GATEWAY = '0016C001F1000001'
VALVE, SENSOR = 'A840410000000001', 'A840410000000002'
RELEASE = '4dc64871b89bf213dc827e747bbc731168ed5262'
INSTALLATION = '3f0a1c52-7d44-4b1e-9a35-0c5d1e2f3a4b'
OTHER_INSTALLATION = '77777777-7777-4777-8777-777777777777'
TENANT = '52f14cd4-c6f1-4fbd-8f87-4025e1d49242'       # ChirpStack's own first tenant
MAC_SUFFIX = '123456'
SERVER = 'https://cloud.example'         # the gateway's own resolver answers names under .invalid or .test itself
COPIED = '2026-12-20T10:00:00Z'                       # when the copy was made


def uid(n):
    return f'{n:08x}-1111-4111-8111-{n:012x}'


APPS = ('sensors', 'actuators', 'field_tester')
PROFILES = ('kiwi', 'strega', 'strega_gen2', 'lsn50', 'clover', 'rak10701', 's2120', 'lorain', 'uc512', 'sdi12')
IDS = {f'chirpstack_app_{name}': uid(i) for i, name in enumerate(APPS, 1)}
IDS |= {f'chirpstack_profile_{name}': uid(i) for i, name in enumerate(PROFILES, 11)}

FARM, CHIRPSTACK = 'data/db/farming.db', 'srv/chirpstack/chirpstack.sqlite'
RADIO = 'data/db/radio.db'
OLD_CHIRPSTACK = 'data/osi-import/chirpstack-0.9.sqlite'
MANIFEST, SETTINGS = 'data/osi-import/manifest', 'data/osi-import/settings'
IMPORT_HOLD, RECOVERY_HOLD = 'etc/osi-import.hold', 'data/db/farming.db.osi-recovery'
ENV = 'srv/node-red/.chirpstack.env'
# 10.1: files of the import itself, which are no copied farm data.
OWN = {MANIFEST, MANIFEST + '.checked', MANIFEST + '.started', IMPORT_HOLD, RECOVERY_HOLD,
       'data/osi-import/confirmed.json'}


# ---------------------------------------------------------------- the farm database

def base_sql(gateway=GATEWAY):
    """What a guest makes through its own routes: the account, a zone and two devices."""
    then = '2026-12-01T08:00:00.000Z'
    return f"""
INSERT INTO users(id,username,password_hash,created_at,updated_at,user_uuid,role)
 VALUES(1,'gate-admin','$2b$10$invalidinvalidinvalidinvalidinvalidinvalidinvalidinva','{then}','{then}','{uid(101)}','admin');
INSERT INTO irrigation_zones(id,name,user_id,zone_uuid,gateway_device_eui,sync_version,timezone,created_at,updated_at)
 VALUES(1,'Gate zone',1,'{uid(102)}','{gateway}',1,'Europe/Zurich','{then}','{then}');
INSERT INTO devices(deveui,name,type_id,user_id,current_state,created_at,updated_at,irrigation_zone_id,gateway_device_eui)
 VALUES('{VALVE}','Gate valve','STREGA_VALVE',1,'CLOSED','{then}','{then}',1,'{gateway}'),
       ('{SENSOR}','Gate sensor','DRAGINO_LSN50',1,NULL,'{then}','{then}',1,'{gateway}');
INSERT INTO valve_settings(device_eui,strega_generation) VALUES('{VALVE}','GEN1')
 ON CONFLICT(device_eui) DO UPDATE SET strega_generation='GEN1';
"""


def history_sql(gateway=GATEWAY, days=5, linked=True, end=COPIED):
    """Days of readings, a finished command, all automation off and the valve cleared (3.2)."""
    rows = days * 144
    empty_day = 'FF' * 24
    sql = f"""
WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<{rows})
INSERT INTO device_data(deveui,swt_1,swt_2,bat_v,ext_temperature_c,recorded_at)
 SELECT '{SENSOR}', 20+i%40, 25+i%30, 3.6, 12.5, strftime('%Y-%m-%dT%H:%M:%fZ','{end}','-'||(i*10)||' minutes') FROM n;
WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<{rows})
INSERT INTO gateway_health_samples(gateway_device_eui,sampled_at,cpu_temp_c,mem_percent)
 SELECT '{gateway}', strftime('%Y-%m-%dT%H:%M:%fZ','{end}','-'||(i*10)||' minutes'), 50+i%10, 40 FROM n;
INSERT INTO valve_schedules(schedule_uuid,device_eui,kind,weekdays_mask,start_time,duration_minutes,timezone,enabled)
 VALUES('{uid(201)}','{VALVE}','WEEKLY',127,'05:30',20,'Europe/Zurich',0);
WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM n WHERE i<6)
INSERT INTO valve_schedule_pushes(push_id,device_eui,purpose,weekday,fport,payload_hex,state,ack_status,queued_at,acked_at)
 SELECT 'gate-clear-'||i,'{VALVE}','WEEKDAY_PLAN',i,14+i,'{empty_day}','ACKED',0,
        strftime('%Y-%m-%d %H:%M:%S','{end}','-120 minutes'), strftime('%Y-%m-%d %H:%M:%S','{end}','-60 minutes') FROM n;
INSERT INTO valve_actuation_expectations(expectation_id,device_eui,zone_id,command_id,commanded_at,
  commanded_duration_seconds,expected_close_at,volume_source,observed_open_at,observed_close_at,reconciliation_state,created_at)
 VALUES('gate-done','{VALVE}',1,'9001','2026-12-10T05:30:00.000Z',600,'2026-12-10T05:40:00.000Z','none',
        '2026-12-10T05:30:20.000Z','2026-12-10T05:40:10.000Z','OBSERVED_COMPLETE','2026-12-10T05:30:00.000Z');
"""
    if linked:
        sql += f"""
INSERT INTO installation_identity(singleton_id,installation_uuid,current_gateway_device_eui,created_at,updated_at)
 VALUES(1,'{INSTALLATION}','{gateway}','2026-12-01T08:10:00.000Z','2026-12-01T08:10:00.000Z')
 ON CONFLICT(singleton_id) DO UPDATE SET installation_uuid=excluded.installation_uuid,
  current_gateway_device_eui=excluded.current_gateway_device_eui;
INSERT OR REPLACE INTO sync_link_state(peer_node,linked,server_url,cloud_user_id,gateway_device_eui,updated_at,installation_uuid)
 VALUES('cloud',1,'{SERVER}','7','{gateway}','2026-12-01T08:10:00.000Z','{INSTALLATION}');
UPDATE users SET auth_mode='server',server_username='gate-admin',server_linked_at='2026-12-01T08:10:00.000Z',
 server_url='{SERVER}',cloud_user_id=7;
INSERT INTO applied_commands(command_id,device_eui,command_type,applied_at,result,originator)
 VALUES('9001','{VALVE}','OPEN_FOR_DURATION','2026-12-10T05:30:00.000Z','APPLIED','cloud');
INSERT INTO command_ack_outbox(command_id,payload_json,created_at,delivered_at)
 VALUES('9001','{{}}','2026-12-10T05:30:01.000Z','2026-12-10T05:30:05.000Z');
INSERT INTO sync_outbox(event_uuid,aggregate_type,aggregate_key,op,payload_json,sync_version,occurred_at,gateway_device_eui)
 VALUES('{uid(401)}','ZONE','{uid(102)}','ZONE_UPSERTED','{{}}',1,'2026-12-02T08:00:00.000Z','{gateway}');
UPDATE sync_outbox SET delivered_at='2026-12-20T09:59:00.000Z' WHERE delivered_at IS NULL;
"""
    return sql


def make_farm(path, **options):
    path.parent.mkdir(parents=True, exist_ok=True)
    shutil.copyfile(SEED, path)
    gateway = options.get('gateway', GATEWAY)
    with closing(sqlite3.connect(path, isolation_level=None)) as db:
        db.execute('PRAGMA foreign_keys=ON')
        db.executescript('BEGIN;' + base_sql(gateway) + history_sql(**options) + 'COMMIT;')
        db.execute('PRAGMA journal_mode=DELETE')
    path.chmod(0o600)


# ---------------------------------------------------------------- the ChirpStack database

def field(number, value):
    """One protobuf field: an integer or bytes."""
    if isinstance(value, int):
        return varint(number << 3) + varint(value)
    return varint(number << 3 | 2) + varint(len(value)) + value


def varint(n):
    out = bytearray()
    while n > 127:
        out.append(n & 127 | 128)
        n >>= 7
    return bytes(out + bytes([n]))


def session(address, up, down):
    """ChirpStack's DeviceSession (api/proto/internal/internal.proto) with synthetic keys."""
    # The five extra channels of the image's EU868 file, as after a join; else ChirpStack sends channel commands first.
    channels = b''.join(field(19, field(1, i) + field(2, field(1, 867100000 + (i-3)*200000) + field(3, 5)
                                                      + field(4, bytes(range(6))))) for i in range(3, 8))
    return b''.join((field(2, address), field(5, b'\x11'*16), field(6, b'\x11'*16), field(7, b'\x11'*16),
                     field(8, field(2, b'\x22'*16)), field(9, up), field(10, down), field(14, 1),
                     field(17, 869525000), field(18, bytes(range(8))), channels, field(23, 1), field(40, b'eu868')))


def templates(path):
    """(all, of a region other than EU868, of Class C) of the profile templates in a ChirpStack database."""
    with closing(sqlite3.connect(f'file:{path}?mode=ro', uri=True)) as db:
        return db.execute("SELECT count(*),count(*) FILTER (WHERE region<>'EU868'),count(*) FILTER (WHERE supports_class_c<>0) "
                          'FROM device_profile_template').fetchone()


def wrong_catalogue(path):
    """Why this database is not one with the profile catalogue of a real 0.9 card, or an empty text."""
    if not path or not Path(path).is_file():
        return f'no ChirpStack database of 0.9 with its profile catalogue: {path} (make_catalogue.py makes one)'
    try:
        found = templates(path)
    except sqlite3.Error as error:
        return f'{path}: {error}'
    if found[0] != TEMPLATES or not found[1] or not found[2]:
        return (f'{path} has {found[0]} profile templates, {found[1]} of another region and {found[2]} of Class C; '
                f'the 0.9 image has {TEMPLATES} with both')
    return ''


def make_chirpstack(path, gateway=GATEWAY, catalogue=None):
    """catalogue: a database of make_catalogue.py, whose profile templates are copied. Every card of the gate has them;
    only host tests that ask nothing about ChirpStack go without."""
    path.parent.mkdir(parents=True, exist_ok=True)
    now = '2026-12-01 08:05:00'
    with closing(sqlite3.connect(f'file:{path}', isolation_level=None, uri=True)) as db:
        db.executescript(CHIRPSTACK_SQL.read_text())
        db.execute('PRAGMA foreign_keys=ON')
        db.execute('BEGIN')
        for key, app in list(IDS.items())[:3]:
            db.execute('INSERT INTO application(id,tenant_id,created_at,updated_at,name,description) VALUES(?,?,?,?,?,?)',
                       (app, TENANT, now, now, key, ''))
        db.execute('INSERT INTO gateway(gateway_id,tenant_id,created_at,updated_at,name,description,latitude,longitude,'
                   "altitude,stats_interval_secs,tags,properties) VALUES(?,?,?,?,'Gate gateway','',0,0,0,30,'{}','{}')",
                   (bytes.fromhex(gateway), TENANT, now, now))
        for key, profile in list(IDS.items())[3:]:
            add_profile(db, profile, key)
        for eui, app, profile, address in ((VALVE, 'actuators', 'strega', 1), (SENSOR, 'sensors', 'lsn50', 2)):
            add_device(db, eui, IDS[f'chirpstack_app_{app}'], IDS[f'chirpstack_profile_{profile}'], address)
        db.execute('COMMIT')
        if catalogue:
            db.execute('ATTACH ? AS source', (f'file:{catalogue}?mode=ro',))
            db.execute('INSERT INTO main.device_profile_template SELECT * FROM source.device_profile_template')
            db.execute('DETACH source')
        db.execute('PRAGMA journal_mode=DELETE')
    path.chmod(0o600)


def add_profile(db, profile, name):
    columns = dict(id=profile, tenant_id=TENANT, created_at='2026-12-01 08:05:00', updated_at='2026-12-01 08:05:00',
                   name=name, region='EU868', mac_version='1.0.3', reg_params_revision='RP002-1.0.3',
                   adr_algorithm_id='default', payload_codec_runtime='JS', uplink_interval=3600, supports_otaa=1,
                   supports_class_b=0, supports_class_c=0, tags='{}', payload_codec_script=f'// {name}',
                   flush_queue_on_activate=1)
    # The other settings of a profile are numbers without a default; zero is what OSI's helper leaves.
    for _, column, kind, required, default, _ in db.execute('PRAGMA table_info(device_profile)').fetchall():
        if required and default is None and column not in columns:
            columns[column] = 0
    db.execute(f'INSERT INTO device_profile({",".join(columns)}) VALUES({",".join("?"*len(columns))})',
               tuple(columns.values()))


def add_device(db, eui, app, profile, address=9):
    now, key = '2026-12-01 08:06:00', bytes.fromhex(eui)
    db.execute('INSERT INTO device(dev_eui,application_id,device_profile_id,created_at,updated_at,name,description,'
               "external_power_source,enabled_class,skip_fcnt_check,is_disabled,tags,variables,join_eui,dev_addr,"
               "device_session) VALUES(?,?,?,?,?,?,'',0,'A',0,0,'{}','{}',?,?,?)",
               (key, app, profile, now, now, eui, bytes(8), bytes([1, 0, 0, address]),
                session(bytes([1, 0, 0, address]), 700 + address, 30 + address)))
    db.execute('INSERT INTO device_keys(dev_eui,created_at,updated_at,nwk_key,app_key,dev_nonces,join_nonce) '
               'VALUES(?,?,?,?,?,?,?)', (key, now, now, bytes([address])*16, bytes(16),
                                         json.dumps({'0'*16: [100 + address]}), 1))


def queue_item(db, eui, number=1):
    db.execute('INSERT INTO device_queue_item(id,dev_eui,created_at,f_port,confirmed,data,is_pending) '
               "VALUES(?,?,'2026-12-20 09:00:00',2,0,?,0)", (uid(300 + number), bytes.fromhex(eui), b'\x41\x05'))


# ---------------------------------------------------------------- UCI files

def uci(sections):
    out = []
    for kind, name, options in sections:
        out.append(f"config {kind}" + (f" '{name}'" if name else ''))
        for key, value in options.items():
            out += [f"\tlist {key} '{v}'" for v in value] if isinstance(value, list) else [f"\toption {key} '{value}'"]
        out.append('')
    return '\n'.join(out)


def read_uci(path):
    """[(kind, name, options)] of a UCI file; a list option is a list."""
    sections = []
    for line in Path(path).read_text().splitlines():
        words = re.findall(r"'([^']*)'|\"([^\"]*)\"|(\S+)", line.split('#')[0])
        words = [a or b or c for a, b, c in words]
        if not words:
            continue
        if words[0] == 'config':
            sections.append((words[1], words[2] if len(words) > 2 else '', {}))
        elif words[0] == 'option':
            sections[-1][2][words[1]] = words[2]
        elif words[0] == 'list':
            sections[-1][2].setdefault(words[1], []).append(words[2])
        else:
            raise ValueError(f'{path}: {line!r}')
    return sections


def config_files(gateway, linked):
    """The four files as 0.9 leaves them; the inactive 2g4 section stays as the package ships it."""
    return {
        'osi-server': [('osi_server', 'cloud', {
            'enabled': '1' if linked else '0', 'device_eui': gateway, 'device_eui_source': 'concentratord-runtime',
            'device_eui_confidence': 'authoritative', 'device_eui_last_verified_at': '2026-12-20T09:00:00Z',
            'device_type': 'GATEWAY', 'firmware_version': '0.9.0', 'server_host': '', 'allow_private_target': '0',
            # Without a stored MQTT password osi-edge takes no copied link for a link.
            **({'mqtt_password': 'gate4-made-up-mqtt-password'} if linked else {}),
            'scoped_access_enabled': '0', 'weather_provider_default': 'open_meteo', **IDS})],
        'chirpstack': [('network', '', {'net_id': '000000', 'enabled_regions': ['eu868']})],
        'chirpstack-concentratord': [
            ('global', '', {'enabled': '1', 'chipset': 'sx1302'}),
            ('sx1301', '', {'model': 'imst_ic880a', 'region': 'EU868', 'channel_plan': 'eu868',
                            'gateway_id': '0101010101010101'}),
            ('sx1302', '', {'model': 'seeed_wm1302', 'region': 'EU868', 'channel_plan': 'eu868', 'gnss': '0',
                            'usb': '0', 'gateway_id': gateway}),
            ('2g4', '', {'model': 'semtech_sx1280z3dsfgw1', 'region': 'ISM2400', 'channel_plan': 'ism2400'})],
        'chirpstack-mqtt-forwarder': [('global', '', {'enabled': '1'}),
                                      ('mqtt', '', {'topic_prefix': 'eu868', 'server': 'tcp://localhost:1883',
                                                    'qos': '0'})],
    }


def link_to(root, url, token):
    """Let a linked farm know a test server instead of the invalid one it was linked to; whether it is linked."""
    with closing(sqlite3.connect(root/FARM)) as db, db:
        linked, = db.execute('SELECT count(*) FROM sync_link_state WHERE linked=1').fetchone()
        db.execute('UPDATE sync_link_state SET server_url=? WHERE linked=1', (url,))
        db.execute("UPDATE users SET server_url=?,server_sync_token=?,server_sync_token_expires_at=1827619200000 "
                   "WHERE auth_mode='server'", (url, token))
    return bool(linked)


def change_uci(root, package, kind, option, value):
    """Set one option of the first section of a kind, or remove it with None."""
    path = root/'etc/config'/package
    sections = read_uci(path)
    options = next((o for k, _, o in sections if k == kind), {})
    if value is None:
        options.pop(option, None)
    else:
        options[option] = value
    write(path, uci(sections), 0o600)


# ---------------------------------------------------------------- the copy on the new card

def write(path, content, mode=0o600):
    path.parent.mkdir(parents=True, exist_ok=True)
    path.unlink(missing_ok=True)
    path.write_bytes(content.encode() if isinstance(content, str) else content)
    path.chmod(mode)


# The names are those of the settings contract between the host tool and 99_config_chirpstack_ap.
SETTINGS_TEXT = """system.hostname=osi-gate
system.timezone=CET-1CEST,M3.5.0,M10.5.0/3
system.zonename=Europe/Zurich
lan.proto=static
lan.address=192.0.2.15
lan.prefix=24
lan.dhcp_server=off
"""


def build(root, *, gateway=GATEWAY, linked=True, days=5, settings=SETTINGS_TEXT, mac_suffix=MAC_SUFFIX,
          source=None, catalogue=None):
    """A finished copy in state 'ready' under root. source: a folder with the databases and settings of a booted
    0.9 card (make_source_card.py) instead of the invented ones. catalogue: see make_chirpstack()."""
    root = Path(root)
    if source is None:
        make_farm(root/FARM, gateway=gateway, days=days, linked=linked)
        make_chirpstack(root/CHIRPSTACK, gateway, catalogue)
        for package, sections in config_files(gateway, linked).items():
            write(root/'etc/config'/package, uci(sections))
        env = {'CHIRPSTACK_API_URL': 'http://localhost:8080', 'CHIRPSTACK_API_KEY': 'synthetic-old-key'}
        env |= {key.upper(): value for key, value in IDS.items()}
        write(root/ENV, ''.join(f'{k}={v}\n' for k, v in env.items()))
        write(root/'srv/node-red/flows.json', '[]\n')
        write(root/'srv/node-red/flows_cred.json', '{}\n')
        write(root/'data/db/osi_auth_token_secret', 'synthetic-secret-synthetic-secret')
    else:
        shutil.copytree(source, root, symlinks=False, dirs_exist_ok=True)
        # Only copied data stays; the import's own files are made below.
        for path in OWN | {OLD_CHIRPSTACK, SETTINGS}:
            (root/path).unlink(missing_ok=True)
    write(root/IMPORT_HOLD, b'')
    write(root/RECOVERY_HOLD, b'')
    write(root/OLD_CHIRPSTACK, (root/CHIRPSTACK).read_bytes())
    write(root/SETTINGS, settings)
    for folder in root.rglob('*'):       # in the overlay these folders lie over the image's own
        if folder.is_dir():
            folder.chmod(0o755)
    root.chmod(0o755)
    (root/'srv/node-red').chmod(0o700)
    seal(root, gatewayEui=gateway, installationUuid=INSTALLATION if linked else None,
         boardFact={'macSuffix': mac_suffix, 'source': 'hostname'})
    return root


# 4.3 and 4.5: what is copied besides the three databases, when the card has it.
COPIED_FILES = ('srv/redis/dump.rdb', ENV, 'data/db/osi_auth_token_secret', 'data/db/osi_session_refresh_v1',
                'srv/node-red/flows.json', 'srv/node-red/flows_cred.json', 'etc/config/osi-server',
                'etc/config/chirpstack', 'etc/config/chirpstack-concentratord', 'etc/config/chirpstack-mqtt-forwarder',
                'etc/dropbear/authorized_keys')


def consolidate(upper, folder):
    """STAND-IN for the copying half of the host tool: the overlay of a 0.9 card, read out, to a source for build().

    upper is a working copy: each database is opened with its log, checkpointed and closed in DELETE mode (4.4)."""
    upper, folder = Path(upper), Path(folder)
    for name in (FARM, CHIRPSTACK, RADIO):
        if not (upper/name).is_file():
            continue
        for tail in ('', '-wal'):
            if (upper/(name + tail)).is_file():
                write(folder/(name + tail), (upper/(name + tail)).read_bytes())
        with closing(sqlite3.connect(folder/name, isolation_level=None)) as db:
            busy, *_ = db.execute('PRAGMA wal_checkpoint(TRUNCATE)').fetchone()
            mode, = db.execute('PRAGMA journal_mode=DELETE').fetchone()
        if busy or mode != 'delete' or any((folder/(name + tail)).exists() for tail in ('-wal', '-shm', '-journal')):
            raise ValueError(f'{name} is not a standalone file')
    for name in COPIED_FILES:
        path = upper/name
        if path.is_symlink():          # a deploy leaves links in /srv/node-red; they stay inside the card
            target = path.readlink()
            path = upper/str(target).lstrip('/') if target.is_absolute() else path.parent/target
            if not path.resolve().is_relative_to(upper.resolve()):
                raise ValueError(f'{name} leaves the card')
        if path.is_file():
            write(folder/name, path.read_bytes())
    # 4.5: a secret that 0.9 does not ship is never reused.
    change_uci(folder, 'chirpstack', 'api', 'secret', None)
    return folder


def digests(path):
    """{table: (rows, digest of its content)} of a database, read with its log."""
    out = {}
    with closing(sqlite3.connect(path)) as db:
        db.text_factory = bytes
        for name in sorted(n.decode() for n, in db.execute(
                "SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%'")):
            rows = sorted(repr(row) for row in db.execute(f'SELECT * FROM "{name}"'))
            out[name] = len(rows), hashlib.sha256('\n'.join(rows).encode()).hexdigest()
    return out


def counts(path):
    with closing(sqlite3.connect(f'file:{path}?mode=ro', uri=True)) as db:
        tables = [n for n, in db.execute("SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%'")]
        return {name: db.execute(f'SELECT count(*) FROM "{name}"').fetchone()[0] for name in sorted(tables)}


def manifest_of(root):
    files = []
    for path in sorted((p for p in root.rglob('*') if p.is_file() and not p.is_symlink()),
                       key=lambda p: '/' + str(p.relative_to(root))):
        name = str(path.relative_to(root))
        if name not in OWN:
            data = path.read_bytes()
            files.append({'path': '/' + name, 'sha256': hashlib.sha256(data).hexdigest(), 'size': len(data)})
    return files


def seal(root, **changes):
    """Write the manifest for what is there now; changes replace whole fields."""
    path = root/MANIFEST
    old = json.loads(path.read_text()) if path.is_file() else {
        'createdAt': COPIED, 'sourceImageSha256': '5a'*32, 'sourceRelease': RELEASE, 'loraCloudAcknowledged': [],
        'valveExceptions': []}
    old['files'] = manifest_of(root)
    old['rowCounts'] = {'farm': counts(root/FARM), 'chirpstack': counts(root/CHIRPSTACK),
                        'radio': counts(root/RADIO) if (root/RADIO).is_file() else None}
    write(path, json.dumps(old | changes, indent=1) + '\n')
