#!/usr/bin/env python3
"""Gate 3: an unlinked gateway calls nobody but its time servers; then link and one command.

Every frame of the guest's network card is captured by the emulator. The link
goes over HTTPS to cloud_server.py on this host, with a certificate made for
this run.
"""
from datetime import datetime, timezone
import hashlib
from pathlib import Path
import re
import secrets
import shutil
import subprocess
import sys
import uuid

import capture
import cloud_server
import gatelib
from gatelib import BOARDS, Gate, NotJudged, REPO, ask, http, must, sql
from gate2_fresh_boot import USER, login

ROOTS = 'edge/go/internal/noderoots/node-v20.18.3-roots.pem'
CONTROL_ADDRESS, CONTROL_NAME = '198.51.100.9', 'gate-control.invalid'
SCOPE = 'a clean unlinked gateway without a weather location and without a pending support request'


def capturing(base):
    """The board's launcher with a frame capture per boot and a way to the test server."""
    class CapturingGuest(base):
        def qemu_args(self, wire_fd, disk, cmdline, inspection):
            args = [str(a) for a in super().qemu_args(wire_fd, disk, cmdline, inspection)]
            plain = f'socket,fd={wire_fd}'
            if args.count(plain) != 1:
                raise NotJudged('the launcher does not name its network card the way the capture expects')
            args[args.index(plain)] = f'socket,id=osinet,fd={wire_fd}'
            return [*args, '-object', f'filter-dump,id=osicap,netdev=osinet,file={self.capture()}']

        def capture(self, boot=None):
            return self.work/f'net-{boot or self.boots}.pcap'

        def reach(self, port):
            """Lead 192.0.2.100:443 in the guest to a port on this host's loopback.

            Guest.launch() offers extra_hostfwd as its only opening in the
            network options, so the guest forward rides on a host forward.
            """
            relay = f'{sys.executable} {Path(__file__).with_name("relay.py")} {port}'.replace(',', ',,')
            self.extra_hostfwd = [(gatelib.free_port(),
                                   f'443,guestfwd=tcp:{cloud_server.ADDRESS}:443-cmd:{relay}')]
    return CapturingGuest


def give_network(vm):
    """The closed emulator network hands out an address but no gateway and no
    resolver, unlike a farm's router. Without them a program gives up before
    it sends a frame and the capture would be empty for the wrong reason."""
    must(vm, 'network', """set -e
uci set network.osi_gate=route
uci set network.osi_gate.interface=lan
uci set network.osi_gate.target=0.0.0.0/0
uci set network.osi_gate.gateway=192.0.2.2
uci add_list network.lan.dns=192.0.2.3
uci commit network
/etc/init.d/network reload""", 60)


def outbound(gate, vm, seconds):
    """Boot the prepared gateway, watch it, judge every boot's capture."""
    clean = sql(vm, 'clean state', """SELECT (SELECT count(*) FROM sync_link_state WHERE linked=1)||'/'||
(SELECT count(*) FROM irrigation_zones WHERE latitude IS NOT NULL OR longitude IS NOT NULL)||'/'||
(SELECT count(*) FROM improvement_requests WHERE local_status='QUEUED')""")
    if clean != '0/0/0':
        raise NotJudged(f'the gateway is not {SCOPE}: {clean}')
    gate.fact('scope of the outbound check', SCOPE)
    names = set(must(vm, 'time servers', 'uci -q get system.ntp.server').split())
    gate.fact('time servers of the image', sorted(names))
    if not must(vm, 'default route', "ip route | grep '^default' || true"):
        raise NotJudged('the guest has no default route, so it cannot try to reach anybody')
    ask(vm, 'watch', f'sleep {seconds}', seconds + 300)
    gate.fact('seconds watched after the dashboard server answered', seconds)

    last = vm.capture()
    judged = {boot: None for boot in range(1, vm.boots)}
    judged[vm.boots] = len(capture.frames(last))
    # The proof that the capture sees what it is there to see.
    ask(vm, 'outbound control', f'curl -s -m 4 http://{CONTROL_ADDRESS}/ ; curl -s -m 8 http://{CONTROL_NAME}/', 60)
    control = capture.sent(last, names, first=judged[vm.boots])['outbound']
    if not (any(CONTROL_ADDRESS in t for t in control) and any(CONTROL_NAME in t for t in control)):
        raise NotJudged(f'the capture missed the deliberate calls: {sorted(control)}')

    found, timed = {}, {}
    for boot, count in judged.items():
        seen = capture.sent(vm.capture(boot), names, last=count)
        gate.keep(vm.capture(boot))
        for text, n in seen['outbound'].items():
            found[f'boot {boot}: {text}'] = n
        for text, n in seen['time'].items():
            timed[text] = timed.get(text, 0) + n
    gate.fact('time sync attempts', timed)
    gate.check('the unlinked gateway tries to reach nothing but its time servers', not found,
               '; '.join(f'{text} ({n}x)' for text, n in sorted(found.items())[:12]))


