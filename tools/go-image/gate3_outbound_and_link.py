#!/usr/bin/env python3
"""Gate 3: an unlinked gateway calls nobody but its time servers; then link and one command.

Between the two it asks a tailscaled without a login for its state, which the
image's login script waits for.

Every frame of the guest's network card is captured by the emulator. The link
goes over HTTPS to cloud_server.py on this host, with a certificate made for
this run.
"""
import contextlib
from datetime import datetime, timezone
import hashlib
import ipaddress
from pathlib import Path
import re
import secrets
import shutil
import subprocess
import sys
import time
import uuid

import capture
import cloud_server
import gatelib
from gatelib import BOARDS, Gate, NotJudged, REPO, ask, http, must, sql
from gate2_fresh_boot import USER, login

ROOTS = 'edge/go/internal/noderoots/node-v20.18.3-roots.pem'
CONTROL_ADDRESS, CONTROL_NAME = '198.51.100.9', 'gate-control.example'
CONTROL_CALLS = (f'TCP connection to {CONTROL_ADDRESS}:80', f'name lookup {CONTROL_NAME} at {capture.RESOLVER}')
TEST_BINARY = '/root/osi-edge.GATE-TEST-CERTIFICATE'
SCOPE = 'a clean unlinked gateway without a weather location and without a pending support request'
# The line of the image's usr/libexec/osi-tailscale-login.sh.
TAILSCALE_STATE = "tailscale status --json 2>/dev/null | jsonfilter -e '@.BackendState' 2>/dev/null"
TAILSCALED = '/usr/sbin/tailscaled'
TAILSCALED_STATE = '/etc/tailscale/tailscaled.state'     # the default of the image's etc/init.d/tailscale
WATCH_SECONDS, REHEARSAL = 900, 'a rehearsal of the script, never a result'
NETWORK_SECONDS = 600     # the growth of the storage comes first, 355 s for the whole second boot at the slowest so far


def capturing(base):
    """The board's launcher with a frame capture per boot and a way to the test server."""
    class CapturingGuest(base):
        def qemu_args(self, wire_fd, disk, cmdline, inspection):
            args = [str(a) for a in super().qemu_args(wire_fd, disk, cmdline, inspection)]
            # The Pi 4 launcher adds the card's address behind the descriptor.
            card = re.compile(rf'socket,fd={wire_fd}(?=,|$)')
            named = [i for i, a in enumerate(args) if card.match(a)]
            if len(named) != 1:
                raise NotJudged('the launcher does not name its network card the way the capture expects')
            args[named[0]] = card.sub(f'socket,id=osinet,fd={wire_fd}', args[named[0]])
            return [*args, '-object', f'filter-dump,id=osicap,netdev=osinet,file={self.net_capture()}']

        def net_capture(self, boot=None):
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


def give_network(gate, vm):
    """The closed emulator network hands out an address but no gateway and no
    resolver, unlike a farm's router. Without them a program gives up before
    it sends a frame and the capture would be empty for the wrong reason.

    The console answers while S08osi-rootfs-resize still grows the storage, minutes before S20network. The settings
    are written at once, so that the services at 99 find them; the reload counts as soon as the network runs."""
    must(vm, 'network', f"""set -e
uci set network.osi_gate=route
uci set network.osi_gate.interface=lan
uci set network.osi_gate.target=0.0.0.0/0
uci set network.osi_gate.gateway=192.0.2.2
uci add_list network.lan.dns={capture.RESOLVER}
uci commit network""", 60)
    start = time.monotonic()
    if not gatelib.wait_until(vm, 'network reload', 'ubus call network reload', NETWORK_SECONDS):
        raise NotJudged(f'the network of the guest does not run after {NETWORK_SECONDS} s')
    gate.fact('seconds until the network of the guest runs', round(time.monotonic() - start))
    gate.allow('test bench', 'the harness set a default route and a resolver in the guest; the emulator offers none')


def outbound(gate, vm, seconds):
    """Watch the prepared gateway and judge every boot's capture; (time servers, frames judged of this boot)."""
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
    start = time.monotonic()
    must(vm, 'watch', f'sleep {seconds}', seconds + 300)
    gate.fact('seconds watched after the dashboard server answered', seconds)
    gate.fact('seconds this watch took, by the clock of the host', round(time.monotonic() - start))

    before = len(capture.frames(vm.net_capture()))
    # The proof that the capture sees what it is there to see.
    ask(vm, 'outbound control', f'curl -s -m 4 http://{CONTROL_ADDRESS}/ ; curl -s -m 8 http://{CONTROL_NAME}/', 60)
    judged = len(capture.frames(vm.net_capture()))
    control = capture.sent(vm.net_capture(), names, first=before, last=judged)
    # Each call may show up several times: curl's connection and lookup are sent again
    # when nobody answers. Both targets are reserved names that no program uses.
    if lost := [call for call in CONTROL_CALLS if not control['outbound'].pop(call, 0)]:
        raise NotJudged(f'the capture missed deliberate calls: {"; ".join(lost)}')

    # Every frame of every boot counts, but for those deliberate calls during the control.
    seen = [(boot, capture.sent(vm.net_capture(boot), names, last=before if boot == vm.boots else None))
            for boot in range(1, vm.boots + 1)] + [(f'{vm.boots}, during the control', control)]
    found, timed = {}, {}
    for boot, kinds in seen:
        for text, n in kinds['outbound'].items():
            found[f'boot {boot}: {text}'] = n
        for text, n in kinds['time'].items():
            timed[text] = timed.get(text, 0) + n
    for boot in range(1, vm.boots + 1):
        gate.keep(vm.net_capture(boot))
    gate.fact('time sync attempts', timed)
    gate.check('the unlinked gateway tries to reach nothing but its time servers', not found,
               '; '.join(f'{text} ({n}x)' for text, n in sorted(found.items())[:12]))
    return names, judged


