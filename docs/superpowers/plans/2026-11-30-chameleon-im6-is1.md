# Chameleon IM6 (I²C) and IS1 (SDI-12) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Read the new VIA IM6 I²C module on the LSN50 over continuous VDD and bring its readings into canonical SWT history through a new radio payload version. Both irrigation paths stay closed to that data until a separate qualification decision, and older modules keep the interpretation they have today. Then gather the bench evidence an IS1 SDI-12 adapter needs.

**Architecture:** A separate firmware image (`chameleon-im6`) reports what the IM6 reports, in a compact payload version `0x03`, with an RTC-backed time budget. The legacy reader path and its tests stay unchanged. The gateway's ChirpStack codec decodes V3 into the existing `Chameleon_*` field names, so `Decode LSN50`, `osi-chameleon-helper`, the schema, history sync, the cloud and the GUI need no change.

Three edge changes are needed:
- A targeted `--repair-lsn50-codec` bootstrap mode, run from `deploy.sh`, that loads the new codec into ChirpStack on already provisioned gateways. It changes only the codec fields of the fetched profile.
- A payload-version interlock in both valve paths, the legacy scheduler query and the conditional-irrigation source gate.
- Tests and docs.

IS1 is evidence-gated, and its adapter is reviewed separately.

**Tech Stack:** STM32L0 C firmware (host tests with gcc, `tests/Makefile`, `build/build.sh`), ChirpStack JS codec, Node.js modules and verifiers, Dragino SDI-12-LB.

**Spec:** No separate design document exists. This plan argues from two sources:
- `/home/phil/.local/share/osi-research/chameleon-2026-11-27/via-parcel-review/review.txt` (IM6/IS1 datasheet review)
- `/home/phil/.local/share/osi-research/chameleon-2026-11-27/briefing.txt` (integration history)

The datasheet text is in `via-parcel-review/im6.txt` and `is1.txt`; the originals are in `/home/phil/kDrive/OSI OS/Hardware/Chameleon/via-parcel/`.

## Global Constraints

- **IM6 status `0x41`** is a bitfield: `0x01` FRESH, `0x02` PROBE_OK, `0x04` RES_OK. A healthy module reads `0x07`. FRESH means a reading exists and is less than 300 s old. Readiness is Rule A (Task 1), tested on the FRESH bit, never `status == 0x01`.
- **PROBE_OK clear on a FRESH status that was actually read** means the temperature and the ROM are invalid. The firmware then sets `TEMP_FAULT|ID_FAULT` and suppresses the array ID, so no SWT is computed; the channel ohms stay diagnostic only. RES_OK is diagnostic and never nulls a connected channel.
- **Open circuit:** the IM6 open value is exactly `9999999` Ω. A V3 channel is open when its compensated or raw value is ≥ `9999999`. Both of that channel's resistance fields then become `"NULL"`.
- **Legacy frames:** V1/V2 frames, including a finite `9999999`, decode exactly as today. The legacy firmware image builds to the same `.bin`/`.hex` as before; every firmware addition sits inside `#ifdef CHAMELEON_IM6`.
- **Time budget:**
  - `HAL_GetTick()` is frozen on this target (`HAL_InitTick` is a stub). The acquisition therefore measures time with the RTC-backed `TimerGetCurrentTime()` and `TimerGetElapsedTime()`. Elapsed time is always computed with `TimerGetElapsedTime()`, which subtracts in RTC ticks and so is wrap-safe; the ms value itself wraps at 4 194 304 000.
  - Under `CHAMELEON_IM6`, `HAL_GetTick()` in `bsp.c` is overridden, but only inside a single foreground IM6 I²C transaction.
    - `bsp.c` owns `static uint8_t s_tick_scope` and `static TimerTime_t s_scope_start`, and implements `void chameleon_board_tick_scope(int active)`. On activation it records `s_scope_start = TimerGetCurrentTime()` first, then sets the flag. On deactivation it clears the flag first.
    - `via_chameleon_im6.c` routes every board I²C call through one internal wrapper. That wrapper calls `chameleon_board_tick_scope(1)` immediately before each call and `chameleon_board_tick_scope(0)` immediately after, on every return path. This covers both `via_chameleon_im6_probe()` at boot and every transaction of `via_chameleon_im6_acquire()`, and the host mock observes the same hook.
    - While scoped, the override returns `TimerGetElapsedTime(s_scope_start)`. That value starts near 0 for each transaction, so HAL's `HAL_GetTick() - tickstart` never crosses a wrap. Unscoped, it returns `uwTick`, the stock behaviour.
    - Boot code before `BSP_sensor_Init`, RCC, flash, ADC and foreground SPI therefore keep legacy HAL timing, and the RTC is read only after `HW_RTC_Init`. An interrupt that runs during a scoped transaction sees a monotonic clock; it cannot end the scope, because the scope belongs to the preempted foreground call.
    - The boot probe uses the same 50 ms transaction bound. A bus stuck at power-up therefore yields `I2C_MISSING` instead of a hang before the IWDG is armed.
  - The whole acquisition, from trigger through the last register read, has a hard 3000 ms budget.
  - Each I²C transaction gets a timeout of `min(50 ms, remaining − 25 ms)`. The 25 ms is reserved for the HAL's fixed bus-busy wait. A transaction is started only if at least 75 ms of budget remain; otherwise the acquisition stops with `TIMEOUT`. Sleeps are bounded by the remaining budget.
  - A timed-out or busy transaction aborts the acquisition and re-initialises I2C1 (`HAL_I2C_DeInit` plus `chameleon_i2c1_init_400khz`).
  - The IWDG window is ~19 s; the IWDG refresh is not used as the bound.