def certificate_patch(binary, roots, authority):
    """(offset, bytes): the test authority in place of one built-in root certificate.

    osi-edge verifies the cloud against the certificates compiled into it
    (noderoots.Pool in main.go) and reads no file or option for more.
    """
    blocks = re.findall(rb'-----BEGIN CERTIFICATE-----.*?-----END CERTIFICATE-----\n', roots, re.S)
    block = max(blocks, key=len)
    if binary.count(roots) != 1 or len(authority) > len(block):
        raise NotJudged('the built-in certificates are not in the osi-edge binary as the source tree has them')
    return binary.index(roots) + roots.index(block), authority + b'\n' * (len(block) - len(authority))


def trust(gate, vm, cloud, source):
    """Exchange one certificate in the guest's own copy of osi-edge."""
    from gate1_zero_node import root_partition
    from run import expand_image
    work = gate.out/'binary'
    work.mkdir()
    try:
        expand_image(gate.image, work/'image.img')
        subprocess.run(['unsquashfs', '-no-progress', '-no-xattrs', '-o', str(root_partition(work/'image.img')),
                        '-d', work/'root', work/'image.img', 'usr/bin/osi-edge'], check=True, capture_output=True)
        binary = (work/'root/usr/bin/osi-edge').read_bytes()
    finally:
        shutil.rmtree(work)
    offset, patch = certificate_patch(binary, (source/ROOTS).read_bytes(), cloud.ca_pem)
    want = hashlib.sha256(binary[:offset] + patch + binary[offset + len(patch):]).hexdigest()
    text = patch.decode().rstrip('\n')
    must(vm, 'exchange certificate', f"""set -e
cat >/tmp/osi-gate-ca <<'PEM'
{text}
PEM
n=$(wc -c </tmp/osi-gate-ca)
while [ "$n" -lt {len(patch)} ]; do echo; n=$((n + 1)); done >>/tmp/osi-gate-ca
cp -p /usr/bin/osi-edge /usr/bin/osi-edge.gate
dd if=/tmp/osi-gate-ca of=/usr/bin/osi-edge.gate bs=1 seek={offset} conv=notrunc
[ "$(sha256sum /usr/bin/osi-edge.gate | cut -c1-64)" = {want} ]
mv /usr/bin/osi-edge.gate /usr/bin/osi-edge
/etc/init.d/osi-edge restart""", 180)
    gate.deviation('one of the certificates compiled into osi-edge was exchanged for the test authority; '
                   'the program code is unchanged')
    if not gatelib.wait_api(vm):
        raise NotJudged('osi-edge does not start with the exchanged certificate')


def request_link(vm, cloud, label):
    return http(vm, label, 'POST', '/api/account-link',
                {'serverUrl': cloud_server.URL, 'action': 'login', 'username': cloud.username,
                 'password': cloud.password}, auth=True)


def refused(gate, vm, cloud):
    """The image as shipped must not link to a server whose certificate nobody signed."""
    if must(vm, 'path to test server', f'curl -sk -m 20 -o /dev/null -w "%{{http_code}}" {cloud_server.URL}/') != '404':
        raise NotJudged('the guest does not reach the test server')
    before = cloud.tls_failures
    status, answer = request_link(vm, cloud, 'link untrusted')
    # The guest has its answer a moment before the server's thread counts the broken handshake.
    broken = gatelib.poll(lambda: cloud.tls_failures > before, 5, 0.1)
    gate.check('the image refuses a server with an unknown certificate',
               status >= 400 and broken and not cloud.links,
               f'HTTP {status} {answer[:200]}; {cloud.tls_failures - before} broken handshakes')


