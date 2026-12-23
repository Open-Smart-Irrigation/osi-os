#!/usr/bin/env python3
"""Can the simulated radio show a class B beacon, and does a concentratord without a forwarder stay silent?

A question about the test bench, asked with any factory image and no imported card: row a6 of gate 4 may only judge beacons
when a beacon that is switched on is seen. The guest gets a private radio configuration, so this never ends as passed.

  check_beacon.py --image 0.9.img.gz --board pi5 --region US915 --out NEW-FOLDER
"""
import dataclasses
import sys
import time

import gatelib
from gatelib import BOARDS, Gate, NotJudged, must
import import_guest as guest
import import_startup as startup

ALONE = ('for s in chirpstack-mqtt-forwarder chirpstack-mqtt-forwarder-mesh chirpstack-udp-forwarder chirpstack-gateway-mesh '
         'chirpstack; do [ -x /etc/init.d/$s ] && /etc/init.d/$s stop >/dev/null 2>&1; done; sleep 8; '
         "pgrep -f '/usr/bin/chirpstack-(mqtt|udp|gateway)' && exit 1; pgrep -f /usr/bin/chirpstack-concentratord-")


def main(argv=None):
    p = gatelib.guest_arguments(gatelib.arguments(__doc__.splitlines()[0]))
    p.add_argument('--region', choices=('EU868', 'US915'), default='US915', help='what the radio model of --qemu can run')
    p.add_argument('--silent-seconds', type=int, default=600)
    a = p.parse_args(argv)

    def body(gate):
        vm = gatelib.start_guest(gate, a)
        try:
            gatelib.commission(vm, gate, a.region)
            must(vm, 'only the concentratord', ALONE, 180)
            air = guest.Air(vm)
            settings = startup.beacon_settings(vm)
            gate.fact('beacon settings in the generated region file', ' '.join(settings.split()))
            frames = air.listen(5)              # what was under way when the forwarder ended
            frames.clear()
            begin = time.monotonic()
            while time.monotonic() - begin < a.silent_seconds:
                must(vm, 'still alone', ALONE.rsplit('; ', 1)[1])
                air.listen(30)
            gate.check(f'without a forwarder and without a GPS time it sends nothing for {a.silent_seconds} s', not frames,
                       f'{len(frames)} frame(s)')
            gate.deviation('a private radio configuration with a GPS receiver behind gpsd')
            startup.beacon_on(vm)
            must(vm, 'restart the radio', '/etc/init.d/chirpstack-concentratord restart; true', 120)
            found = gatelib.poll(lambda: startup.beacon(air.listen(5), startup.spare_bytes(settings)), 420, 0)
            log = must(vm, 'radio log', 'logread | grep -i -e gps -e beacon | tail -12 | cut -c1-200; cat /tmp/osi-gate-gpsd.log')
            gate.fact('what the concentratord says', log.splitlines())
            if not found:
                raise NotJudged('the simulated radio shows no beacon; row a6 cannot judge beacons on it')
            gate.check('the simulated radio shows a beacon that is switched on', True, found[0].hex())
        finally:
            gatelib.stop_guest(vm)
    board = dataclasses.replace(BOARDS[a.board], radio_regions=(a.region,))
    return Gate('beacon on the bench', board, a.image, a.out).run(body)


if __name__ == '__main__':
    sys.exit(main())