- **Reference (`0x24`)** is read as uint32. Only a reference that was actually read is judged:
  - 9980–10020 Ω sets `Ref_OK`.
  - Outside 9500–10500 Ω, an OSI-chosen gross-fault band, sets `Data_Invalid`, so all channels become null.
  - Between the two bands, data is kept and flagged.
  - Not read: `Ref_OK`/`Ref_Ohm` are null and the data is kept.
  - A reference pass does not qualify the range.
- **Wiring:** IM6 Vcc on LSN50 VDD, SCL PB6, SDA PB7. No switched rail. VDD must stay ≥ 3.3 V under load (measured in Tasks 1 and 5).
- **Calibration** is unchanged: compensated ohms → per-array VIA coefficients → `resistanceOhmsToKpa`. It may be used only after channel-to-terminal mapping is confirmed (Task 1).
- **Valve interlock:**
  - The legacy scheduler accepts Chameleon rows only with `payload_version` NULL, 1 or 2.
  - Conditional irrigation applies the same rule twice. Its source gate checks the latest row. Its sample query drops every `device_data` row in the window whose linked `chameleon_readings` row has another version; the WATERMARK exclusion works the same way. This covers a firmware downgrade on the same EUI.
  - One residual remains: a V3 canonical row whose diagnostic write failed has no link. The zone rule below covers it.
  - Lifting this for V3 is a separate reviewed change after Task 5.
  - Independently, V3 devices stay out of irrigated zones until that change ships. This also covers a deploy rollback that restores an older, non-interlocked payload.
- **Codec first:** a gateway must have the new codec confirmed in ChirpStack, on the profile the device is registered to, before any V3 node joins.
- **No other edge surfaces:** no schema, `flows.json`, sync-contract or cloud change. If a task appears to need one, stop and go back to council.
- **Profile parity:** every edit under `conf/full_raspberrypi_bcm27xx_bcm2712/files/` is mirrored to `bcm2709`. The three `chirpstack-bootstrap.js` copies (scripts plus both profiles) stay identical.
- **Doc hygiene:** no real EUIs, array IDs, customer or gateway names in code, docs or commits. Tests reuse the array-ID fixture in `scripts/verify-lsn50-chameleon-codec.js`, and docs carry no 16-hex IDs. `node scripts/verify-doc-hygiene.js` must pass.
- **Temperature:** bench nodes run with `temp_enabled=0`. The raw-ADC `TempC1` fallback in `Decode LSN50` is a pre-existing bug for all Chameleon frames; an issue is filed in Task 4.

## Review Focus

1. **Some channels open on a healthy reading** (compensated or raw only): connected channels still produce SWT. Tests: `test_im6_partial_open`, `test_im6_partial_open_raw_only`, codec cases `v3 partial open (comp)` and `v3 partial open (raw only)`.
2. **`9999999` in V1/V2 frames** keeps today's behaviour. Tests: codec cases `v1 9999999 unchanged`, `v2 9999999 unchanged`, and the V1/V2 snapshot comparison.
3. **Stale, hung or slow reads** must send neither old values nor block past 3 s. Tests: `test_im6_stale_fresh_not_accepted`, `test_im6_fresh_timeout`, `test_im6_bus_timeout_aborts`, `test_im6_late_ready_slow_reads`, `test_im6_budget_across_rtc_wrap`, `test_im6_recovers_next_cycle`. The Task 4 bench run holds SDA low for one cycle and across a reset, and separately removes the temperature/ID pair (a PROBE_OK-clear case). The non-FRESH timeout path is covered by host tests. The bench run also checks that downlinks still work on the IM6 image.
4. **Codec not active on the profile in use.** Tests: Task 3 message-level preservation and UCI-first tests; the Task 4 read-back on the device's own profile.
5. **V3 reaching a valve.** Tests:
   - the Task 3 scheduler predicate test
   - the conditional-irrigation eligibility test and the mixed-window test (older V3, newer V1)
   - the query-to-decision harness case asserting that V3 produces no actuator command

---

## Track 0: Bench evidence

### Task 1: IM6 bench evidence (after Task 2, before Task 4 step 4)

**Amended 2026-12-02 (owner decision).** The IM6 is taken to keep the operating contract of VIA's existing `VIAChameleonI2C` library (`/home/phil/kDrive/OSI OS/Hardware/Chameleon/VIAChameleonI2CMaster`): a trigger clears the ready state while the module measures, and completion sets it again. Where the IM6 datasheet differs (status bitfield, `9999999` open value, `0x24`), the datasheet wins. Firmware therefore uses Rule A and no longer waits for register captures; this task confirms the assumption on hardware. If it is wrong, Rule A reports `TIMEOUT` on every cycle and never sends old values. No USB-I²C adapter is needed. IS1 evidence is Task 6.

**Files:** `/home/phil/.local/share/osi-research/chameleon-2026-11-27/bench/im6-<board>-<date>.txt` (one per board) and `bench/README.txt`.

