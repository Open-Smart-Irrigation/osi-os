# T-Watch Ultra offline bench

## Plan

The question is how much farm information a farmer can read per Class A exchange,
and whether a lost reply duplicates a schedule. This experiment uses synthetic
data only. It does not change the Surveyor proposal or any installed gateway.

1. Build a temporary farm with the OSI valve tests' seed helper. Populate one
   sensor and one valve per zone. Read canonical kPa from device_data. Use the
   existing schedule API and capture worker output in memory.
2. Share the C++ request and display logic between a host executable and the
   Ultra sketch. Give the sketch a serial simulation transport. Do not transmit RF.
3. Measure packets for 1, 5, 8, 10, 25 and 50 zones. Compare full pages, individual
   reads and changes. Drop requests and replies. Replay duplicates, reorder
   replies and inject stale plans. Keep all test outputs outside the checkout.
4. Cross-compile the SX1262 target. Run OSI radio and valve regression tests.
   Keep physical measurements separate from calculated airtime.

## Run the bench

Use Node 22.23 or later with node:sqlite. From this folder on Linux x86-64, run

```sh
bash native.sh
node console.js
```

The first command uses g++ or the local Podman image docker.io/library/node:22-bookworm.
If the image is absent, pull it before offline use. Enter the button number printed
by the console and press Return. Try 0, 1, 1, 0, 2, 3 to read the overview, open
plot 1, inspect history, go back and confirm a one-time test schedule. Enter q to quit.
The console prints the two payload lengths for each exchange.

For the full run, install the pinned vendor libraries and toolchain once with network
access. Run the checks offline after setup.

```sh
bash setup.sh
bash verify.sh
```

The full run needs Podman and the same Node image. The build uses Arduino CLI 1.6.0,
ESP32 core 3.3.10, LilyGoLib and its matching library collection (see setup.sh).
It targets the Ultra SX1262 variant. Nothing flashes or provisions a device.
The host layout test uses LVGL at 410 by 502 with a host allocator. It sends
button events and checks label bounds. It cannot test the touch controller.
The CLI and sketch share WatchClient.h and its serial decoder. The sketch sends
OSI followed by a space and lowercase hex over USB serial at 115200. Running
`node console.js --serial` accepts those lines on stdin and returns reply hex on
stdout. Each line ends in a newline. Start both ends afresh for each session.

The default output directory is ~/.cache/osi-twatch. Set B to a separate absolute
path to change it. The build places the application in out/Watch.ino.bin.
result.json holds farm sizes and loss trials. timing.json holds the paced retries.

## What crosses the simulated link

Each request starts with operation, little-endian 16-bit sequence, and zero-based
page or plot. The gateway echoes those fields and appends its UTC minute as a
little-endian 32-bit value. All other multi-byte fields are little-endian.

| Action | Request bytes | Reply bytes | Content |
| --- | ---: | ---: | --- |
| 1 Overview | 4 | 10–24 | Page bits 0–2, row count bits 3–6, more bit 7. Per plot, shallow kPa and flags for old data and an active plan. |
| 2 Detail | 4 | 20 | Three depths, flags, revision, next one-time UTC minute and length, number of weekly plans. |
| 3 History | 4 | 36 | 28 rolling six-hour shallow kPa means, oldest first. |
| 4 Create | 16 | 9 | Revision, detail minute, start minute, duration and weekday mask. The receipt reports saved, conflict, expired or rejected. |

The fixture assumes 15, 30 and 60 cm. The watch displays whole kPa after averaging.
254 means above 253 kPa, 255 means unknown. Old means over 60 minutes at query time.
The simulator uses UTC and starts at the current minute. Test cases advance time
explicitly. The console clock stays fixed. One-time starts advance by 30 minutes.
Weekly starts use Monday, Wednesday and Friday. These controls create schedules
only. A database receipt says nothing about water flow.

## Results and limits

At SF12 the eight-plot overview costs 1.810432 seconds of gateway airtime.
Eight separate detail replies cost 14.483456 seconds and carry more information.
The bitmap estimate assumes a matching cache and one changed cell. The client
uses whole pages. No delta sync runs on the bench.

The seeded loss sweep gives each transaction at most three attempts. At 30%
independent loss per direction and a 10% chance of a late response, 833 of 1,000
transactions returned a reply. 150 reached the gateway without a received reply.
The remaining 17 never reached it. These are transport outcomes. The separate
SQLite tests check whether retries change stored schedules.

The timing stress test assumes 125 kHz, coding rate 4/5, one sub-band per sender,
1% pacing per sender, RX1 at one second and no other traffic. Two lost schedule
uplinks after a successful detail read put the third attempt 461.54 seconds
after that read at SF12. The five-minute edit expires. Re-read the schedule
before making a fresh decision. Retrying the original bytes after a lost receipt
returns the recorded outcome within the session.

This experiment runs one watch, one disposable database and an append-only
schedule list. The revision is the row count. The receipt cache lives in memory
for one session. It cannot cover a reboot, identifier wrap, another writer or
edits to existing rows. No production credentials, network endpoints, radio
transmissions or live valve queues participate. The Class A timing model omits
RX2, channel selection, MAC options, joins and other farm traffic. It does not
measure coexistence or coverage.

Before a hardware trial, confirm the radio variant and band. Test display and
USB against this fixture first. Test OTAA and downlink timing separately on an
isolated ChirpStack bench. A live write path needs persistent replay protection,
farm permissions and conflict checks against actual plan revisions.
