"""What a guest sent, read from a QEMU filter-dump capture (pcap, Ethernet)."""
import ipaddress
from pathlib import Path
import struct

LOCAL = ipaddress.ip_network('192.0.2.0/24')
# The emulator's own ends of the closed network: gateway, resolver, test server.
OURS = {'192.0.2.2', '192.0.2.3', '192.0.2.100'}


def frames(path):
    """Every complete Ethernet frame; a capture being written may end in half a record."""
    data = Path(path).read_bytes()
    if len(data) < 24:
        return []
    order = {b'\xd4\xc3\xb2\xa1': '<', b'\xa1\xb2\xc3\xd4': '>'}.get(data[:4])
    if order is None or struct.unpack_from(order + 'I', data, 20)[0] != 1:
        raise ValueError(f'{path} is not an Ethernet pcap')
    out, at = [], 24
    while at + 16 <= len(data):
        size = struct.unpack_from(order + 'I', data, at + 8)[0]
        if at + 16 + size > len(data):
            break
        out.append(data[at + 16:at + 16 + size])
        at += 16 + size
    return out


def dns_name(message):
    labels, at = [], 12
    while at < len(message) and message[at]:
        size = message[at]
        if size > 63 or at + 1 + size > len(message):
            return '?'
        labels.append(message[at + 1:at + 1 + size].decode('ascii', 'replace').lower())
        at += 1 + size
    return '.'.join(labels) or '?'


def attempt(frame, time_servers):
    """(kind, text) of one frame the guest sent, None for a frame it received.

    kind is 'outbound' for a try to reach something beyond the local network,
    'time' for time sync, and 'local' for the rest.
    """
    if len(frame) < 34:
        return None
    ether, ip = struct.unpack_from('>H', frame, 12)[0], frame[14:]
    if ether == 0x0800:
        head = (ip[0] & 15) * 4
        proto = ip[9]
        source, target = (ipaddress.ip_address(ip[a:a + 4]) for a in (12, 16))
        ip = ip[:struct.unpack_from('>H', ip, 2)[0]]
        multicast = target.is_multicast or str(target) == '255.255.255.255' or target == LOCAL.broadcast_address
    elif ether == 0x86dd and len(ip) >= 40:
        head, proto = 40, ip[6]
        source, target = ipaddress.ip_address(ip[8:24]), ipaddress.ip_address(ip[24:40])
        multicast = target.is_multicast
    else:
        return None if ether in (0x0806, 0x86dd) else ('local', f'ethertype {ether:#06x}')
    if str(source) in OURS:
        return None
    segment = ip[head:]
    where = str(target)
    if multicast:
        return 'local', f'multicast to {where}'
    beyond = not (target in LOCAL if target.version == 4 else target.is_link_local)
    if proto == 17 and len(segment) >= 8:
        port = struct.unpack_from('>H', segment, 2)[0]
        if port == 53:
            name = dns_name(segment[8:])
            return ('time' if name in time_servers else 'outbound'), f'name lookup {name} at {where}'
        if port == 123:
            return 'time', f'NTP to {where}'
        if port == 67 and not beyond:
            return 'local', 'DHCP'
        # A closed network has nobody to talk to, so a datagram to its gateway counts.
        source_port = struct.unpack_from('>H', segment, 0)[0]
        return 'outbound', f'UDP {source_port} to {where}:{port}'
    if proto == 6 and len(segment) >= 14:
        port, flags = struct.unpack_from('>H', segment, 2)[0], segment[13]
        if flags & 0x12 == 0x02:
            return 'outbound', f'TCP connection to {where}:{port}'
        return 'local', 'TCP answer'
    return ('outbound' if beyond else 'local'), f'IP protocol {proto} to {where}'


def sent(path, time_servers, first=0, last=None):
    """{kind: {text: count}} over the frames first..last of one capture."""
    out = {'outbound': {}, 'time': {}, 'local': {}}
    for frame in frames(path)[first:last]:
        found = attempt(frame, time_servers)
        if found:
            out[found[0]][found[1]] = out[found[0]].get(found[1], 0) + 1
    return out
