# Emulator gates for the Go-only image

These scripts judge a finished OSI 1.0 factory image in the emulator. No physical board is involved. `run_gates.py` runs the gates in order, stops at the first one that is not green, and writes `results.md` and `results.json` with the SHA-256 of the image.

```bash
export GO=/path/to/go            # gate 1 reads the build settings of osi-edge with it
nice python3 tools/go-image/run_gates.py --image IMAGE.img.gz --board pi5 --out NEW_FOLDER
```

For a Pi 4 image use `--board pi4`. That board has 2 GiB in the emulator, and its launcher starts only where it sees no network, so run the command through [pi4-arm64/run.sh](pi4-arm64/README.md), which ends it after `CHECK_SECONDS`.

The exit status is 0 only when all seven gates passed on the unchanged image. It is 3 when all seven passed and at least one changed something in the guest, which is no proof for the shipped image. It is 4 when all seven passed and at least one of gates 5 to 7 did so with the test link. A gate without a script is listed as "not run", and the run is then no pass. `--only 1,2` runs a selection; `--gate-args '3:--trust-test-server'` hands options to one gate.

| Gate | Script | Guest |
|---|---|---|
| 1 Zero-Node | `gate1_zero_node.py` | none, reads the root filesystem and the boot partition |
| extra: names on the card sheet | `check_card_sheet.py` | none |
| 2 Fresh boot | `gate2_fresh_boot.py` | blank card up to one stored uplink; LuCI without its flash and reset page; no `/ubus`; the broker for local clients alone; Redis started again; new IPv6 connections from private addresses alone |
| extra: card sizes | `check_card_sizes.py` | first and second boot on three sizes of card |
| 3 Outbound connections and link | `gate3_outbound_and_link.py` | blank card, the state of Tailscale, then the test server |
| 4 Card import | `gate4_card_import.py` | imported 0.9 cards, one per row |
| 5 to 7 | `gate5_timers.py`, `gate6_interrupted_command.py`, `gate7_power_cut.py` | |

## Interface of a gate

A gate takes `--image`, `--board` and `--out`, an empty or new folder. It exits 0 for a pass, 1 for a failure, 2 when it could not judge, 3 for "passed with changes" and 4 for "pass with test link". It writes `result.json` with the gate, the board, the image's SHA-256, the checks and the evidence paths. `gatelib.Gate` does this.

The runner takes a result only when it fits: the gate's name starts with its key (`5 real timers`), `status` and `exit` agree with the exit status, and a pass has an empty `not_judged` and an empty `deviations` list. Anything else counts as "could not judge". These lists need reading:

- `deviations`: what the gate changed in the guest or the image. One entry turns a pass into exit 3.
- `allowed_changes`: changes that do not stand in the way of a pass. `test bench` is what the emulator cannot offer, such as a default route; `agreed` is a change the owner has agreed to.
- `findings`: behaviour of the image that somebody has to decide on.
- `not_judged`: checks without an answer. One of them is enough for exit 2 when nothing failed.

Gates 2, 5, 6 and 7 copy `/data/log/osi-system.log` and its rotated `.old` file from the card into the guest folder before they delete the card, after a green run too. A run without that log is not judged. The last half minute of the guest may be missing in it. When a simulated uplink is not stored, look there for the frame:

- Concentratord has no `Frame received` line with its counter: the frame was lost before ChirpStack.
- The line is there, and ChirpStack's `Deduplication error` with `Zero items in collect set` follows for the same uplink: the known limit of ChirpStack in [the build guide](../../docs/build/building-firmware.md#known-limits-of-10). One repeat of the gate is allowed.
- Any other loss is a finding about the image.

`gatelib.commission(vm, gate, region)` takes a blank card to a provisioned gateway for the gates that start there. `cloud_server.CloudServer` is the isolated cloud: `queue(kind, payload, **outer)` leaves a command, with `outer` for fields beside the payload such as `eventUuid`, `effectKey` and the lease, `answers(id)` returns what the gateway answered. A guest reaches it as `https://192.0.2.100`; the emulator starts `relay.py` for each connection.

## The test link of gates 5 to 7

