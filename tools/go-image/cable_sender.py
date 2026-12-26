"""Another machine on the guest's cable, with any sender address.

The emulated network forwards IPv4 from its own address alone. This puts whole
frames on the cable, through a filter of the emulator, and reads the answers
from the capture of the same network card.
"""
import ipaddress
import os
import socket
import struct
import time

import capture
from gate3_outbound_and_link import capturing

MAC = bytes.fromhex('020000000009')
SOCKET = 'cable.sock'
SYN, RST, SYN_ACK = 0x02, 0x04, 0x12
ROUNDS, SECONDS = 4, 5


def checksum(source, target, proto, data):
    data = source.packed + target.packed + struct.pack('>II', len(data), proto) + data
    data += b'\0' * (len(data) % 2)
    total = sum(struct.unpack(f'>{len(data) // 2}H', data))
    while total >> 16:
        total = (total & 0xffff) + (total >> 16)
    return ~total & 0xffff


def header_sum(data):
    total = sum(struct.unpack('>10H', data))
    while total >> 16:
        total = (total & 0xffff) + (total >> 16)
    return ~total & 0xffff


def frame(mac, source, target, proto, data, at):
    """One packet; `at` is where the checksum belongs in data."""
    data = data[:at] + struct.pack('>H', checksum(source, target, proto, data)) + data[at + 2:]
    if source.version == 6:
        ether, head = 0x86dd, struct.pack('>IHBB', 6 << 28, len(data), proto, 255) + source.packed + target.packed
    else:
        ether, head = 0x0800, struct.pack('>BBHHHBBH', 0x45, 0, 20 + len(data), 1, 0, 64, proto, 0) + source.packed + target.packed
        head = head[:10] + struct.pack('>H', header_sum(head)) + head[12:]
    return (mac + MAC + struct.pack('>H', ether) + head + data).ljust(60, b'\0')


def hello(mac, source, target):
    """Ask for the guest's hardware address; the guest learns the sender's from the question."""
    if source.version == 4:
        return (b'\xff' * 6 + MAC + struct.pack('>HHHBBH', 0x0806, 1, 0x0800, 6, 4, 1)
                + MAC + source.packed + bytes(6) + target.packed).ljust(60, b'\0')
    group = ipaddress.ip_address('ff02::1:ff00:0').packed[:13] + target.packed[13:]
    question = struct.pack('>BBHI', 135, 0, 0, 0) + target.packed + b'\1\1' + MAC
    return frame(b'\x33\x33' + group[12:], source, ipaddress.ip_address(group), 58, question, 2)


def connect(mac, source, target, port, own, flags=SYN, number=1):
    return frame(mac, source, target, 6, struct.pack('>HHIIBBHHH', own, port, number, 0, 0x50, flags, 64000, 0, 0), 16)


def answer(data, source, target, port, own):
    """'accepted', 'refused' or None: what this frame of the guest says to that connection."""
    if data[:6] != MAC or len(data) < 54:
        return None
    if data[12:14] == b'\x86\xdd':
        proto, sender, receiver, segment = data[20], data[22:38], data[38:54], data[54:]
    elif data[12:14] == b'\x08\0':
        proto, sender, receiver, segment = data[23], data[26:30], data[30:34], data[14 + (data[14] & 15) * 4:]
    else:
        return None
    if proto != 6 or (sender, receiver) != (target.packed, source.packed) or len(segment) < 14 \
            or struct.unpack_from('>HH', segment) != (port, own):
        return None
    return 'refused' if segment[13] & RST else 'accepted' if segment[13] & SYN_ACK == SYN_ACK else None


def sending(base):
    """The board's launcher with a capture of the network card and a way to put frames on its cable."""
    class SendingGuest(capturing(base)):
        def qemu_args(self, wire_fd, disk, cmdline, inspection):
            return [*super().qemu_args(wire_fd, disk, cmdline, inspection),
                    '-chardev', f'socket,id=osicable,path={SOCKET},server=on,wait=off',
                    '-object', 'filter-redirector,id=osisend,netdev=osinet,queue=tx,indev=osicable']

        def from_the_cable(self, mac, cases):
            """{(source, port): answer} for a new connection from each (source, target, port); None: no answer."""
            mac, told = bytes.fromhex(mac.replace(':', '')), {}
            cases = [(ipaddress.ip_address(s), ipaddress.ip_address(t), port, 50000 + n) for n, (s, t, port) in enumerate(cases)]
            folder = os.open(self.work, os.O_RDONLY)          # a socket's path has room for 107 bytes
            try:
                with socket.socket(socket.AF_UNIX) as cable:
                    cable.settimeout(10)
                    cable.connect(f'/proc/self/fd/{folder}/{SOCKET}')
                    first = len(capture.frames(self.net_capture()))
                    for number in range(1, ROUNDS + 1):
                        for make in (lambda c: hello(mac, *c[:2]), lambda c: connect(mac, *c, number=number)):
                            for case in cases:
                                if (str(case[0]), case[2]) not in told:
                                    data = make(case)
                                    cable.sendall(struct.pack('>I', len(data)) + data)
                            time.sleep(1)
                        end = time.monotonic() + SECONDS
                        while len(told) < len(cases) and time.monotonic() < end:
                            for data in capture.frames(self.net_capture())[first:]:
                                for source, target, port, own in cases:
                                    said = answer(data, source, target, port, own)
                                    if said:
                                        told.setdefault((str(source), port), said)
                            time.sleep(0.5)
                    for case in cases:                       # leave no half-open connection behind
                        if told.get((str(case[0]), case[2])) == 'accepted':
                            data = connect(mac, *case, flags=RST, number=ROUNDS + 2)
                            cable.sendall(struct.pack('>I', len(data)) + data)
            finally:
                os.close(folder)
            return {(str(s), port): told.get((str(s), port)) for s, _, port, _ in cases}
    return SendingGuest
