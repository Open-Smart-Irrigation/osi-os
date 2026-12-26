#!/usr/bin/env python3
"""The whole firewall of an unpacked image, read by nft in check mode.

fw4 hands its rules and every file of /usr/share/nftables.d to nft as one set.
One line that nft refuses leaves the gateway without any rule, so the image's
own fw4 renders the set here and nft judges it: before the network runs, as at
the start of a boot, and with the cable's network. The same set with one bad
line must be refused, by the name of its file; that shows that nft reads them.

    firewall_rules.py ROOTFS
"""
import json
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tempfile

FOLDER = 'usr/share/nftables.d'
OURS = ('chain-pre/input/10-osi-tailscale.nft', 'chain-pre/input_lan/10-osi-ipv6-tcp.nft')
BROKEN = 'chain-pre/input_lan/99-broken.nft'
CABLE = {'lan': {'up': True, 'device': 'eth0', 'physdev': 'eth0',
                 'ipaddrs': [{'family': 4, 'addr': '192.0.2.15', 'mask': '255.255.255.0', 'bits': 24}]}}
TOOLS = ('bwrap', 'unshare', 'nft')
SECONDS = 60


class NoAnswer(Exception):
    """The rules could not be rendered or read; this says nothing about them."""


def render(rootfs, folder, networks):
    """fw4 of the image, in a sandbox of the image, with the files of `folder` in place of its own."""
    with tempfile.TemporaryFile('w+') as state:
        json.dump({'networks': networks, 'ubus_rules': []}, state)
        state.flush()
        state.seek(0)
        fd = str(state.fileno())
        done = subprocess.run(
            ['bwrap', '--unshare-all', '--die-with-parent', '--clearenv', '--setenv', 'PATH', '/usr/sbin:/usr/bin:/sbin:/bin',
             '--setenv', 'ACTION', 'start', '--ro-bind', rootfs, '/', '--ro-bind', folder, f'/{FOLDER}', '--proc', '/proc',
             '--dev', '/dev', '--tmpfs', '/tmp', '--dir', '/tmp/run', '--file', fd, '/tmp/run/fw4.state',
             '/usr/bin/utpl', '-S', '/usr/share/firewall4/main.uc'],
            pass_fds=(state.fileno(),), capture_output=True, text=True, timeout=SECONDS)
    if done.returncode or 'chain input {' not in done.stdout:
        raise NoAnswer(f'fw4 did not render its rules: {done.stderr.strip()[-300:]}')
    return done.stdout


def refusal(rules, rootfs, folder):
    """What nft says against the rules, '' when it takes them. The included files are those of the image."""
    rules = re.sub(rf'include "/{FOLDER}/', lambda _: f'include "{folder}/', rules)
    rules = re.sub(r'include "/etc/', lambda _: f'include "{rootfs}/etc/', rules)
    done = subprocess.run(['unshare', '--map-root-user', '--net', 'nft', '--check', '--file', '-'],
                          input=rules, capture_output=True, text=True, timeout=SECONDS)
    if done.stderr.startswith('unshare:'):
        raise NoAnswer(done.stderr.strip())
    return '' if done.returncode == 0 else done.stderr.strip() or f'nft ended with {done.returncode}'


def problems(rootfs):
    """What is wrong with the firewall of the image; [] when nothing is."""
    rootfs = Path(rootfs).resolve()
    missing = [tool for tool in TOOLS if not shutil.which(tool)]
    if missing:
        raise NoAnswer(f'needs {", ".join(missing)}')
    folder, out = rootfs/FOLDER, []
    with tempfile.TemporaryDirectory() as work:
        bad = Path(work)/'nftables.d'
        shutil.copytree(folder, bad)
        (bad/BROKEN).parent.mkdir(parents=True, exist_ok=True)
        (bad/BROKEN).write_text('this is no rule\n')
        for name, networks in (('before the network runs', {}), ('with the cable', CABLE)):
            rules = render(rootfs, folder, networks)
            out += [f'{name}: {file} is not in the rules' for file in OURS if f'include "/{FOLDER}/{file}"' not in rules]
            if networks and not re.search(r'iifname "?\{? ?"?eth0"?.* jump input_lan', rules):
                out.append(f'{name}: nothing leads to the rules of the zone lan')
            said = refusal(rules, rootfs, folder)
            if said:
                out.append(f'{name}: nft refuses the rules: {said[:300]}')
                continue
            said = refusal(render(rootfs, bad, networks), rootfs, bad)
            if Path(BROKEN).name not in said:
                raise NoAnswer(f'{name}: a file with a bad line was not refused for it: {said[:300] or "accepted"}')
    return out


def main(argv):
    if len(argv) != 1:
        sys.exit(__doc__)
    try:
        found = problems(argv[0])
    except (NoAnswer, OSError, subprocess.TimeoutExpired) as error:
        print(f'not judged: {error}')
        return 2
    print('\n'.join(found) or 'nft takes the whole firewall of the image, and refuses it with one bad line')
    return int(bool(found))


if __name__ == '__main__':
    sys.exit(main(sys.argv[1:]))