- [ ] **Step 1: Register transcripts.** Flash the `chameleon-im6-diag` image (Task 2) on the LSN50 and capture its UART log. Do not use the v1.5 firmware.

  For each board: trigger `0x40`, then log `0x41` every 50 ms from the first poll, with timestamps. At FRESH, read `0x01`, `0x11–0x13`, `0x21–0x23`, `0x24`, `0x30` and `0x42`, then read them again 500 ms later. Cases:

  | Case | Setup |
  |---|---|
  | a | all channels on a wet array |
  | b | one channel disconnected |
  | c | all channels disconnected |
  | d | temperature/ID pair disconnected |
  | e | power-up, then status only |
  | f | two triggers 60 s apart; log the status sequence after the second |
  | g | an open channel with the probe well away from 22 °C, to see whether an open channel's comp value moves off `9999999` |

- [ ] **Step 2: Channel mapping.** Fit known resistors (1 kΩ on Blue, 10 kΩ on White, 100 kΩ on Red). Confirm that `0x11/0x12/0x13` follow Top/Middle/Bottom. Compare one known array between the IM6 and the VIA field reader, per channel.
- [ ] **Step 3: Power.** Measure IM6 current asleep and while measuring. On the assembled node with the IM6 on PB6/PB7, measure:
  - STOP current
  - charge over one complete uplink cycle at the production interval (wake, acquisition, radio TX and RX windows)
  - the VDD minimum during acquisition and TX

  Record the meter, range and battery type.
- [ ] **Step 4: Provenance.** Record the board markings. Record VIA's statement of the delivered firmware (v4.1 expected; there is no version register), and ask VIA if it is unclear.
- [ ] **Step 5: Decision record in the README.**
  - **(i) Readiness: Rule A.** Poll from the trigger. Accept only after seeing FRESH clear and then set again. A FRESH that never clears ends in `TIMEOUT`. Case f on the bench confirms that FRESH clears after the second trigger. If it does not, Track A stops: a fixed-wait rule needs VIA's written confirmation that a trigger always starts a new measurement and that the registers update atomically on completion, and a reviewed plan change.
    - The wake counter `0x42` and value comparisons are not readiness evidence.
  - **(ii) Settle.** Keep the 250 ms post-ready settle unless case a's two reads were identical. Slow transactions are cut off by the 3000 ms budget and reported as `TIMEOUT`.
  - **(iii)** Open-channel comp behaviour (case g).
  - **(iv)** Mapping result.
  - **(v)** Measured currents.

---

## Track A: IM6 on the LSN50

Firmware repo: `/home/phil/Repos/LoRa_STM32-claude`. `FW` = `STM32CubeExpansion_LRWAN/Projects/Multi/Applications/LoRa/DRAGINO-LRWAN(AT)`.

### Task 2: Firmware IM6 image and V3 payload

**Files:**
- Create: `FW/src/via_chameleon_im6.c`, `FW/inc/via_chameleon_im6.h` (built only with `-DCHAMELEON_IM6`, which also defines `USE_CHAMELEON`)
- Modify: `FW/src/bsp.c`. Under `CHAMELEON_IM6` only:
  - `sensor_read` calls `via_chameleon_im6_acquire` instead of `via_chameleon_acquire`, and the legacy acquire is compiled out.
  - The probe and `g_chameleon_last_sample` use the IM6 sample.
  - Add `uint32_t chameleon_board_millis(void)` (`TimerGetCurrentTime()`) and `uint32_t chameleon_board_elapsed_ms(uint32_t start)` (`TimerGetElapsedTime()`).
  - Add the transaction-scoped `HAL_GetTick()` override and implement `chameleon_board_tick_scope(int active)`, as described in Global Constraints. The driver calls the hook; the host mock implements and observes it.
  - In `BSP_sensor_Init`, the boot probe calls `via_chameleon_im6_probe()`, and `BSP_sensor_Read` calls `via_chameleon_im6_acquire()`.
  - The I²C transaction timeout is caller-supplied, per the budget rule.
  - `HAL_BUSY` maps to `CHAMELEON_I2C_ERR_TIMEOUT`, and timeout or busy re-initialises I2C1.
- Modify: `FW/src/main.c` (in the mode-3 Chameleon branch, under `CHAMELEON_IM6`, call `chameleon_payload_encode_v3`)
- Modify: `FW/inc/bsp.h` (under `CHAMELEON_IM6`, include `via_chameleon_im6.h` and declare `bsp_chameleon_last_sample` returning the IM6 sample)
- Modify: `FW/inc/chameleon_payload.h`, `FW/src/chameleon_payload.c` (V3 encoder under `#ifdef CHAMELEON_IM6`)
- Modify: `build/build.sh` (`chameleon-im6`, `chameleon-im6-dummy` and `chameleon-im6-diag` targets, each with its own output name)
- Create: `tests/mock_chameleon_im6.c/.h`, `tests/test_chameleon_im6.c`; Modify: `tests/Makefile`
- Modify: `README-chameleon-claude.md` (IM6 wiring and image names; the legacy image is for IM1/IM5, the IM6 image is for IM6)