def of_tailscale(text, servers):
    """Is this one of the calls tailscaled 1.104.6 makes without a login?

    It can ask the relay servers compiled into it when a name lookup fails
    (dnsfallback.go), and it asks the router for a port mapping (portmapper.go).
    The kernel's answer to its test of its own network device comes with them.
    A lookup of its login server is not among them, nor is one of
    log.tailscale.com: the image's init switches the log upload off.
    """
    relay = re.fullmatch(r'TCP connection to (\S+):443', text)
    return (text == capture.TUNNEL_ANSWER
            or re.fullmatch(r'UDP \d+ to 192\.0\.2\.2:5351', text) is not None
            or relay is not None and relay[1] in servers)


def tailscale(gate, vm, names, judged):
    """The state of a tailscaled without a login; only after outbound(), which judges the image as it is.

    The image keeps Tailscale off on a blank card, so it is started here. An
    image that runs it from the start gets no allowance for its calls.
    """
    runs = ask(vm, 'tailscaled runs', 'pidof tailscaled || /etc/init.d/tailscale enabled')[0] == 0
    gate.fact('tailscaled runs on a gateway without a login', 'yes' if runs else 'no')
    servers, start = set(), None
    if not runs:
        listed = ask(vm, 'relay servers', f"""tr '\\000' '\\n' <{TAILSCALED} |
grep -oE '"IPv[46]": *"[0-9a-fA-F.:]+"' | cut -d'"' -f4 | sort -u""", 120)[1].split()
        for address in listed:
            with contextlib.suppress(ValueError):
                servers.add(str(ipaddress.ip_address(address)))
        if not servers:
            raise NotJudged(f'no relay server found in {TAILSCALED}, so its calls cannot be told from others')
        start = len(capture.frames(vm.net_capture()))
        used = must(vm, 'start tailscaled',
                    f'[ ! -e {TAILSCALED_STATE} ] || echo used; /etc/init.d/tailscale start >/dev/null', 90)
        gate.allow('agreed', 'the harness started tailscaled to ask for its state, after the outbound check was judged, '
                             'and stopped it again')
    state = ask(vm, 'tailscale state', f"""n=0
while :; do
    state=$({TAILSCALE_STATE})
    case "$state" in '' | NoState) ;; *) break ;; esac
    n=$((n + 1)); [ "$n" -lt 150 ] || break
    sleep 2
done
printf '<%s>\\n' "$state" """, 1200)[1]
    gate.check('the state of Tailscale without a login is the bare word NeedsLogin', state == '<NeedsLogin>', state)
    if not runs:
        # procd ends the program after the stop script has returned. A state file means a used card to the image.
        must(vm, 'stop tailscaled', f"""/etc/init.d/tailscale stop || exit 1
n=0
while pidof tailscaled >/dev/null; do
    n=$((n + 1)); [ "$n" -lt 60 ] || exit 1
    sleep 1
done
{'' if used else f'rm -f {TAILSCALED_STATE}'}""", 120)

    # Up to the start every call counts, also one that looks like Tailscale's.
    other = {text if runs else f'before the start: {text}': n for text, n in
             capture.sent(vm.net_capture(), names, first=judged, last=start)['outbound'].items()}
    if not runs:
        theirs = {}
        for text, n in capture.sent(vm.net_capture(), names, first=start)['outbound'].items():
            # Its device is tested once per start; a second answer has another reason.
            known = of_tailscale(text, servers) and (text != capture.TUNNEL_ANSWER or n == 1)
            (theirs if known else other)[text] = n
        gate.fact('calls of the tailscaled the harness started', theirs)
        gate.fact('relay servers compiled into tailscaled', len(servers))
    gate.check('nothing else tries to reach anybody during the Tailscale check', not other,
               '; '.join(f'{text} ({n}x)' for text, n in sorted(other.items())[:12]))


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
    """Run osi-edge from a copy in which one certificate is exchanged."""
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
    shipped = hashlib.sha256(binary).hexdigest()
    changed = hashlib.sha256(binary[:offset] + patch + binary[offset + len(patch):]).hexdigest()
    text = patch.decode().rstrip('\n')
    # A copy under its own name, bound over the program until the guest stops: the
    # shipped file stays as it is, and the copy is deleted with the guest's card.
    out = must(vm, 'exchange certificate', f"""set -e
cat >/tmp/osi-gate-ca <<'PEM'
{text}
PEM
n=$(wc -c </tmp/osi-gate-ca)
while [ "$n" -lt {len(patch)} ]; do echo; n=$((n + 1)); done >>/tmp/osi-gate-ca
cp -p /usr/bin/osi-edge {TEST_BINARY}
dd if=/tmp/osi-gate-ca of={TEST_BINARY} bs=1 seek={offset} conv=notrunc
sha256sum </usr/bin/osi-edge | cut -c1-64
sha256sum <{TEST_BINARY} | cut -c1-64
wc -c </usr/bin/osi-edge
wc -c <{TEST_BINARY}
cmp -l /usr/bin/osi-edge {TEST_BINARY} | awk 'NR == 1 {{ a = $1 }} {{ b = $1 }} END {{ print a + 0, b + 0, NR }}'""", 180)
    values = out.split()
    if values[:2] != [shipped, changed] or values[2:4] != [str(len(binary))] * 2:
        raise NotJudged(f'the exchanged program is not the one intended: {values}')
    first, last, count = map(int, values[4:])  # cmp counts bytes from 1
    if not offset < first <= last <= offset + len(patch):
        raise NotJudged(f'bytes {first} to {last} differ, outside the certificate at {offset + 1} to {offset + len(patch)}')
    gate.fact('osi-edge as shipped, SHA-256', shipped)
    gate.fact('osi-edge with the test certificate, SHA-256', changed)
    gate.fact('bytes that differ', f'{count}, all within {offset + 1} to {offset + len(patch)}, '
                                   f'the place of one certificate; both files have {len(binary)} bytes')
    must(vm, 'use test binary', f'mount --bind {TEST_BINARY} /usr/bin/osi-edge && /etc/init.d/osi-edge restart', 90)
    gate.allow('agreed', 'the link ran with a copy of osi-edge in which one compiled-in certificate is exchanged for '
                         'the test authority; the program code is unchanged, see the two hashes')
    if not gatelib.wait_api(vm):
        raise NotJudged('osi-edge does not start with the exchanged certificate')


