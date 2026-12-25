#!/usr/bin/env python3
"""Extra check: the settings pages carry the names the card sheet for 1.0 uses.

Offline, from the menu and page files in the image's root filesystem. It is
not one of the seven gates.
"""
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys

import gatelib
from gatelib import BOARDS, Gate, NotJudged
from gate1_zero_node import root_partition, unpack
from run import expand_image

RADIO = ('www/luci-static/resources/chirpstack-concentratord.js',
         'www/luci-static/resources/view/chirpstack/concentratord.js')
# LuCI's theme prints the ID at the bottom of every page, whatever the radio chip.
THEME = 'etc/uci-defaults/30_luci-theme-argon'
FOOTER = 'usr/lib/lua/luci/view/themes/argon/footer.htm'
ID_SCRIPT = 'usr/bin/gateway-id.sh'
FEED = gatelib.REPO/'feeds/chirpstack-openwrt-feed'
SOURCES = {FOOTER: FEED/'theme/luci-theme-argon/luasrc/view/themes/argon/footer.htm',
           ID_SCRIPT: FEED/'chirpstack/chirpstack-concentratord/files/gateway-id.sh'}
# (name on the sheet, menu path)
MENUS = (('System', 'admin/system'), ('Administration', 'admin/system/admin'),
         ('ChirpStack', 'admin/chirpstack'), ('Concentratord', 'admin/chirpstack/concentratord'),
         ('Slot 1', 'admin/chirpstack/concentratord/slot1'))


def menus(rootfs):
    entries = {}
    for path in sorted((rootfs/'usr/share/luci/menu.d').glob('*.json')):
        for key, entry in json.loads(path.read_text()).items():
            entries.setdefault(key, {}).update(entry)
    return entries


def label(text, name):
    """The page asks LuCI for exactly this text: _('name') or _("name")."""
    return re.search(r"""_\(\s*(['"])""" + re.escape(name) + r'\1\s*[,)]', text) is not None


def read(rootfs, name):
    path = rootfs/name
    return path.read_text(errors='replace') if path.is_file() else ''


def differences(rootfs):
    """[(name on the sheet, what the image has instead)]; empty when all agree."""
    odd = []
    entries = menus(rootfs)
    for name, path in MENUS:
        title = entries.get(path, {}).get('title')
        if title != name:
            odd.append((name, f'menu {path} is {title!r}' if title else f'no menu {path}'))
    view = entries.get('admin/system/admin', {})
    passwords = [e for k, e in entries.items() if k.startswith('admin/system/admin')
                 and e.get('action', {}).get('path') == 'system/password']
    if not view or not passwords or not (rootfs/'www/luci-static/resources/view/system/password.js').is_file():
        odd.append(('a password page under Administration', 'no menu entry with the view system/password'))
    form, page = (read(rootfs, name) for name in RADIO)
    if entries.get(MENUS[-1][1], {}).get('action', {}).get('path') != 'chirpstack/concentratord' or not page:
        odd.append(('the radio page under Slot 1', 'the menu does not lead to view/chirpstack/concentratord.js'))
    if not label(form, 'Enabled'):
        odd.append(('Enabled', 'no such field on the radio page'))
    chips = re.findall(r"""id:\s*["'](sx1301|sx1302|2g4)["'],\s*name:\s*["']([^"']+)["']""", page)
    if not chips or not re.search(r'\.tabbed\s*=\s*(true|!0)', form):
        odd.append(('a tab for each chipset', f'tabs found: {[n for _, n in chips]}'))
    base = ''.join(read(rootfs, f'www/luci-static/resources/{n}') for n in ('form.js', 'ui.js', 'luci.js'))
    if not label(base, 'Save & Apply'):
        odd.append(('Save & Apply', 'no such button in the LuCI base files'))
    # Gate 2 looks at the page in the guest. The SX1301 tab also has a field "Gateway ID", which only asks for one.
    if '/luci-static/argon' not in ''.join(re.findall(r'^\s*set luci\.main\.mediaurlbase=(.*)', read(rootfs, THEME), re.M)):
        odd.append(('Gateway ID', 'the theme with the ID at the bottom is not switched on'))
    # The reviewed files show the ID. A changed one could hide the line or never get an ID, and still have the right words.
    odd += [('Gateway ID', f'/{name} is not the file of the source tree')
            for name, source in SOURCES.items() if read(rootfs, name) != source.read_text(errors='replace')]
    return odd


def channel_plans(rootfs):
    """{tab: [channel plan]}: what the radio page offers, from running its own code."""
    done = subprocess.run(['node', Path(__file__).with_name('radio_page_plans.cjs'), *(rootfs/name for name in RADIO)],
                          capture_output=True, text=True, timeout=30)
    if done.returncode:
        raise NotJudged(f'the radio page does not run: {done.stderr.strip()[-300:]}')
    return json.loads(done.stdout)


def body(gate):
    work = gate.out/'work'
    work.mkdir()
    try:
        expand_image(gate.image, work/'image.img')
        rootfs = work/'rootfs'
        unpack(work/'image.img', root_partition(work/'image.img'), rootfs, gate.out)
        judge(gate, rootfs)
        gatelib.check_target(gate, rootfs)
    finally:
        for top, _, _ in os.walk(work):
            os.chmod(top, 0o700)
        shutil.rmtree(work)


def judge(gate, rootfs):
    odd = differences(rootfs)
    gate.check('every name of the card sheet is on the settings pages', not odd,
               '; '.join(f'{name}: {found}' for name, found in odd))
    # 1.0 sets up its device profiles for EU868 only (owner's ruling, 23 Dec 2026).
    plans = {tab: channel_plans(rootfs).get(tab) for tab in ('sx1301', 'sx1302')}
    gate.check('the SX1301 and SX1302 tabs offer the channel plan eu868 alone',
               all(offered == ['eu868'] for offered in plans.values()), plans)


def main(argv=None):
    a = gatelib.arguments(__doc__.splitlines()[0]).parse_args(argv)
    return Gate('sheet names', BOARDS[a.board], a.image, a.out).run(body)


if __name__ == '__main__':
    sys.exit(main())
