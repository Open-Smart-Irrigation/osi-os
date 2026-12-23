"""Data and storage for the time of stage A (question of the CTO, 2026-12-23): a ChirpStack 4.12.1 database as a gateway
may have it after years, a clearly larger one, and a card as slow as a bad SD card.

How the sizes were chosen. ChirpStack stores no uplinks, so its database grows by what people add and by what
devices leave behind. From the schema of 4.12.1, per table:

  device, device_keys       one row per device; device_keys.dev_nonces keeps every DevNonce a device ever joined with
                            (up to 65,536 numbers per device), so it grows with each join
  device_profile            one row per profile with its codec as text (OSI's codecs have 3 to 59 kB). The upgrade copies this
                            table row by row (20251208135428), the only copy among its nine migrations
  application_integration   searched whole for LoraCloud (20250804085827)
  device_queue_item         frames that wait; nothing on a copy for a valve, some for sensors
  device_profile_template   empty on 0.9, full only where somebody imported a catalogue
  application, api_key, gateway, multicast_group    small rows, few

  NORMAL   50 devices that joined once a day for a year, OSI's ten profiles with their codecs
  LARGE    1,000 devices with 5,000 joins each, 510 profiles with the largest codec, 200 applications with an
           integration, 20,000 waiting frames, a catalogue of 2,000 templates: about 100 MB, as large as the
           largest FARM database seen so far (103 MiB). No ChirpStack database of that size is known.
"""
from contextlib import closing
import json
from pathlib import Path
import sqlite3
import subprocess
import tempfile
import time

from gatelib import NotJudged, REPO
import import_farm as farm

CODECS = REPO/'conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/codecs'
NOW = '2026-12-01 08:05:00'
NORMAL = dict(devices=50, joins=365, profiles=0, applications=0, frames=50, templates=0, keys=1, days=30)
LARGE = dict(devices=1000, joins=5000, profiles=500, applications=200, frames=20000, templates=2000, keys=100, days=1500)
SIZES = {'normal': NORMAL, 'large': LARGE}

# A slow card. 10 MB/s is the least sequential write speed of Speed Class 10 and UHS class 1; the application class A1
# asks for 1,500 random reads and 500 random writes per second (SD Physical Layer Specification, from memory: this
# host has no network to look it up). A card without an A class promises no random speed at all, so the limits below
# are a fifth of A1. That fifth is an assumption, not a measurement.
SLOW_CARD = {'bps-read': 20_000_000, 'bps-write': 10_000_000, 'iops-read': 300, 'iops-write': 100}


def throttled(limits):
    """The words for a QEMU drive."""
    return ''.join(f',throttling.{name}={value}' for name, value in limits.items())


def slow_guest(cls, limits):
    """A guest class whose card has these limits."""
    class Slow(cls):
        def qemu_args(self, fd, disk, cmdline, inspection):
            return super().qemu_args(fd, disk + throttled(limits), cmdline, inspection)
    return Slow


def measured(qemu, limits, seconds=2):
    """Operations and bytes per second that this QEMU lets through, asked without a machine: {name: value}."""
    out = {}
    with tempfile.TemporaryDirectory() as folder:
        disk = Path(folder)/'disk'
        with disk.open('wb') as f:
            f.truncate(1 << 28)
        for name in ('iops-read', 'iops-write', 'bps-read', 'bps-write'):
            size = 4096 if name.startswith('iops') else 1 << 20
            # A limit lets one burst of a tenth of a second pass; asking for `seconds` of work hides that.
            count = max(8, int(limits.get(name, 20000 if size == 4096 else 1 << 27) * seconds / (1 if size == 4096 else size)))
            verb = 'read' if name.endswith('read') else 'write'
            asked = [{'execute': 'qmp_capabilities'}] + [
                {'execute': 'human-monitor-command', 'arguments': {'command-line': f'qemu-io d "{verb} {(i % 200) * size} {size}"'}}
                for i in range(count)] + [{'execute': 'quit'}]
            begin = time.monotonic()
            done = subprocess.run([qemu, '-M', 'none', '-nodefaults', '-display', 'none', '-qmp', 'stdio', '-drive',
                                   f'if=none,id=d,format=raw,file={disk}{throttled(limits)}'],
                                  input='\n'.join(map(json.dumps, asked)), capture_output=True, text=True, timeout=120)
            if done.returncode or done.stdout.count('ops/sec') != count:
                raise NotJudged(f'the storage limit cannot be measured: {done.stderr[-200:]}')
            out[name] = count * (1 if size == 4096 else size) / (time.monotonic() - begin)
    return out


