"""The closed emulator network, with the launcher's own bridge command and no guest.

A small program takes the place of the emulator: it gets the network socket
Guest.launch() would hand to QEMU and speaks Ethernet on it.
"""
import json
import shutil
import socket
import struct
import subprocess
import sys
import tempfile
import threading
import unittest
from pathlib import Path

import capture
import gatelib
from gate3_outbound_and_link import capturing

Guest = gatelib.BOARDS['pi5'].guest()
MAC = bytes.fromhex('020000000001')


def checksum(data):
    data += b'\0' * (len(data) % 2)
    total = sum(struct.unpack(f'>{len(data) // 2}H', data))
    while total >> 16:
        total = (total & 0xffff) + (total >> 16)
    return ~total & 0xffff


class Wire:
    """QEMU's socket netdev: a length and an Ethernet frame."""

    def __init__(self, fd):
        self.sock, self.buffer = socket.socket(fileno=fd), b''

    def send(self, target, ether, data):
        frame = (target + MAC + struct.pack('>H', ether) + data).ljust(60, b'\0')
        self.sock.sendall(struct.pack('>I', len(frame)) + frame)

    def receive(self, test, seconds=5):
        self.sock.settimeout(seconds)
        try:
            while True:
                while len(self.buffer) < 4 or len(self.buffer) < 4 + struct.unpack('>I', self.buffer[:4])[0]:
                    part = self.sock.recv(65536)
                    if not part:
                        return None
                    self.buffer += part
                size = struct.unpack('>I', self.buffer[:4])[0]
                frame, self.buffer = self.buffer[4:4 + size], self.buffer[4 + size:]
                if test(frame):
                    return frame
        except TimeoutError:
            return None

    def ip(self, mac, source, target, proto, data):
        head = struct.pack('>BBHHHBBH4s4s', 0x45, 0, 20 + len(data), 1, 0, 64, proto, 0,
                           socket.inet_aton(source), socket.inet_aton(target))
        self.send(mac, 0x800, head[:10] + struct.pack('>H', checksum(head)) + head[12:] + data)


def stand_in(fd):
    """DHCP offer, then one TCP exchange with the test server's address."""
    wire, out = Wire(fd), {}
    boot = struct.pack('>BBBBIHH16s16s192s', 1, 1, 6, 0, 7, 0, 0x8000, b'', MAC, b'')
    ask = boot + bytes.fromhex('63825363 350101 37020306 ff'.replace(' ', ''))
    udp = struct.pack('>HHHH', 68, 67, 8 + len(ask), 0) + ask
    wire.ip(b'\xff' * 6, '0.0.0.0', '255.255.255.255', 17, udp)
    offer = wire.receive(lambda f: f[12:14] == b'\x08\0' and f[23] == 17 and f[34:38] == b'\0\x43\0\x44')
    options, at = {}, 14 + 20 + 8 + 240
    while offer and offer[at] != 255:
        if offer[at] == 0:
            at += 1
            continue
        options[offer[at]] = offer[at + 2:at + 2 + offer[at + 1]].hex()
        at += 2 + offer[at + 1]
    out['offered'] = sorted(options)

    me, server = '192.0.2.15', '192.0.2.100'
    out['senders'] = [offer[6:12].hex()] if offer else []
    wire.send(b'\xff' * 6, 0x806, struct.pack('>HHBBH6s4s6s4s', 1, 0x800, 6, 4, 1, MAC, socket.inet_aton(me),
                                              b'', socket.inet_aton(server)))
    reply = wire.receive(lambda f: f[12:14] == b'\x08\x06' and f[20:22] == b'\0\x02')
    out['server_on_wire'] = bool(reply)
    mac = reply[22:28] if reply else b'\xff' * 6
    out['senders'] += [reply[6:12].hex(), mac.hex()] if reply else []

    def tcp(target, port, flags, seq, ack, data=b''):
        body = struct.pack('>HHIIBBHHH', 40000 + port, port, seq, ack, 0x50, flags, 64000, 0, 0) + data
        pseudo = socket.inet_aton(me) + socket.inet_aton(target) + struct.pack('>BBH', 0, 6, len(body))
        body = body[:16] + struct.pack('>H', checksum(pseudo + body)) + body[18:]
        wire.ip(mac, me, target, 6, body)

    def answer(flags):
        return wire.receive(lambda f: f[12:14] == b'\x08\0' and f[23] == 6 and f[47] & flags == flags, 8)

    tcp(server, 443, 2, 100, 0)
    syn = answer(0x12)
    out['connected'] = bool(syn)
    if syn:
        ack = struct.unpack_from('>I', syn, 38)[0] + 1
        tcp(server, 443, 0x10, 101, ack)
        tcp(server, 443, 0x18, 101, ack, b'hello\n')
        data = answer(0x18)
        size = struct.unpack_from('>H', data, 16)[0] - 40 if data else 0
        out['answer'] = data[54:54 + size].decode() if data else None
    # The resolver takes a question and never answers: no time server gets an address this way.
    question = struct.pack('>HHHHHH', 1, 256, 1, 0, 0, 0) + b'\4pool\3ntp\3org\0' + struct.pack('>HH', 1, 1)
    wire.ip(bytes.fromhex('5255c0000203'), me, '192.0.2.3', 17,
            struct.pack('>HHHH', 5001, 53, 8 + len(question), 0) + question)
    out['resolved'] = bool(wire.receive(lambda f: f[12:14] == b'\x08\0' and f[23] == 17 and f[34:36] == b'\0\x35', 3))
    # Beyond the closed network the emulator itself refuses: a reset, never an opened connection.
    tcp('198.51.100.9', 80, 2, 100, 0)
    reply = wire.receive(lambda f: f[12:14] == b'\x08\0' and f[23] == 6
                         and f[26:30] == socket.inet_aton('198.51.100.9'), 3)
    out['outside'] = 'reset' if reply and reply[47] & 0x16 == 0x14 else reply and reply[47]
    print('RESULT ' + json.dumps(out), flush=True)


