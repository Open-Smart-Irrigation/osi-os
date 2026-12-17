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
The console prints the two payload lengths for each exchange. Try 0, 3, 1, 2,
3, 0 in a new session to see a full overview, an unchanged refresh, a detail read,
a one-time schedule and a refresh with one changed row.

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
| 1 Overview | 4 or 6 | 9–24 | Page bits 0–2, row count bits 3–6, more bit 7. Per plot, shallow kPa and flags for old data and an active plan. |
| 2 Detail | 4 | 14 or 20 | Three depths, flags, revision, next one-time UTC minute and length, number of weekly plans. |
| 3 History | 4 | 36 | 28 rolling six-hour shallow kPa means, oldest first. |
| 4 Create | 16 | 9 | Revision, detail minute, start minute, duration and weekday mask. The receipt reports saved, conflict, expired or rejected. |

The watch keeps its last overview page. To refresh that page it appends the
cached 16-bit sequence to the request. A reply with a zero row count uses byte
8 as a bitmap (low bit first) followed by changed pairs in plot order. An
unchanged page costs nine bytes. A mismatch, duplicate request, reordered read
or patch as large as a full page triggers a full snapshot. The watch validates
the mask and length before replacing its cache. Details omit the last six bytes
when there is no active schedule. The client clears the previous fields.

The fixture assumes 15, 30 and 60 cm. The watch displays whole kPa after averaging.
254 means above 253 kPa, 255 means unknown. Old means over 60 minutes at query time.
The simulator uses UTC and starts at the current minute. Test cases advance time
explicitly. The console clock stays fixed. One-time starts advance by 30 minutes.
Weekly starts use Monday, Wednesday and Friday. These controls create schedules
only. A database receipt says nothing about water flow.

## Results and limits

At SF12 the eight-plot overview costs 1.810432 seconds of gateway airtime.
Eight separate detail replies for plots without plans cost 11.862016 seconds
and carry more information. Repeating the first page costs 1.318912 seconds
down if unchanged, or 1.482752 seconds after scheduling one plot. At SF12
both four- and six-byte requests use 1.318912 seconds up. These figures exclude
the wait between transmissions. Large farms need multiple pages.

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

### Combined timing and loss

Run `node timing.js` for the paired experiment. Each trial starts after a
successful detail read. The model allows 15 seconds to edit, chooses a random
offset within the UTC minute and reuses the same three sets of packet losses
for each strategy. A create expires when the difference between the two whole
minute stamps exceeds five. The first delivered attempt fixes the outcome.
A lost reply leaves that outcome unknown to the watch until it gets a receipt.
The model assumes a valid, conflict-free request. Five fault traces also run
through the native watch and the disposable SQLite fixture.

The coordinated strategy delays the next uplink just enough for RX1 to clear
the gateway cooldown inferred from the last heard reply. Only the simulation
uses this strategy. The serial sketch has no radio scheduler.

With SF12, 30% loss per direction and 10% late replies, each row covers 1,000
trials. Expired includes rejections whose replies were lost.

| Send strategy | Detail bytes | Saved and confirmed | Saved without confirmation | Expired | Never reached gateway |
| --- | ---: | ---: | ---: | ---: | ---: |
| Earliest permitted uplink | 20 | 671 | 246 | 56 | 27 |
| Coordinated | 20 | 667 | 88 | 218 | 27 |
| Coordinated | 14 | 759 | 111 | 103 | 27 |

Waiting for RX1 reduces uncertainty but can leave less time for retries.
Shorter detail packets reduce that wait when no plan exists. The 14-byte case
still produces more expiries than sending immediately. These comparisons do
not establish a field default.

### Restart boundary

This experiment runs one watch, one disposable database and an append-only
schedule list. The revision is the row count. The test endpoint writes the
request bytes and receipt minute into the synthetic schedule label as part of
the API insert. A simulated endpoint restart clears both caches and reopens
the fixture read-only to reconstruct successful receipts, including fired
schedules. Rejections stay in memory. The test helper deletes the database at
exit. Start a new session after a watch reboot. Sequence wrap, simultaneous
writers and edits to existing rows remain outside the experiment.

No production credentials, network endpoints, radio
transmissions or live valve queues participate. The Class A timing model omits
RX2, channel selection, MAC options, joins and other farm traffic. It does not
measure coexistence or coverage.

Before a hardware trial, confirm the radio variant and band. Test display and
USB against this fixture first. Test OTAA and downlink timing separately on an
isolated ChirpStack bench. A live write path needs persistent replay protection,
farm permissions and conflict checks against actual plan revisions.
