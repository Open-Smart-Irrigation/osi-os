"""What the board's firmware reads from an image before any kernel runs: config.txt and the device tree.

The emulators do not test it. raspi5b.c builds the nodes behind the RP1 chip anew (GPIO, PWM, Ethernet and the name
gpiochip0), tools/raspi4/pi4.py sets others, and both start the kernel with their own first program. An image with a
damaged tree or another start program would pass every gate that boots it and fail on the board.
"""
import struct
import subprocess

SETTINGS = {'spi=on', 'i2c_arm=on'}
# Each of these replaces a file the firmware picks by itself. The image has the files under their usual names.
REPLACED = {'armstub', 'kernel', 'device_tree', 'os_prefix', 'overlay_prefix'}
# Alias of the device tree -> (how the node's compatible list begins, switched on in the tree itself).
# The others are switched on by SETTINGS.
BOARDS = {
    'pi5': {
        'trees': ('bcm2712-rpi-5-b.dtb', 'bcm2712d0-rpi-5-b.dtb'), 'files': (), 'settings': {'cooling_fan=okay'},
        'aliases': {'gpiochip0': ('raspberrypi,rp1-gpio', True), 'ethernet0': ('raspberrypi,rp1-gem', True),
                    'mmc0': ('brcm,bcm2712-sdhci', True), 'spi0': ('snps,dw-apb-ssi', False),
                    'i2c1': ('snps,designware-i2c', False)},
        'nodes': {'/cooling_fan': 'pwm-fan'}},
    'pi4': {
        'trees': ('bcm2711-rpi-4-b.dtb',), 'files': ('start4.elf', 'fixup4.dat'), 'settings': set(),
        'aliases': {'gpio': ('brcm,bcm2711-gpio', True), 'ethernet0': ('brcm,bcm2711-genet-v5', True),
                    'mmc0': ('brcm,bcm2711-emmc2', True), 'spi0': ('brcm,bcm2835-spi', False),
                    'i2c1': ('brcm,bcm2711-i2c', False)},
        'nodes': {}},
}


class Unreadable(Exception):
    pass


def read(volume, name):
    done = subprocess.run(['mtype', '-i', volume, f'::{name}'], stdout=subprocess.PIPE, stderr=subprocess.DEVNULL)
    if done.returncode or not done.stdout:
        raise Unreadable(f'{name} is missing or empty')
    return done.stdout


def tree(data):
    """{path: {property: bytes}} of a flattened device tree."""
    nodes, path = {}, []
    try:
        magic, size, at, strings = struct.unpack_from('>4I', data)
        if magic != 0xd00dfeed or size > len(data):
            raise ValueError
        while True:
            token, = struct.unpack_from('>I', data, at)
            at += 4
            if token == 1:
                end = data.index(b'\0', at)
                path.append(data[at:end].decode())
                at = end + 4 & ~3
                nodes['/'.join(path) or '/'] = {}
            elif token == 2:
                path.pop()
            elif token == 3:
                length, name = struct.unpack_from('>II', data, at)
                name += strings
                nodes['/'.join(path) or '/'][data[name:data.index(b'\0', name)].decode()] = data[at + 8:at + 8 + length]
                at = at + 8 + length + 3 & ~3
            elif token == 9:
                return nodes
            elif token != 4:
                raise ValueError
    except (struct.error, ValueError, IndexError, KeyError):
        raise Unreadable('is no device tree') from None


def text(value):
    return value.split(b'\0')[0].decode(errors='replace')


def switched_on(nodes, path):
    """The node and every one above it: a bus that is off hides what is behind it."""
    while path:
        if text(nodes.get(path, {}).get('status', b'okay')) not in ('okay', 'ok'):
            return False
        path = path.rpartition('/')[0]
    return True


def tree_problems(nodes, board):
    aliases, out = nodes.get('/aliases', {}), []
    for alias, (kind, on) in board['aliases'].items():
        path = text(aliases.get(alias, b''))
        found = text(nodes.get(path, {}).get('compatible', b''))
        if not path or found != kind:
            out.append(f'{alias} is {found or "no device"}, expected {kind}')
        elif not switched_on(nodes, path if on else path.rpartition('/')[0]):
            out.append(f'{alias} is switched off')
        elif alias == 'spi0':
            radio = nodes.get(f'{path}/spidev@0', {})       # its own state; SETTINGS switch on the bus above it
            if text(radio.get('compatible', b'')) != 'spidev' or text(radio.get('status', b'okay')) not in ('okay', 'ok'):
                out.append('spi0 has no spidev@0, the device of the radio')
    for path, kind in board['nodes'].items():
        if text(nodes.get(path, {}).get('compatible', b'')) != kind:
            out.append(f'{path} is no {kind}')
    switches = nodes.get('/__overrides__', {})
    return out + [f'config.txt cannot set {name}' for name in sorted(s.partition('=')[0] for s in SETTINGS | board['settings'])
                  if not switches.get(name)]


def config_problems(volume, wanted):
    out, seen, given = [], [], set()

    def scan(name):
        if name in seen:
            raise Unreadable(f'{name} is included twice')
        seen.append(name)
        everywhere = True
        for line in read(volume, name).decode(errors='replace').splitlines():
            line = line.partition('#')[0].strip()
            if line.startswith('['):
                everywhere = line.lower() == '[all]'
            elif line.startswith('include '):
                scan(line.split(None, 1)[1])
            key, _, value = (part.strip() for part in line.partition('='))
            if key in REPLACED:
                out.append(f'{name} replaces a file: {line}')
            elif key == 'dtparam' and everywhere:
                given.update(value.split(','))
    scan('config.txt')
    return out + [f'config.txt does not set dtparam={setting}' for setting in sorted(wanted - given)]


def problems(disk, offset, name):
    """Everything on the boot partition at this byte offset that the board would trip over; empty when good."""
    board, volume, out = BOARDS[name], f'{disk}@@{offset}', []
    try:
        out += config_problems(volume, SETTINGS | board['settings'])
    except Unreadable as error:
        out.append(str(error))
    for file in (*board['files'], *board['trees']):
        try:
            data = read(volume, file)
            if file in board['trees']:
                out += [f'{file}: {p}' for p in tree_problems(tree(data), board)]
        except Unreadable as error:
            out.append(str(error) if file in str(error) else f'{file} {error}')
    return out