These gates link the gateway to the test server over plain HTTP on its own loopback, which nginx in the guest passes on. For that they add one nginx file and set `osi-server.cloud.allow_private_target` from 0 to 1. Both changes are in `allowed_changes` as `test link`, and the gate ends with exit 4 at best, "pass with test link". Such a run does not prove the real cloud connection; only gate 3 does. The changed card is deleted after the run and is no input for another gate. Rewritten device profiles are not part of this: they stay in `deviations`, so gates 6 and 7 cannot pass with them.

Gate 5 stages a second row for the seven short timers that matter for water and data, once their first trace is there: a timer that fires once and stops is red. The other timers are judged by one firing. The host tests compare the interval of every timer with the flows of 0.9.

Gates 6 and 7 also need `--open-rule`. It says which rule holds for an opening whose record or answer an interruption removed: `before` when the image does not have the Go change that stores an opening safely before it is sent, or the full commit of that change when it has it. Without the option the gates end with exit 2.

A second opening after a cut is red under every value. With `before` the result adds the reason: it is expected on the first image, because the durable opening comes with Go batch 2. Only openings from the cloud and from schedules get that reason, because `osi-edge` can send them again by itself. No code repeats an opening by hand or by the local timed action. If such a repeat or any foreign frame is among the frames too many, the result says that batch 2 does not explain it.

A frame can also arrive after its cut was judged, or between two cuts. After the last cut and the two faults, gate 7 therefore listens for 150 s, empties ChirpStack's queue and judges all command frames of the run again. If that cannot be done the run is not judged, but a second opening that was already seen stays red. One second opening can be right: after the cut at `daily open` the guest clock starts at another date, and if it passes 06:00 UTC before the end of the run, the daily check may open the valve again. The gate therefore reads the guest clock in every later boot, first when the dashboard server answers: `osi-edge` starts its timers just before that. If 06:00 passed since that first look at least once for each extra `daily open`, that point is not judged, never passed. A clock that cannot be read explains nothing. A second `daily open` without it, and every other second opening, stays red.

These are the kinds of opening in the source of `osi-edge`:

| # | Opening | Sent by | Cut in gate 7 |
|---|---|---|---|
| 1 | timed open by hand | `valve_commands.go`, `dispatchValve` | `timed open` |
| 2 | timed open from the cloud (`VALVE_COMMAND`, `OPEN_FOR_DURATION`, `SET_STREGA_TIMED_ACTION`) | `sync_cloud_valve.go`, `dispatchValve` | `cloud open`, one for all three |
| 3 | local timed action | `strega_routes.go`, `dispatchValve` | `timed action` |
| 4 | daily check at 06:00 | `daily_schedule.go`, `dispatchValve` | `daily open`. After the cut it turns red only if the restart itself repeats the opening: `osi-edge` runs the daily check only at 06:00, and a repeat after another 06:00 is not judged |
| 5 | one-time schedule | `valve_once.go`, `dispatchValve` | `one-time open` |
| 6 | weekly plan, the valve then opens by itself | `enqueuePlanPushAttempt` | none: sent twice, it writes the same plan again |
| 7 | partial opening, port 27 | `sendStregaSetting`, `dispatchValveOpaque` | `partial opening`, from the cloud; the dashboard uses the same send function |
| 8 | flushing, port 28 | `sendStregaSetting`, `dispatchValveOpaque` | `flushing`, from the cloud; the dashboard uses the same send function |
| 9 | permanent open, port 1 | nothing | none: `sendCloudStregaSetting` refuses a setting that would send it (`actuatingValveEffect`), and the other senders have no such frame |
| 10 | conditional opening | `sendDueOwner` | none: built only with the tag `eventtrace`, never for an image |
| – | timed close, after which the valve can open again | `sendStregaTimedRoute`, `dispatchValve` | none: only a new request sends it, so a lost record cannot repeat it. A cancel drops it from the queue and says so |

The table `SENDS` in `test_gate7_power_cut.py` names every place that sends to ChirpStack's queue, with its cut or the reason for none. A send that is not in the table fails the test. It is a text search that needs no Go toolchain, and a send can be written so that it does not see it. The fuller search is the Go test `TestEveryValveEnqueueSiteClassified`, which reads the syntax tree of `cmd/osi-edge`, so line breaks and comments cannot mislead it. It also looks for a generic gRPC call and for a message to the local broker. A second test here compares `SENDS` with the tables of the Go test, so a send that only the Go test finds needs a row here too.