def link(gate, vm, cloud, password):
    status, answer = request_link(vm, cloud, 'link')
    if not gate.check('the gateway links over HTTPS', status == 200 and len(cloud.links) == 1,
                      f'HTTP {status}' + ('' if status == 200 else f' {answer[:300]}')):
        return
    eui = must(vm, 'gateway eui', 'uci get osi-server.cloud.device_eui').upper()
    gate.check('the link names this gateway', cloud.links[0].get('gatewayDeviceEui') == eui)
    # The link asks for a service restart; the first poll follows it.
    path = f'/api/v1/sync/gateways/{eui}/pending-commands'
    if not gate.check('the linked gateway asks the server for commands',
                      gatelib.poll(lambda: cloud.seen('GET', path), 420)):
        return
    if not gatelib.wait_api(vm) or not login(vm, password):
        raise NotJudged('no login after the link')
    status, answer = http(vm, 'zone', 'POST', '/api/irrigation-zones', {'name': 'Gate zone'}, auth=True)
    if status not in (200, 201):
        raise NotJudged(f'no zone for the command: {status} {answer[:200]}')
    zone, actor = sql(vm, 'zone ids', "SELECT z.zone_uuid||' '||u.user_uuid FROM irrigation_zones z "
                                      "JOIN users u ON u.id=z.user_id WHERE z.name='Gate zone'").split()
    command = cloud.queue('UPSERT_ZONE_NAME', {
        'command_id': str(uuid.uuid4()), 'command_type': 'UPSERT_ZONE_NAME', 'zone_uuid': zone,
        'actor_user_uuid': actor, 'gateway_device_eui': eui,
        'requested_at': datetime.now(timezone.utc).strftime('%Y-%m-%dT%H:%M:%S.000Z'),
        'values': {'name': 'Renamed by the cloud'}})
    gatelib.poll(lambda: cloud.answers(command), 180)
    answers = cloud.answers(command)
    gate.check('the command is answered as applied',
               answers and all((a.get('status'), a.get('result')) == ('ACKED', 'APPLIED') for a in answers),
               [(a.get('status'), a.get('result'), a.get('reason')) for a in answers])
    gate.check('the command took effect in the farm database',
               sql(vm, 'zone name', f"SELECT name FROM irrigation_zones WHERE zone_uuid='{zone}'")
               == 'Renamed by the cloud')
    ask(vm, 'after answer', 'sleep 45', 120)
    gate.check('the command was carried out and answered once',
               sql(vm, 'ledger', f"SELECT (SELECT count(*) FROM applied_commands WHERE command_id='{command}')||'/'||"
                                 '(SELECT count(*) FROM command_ack_outbox WHERE delivered_at IS NULL)') == '1/0'
               and len(cloud.answers(command)) == 1, f'{len(cloud.answers(command))} answers')


def judge(gate, vm, cloud, seconds, trust_server=None):
    gatelib.first_boot(vm)
    give_network(vm)
    if not gatelib.wait_api(vm) or not gatelib.identity_from_radio(vm, gate, gatelib.radio_region(gate.board)):
        raise NotJudged('the gateway could not be prepared; see gate 2')
    gatelib.reboot(vm)
    if not gatelib.wait_api(vm) or ask(vm, 'provisioned', gatelib.PROVISIONED)[0]:
        raise NotJudged('ChirpStack is not provisioned after one restart; see gate 2')
    outbound(gate, vm, seconds)
    password = secrets.token_urlsafe(18)
    if http(vm, 'account', 'POST', '/auth/register', {'username': USER, 'password': password})[0] != 201 \
            or not login(vm, password):
        raise NotJudged('no first account; see gate 2')
    refused(gate, vm, cloud)
    if trust_server is None:
        gate.cannot_judge('link over HTTPS and one command answered',
                          'osi-edge accepts only the certificates compiled into it (cmd/osi-edge/main.go: '
                          'wireCloud(path, noderoots.Pool())), so no unchanged image can link to a test server; '
                          '--trust-test-server exchanges one certificate in the guest')
        return
    trust_server(gate, vm, cloud)
    link(gate, vm, cloud, password)


def main(argv=None):
    p = gatelib.guest_arguments(gatelib.arguments(__doc__.splitlines()[0]))
    p.add_argument('--watch', type=int, default=900, help='seconds to watch the unlinked gateway')
    p.add_argument('--trust-test-server', action='store_true',
                   help='exchange one certificate compiled into osi-edge, in the guest, for the test authority; '
                        'recorded as a deviation')
    p.add_argument('--source', type=Path, default=REPO, help='the tree the image was built from')
    a = p.parse_args(argv)
    board = BOARDS[a.board]

    def body(gate):
        with cloud_server.CloudServer(gate.out/'server') as cloud:
            vm = gatelib.start_guest(gate, a, capturing(board.guest()))
            try:
                vm.reach(cloud.port)
                judge(gate, vm, cloud, a.watch,
                      (lambda g, v, c: trust(g, v, c, a.source.resolve())) if a.trust_test_server else None)
            finally:
                gatelib.stop_guest(vm)
                cloud.write_log(gate.keep(gate.out/'server-requests.json'))
                (gate.out/'server/server.key').unlink(missing_ok=True)
    return Gate('3 outbound and link', board, a.image, a.out).run(body)


if __name__ == '__main__':
    sys.exit(main())