class StandIn(Guest):
    def __init__(self, work):
        self.work = self.receipts = Path(work)
        self.qemu, self.ram, self.upgrade, self.private, self.direct_io = 'none', 1, None, False, False
        self.process = self.bridge = self.radio = None
        self.boots, self.port = 0, gatelib.free_port()
        (self.work/'cmdline.txt').write_text('')

    def qemu_args(self, wire_fd, disk, cmdline, inspection):
        return [sys.executable, __file__, 'stand-in', '-nic', f'socket,fd={wire_fd}']


@unittest.skipUnless(shutil.which('qemu-system-x86_64'), 'no QEMU for the bridge')
class ClosedNetwork(unittest.TestCase):
    def test_network(self):
        with tempfile.TemporaryDirectory(dir=Path.cwd()) as folder, socket.create_server(('127.0.0.1', 0)) as server:
            def echo():
                peer, _ = server.accept()
                with peer:
                    peer.sendall(b'got ' + peer.recv(100))
                    peer.recv(100)
            threading.Thread(target=echo, daemon=True).start()
            vm = capturing(StandIn)(folder)
            vm.reach(server.getsockname()[1])
            vm.launch()
            try:
                out = json.loads(vm.expect(rb'RESULT (.*?)\r?\n', 40).group(1))
            finally:
                errors = (vm.work/'bridge.stderr').read_text()
                vm.stop()
                console = (vm.work/'qemu-1.serial').read_text()
        self.assertEqual([e for e in errors.splitlines() if 'hub 0 with no nics' not in e], [])
        # The capture must not take the place of the launcher's console log.
        self.assertIn('RESULT', console)
        # The reason for give_network(): no router (3) and no resolver (6) in the offer.
        self.assertNotIn(3, out['offered'])
        self.assertNotIn(6, out['offered'])
        self.assertIn(1, out['offered'])
        # capture.py tells the emulator's own frames by these addresses.
        self.assertEqual(len(out['senders']), 3)
        self.assertLessEqual({bytes.fromhex(s) for s in out['senders']}, capture.EMULATOR)
        self.assertNotIn(MAC, capture.EMULATOR)
        self.assertFalse(out['resolved'])
        self.assertEqual((out['connected'], out['answer'], out['outside']), (True, 'got hello\n', 'reset'))


class EveryBoard(unittest.TestCase):
    """The capture and the memory with each board's real emulator arguments; nothing is started."""

    def arguments(self, board, folder, change=lambda args: args):
        class Changed(board.guest()):
            def qemu_args(self, *given):
                return change(super().qemu_args(*given))
        vm = capturing(Changed).__new__(capturing(Changed))
        vm.work = vm.receipts = Path(folder)
        vm.qemu, vm.ram, vm.boots, vm.private = Path('/none/qemu'), board.ram, 1, False
        if board.name == 'pi4':
            vm.extra_args = ()
        return vm.qemu_args(7, 'disk', 'console=x', False)

    def test_capture(self):
        self.assertEqual(sorted(gatelib.BOARDS), ['pi4', 'pi5'])
        for board in gatelib.BOARDS.values():
            with self.subTest(board.name), tempfile.TemporaryDirectory(dir=Path.cwd()) as folder:
                args = self.arguments(board, folder)
                card = args[args.index('-nic') + 1]
                self.assertEqual(card.split(',')[:3], ['socket', 'id=osinet', 'fd=7'])
                self.assertEqual(card.split(',')[3:], ['mac=52:54:00:27:11:04'] if board.name == 'pi4' else [])
                self.assertEqual(args[args.index('-object') + 1],
                                 f'filter-dump,id=osicap,netdev=osinet,file={folder}/net-1.pcap')
                self.assertEqual(args[args.index('-m') + 1], {'pi4': '2G', 'pi5': '4G'}[board.name])

    def test_unknown_card_is_not_judged(self):
        for name, change in (
                ('no card', lambda args: [a for a in args if not str(a).startswith('socket,')]),
                ('two cards', lambda args: [*args, '-nic', 'socket,fd=7']),
                ('another descriptor', lambda args: [str(a).replace('fd=7', 'fd=70') for a in args])):
            for board in gatelib.BOARDS.values():
                with self.subTest(name, board=board.name), tempfile.TemporaryDirectory(dir=Path.cwd()) as folder, \
                        self.assertRaises(gatelib.NotJudged):
                    self.arguments(board, folder, change)

    def test_memory(self):
        for given, expected in (([], {'pi4': 2, 'pi5': 4}), (['--ram', '1'], {'pi4': 1, 'pi5': 1})):
            for board in gatelib.BOARDS.values():
                a = gatelib.guest_arguments(gatelib.arguments('x')).parse_args(
                    ['--image', 'i', '--board', board.name, '--out', 'o', '--qemu', __file__, *given])
                gate = type('Gate', (), {'board': board, 'out': Path('.'), 'image': 'i', 'keep': lambda *_: None})()
                taken = []
                gatelib.start_guest(gate, a, lambda work, image, qemu, ram: taken.append(ram))
                self.assertEqual(taken, [expected[board.name]])


if __name__ == '__main__':
    if sys.argv[1:2] == ['stand-in']:
        stand_in(int(next(a for a in sys.argv if a.startswith('socket,')).rpartition('=')[2]))
    else:
        unittest.main()