def request_link(vm, cloud, label):
    return http(vm, label, 'POST', '/api/account-link',
                {'serverUrl': cloud_server.URL, 'action': 'login', 'username': cloud.username,
                 'password': cloud.password}, auth=True)


def refused(gate, vm, cloud):
    """The image as shipped must not link to a server whose certificate nobody signed."""
    # Without its token the server refuses every path but the link.
    code = must(vm, 'path to test server', f'curl -sk -m 20 -o /dev/null -w "%{{http_code}}" {cloud_server.URL}/')
    if code != '401':
        raise NotJudged(f'the guest does not reach the test server: HTTP {code}')
    before = cloud.tls_failures
    status, answer = request_link(vm, cloud, 'link untrusted')
    # The guest has its answer a moment before the server's thread counts the broken handshake.
    broken = gatelib.poll(lambda: cloud.tls_failures > before, 5, 0.1)
    gate.check('the image refuses a server with an unknown certificate',
               status >= 400 and broken and not cloud.links,
               f'HTTP {status} {answer[:200]}; {cloud.tls_failures - before} broken handshakes')


def link(gate, vm, cloud):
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
    if not gatelib.wait_api(vm):
        raise NotJudged('the dashboard server does not answer after the link')
    # From here on osi-edge checks the server's password against the verifier the server sent.
    if not gate.check('the account logs in with its server password after the link', login(vm, cloud.password)):
        return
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
    if seconds < WATCH_SECONDS:
        gate.cannot_judge(REHEARSAL, f'the unlinked gateway is watched for {seconds} s instead of {WATCH_SECONDS} s')
    gatelib.first_boot(vm)
    give_network(gate, vm)
    if not gatelib.wait_api(vm) or not gatelib.identity_from_radio(vm, gate, gatelib.radio_region(gate.board)):
        raise NotJudged('the gateway could not be prepared; see gate 2')
    gatelib.reboot(vm)
    if not gatelib.wait_api(vm) or ask(vm, 'provisioned', gatelib.PROVISIONED)[0]:
        raise NotJudged('ChirpStack is not provisioned after one restart; see gate 2')
    tailscale(gate, vm, *outbound(gate, vm, seconds))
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
    link(gate, vm, cloud)


def main(argv=None):
    p = gatelib.guest_arguments(gatelib.arguments(__doc__.splitlines()[0]))
    p.add_argument('--watch', type=int, default=WATCH_SECONDS,
                   help='seconds to watch the unlinked gateway; fewer than the default is a rehearsal and never a pass')
    p.add_argument('--trust-test-server', action='store_true',
                   help='link with a copy of osi-edge that has the test authority in place of one certificate; '
                        'agreed change, named in the result')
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