def load(path, *, devices, joins, profiles, applications, frames, templates, keys, days):
    """Add rows to the invented ChirpStack database, which has two devices, three applications and ten profiles."""
    codecs = {p.stem: p.read_text() for p in CODECS.glob('*.js')}
    largest = max(codecs.values(), key=len)
    nonces = json.dumps({'0' * 16: list(range(1, joins + 1))}, separators=(',', ':'))
    with closing(sqlite3.connect(path, isolation_level=None)) as db:
        for word in ('PRAGMA foreign_keys=ON', 'PRAGMA synchronous=OFF', 'BEGIN'):
            db.execute(word)
        used = {'kiwi': 'tektelic_agriculture', 'clover': 'tektelic_agriculture', 'strega': 'strega_gen1', 'lsn50': 'dragino_lsn50',
                'strega_gen2': 'strega_gen2', 's2120': 'sensecap_s2120', 'lorain': 'aquascope_lorain', 'uc512': 'milesight_uc512',
                'sdi12': 'dragino_sdi12'}
        for name, codec in used.items():
            db.execute('UPDATE device_profile SET payload_codec_script=? WHERE id=?',
                       (codecs[f'{codec}_decoder'], farm.IDS[f'chirpstack_profile_{name}']))
        for n in range(profiles):
            farm.add_profile(db, farm.uid(10_000 + n), f'other profile {n}')
        db.execute("UPDATE device_profile SET payload_codec_script=? WHERE name LIKE 'other profile%'", (largest,))
        for n in range(applications):
            app = farm.uid(20_000 + n)
            db.execute('INSERT INTO application(id,tenant_id,created_at,updated_at,name,description) VALUES(?,?,?,?,?,?)',
                       (app, farm.TENANT, NOW, NOW, f'application {n}', ''))
            db.execute("INSERT INTO application_integration VALUES(?,'Http',?,?,'{}')", (app, NOW, NOW))
        for n in range(devices):
            farm.add_device(db, f'{0xA840420000000000 + n:016X}', farm.IDS['chirpstack_app_sensors'],
                            farm.IDS['chirpstack_profile_kiwi'], address=n % 200 + 10)
        db.execute('UPDATE device_keys SET dev_nonces=?', (nonces,))
        for n in range(frames):
            farm.queue_item(db, f'{0xA840420000000000 + n % devices:016X}', 1000 + n)
        # A template has most columns of a profile; its own numbers stay zero.
        names = [r[1] for r in db.execute('PRAGMA table_info(device_profile_template)') if r[1] not in ('id', 'vendor', 'firmware')]
        known = {r[1] for r in db.execute('PRAGMA table_info(device_profile)')}
        values = ','.join(name if name in known else '0' for name in names)
        for n in range(templates):
            db.execute(f"INSERT INTO device_profile_template(id,vendor,firmware,{','.join(names)}) SELECT ?,'gate','1.0',"
                       f"{values} FROM device_profile WHERE id=?", (f'template-{n}', farm.IDS['chirpstack_profile_strega']))
        for n in range(keys):
            db.execute('INSERT INTO api_key(id,created_at,name,is_admin,tenant_id) VALUES(?,?,?,1,NULL)', (farm.uid(30_000 + n), NOW, f'key {n}'))
        db.execute('COMMIT')
    return sizes(path)


def sizes(path):
    return {'bytes': Path(path).stat().st_size, **{k: v for k, v in farm.counts(path).items() if v}}
