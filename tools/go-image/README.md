# Emulator gates for the Go-only image

These scripts judge a finished OSI 1.0 factory image in the emulator. No physical board is involved. `run_gates.py` runs the gates in order, stops at the first one that is not green, and writes `results.md` and `results.json` with the SHA-256 of the image.

```bash
export GO=/path/to/go            # gate 1 reads the build settings of osi-edge with it
nice python3 tools/go-image/run_gates.py --image IMAGE.img.gz --board pi5 --out NEW_FOLDER
```

The exit status is 0 only when all seven gates passed on the unchanged image. It is 3 when all seven passed and at least one changed something in the guest, which is no proof for the shipped image. A gate without a script is listed as "not run", and the run is then no pass. `--only 1,2` runs a selection; `--gate-args '3:--trust-test-server'` hands options to one gate.

| Gate | Script | Guest |
|---|---|---|
| 1 Zero-Node | `gate1_zero_node.py` | none, reads the root filesystem |
| extra: names on the card sheet | `check_card_sheet.py` | none |
| 2 Fresh boot | `gate2_fresh_boot.py` | blank card up to one stored uplink |
| extra: card sizes | `check_card_sizes.py` | first and second boot on three sizes of card |
| 3 Outbound connections and link | `gate3_outbound_and_link.py` | blank card, then the test server |
| 4 Card import | not written, waits for the import design | |
| 5 to 7 | `gate5_timers.py`, `gate6_interrupted_command.py`, `gate7_power_cut.py` | |

## Interface of a gate

A gate takes `--image`, `--board` and `--out`, an empty or new folder. It exits 0 for a pass, 1 for a failure, 2 when it could not judge and 3 for "passed with changes". It writes `result.json` with the gate, the board, the image's SHA-256, the checks and the evidence paths. `gatelib.Gate` does this.

The runner takes a result only when it fits: the gate's name starts with its key (`5 real timers`), `status` and `exit` agree with the exit status, and a pass has an empty `not_judged` and an empty `deviations` list. Anything else counts as "could not judge". These lists need reading:

- `deviations`: what the gate changed in the guest or the image. One entry turns a pass into exit 3.
- `allowed_changes`: changes that do not stand in the way of a pass. `test bench` is what the emulator cannot offer, such as a default route; `agreed` is a change the owner has agreed to.
- `findings`: behaviour of the image that somebody has to decide on.
- `not_judged`: checks without an answer. One of them is enough for exit 2 when nothing failed.

`gatelib.commission(vm, gate, region)` takes a blank card to a provisioned gateway for the gates that start there. `cloud_server.CloudServer` is the isolated cloud: `queue(kind, payload, **outer)` leaves a command, with `outer` for fields beside the payload such as `eventUuid`, `effectKey` and the lease, `answers(id)` returns what the gateway answered. A guest reaches it as `https://192.0.2.100`; the emulator starts `relay.py` for each connection.

## Options that change the guest

Both are off by default.

`--rewrite-profile-region` (gate 2) moves the ChirpStack profiles to US915, for an emulator built before the EU868 calibration was added. It is a deviation, so the gate ends with exit 3 at best. It goes away with that emulator.

`--trust-test-server` (gate 3) links with a copy of `osi-edge` in which one compiled-in certificate is exchanged for the test authority. The program trusts no other source of certificates, so without the option gate 3 checks the refusal and cannot judge the link. The copy has its own name and is bound over the program until the guest stops; the shipped file stays unchanged. A byte comparison has to show that both files have the same length and differ only at the place of that certificate, and the result has both hashes. This is the one agreed change.

## What gate 3 counts as an outbound attempt

Every frame that does not carry one of the emulator's own hardware addresses, unless `capture.py` names it as harmless: ARP inside the closed network, DHCP, neighbour discovery, answers to the harness, a lookup of a configured time server at the resolver of the test network, and NTP to an address the image has configured. That resolver never answers, so a gateway with time server names sends no NTP packet at all. The scope is a clean gateway without a link, a weather location or a pending support request.

## The emulator

`tools/raspi5/build.sh` builds it. Two scripts check a built emulator through its registers, without guest code, in about a second each. Run them from a folder on disk:

```bash
python3 tools/go-image/check_radio_model.py --qemu QEMU --image ANY_PI5_IMAGE
python3 tools/go-image/check_card_model.py --qemu QEMU --image ANY_PI5_IMAGE
```

The first one needs the image calibration and eight channels of EU868 and of US915, and the refusal of frames outside them. The second lists the card sizes the emulator takes. Stock QEMU takes powers of two only; `build.sh` changes that above 2 GiB for the card size check, so a pass there says nothing about real cards.

## Tests

Each check has a case in which it must fail. The tests boot no guest: stand-ins answer for it, or the guest's scripts run in the host's shell.

```bash
cd tools/go-image && nice python3 -m unittest test_offline test_guest_gates test_run_gates test_network test_gate4_card_import test_import_startup test_import_tools
```

`test_network` needs the Pi 5 emulator binary, which it starts without a machine. The last three files belong to gate 4. `test_import_tools` tries one fault per row, code and check, four at a time; with `GATE4_ALL_CASES=1` it tries the whole fault table.

Gate 4 needs the ChirpStack profile catalogue of a 0.9 gateway, which is not in the repository (56 MB). Make it once from an unpacked 0.9 image with `make_catalogue.py --rootfs UNPACKED-0.9-ROOT --out FILE` and pass it as `--catalogue FILE`. Without it the gate ends as "could not judge". The row `catalogue` also needs `/opt/chirpstack-device-profiles` of the 1.0 image; in a stand-in run it belongs in the folder given with `--files`.

In a whole run, `run_gates.py` hands gate 4 its options. `--start-up` names the commit the image was built from, whose start-up files the image has to carry; there is no default. The SHA-256 is that of the accepted `osi-edge` program, not of the image. Without any of the three nothing is judged:

```bash
python3 run_gates.py --image IMAGE.img.gz --board pi5 --out FOLDER --gate-args '4:--start-up COMMIT --edge-sha256 SHA256-OF-OSI-EDGE --catalogue /absolute/path/catalogue.sqlite'
```

Add `--old-image`, `--source` or `--host-tool` in the same quotes for the rows that need them. Before any row, gate 4 makes one private copy of the raw image in its output folder, checks the guards in it and writes every card from it. The copy needs the space of the raw image and is deleted at the end.