**Interfaces:**
- **Wire format, V3 = 41 bytes**, all multi-byte fields big-endian. This leaves 10 bytes of FOpts headroom at EU868 DR0 (limit 51).

  | Bytes | Content |
  |---|---|
  | 0–7 | Stock V1 prefix |
  | 8 | `0x03` |
  | 9 | Flags: `I2C_MISSING 0x01`, `TIMEOUT 0x02`, `TEMP_FAULT 0x04`, `ID_FAULT 0x08`, `CH1/2/3_OPEN 0x10/0x20/0x40`; `0x80` reserved 0 |
  | 10–11 | int16 temperature ×100 |
  | 12–20 | Compensated R1–R3 as uint24 |
  | 21–29 | Raw R1–R3 as uint24 |
  | 30–37 | Array ID |
  | 38 | IM6 status as read (`0x00` if not read) |
  | 39–40 | Reference as uint16: `0xFFFF` = not read; a read value ≥ `0xFFFE` saturates to `0xFFFE` |

  A resistance ≥ `9999999` sets the channel's open bit. Values above `0xFFFFFF` encode as `0xFFFFFF`.
- `chameleon_im6_sample_t` is the V1 sample fields plus `uint8_t module_status; uint8_t status_read; uint8_t ref_read; uint32_t ref_ohm;`. The acquire zeroes the sample, so `status_read`/`ref_read` start false.
- `int via_chameleon_im6_acquire(chameleon_im6_sample_t *s)` returns 1 if usable, 0 otherwise; the flags are always set.
- `size_t chameleon_payload_encode_v3(uint8_t *buf, size_t len, const chameleon_im6_sample_t *s)` returns 41 or 0.

- [ ] **Step 0: Commit the parser fix** in the `fix/chameleon-v15-at-parser` worktree, as two commits:
  1. `fix(chameleon): size AT parser sscanf targets to their format width` (`at.c`, `build/check_sscanf_widths.py`, `tests/test_at_mod_parser.py`, `tests/Makefile`, `build/build.sh`, `build/cflags.rsp`)
  2. `build(chameleon): regenerate v1.5 images with the parser fix` (`build/LSN50-chameleon.*`)

  `make -C tests test` must print `all host tests passed`. Then create the branch `feature/chameleon-im6`.
- [ ] **Step 1: Write failing tests** in `tests/test_chameleon_im6.c`, using values constructed from the datasheet. Task 1 captures are compared against them later.
  - The mock clock advances on sleeps and on each I²C call by its simulated duration. A timed-out call costs its full bound plus 25 ms of bus-busy wait.
  - The mock models the RTC ms modulus 4 194 304 000.
  - The mock implements `chameleon_board_tick_scope` and records whether each I²C call ran inside a scope.
  - `test_im6_ready_healthy`: from a datasheet-conformant cycle (FRESH clears at the trigger, sets at ~1 s), `module_status == 0x07`, three channels, `ref_ohm == 10000`, no flags.
  - `test_im6_probe_not_ok`: FRESH with PROBE_OK clear sets `TEMP_FAULT|ID_FAULT` and zeroes the ID; ohms populated; returns 1.
  - `test_im6_all_ff_rom`: a healthy status with an all-`FF` ROM sets `ID_FAULT`.
  - `test_im6_partial_open`: comp R2 `9999999` sets only `CH2_OPEN`. `test_im6_partial_open_raw_only`: raw R2 `9999999` with a finite comp sets `CH2_OPEN`.
  - `test_im6_equal_raw_comp_ok`: equal raw and comp on a connected channel sets no flag and causes no retry.
  - `test_im6_stale_fresh_not_accepted`:
    - (1) status `0x07` continuously and pre-trigger values throughout gives `TIMEOUT` with no values accepted. (2) The sequence (FRESH clears at the trigger and sets again with new values at ~1 s) returns the post-trigger set.
  - `test_im6_fresh_timeout`: status stuck `0x00` sets `TIMEOUT`. The acquire returns at mock time ≤ 3000 ms, with `status_read` true and `ref_read` false.
  - `test_im6_late_ready_slow_reads`: ready (clear→set) first at 2700 ms, with every read taking 45 ms. The acquire starts no transaction with less than 75 ms left, sets `TIMEOUT`, and never exceeds 3000 ms.
  - `test_im6_budget_across_rtc_wrap`: the RTC rollover is placed inside the first status read that sees readiness, and the mock simulates a 20 ms HAL wait in that call. The test asserts that this transaction's start and end straddle the rollover. A healthy cycle completes with no early or late timeout, and the scoped tick seen inside that transaction stays below 100.
  - `test_im6_tick_override_scoped`: every I²C call runs inside a scope, no scope is open between calls, and none is left open after each exit path (healthy, timeout, bus error, probe failure).
  - `test_im6_bus_timeout_aborts`: the first status read times out, so `I2C_MISSING` is set, the I²C re-init hook is called once, the acquire returns within 100 ms of the failing call's start, and `status_read` is false.
  - `test_im6_probe_bounded`: `via_chameleon_im6_probe()` against a stuck bus returns failure within 100 ms of mock time, inside a tick scope.
  - `test_im6_ref_nack`: a reference NACK gives `ref_read == 0`; other fields intact; no `I2C_MISSING`.
  - `test_im6_recovers_next_cycle`: a timeout cycle followed by a healthy cycle gives a healthy second sample.
  - `test_payload_v3_layout`: the shared vector `V3_HEALTHY_R2_OPEN` (flags `0x20`, status `0x07`, ref 10000, R2 comp `9999999`; the encoder derives the open bits from the values) encodes to the exact 41 bytes written in the test.
  - `test_payload_v3_saturation`: ref 75536 encodes as `0xFFFE`, not-read as `0xFFFF`, and a resistance of 20 000 000 as `0xFFFFFF` with the open bit set.
