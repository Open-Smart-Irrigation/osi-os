#!/usr/bin/env python3
"""Make the ChirpStack database with the profile catalogue that every real 0.9 card has.

A 0.9 gateway loads the catalogue at its first start, from files in its image: /etc/init.d/zzz-lorawan-devices.init calls
its own ChirpStack 4.12.1. This runs that very start script on an invented database, with the image's own programs under
qemu-user and without a network. It takes some minutes, so keep the file (56 MB, not for the repository) and hand it to
gate4_card_import.py as --catalogue.

  make_catalogue.py --rootfs UNPACKED-0.9-ROOT --out NEW-FILE
"""
import argparse
from contextlib import closing
import os
from pathlib import Path
import sqlite3
import subprocess
import sys
import tempfile

import gatelib
import import_farm as farm
import import_gateway

SCRIPT = """mkdir -p /var/etc/chirpstack /var/lock /var/run
. /lib/functions.sh; . /etc/init.d/chirpstack; configuration
/bin/sh /etc/rc.common /etc/init.d/zzz-lorawan-devices.init start
cd /opt/lorawan-devices && [ -s SRCREV ] && cmp SRCREV SRCREV.lastimport"""


def make(rootfs, out):
    """Why there is no catalogue, or an empty text."""
    with tempfile.TemporaryDirectory(dir=out.parent, prefix='catalogue-') as folder:
        data, upper, work = (Path(folder)/name for name in ('data', 'upper', 'work'))
        for path in (upper, work):
            path.mkdir()
        database = data/'chirpstack.sqlite'
        farm.make_chirpstack(database)
        try:
            done = subprocess.run(
                ['bwrap', '--unshare-all', '--die-with-parent', '--uid', '0', '--gid', '0', '--overlay-src', rootfs, '--overlay',
                 upper, work, '/', '--proc', '/proc', '--dev', '/dev', '--tmpfs', '/tmp', '--bind', data, '/srv/chirpstack',
                 '--clearenv', '--setenv', 'PATH', '/usr/sbin:/usr/bin:/sbin:/bin', '--setenv', 'HOME', '/root',
                 '/bin/sh', '-c', SCRIPT], stdin=subprocess.DEVNULL, capture_output=True, text=True, timeout=3600)
        finally:
            import_gateway.discard(work)
        # The script ends well even when its import did not; only the mark tells.
        if done.returncode:
            return f'the import did not end well: {(done.stdout + done.stderr)[-400:]}'
        with closing(sqlite3.connect(database, isolation_level=None)) as db:
            db.execute('PRAGMA journal_mode=DELETE')        # one file, without a log beside it
        wrong = farm.wrong_catalogue(database)
        if not wrong:
            database.chmod(0o400)
            os.link(database, out)
        return wrong


def main(argv=None):
    p = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    p.add_argument('--rootfs', type=Path, required=True)
    p.add_argument('--out', type=Path, required=True)
    a = p.parse_args(argv)
    if a.out.exists():
        p.error(f'{a.out} exists')
    wrong = make(a.rootfs.resolve(), a.out.resolve())
    if wrong:
        print(f'no catalogue: {wrong}', file=sys.stderr)
        return 2
    print(gatelib.sha256(a.out), a.out, farm.templates(a.out))
    return 0


if __name__ == '__main__':
    sys.exit(main())
