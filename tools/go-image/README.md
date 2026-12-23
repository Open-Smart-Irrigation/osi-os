# Emulator gates for the Go-only image

These scripts judge a finished OSI 1.0 factory image in the emulator. No physical board is involved. `run_gates.py` runs the gates in order, stops at the first one that is not green, and writes `results.md` and `results.json` with the SHA-256 of the image.

```bash
export GO=/path/to/go            # gate 1 reads the build settings of osi-edge with it
nice python3 tools/go-image/run_gates.py --image IMAGE.img.gz --board pi5 --out NEW_FOLDER
```

The exit status is 0 only when all seven gates passed. A gate without a script is listed as "not run", and the run is then no pass. `--only 1,2` runs a selection; `--gate-args '2:--rewrite-profile-region'` hands options to one gate.

| Gate | Script | Guest |
|---|---|---|
| 1 Zero-Node | `gate1_zero_node.py` | none, reads the root filesystem |
| extra: names on the card sheet | `check_card_sheet.py` | none |
| 2 Fresh boot | `gate2_fresh_boot.py` | blank card up to one stored uplink |
| 3 Outbound connections and link | `gate3_outbound_and_link.py` | blank card, then the test server |
| 4 Card import | not written, waits for the import design | |
| 5 to 7 | `gate5_timers.py`, `gate6_interrupted_command.py`, `gate7_power_cut.py` | |

## Interface of a gate

A gate takes `--image`, `--board` and `--out`, an empty or new folder. It exits 0 for a pass, 1 for a failure and 2 when it could not judge, and writes `result.json` with the gate, the board, the image's SHA-256, the checks and the evidence paths. `gatelib.Gate` does this. Three more lists in the file need reading even when the gate is green:

- `deviations`: what the gate changed in the guest. Such a run says nothing about that point of the shipped image.
- `findings`: behaviour of the image that somebody has to decide on, for example a restart the dashboard does not ask for.
- `not_judged`: checks without an answer. One of them is enough for exit 2 when nothing failed.

`gatelib.commission(vm, gate, region)` takes a blank card to a provisioned gateway for the gates that start there. `cloud_server.CloudServer` is the isolated cloud: `queue(kind, payload, **outer)` leaves a command, with `outer` for fields beside the payload such as `eventUuid`, `effectKey` and the lease, `answers(id)` returns what the gateway answered. A guest reaches it as `https://192.0.2.100`; the emulator starts `relay.py` for each connection.

## Options that change the guest

Both are off by default, and both are recorded under `deviations`.

`--rewrite-profile-region` (gate 2) moves the ChirpStack profiles to US915. The image provisions EU868, and the Pi 5 radio model runs only a US915 concentrator. Without the option gate 2 cannot judge the uplink.

`--trust-test-server` (gate 3) exchanges one of the certificates compiled into `osi-edge` for the test authority. The program trusts no other source of certificates, so without the option gate 3 checks the refusal and cannot judge the link.

## Tests

Each check has a case in which it must fail. The tests boot no guest: stand-ins answer for it, or the guest's scripts run in the host's shell.

```bash
cd tools/go-image && nice python3 -m unittest test_offline test_guest_gates test_run_gates test_network
```

`test_network` needs the Pi 5 emulator binary, which it starts without a machine.