```bash
nice python3 tools/go-image/run_gates.py --image IMAGE.img.gz --board pi5 --out NEW_FOLDER \
    --gate-args '3:--trust-test-server' --gate-args '6:--open-rule before' --gate-args '7:--open-rule before'
```

## Options that change the guest

Both are off by default.

`--rewrite-profile-region` (gate 2) moves the ChirpStack profiles to US915, for an emulator built before the EU868 calibration was added. It is a deviation, so the gate ends with exit 3 at best. It goes away with that emulator.

`--trust-test-server` (gate 3) links with a copy of `osi-edge` in which one compiled-in certificate is exchanged for the test authority. The program trusts no other source of certificates, so without the option gate 3 checks the refusal and cannot judge the link. The copy has its own name and is bound over the program until the guest stops; the shipped file stays unchanged. A byte comparison has to show that both files have the same length and differ only at the place of that certificate, and the result has both hashes. This is an agreed change.

## What gate 3 counts as an outbound attempt

Every frame that does not carry one of the emulator's own hardware addresses, unless `capture.py` names it as harmless: ARP inside the closed network, DHCP, neighbour discovery, answers to the harness, a lookup of a configured time server at the resolver of the test network, and NTP to an address the image has configured. That resolver never answers, so a gateway with time server names sends no NTP packet at all. The scope is a clean gateway without a link, a weather location or a pending support request.

## Tailscale in gate 3

`osi-tailscale-login.sh` in the image waits for the bare word `NeedsLogin` from `tailscale status --json | jsonfilter -e '@.BackendState'`. Gate 3 runs the same line and accepts no other answer. Tailscale is off on a blank card, so the gate starts `tailscaled` itself, but only after it has judged the capture of the unlinked gateway, and stops it again. This is an agreed change too.

The result lists the calls of that `tailscaled` as a fact. Only three kinds count as its own, all read in the source of 1.104.6: port 443 of the relay servers compiled into the program, the port mapping request to the router, and the kernel's answer to the program's test of its own network device. The init script switches the log upload off with `TS_NO_LOGS_NO_SUPPORT=true`, so a lookup of `log.tailscale.com` is red. Any other call in that time is red, and so is one of these three before the start. An image that runs Tailscale from the start gets no allowance; the gate then asks for the state without starting anything.

## The boot partition in gate 1

The emulators do not show whether the image's device tree is good. `tools/raspi5/raspi5b.c` builds the nodes behind the RP1 chip anew, among them GPIO, PWM, Ethernet and the name `gpiochip0`. `tools/raspi4/pi4.py` sets others. Both start the kernel with a first program of their own, whatever `config.txt` names. So gate 1 reads `config.txt` and the board's device trees from the image: the devices the gateway needs have to be there under their names, network, storage and GPIO switched on, SPI and I2C switched on by `config.txt`. A setting that replaces the start program, the kernel or the tree is red. Whether the firmware of a real board accepts the partition stays open until the bench test.

## LuCI's flash page in gate 2

The page "Backup / Flash Firmware" flashes or resets the gateway, and both lose the farm data. The gate logs in to LuCI, asks for the page and reads the menu. The same login has to get the reboot page and its menu entry, otherwise the check is not judged. LuCI's menu data still holds the hidden entry, marked `"satisfied": false`; its own menu leaves such entries out, and so does the gate. An image built before `da784e87e` lacks the file that hides the page and is red here.

LuCI's pages send their calls to `admin/ubus`, and nginx does not serve `/ubus`. With the same login the gate sends LuCI's own list request to both addresses: the first has to answer it, the second has to answer 404.

## The Gateway ID in gate 2

The card sheet has a person reload the radio page after Save & Apply and read the Gateway ID at the bottom. LuCI's theme prints it there, for every radio chip, and hides it on screens up to 480 pixels wide. After the radio is on, the gate asks for that page for up to a minute and compares the line with the ID the gateway has stored. It reads the text and does not draw the page: a footer in a comment or with a changed opening tag does not count, and the sheet check compares the two files behind the line with the source tree. A style sheet that hides the line would go unnoticed.

## The emulator