- [ ] **Step 2: Run** `make -C tests test`. Expected: the build fails on the missing IM6 symbols, and the legacy tests are untouched.
- [ ] **Step 3: Implement** to the Interfaces and Global Constraints, using Rule A and the 250 ms settle. Task 1 case a may later justify removing the settle.
  - Read `0x24` last.
  - Never read `0x42` in the uplink path (the diagnostic image is not an uplink image).
  - The `chameleon-im6-diag` image (`-DCHAMELEON_IM6 -DCHAMELEON_IM6_DIAG`) is for the bench only. It never runs the ordinary acquire and never sends an uplink, and it needs no LoRaWAN join. At boot it logs status only, before any trigger (case e). It then runs one capture cycle every 60 s (case f). Each cycle prints over UART:
    - the trigger result, then every `0x41` read with its elapsed ms at ~50 ms spacing for 3000 ms;
    - at the first FRESH clear→set, the registers `0x01`, `0x11–0x13`, `0x21–0x23`, `0x24`, `0x30` and `0x42`, and the same registers again 500 ms later, while status logging continues around them. If no transition is seen in 3000 ms, it says so and dumps once.

    Transactions are scoped and bounded as in the acquire. Any bus fault ends the whole cycle. Print retries are bounded, so a stalled UART cannot hold the node until the watchdog resets it. All of this is compiled out of the other images.
  - The dummy image sends `V3_HEALTHY_R2_OPEN` with R2 connected (10000).
- [ ] **Step 4: Run** `make -C tests test`. Expected: `all host tests passed`.
- [ ] **Step 5: Build** with `build/build.sh` for `chameleon`, `chameleon-im6`, `chameleon-im6-dummy` and `chameleon-im6-diag`. Expected:
  - The legacy `.bin`/`.hex` are byte-identical to Step 0's (the `.elf` may differ in debug info).
  - The IM6 map file shows exactly one strong `HAL_GetTick`, from `bsp.o`.

  Record the IM6 SHA-256s in the README.
- [ ] **Step 6: Commit** with `feat(chameleon): IM6 image with RTC-bounded FRESH readiness, 9999999 open sentinel and compact V3 payload`, then the images in a separate commit, `build(chameleon): add IM6 images`.

### Task 3: Edge codec, codec delivery and valve interlock

Edge repo: this worktree. Every bcm2712 edit is mirrored to bcm2709.

**Files:**
- Modify: `conf/.../node-red/codecs/dragino_lsn50_decoder.js`
- Modify: `conf/.../node-red/osi-chirpstack-helper/index.js` (new method; `updateDeviceProfile` stays, because `verify-sync-flow.js` pins it)
- Modify: `scripts/chirpstack-bootstrap.js` and both profile copies:
  - the new mode and the usage string
  - an `inPlaceCodec` option on `getOrCreateProfileWithCodec`, used only by the LSN50 call. The other profiles keep today's behaviour. `ensureProfileCodec` (Kiwi/Clover) is unchanged; it has the same rebuild-and-reset behaviour and gets an issue.
