"""Compare the addresses in a Pi 4 device tree with those of the emulator binary that is about to run it.

usage: address_map.py QEMU DTB    0 fits, 1 does not fit

The emulator is asked itself (info mtree, processors stopped), so nobody has to
keep a list of its addresses.
"""
from pathlib import Path
import re
import struct
import subprocess
import sys

# Device-tree type -> name of the emulator's region. Every enabled node of these types is compared; the rest is not modelled.
MODELLED = {
    'brcm,bcm2711-cprman': 'bcm2835-cprman', 'brcm,bcm2835-mbox': 'bcm2835-mbox', 'brcm,bcm2711-gpio': 'bcm2838_gpio',
    'arm,pl011': 'pl011', 'brcm,bcm2835-spi': 'bcm2835-spi', 'brcm,bcm2711-i2c': 'bcm2835-i2c',
    'brcm,bcm2835-aux': 'bcm2835-aux', 'brcm,bcm2835-usb': 'dwc2', 'arm,gic-400': 'gic_dist',
    'brcm,bcm2711-avs-monitor': 'bcm2838-thermal', 'brcm,bcm2835-dma': 'bcm2835-dma', 'brcm,bcm2711-pm': 'bcm2835-powermgt',
    'brcm,bcm2711-rng200': 'bcm2838-rng200', 'brcm,bcm2835-mmc': 'sdhci', 'brcm,bcm2711-emmc2': 'sdhci',
    'brcm,bcm2711-pcie': 'bcm2838_pcie_cfg_regs', 'brcm,bcm2711-genet-v5': 'bcm2838_genet_regs',
    'brcm,bcm2836-l1-intc': 'bcm2836-control'}
INSIDE = {'brcm,bcm2835-mbox': 0x80}    # the tree names the mailbox itself, the emulator the block it sits in
FEWEST = 15     # fewer compared addresses mean that the tree was not understood


def tree(data):
    """{path: {property: bytes}} of a flattened device tree."""
    head = struct.unpack('>10I', data[:40])
    at, strings, path, nodes = head[2], head[3], [], {}

    def text(offset):
        return data[offset:data.index(b'\0', offset)].decode()

    while True:
        token, = struct.unpack_from('>I', data, at)
        at += 4
        if token == 1:
            name = text(at)
            path.append(name)
            at = (at + len(name) + 4) & ~3
            nodes['/'.join(path) or '/'] = {}
        elif token == 2:
            path.pop()
        elif token == 3:
            size, name = struct.unpack_from('>II', data, at)
            at += 8
            nodes['/'.join(path) or '/'][text(strings + name)] = data[at:at + size]
            at = (at + size + 3) & ~3
        elif token == 9:
            return nodes


def words(value):
    return struct.unpack(f'>{len(value) // 4}I', value)


def number(cells):
    return sum(c << 32 * i for i, c in enumerate(reversed(cells)))


def cpu_address(nodes, path):
    """First address of a node as the processor sees it, through every ranges above it."""
    parent = path.rpartition('/')[0]
    cells = words(nodes[parent or '/'].get('#address-cells', b'\0\0\0\2'))[0]
    address = number(words(nodes[path]['reg'])[:cells])
    while parent:
        above = parent.rpartition('/')[0] or '/'
        ranges = nodes[parent].get('ranges')
        up, size = words(nodes[above]['#address-cells'])[0], words(nodes[parent]['#size-cells'])[0]
        if ranges is None:
            raise ValueError(f'{parent} has no ranges')
        w = words(ranges)
        step = cells + up + size
        for i in range(0, len(w), step):
            child, cpu, length = number(w[i:i + cells]), number(w[i + cells:i + cells + up]), number(w[i + cells + up:i + step])
            if child <= address < child + length:
                address += cpu - child
                break
        else:
            if w:
                raise ValueError(f'{path}: {address:#x} is outside the ranges of {parent}')
        cells, parent = up, '' if above == '/' else above
    return address


def emulator_map(text):
    """(regions {(name, first address)}, PCIe window (processor, bus, size)) from the answer to info mtree"""
    system = text.split('address-space: memory\n', 1)[1].split('\n\n', 1)[0]
    regions = {(m[2], int(m[1], 16)) for m in re.finditer(
        r'^ +([0-9a-f]{16})-[0-9a-f]{16} \(prio -?\d+, [^)]*\): (\S+)$', system, re.M)}
    w = re.search(r'^ +([0-9a-f]{16})-([0-9a-f]{16}) .*alias bcm2838_pcie_mmio_alias @\S+ ([0-9a-f]{16})-[0-9a-f]{16}$', system, re.M)
    first, last, bus = (int(x, 16) for x in w.groups())
    return regions, (first, bus, last - first + 1)


def differences(nodes, regions, window):
    """(list of differences, number of addresses compared)"""
    bad, seen = [], 0
    for path, node in nodes.items():
        kind = node.get('compatible', b'').split(b'\0')[0].decode()
        if kind not in MODELLED or 'reg' not in node or node.get('status', b'okay\0').rstrip(b'\0') not in (b'okay', b'ok'):
            continue
        seen += 1
        address = cpu_address(nodes, path)
        if (MODELLED[kind], address - INSIDE.get(kind, 0)) not in regions:
            bad.append(f'{path}: the tree says {address:#x}, the emulator has no {MODELLED[kind]} there')
        if kind == 'brcm,bcm2711-pcie':
            r = words(node['ranges'])
            tree_window = (number(r[3:5]), number(r[1:3]), number(r[5:7]))
            seen += 2
            if len(r) != 7 or tree_window != window:
                bad.append('PCIe window: tree %#x -> bus %#x, %#x bytes; emulator %#x -> bus %#x, %#x bytes' % (tree_window + window))
            d = words(node['dma-ranges'])
            if len(d) != 7 or number(d[1:3]) != number(d[3:5]):
                bad.append('PCIe memory access: the tree shifts the addresses, the emulator does not')
    return bad, seen


def ask(qemu):
    """The emulator's own answer to info mtree. No guest code runs."""
    return subprocess.run(
        [qemu, '-M', 'raspi4b', '-m', '2G', '-S', '-display', 'none', '-serial', 'none', '-nic', 'none', '-monitor', 'stdio'],
        input='info mtree\nquit\n', capture_output=True, text=True, timeout=60, check=True).stdout


def require_fit(qemu, dtb):
    """Raise when the emulator is not the one this device tree needs; else return what was compared."""
    regions, window = emulator_map(ask(qemu))
    bad, seen = differences(tree(Path(dtb).read_bytes()), regions, window)
    if seen < FEWEST:
        bad.append(f'only {seen} addresses compared')
    if bad:
        raise RuntimeError(f'not started, {qemu} does not fit the device tree of this image '
                           '(README.md, "Which emulator"):\n' + '\n'.join(bad))
    return f'address map fits: {seen} addresses compared, PCIe window %#x -> bus %#x, %#x bytes' % window


if __name__ == '__main__':
    if len(sys.argv) != 3:
        raise SystemExit(__doc__)
    try:
        print(require_fit(*sys.argv[1:]))
    except RuntimeError as error:
        raise SystemExit(str(error))
