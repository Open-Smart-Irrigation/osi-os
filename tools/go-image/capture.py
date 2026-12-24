"""What a guest sent, read from a QEMU filter-dump capture (pcap, Ethernet).

Every frame that does not come from the emulator's own end counts as an
attempt to reach somebody unless it is named below as harmless.
"""
import ipaddress
from pathlib import Path
import struct

LOCAL = ipaddress.ip_network('192.0.2.0/24')
RESOLVER = '192.0.2.3'
# The emulator's own ends of the closed network: gateway, resolver, test server.
OURS = {'192.0.2.2', RESOLVER, '192.0.2.100'}
# libslirp's own hardware addresses are 52:55 or 52:56 and the last four bytes
# of the address it speaks for. The guest's card has another one.
EMULATOR = ({b'\x52\x55' + ipaddress.ip_address(a).packed for a in OURS}
            | {b'\x52\x56\0\0\0' + bytes([n]) for n in (2, 3)})
# Neighbour and router discovery, and the group reports that go with it.
IPV6_NEIGHBOURS = {131, 132, 133, 134, 135, 136, 143}
# At its start tailscaled 1.104.6 writes a TCP segment with this content and no time to live into
# its own network device, from and to its service address, to see whether the kernel joins such
# segments. The kernel answers that the time to live ran out, and the answer leaves by the default route.
TUNNEL_ADDRESS, TUNNEL_PROBE = ipaddress.ip_address('100.100.100.100'), b'tailscale-probe-tun-gro' * 2
TUNNEL_ANSWER = f"the kernel's answer to tailscaled's test of its own network device, to {TUNNEL_ADDRESS}"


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
    """(kind, text) of one frame the guest sent, None for one of the emulator's.

    kind is 'time' for time sync with a server the image names, 'local' for
    what is named here as harmless, and 'outbound' for everything else.
    """
    # The emulator sends to the guest or to a group, never to itself: a frame with
    # its address at both ends was sent by the guest under a borrowed one.
    if frame[6:12] in EMULATOR and frame[:6] not in EMULATOR:
        return None
    try:
        return judge(frame, time_servers)
    except (struct.error, IndexError, ValueError):
        return 'outbound', f'unreadable frame of {len(frame)} bytes'


def judge(frame, time_servers):
    ether, ip = struct.unpack_from('>H', frame, 12)[0], frame[14:]
    if ether == 0x0806:
        asked = ipaddress.ip_address(ip[24:28])
        return 'local' if asked in LOCAL else 'outbound', f'ARP for {asked}'
    if ether == 0x0800:
        head, proto = (ip[0] & 15) * 4, ip[9]
        target = ipaddress.ip_address(ip[16:20])
        ip = ip[:struct.unpack_from('>H', ip, 2)[0]]
    elif ether == 0x86dd:
        head, proto = 40, ip[6]
        target = ipaddress.ip_address(ip[24:40])
        if proto == 0:  # hop-by-hop options, in front of every group report
            proto, head = ip[40], 48 + ip[41] * 8
    else:
        return 'outbound', f'ethertype {ether:#06x}'
    segment, where = ip[head:], str(target)
    if proto == 17:
        source_port, port = struct.unpack_from('>HH', segment)
        data = segment[8:]
        if port == 53:
            name = dns_name(data)
            timed = where == RESOLVER and name in time_servers
            return 'time' if timed else 'outbound', f'name lookup {name} at {where}'
        if port == 123 and where in time_servers and len(data) >= 48 and data[0] & 7 == 3:
            return 'time', f'NTP to {where}'
        if (source_port, port) == (68, 67) and (where == '255.255.255.255' or where in OURS):
            return 'local', 'DHCP'
        if (source_port, port, where) == (546, 547, 'ff02::1:2'):
            return 'local', 'DHCPv6'
        return 'outbound', f'UDP {source_port} to {where}:{port}'
    if proto == 6:
        port, flags = struct.unpack_from('>H', segment, 2)[0], segment[13]
        if where in OURS and flags & 0x12 != 0x02:
            return 'local', 'TCP answer'
        return 'outbound', f'TCP connection to {where}:{port}'
    if proto == 1 and target == TUNNEL_ADDRESS and segment[:2] == b'\x0b\0':
        quoted, both = segment[8:], TUNNEL_ADDRESS.packed * 2
        if (quoted[:1], quoted[9:10], quoted[12:20], quoted[40:]) == (b'\x45', b'\x06', both, TUNNEL_PROBE):
            return 'outbound', TUNNEL_ANSWER
    if proto == 2 and target.version == 4 and target in ipaddress.ip_network('224.0.0.0/24'):
        return 'local', 'group report'
    if proto == 58 and segment[0] in IPV6_NEIGHBOURS and (target.is_link_local or where.startswith('ff02::')):
        return 'local', 'IPv6 neighbour discovery'
    return 'outbound', f'IP protocol {proto} to {where}'


def sent(path, time_servers, first=0, last=None):
    """{kind: {text: count}} over the frames first..last of one capture."""
    out = {'outbound': {}, 'time': {}, 'local': {}}
    for frame in frames(path)[first:last]:
        found = attempt(frame, time_servers)
        if found:
            out[found[0]][found[1]] = out[found[0]].get(found[1], 0) + 1
    return out