- Modify: `deploy.sh`
- Modify: `conf/.../node-red/osi-scheduler-mean-query/index.js`
- Modify: `conf/.../node-red/osi-irrigation-policy/observations.js`
- Test:
  - `scripts/verify-lsn50-chameleon-codec.js`
  - `scripts/verify-lsn50-chameleon-swt.js`
  - `scripts/test-unified-soil-tension-scheduler.js`
  - `conf/.../osi-irrigation-policy/observations.test.js`
  - `conf/.../osi-chirpstack-helper/index.test.js` (helper message-level tests)
  - `scripts/test-chirpstack-bootstrap-clover.js` (the new mode's cases go here; it is the non-root harness)
  - `scripts/test-chirpstack-env-file.js`: exit-74 coverage only, by extending an existing T-case. If the root TAP oracle's case list must change, update it deliberately and record green root CI, because it runs only as root (`sudo -n`).
  - the matching `scripts/test-deploy-gateway-setup.js` cases

**Interfaces:**
- **Codec V3 output:** the V1 keys plus `Chameleon_Data_Invalid` (bool), `Chameleon_Module_Status` (int), `Chameleon_Ref_Ohm` (int when read, else `"NULL"`) and `Chameleon_Ref_OK` (bool when read, else `"NULL"`). Rules:
  - `refRead` is `ref != 0xFFFF`.
  - `Data_Invalid` is `I2C_MISSING || TIMEOUT || (refRead && (ref < 9500 || ref > 10500))`.
  - `Temp_Fault` is `flag || (statusRead && (status & 0x01) && !(status & 0x02))`, where `statusRead` means no `I2C_MISSING`. `ID_Fault` follows the same rule.
  - A channel is open when its flag bit is set, or comp or raw is ≥ `9999999`. Both of its R fields become `"NULL"`.
  - The ID is `"NULL"` on an ID fault or when the data is invalid.
- **Helper:** `async setDeviceProfileCodec(profileId: string, codecScript: string, opts: { backupDir?: string }): Promise<{ changed: boolean; missing?: boolean }>`.
  - Fetches the `DeviceProfile` message and returns `changed: false` when the runtime is already 2 (JS) and the normalized script is equal.
  - Otherwise:
    1. If `backupDir` is set: create it recursively (lazily, only now), then write the raw previous script bytes with flag `wx` to `<backupDir>/<profileId>-codec-previous.js`, and its SHA-256 to `<same>.sha256` (also printed). Any backup failure throws before the update.
    2. Set only `payloadCodecRuntime = 2` and `payloadCodecScript` on that same message.
    3. Update, re-fetch, and verify both fields.
  - It throws on an empty script or a verification mismatch.
  - A profile that is not found returns `{ changed: false, missing: true }`.
  - Callers log "updated" only when `changed` is true.
- **Full bootstrap:** before the LSN50 call, resolve the existing LSN50 profile ID UCI-first, then from env.
  - If that profile exists in ChirpStack, it is the one updated in place, with backup first, and the ID persisted to env and UCI. The name match is used only when no configured profile exists.
  - If a different profile also matches the LSN50 name, it is left alone, and a NOTE names its ID as not patched.
  - The LSN50 call passes `inPlaceCodec: true` and the backup directory.
- **Backup directory:** `OSI_CODEC_BACKUP_DIR`.
  - `deploy.sh` passes `OSI_CODEC_BACKUP_DIR="${OSI_CODEC_BACKUP_DIR:-/data/db/backups/osi-os-${DEPLOY_STAMP:-manual}/chirpstack-codecs}/<step>"`, with no `mkdir`. `<step>` is `gen2` for the Gen2 bootstrap and `repair` for the repair. A Gen2 backup written before a failed update therefore cannot block the repair's own `wx` backup. A no-op deploy creates nothing.
  - On a manual run with it unset, the default is `/data/db/backups/chirpstack-codecs-<UTC timestamp>`.
  - Test harnesses, including `test-chirpstack-env-file.js` T7's Gen2 fragment run, bind it into their fixture directory.
- **Bootstrap mode `--repair-lsn50-codec`:** modelled on `--repair-soil-profiles`.
  - Credentials come from the secured env file and a key is never created.
  - The profile ID is resolved like `node-red.init`: UCI `CHIRPSTACK_PROFILE_LSN50` first, then the env file. The resolved ID and its source are logged. If neither exists, or the profile is not found in ChirpStack, it prints a NOTE and exits 0.
  - It is a usage error (exit 2) together with `--repair-soil-profiles`.
  - Exit codes: 0 ok or no-op, 1 failure, 2 usage, 74 credential env-file error.
- **`deploy.sh` block:** placed after the soil block and before the final secure block.
  - It runs whenever the ChirpStack env file exists, not under the soil block's `CHIRPSTACK_APP_SENSORS` guard, so a gateway whose IDs live only in UCI still gets the repair. The CLI decides whether an LSN50 profile exists.
  - Environment: `ENV_FILE`, `OSI_CHIRPSTACK_GRPC_DEADLINE_MS=20000`, `OSI_CHIRPSTACK_HELPER="$MODULE_STAGE/osi-chirpstack-helper"` and `OSI_CODEC_BACKUP_DIR`.
  - Exit handling `1|74|*` mirrors the soil block. The closing-banner rerun line uses `$BOOTSTRAP_SCRIPT_FALLBACK`.
- **Scheduler:** the LSN50 `row_ok` branch also requires `(cr.payload_version IS NULL OR cr.payload_version IN (1, 2))`.
- **Conditional irrigation:**
  - `chameleonEligibility` selects `payload_version` and returns `{ eligible: false, reason: 'payload_version_unqualified' }` unless it is NULL, 1 or 2.
  - `readSoilSource`'s sample query adds a `chameleon_ineligible` column, set when a `chameleon_reading_links` → `chameleon_readings` row has `payload_version` other than NULL, 1 or 2. Those samples are filtered out like `watermark_ineligible`.

- [ ] **Step 1: Failing codec cases.** Snapshot today's V1/V2 outputs for the existing fixtures first. Then add:
  - `v3 healthy`
  - `v3 partial open (comp)`
  - `v3 partial open (raw only)`
  - `v3 probe not ok`
  - `v3 ref drift` (10100: flagged, data kept, `Data_Invalid` false)
  - `v3 ref gross` (11000: `Data_Invalid` true, R fields `'NULL'`, `Ref_Ohm` 11000)
  - `v3 ref not read` (`0xFFFF`: `Data_Invalid` false, data kept, `Ref_Ohm`/`Ref_OK` `'NULL'`)
  - `v3 timeout`: `Data_Invalid` true and `Temp_Fault`/`ID_Fault` false. Status `0x00` was read, but FRESH is clear.
  - `v3 i2c missing`: no probe faults.
  - `v3 short frame` (40 bytes: stock decode)
  - `v1 9999999 unchanged`, `v2 9999999 unchanged`
  - `v1/v2 snapshots identical`

  The vectors are Task 2's `V3_HEALTHY_R2_OPEN` and its variants.
- [ ] **Step 2: Failing valve cases.**
  - `verify-lsn50-chameleon-swt.js`: a linked V3 row is ineligible, and versions NULL, 1 and 2 are eligible.
  - `observations.test.js`:
    - A calibrated, fault-free V3 latest row gives `payload_version_unqualified`.
    - Mixed window: older linked V3 samples followed by a newer healthy V1 latest row. The V3 samples are excluded from `samples`, and only the V1 values remain.
  - `test-unified-soil-tension-scheduler.js`: a V3-only zone at or above threshold (`swt1: 80`, `threshold_kpa: 50`) produces no actuator message, and the same zone with V1 still opens.
- [ ] **Step 3: Failing codec-delivery cases.**
  - Helper: with a real `profilePb.DeviceProfile` carrying a non-EU868 region, tags, measurements, a class-C flag and a custom uplink interval, `setDeviceProfileCodec` sends a message in which only the codec runtime and script differ, read from the captured update request. When both already match, no update is sent. An empty script throws.
  - Helper backup:
    - A stale codec writes `<profileId>-codec-previous.js` byte-identical to the old script, plus a matching `.sha256`, creating the directory.
    - A no-op writes and creates nothing.
    - An existing backup file or a failed write throws, and no update is sent.
    - A missing profile gives `missing: true` and no update.
  - Bootstrap tests in the clover harness:
    - UCI-only, env-only, and conflicting UCI/env IDs, where UCI wins.
    - No LSN50 profile: NOTE and exit 0.
    - A missing API key exits 1, and no key is created.
    - Combined flags exit 2.
    - A verification mismatch exits 1.
    - The full-bootstrap LSN50 call goes in place and backs up first, while other profiles' calls are unchanged.
    - Gen2 path with a UCI-only LSN50 ID that differs from the name-matched profile: that UCI profile is updated and its ID kept in UCI and env, and the NOTE names the unpatched name-matched profile.
    - Gen2 backup written, then its update RPC fails, then the repair runs in the same deploy: the repair writes its own backup under `repair/` and succeeds.
    - The three copies stay identical.
  - Deploy fragment tests:
    - the block's placement
    - it runs without `CHIRPSTACK_APP_SENSORS` in the env file
    - the environment variables, including `OSI_CODEC_BACKUP_DIR` with distinct `gen2`/`repair` subdirectories
    - `1|74|*` handling and the banner line
- [ ] **Step 4: Run** all of the above. Expected: FAIL.
- [ ] **Step 5: Implement**, then mirror to bcm2709:
  - the codec branch `isChameleonV3(bytes)` (`length >= 41 && bytes[8] == 0x03`)
  - the helper method
  - the bootstrap mode, the LSN50 `inPlaceCodec` call and the UCI-first ID resolution in full bootstrap
  - the `deploy.sh` block and `OSI_CODEC_BACKUP_DIR` passing
  - the scheduler predicate
  - the conditional-irrigation eligibility gate and `chameleon_ineligible` sample filter
- [ ] **Step 6: Run** the Verification summary edge list. Expected: all pass. `test-deploy-node-files.js` needs the release-smoke fixture that CI installs (`.github/workflows/release-smoke.yml`); run it with that fixture, or record it as environment-blocked locally and green in CI.
- [ ] **Step 7: Commit** as four commits:
  1. `feat(lsn50): decode Chameleon V3 (IM6) frames`
  2. `fix(chirpstack): update the LSN50 profile codec in place, with a backup`
  3. `feat(deploy): repair the LSN50 ChirpStack codec on provisioned gateways`
  4. `fix(irrigation): keep unqualified Chameleon V3 rows out of both valve paths`

### Task 4: End-to-end proof and the demo gateway

**Files:**
- Modify: `scripts/verify-lsn50-chameleon-persistence.js` (use `scripts/lib/flow-node-harness.js`)
- Modify: `docs/chameleon-integration.md` (a V3 section only)
- Modify: `docs/sync/chameleon-calibration.md` (one line: the IM6 is a reader change)
- Modify: `.claude/skills/osi-agronomy-sensors-reference` Chameleon section (V3, the per-version open sentinel, the interlock)

- [ ] **Step 1: Failing end-to-end fixture.** Run `V3_HEALTHY_R2_OPEN` through: codec → `lsn50-decode-fn` → `lsn50-apply-config` → `buildReadingRow` → SQLite write and link → calibration-miss backfill → history serialization. Assert:
  - `payload_version=3`
  - R2 comp and raw null, `ch2_open=1`
  - `swt_1`/`swt_3` finite with fixture coefficients, and `swt_2` null after backfill
  - the history payload carries the nulls

  Add two variants: the timeout frame gives all SWT null, and the ref-gross frame gives `data_invalid=1` with all SWT null.
- [ ] **Step 2: Run** it. Expected: FAIL until the fixture is wired. If product code fails, stop and go back to council.
- [ ] **Step 3: Run the full gate list** (Verification summary). Expected: all pass. File an issue for the `TempC1` fallback on Chameleon frames.
- [ ] **Step 4: Demo gateway** (under `osi-live-ops-runbook`; Phil names the gateway).
  1. Deploy.
  2. Read back the codec on the profile the IM6 device is registered on (device → profile ID → script contains `isChameleonV3`, runtime JS).
  3. Confirm that a legacy LSN50 decodes as before.
  4. Confirm that the IM6 device is in no irrigation zone.
  5. Flash `chameleon-im6`, then set MOD3 and the interval by downlink.
  6. Logic-analyse the first post-sleep transaction on PB6/PB7 (ACK and SCL stretch).
  7. Over 2 h, confirm V3 events, `payload_version=3` rows, and SWT for connected, calibrated channels.
  8. Disconnect one channel: only its SWT goes null.
  9. Hold SDA low for one cycle, then (separately) remove the temperature/ID pair. Each gives a flagged uplink in its normal slot, with no watchdog reset (no rejoin, `f_cnt` continuous). Then reset the node with SDA held low: it boots, joins, and sends a flagged `I2C_MISSING` uplink.
  10. On the IM6 image: OTAA join succeeds, and at least 9 of 10 confirmed downlinks are acknowledged at DR5 (for example interval changes). An AT configuration change survives a reset.
- [ ] **Step 5: Record** the results in the bench README.
- [ ] **Step 6: Commit** with `test(lsn50): V3 end-to-end fixture; docs: IM6 reader and V3 payload`.

### Task 5: Soak (gate before field use or interlock lift)

- [ ] Two LSN50+IM6 units, outside irrigated zones, on production batteries at the production interval for 14 days. Pass criteria:
  - **Delivery:** for each unit, received V3 application payloads are ≥ 95 % of the scheduled cycles over the whole soak window, start to end. Counting is per LoRaWAN session, and MAC-only empty frames count as missing.
  - **Stability:** zero unexpected rejoins or `f_cnt` resets.
  - **Health:** ≥ 95 % of received frames have status `0x07` (decoded from `payload_b64`), `data_invalid=0` and SWT on every declared connected, calibrated channel. Declare the channel set before the soak.
  - **Frozen data:** no run of byte-identical resistance triples longer than 6 consecutive frames.
  - **Reference:** read on ≥ 95 % of frames and within 9980–10020 on all of them.
  - **Interruptions:** no `i2c_missing`/`timeout` run longer than 1 h.
  - **Battery:** VDD under load ≥ 3.3 V at the start and end. Projected life must be ≥ 5 years; the design target is 5–10 years (Phil, 2026-11-30). The projection is Task 1's measured charge over one full production interval (which already includes the STOP time) × intervals per day, against rated capacity derated for the expected low temperature and for self-discharge over the projected life.
- [ ] Record the results. A pass feeds a separate reviewed change that lifts the interlock. A fail stops field rollout.

---

## Track B: IS1 SDI-12 (evidence and decision only)

### Task 6: IS1 evidence and decision

- [ ] **Step 1:** With a USB SDI-12 adapter at 12 V, log full responses to `0I!`, `0M!`→`0D0!`→`0D1!`, `0M1!`→`0D0!`, `0V!`→`0D0!` and `0XD!` for Task 1 cases a–d.
- [ ] **Step 2:** On a Dragino SDI-12-LB, measure the supply at the IS1 (must be ≥ 5.1 V). Capture uplinks for `0D0!` and `0D1!` from the same `0M!` cycle. Check whether the recipe's fixed cuts (`cutForValueCount`) frame the variable-length replies. Check that the four ID words rebuild into a valid ROM: zero-padded, family `0x28`, Dallas CRC.
- [ ] **Step 3:** Write a decision in the bench README:
  - viability
  - sentinels: `2000000` = open; `-127.00` and zero words = no probe
  - conversion location: an `osi-sdi12-normalize` family that outputs ohms and an ID, with kPa from `osi-chameleon-helper`
  - storage: `chameleon_readings`, or a schema change, which means council

  The adapter is planned and reviewed separately.

---

## Verification summary (gate runner re-runs these)

```
make -C <im6 firmware worktree>/tests test
node scripts/verify-lsn50-chameleon-codec.js
node scripts/verify-codec-robustness.js
node scripts/verify-lsn50-watermark-codec.js
node scripts/verify-lsn50-chameleon-persistence.js
node scripts/verify-lsn50-chameleon-swt.js
node scripts/verify-chameleon-calibration.js
node --test scripts/test-unified-soil-tension-scheduler.js
node --test conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-irrigation-policy/observations.test.js
node --test conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-chirpstack-helper/index.test.js
node --test conf/full_raspberrypi_bcm27xx_bcm2709/files/usr/share/node-red/osi-chirpstack-helper/index.test.js
node --test scripts/test-chirpstack-bootstrap-clover.js
node --test scripts/test-chirpstack-env-file.js   # root only (sudo -n); otherwise record green root CI
node --test scripts/test-deploy-*.js     # test-deploy-node-files.js needs the CI release-smoke fixture
node scripts/verify-profile-parity.js
node scripts/verify-sync-flow.js
node scripts/verify-doc-hygiene.js
```

## Out of scope

- The v1.7 switched-5 V line and the direct-array design.
- The calibration follow-ups and stale doc statements from briefing §9, which get their own docs change.
- Conditional-irrigation per-sample diagnostic fault checks beyond the payload-version filter.
- The `TempC1` fallback, which gets an issue.
- The `ensureProfileCodec` Kiwi/Clover profile rebuild, which gets an issue.
- Lifting the interlock.
- Cloud changes: `payload_version` is an unconstrained integer there, and the edge nulls open channels before sync.