`tools/raspi5/build.sh` builds the one for the Pi 5, `tools/raspi4/build.sh` the one for the Pi 4. Two scripts check a built Pi 5 emulator through its registers, without guest code, in about a second each. Run them from a folder on disk:

```bash
python3 tools/go-image/check_radio_model.py --qemu QEMU --image ANY_PI5_IMAGE
python3 tools/go-image/check_card_model.py --qemu QEMU --image ANY_PI5_IMAGE
```

The first one needs the image calibration and eight channels of EU868 and of US915, and the refusal of frames outside them. The second lists the card sizes the emulator takes. Stock QEMU takes powers of two only; `build.sh` changes that above 2 GiB for the card size check, so a pass there says nothing about real cards.

## Tests

Each check has a case in which it must fail. The tests boot no guest: stand-ins answer for it, or the guest's scripts run in the host's shell.

```bash
cd tools/go-image && nice python3 -m unittest test_offline test_guest_gates test_run_gates test_network test_gate5_timers test_gate6_interrupted_command test_gate7_power_cut test_gate4_card_import test_import_startup test_import_tools
```

`test_network` needs the Pi 5 emulator binary, which it starts without a machine. The last three files belong to gate 4. `test_import_tools` tries one fault per row, code and check, four at a time; with `GATE4_ALL_CASES=1` it tries the whole fault table.

Gate 4 needs the ChirpStack profile catalogue of a 0.9 gateway, which is not in the repository (56 MB). Make it once from the extracted files of a 0.9 image with `make_catalogue.py --rootfs UNPACKED-0.9-ROOT --out FILE` and pass it as `--catalogue FILE`. Without it the gate ends as "could not judge". The row `catalogue` also needs `/opt/chirpstack-device-profiles` of the 1.0 image; in a stand-in run it belongs in the folder given with `--files`.

In a whole run, `run_gates.py` hands gate 4 its options. `--start-up` names the commit the image was built from, whose start-up files the image has to carry; there is no default. The SHA-256 is that of the accepted `osi-edge` program, not of the image. Without any of the three nothing is judged:

```bash
python3 run_gates.py --image IMAGE.img.gz --board pi5 --out FOLDER --gate-args '4:--start-up COMMIT --edge-sha256 SHA256-OF-OSI-EDGE --catalogue /absolute/path/catalogue.sqlite'
```

Add `--old-image`, `--source` or `--host-tool` in the same quotes for the rows that need them. Before any row, gate 4 makes one private copy of the raw image in its output folder, checks the guards in it and writes every card from it. The copy needs the space of the raw image and is deleted at the end.

## The host checks of the 0.9 emulator suites

The gates start their guests with `suite_vm.py`, `run.py`, `radio_suite.py` and `lorawan.py` from `tools/raspi5`. `go-image.yml` therefore runs the part of `tools/raspi5/test_acceptance.py` that tests this code: `RadioTests`, `BoundaryTests`, `SlowBootBudgetTests`, `BootWaitTests` and five single tests of the guest's console, power-off and port forwarding. It also runs `scripts/test-tailscale-init.js` for the start script the image ships. A skipped emulator test is red.

The rest is retired for 1.0. The files stay, because 0.9 uses them.

| Retired | Reason |
|---|---|
| `FlowTests` | power cuts while `flows.json` is written, and the 0.9 upgrade; the image has no Node-RED |
| `BundleNameTests`, `ProgressTests` | name and progress of a `deploy.sh` run, which 1.0 does not have |
| `TailscaleBootTests`, but for three | a boot of 0.9 in which Tailscale's cleanup hangs, judged by the start of Node-RED; `test-tailscale-init.js` tests the limit in the start script itself |
| `BootTimingTests`, `BootTimingReadTests` | `boot_timing.py`, which reads start times of Node-RED from the system log; no gate uses it |
| `Pi5M1Tests`, `Pi5R8Tests`, but for one each | cuts during a 0.9 deploy and in `flows.json`; two of them need a function `osi-bootstrap` no longer has. Gate 2 tests the first account and the first boot, gate 7 the power cut |
| `tools/raspi4/test_acceptance.py` | the 32-bit Pi 4 model and its launcher; the 1.0 image for the Pi 4 is 64-bit. The checks of its fixed network address are in `tools/go-image/pi4-arm64/test_pi4_arm64.py` |
