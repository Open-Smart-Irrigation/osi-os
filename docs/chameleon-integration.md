# Chameleon Integration

The VIA Chameleon module is a 3-channel resistive soil-moisture sensor array that plugs into a Dragino LSN50 via I²C. This document covers the full integration stack: hardware protocol, LSN50 firmware, edge pipeline, calibration system, cloud mirror, and operational procedures.

For the raw I²C protocol, vendor command set, and wiring details see [docs/hardware/chameleon-reference.md](hardware/chameleon-reference.md).

---

## 1. Architecture

```
LSN50 firmware (STM32)
  │  I²C @ 400 kHz
  └─► VIA Chameleon module
        raw + temp-compensated ohm readings
        DS18B20 array ID (8 bytes)

LSN50 LoRaWAN uplink (FPort 2, V2 payload)
  │
  ▼
ChirpStack (demo gateway)
  │  MQTT application/+/device/+/event/up
  ▼
Node-RED LSN50 decoder
  │  decode object fields → _chameleonDecoded
  │  lookup array_id in chameleon_calibrations
  │  compute kPa inline, with the default curve if there is no calibration
  ▼
SQLite farming.db
  ├── device_data      (swt_1/2/3 kPa, an estimate if default, NULL if pending)
  └── chameleon_readings (r_ohm_comp/raw, calibration_status, comp_pending)

30s sync poll
  ├── calibration-missing-query → calibration-batch-fetch → osi-server
  │     POST /api/v1/sync/chameleon/calibrations/lookup
  │     → osi-server queries via.farm → stores result → responds
  │     → edge inserts into chameleon_calibrations
  │     → calibration-local-backfill recomputes swt_* for default and pending rows
  └── sync outbox → osi-server CHAMELEON_READING_APPENDED events

osi-server (Spring Boot + Postgres)
  ├── chameleon_calibrations (via.farm cache)
  └── chameleon_readings (swt_1/2/3 computed by ChameleonRecomputeService)
        ▲
        └── ViaFarmClient → GET https://via.farm/api/curve_params/?temperature_id_full=…
```

---

## 2. LSN50 Firmware Payload (V2)

The custom firmware (`feature/chameleon-i2c-reader` in `Project-OSI/LoRa_STM32`) uses FPort 2 with a 32-byte frame. The ChirpStack codec decodes this into the `object` fields that Node-RED reads.

### V2 object fields

| Field | Type | Meaning |
|---|---|---|
| `Chameleon_Payload_Version` | int | Must be `2` to trigger the V2 path |
| `Chameleon_Status_Flags` | int | Raw status byte |
| `Chameleon_Data_Invalid` | bool | Status bit 0x01 — measurement fault |
| `Chameleon_I2C_Missing` | bool | Chameleon not found on I²C bus |
| `Chameleon_Timeout` | bool | Measurement timed out |
| `Chameleon_Temp_Fault` | bool | DS18B20 fault (-127 °C sentinel) |
| `Chameleon_ID_Fault` | bool | DS18B20 ID all-FF sentinel |
| `Chameleon_CH1_Open` / `_CH2_Open` / `_CH3_Open` | bool | 10 MΩ open-circuit sentinel |
| `Chameleon_TempC` | float | DS18B20 temperature (°C) |
| `Chameleon_R1_Ohm_Comp` / `R2` / `R3` | int | Temperature-compensated resistance (Ω) |
| `Chameleon_R1_Ohm_Raw` / `R2` / `R3` | int | Uncompensated resistance (Ω) |
| `Chameleon_Array_ID` | string | DS18B20 ROM code, 16-char hex, e.g. `28F80000000000C1` |

`comp_pending` (status bit 0x80) is set by the firmware when it has raw readings but hasn't yet applied its internal temperature correction. The edge decoder stores this flag in `chameleon_readings.comp_pending`.

### V1.5 (legacy)

Earlier firmware does not include `Chameleon_Payload_Version`. The decoder falls back to the V1 path (no `data_invalid`, no `comp_pending`). Devices still running V1.5 can coexist with V2 devices on the same gateway.

### V3 (VIA IM6 module)

V3 is the payload of the LSN50 firmware that reads the Chameleon through the VIA IM6 module. It is a frame of at least 41 bytes on FPort 2 with `Chameleon_Payload_Version` 3. The qualification decoder (`dragino_lsn50_im6_decoder.js`) emits every V1 key plus `Chameleon_Data_Invalid`, `Chameleon_Module_Status` (the IM6 status byte), `Chameleon_Ref_Ohm` (the module's reference-resistor reading) and `Chameleon_Ref_OK`. A frame tagged V3 (byte 8 = 0x03) that is shorter than 41 bytes decodes as a stock LSN50 frame with no Chameleon keys. A valid V2 frame is shorter (32 bytes minimum) and still decodes as Chameleon.

- **Open channel.** The decoders differ per version. V1 sets `Chameleon_CHn_Open` from the status byte (0x10, 0x20, 0x40) and nulls that channel's resistances; the shared calibration helper additionally rejects any resistance of 10,000,000 Ohm or more. V2 sets it when the compensated value equals exactly 10,000,000 Ohm. V3 sets it when the compensated or the raw value is 9,999,999 Ohm or more, or when its CH_OPEN status bit (0x10, 0x20, 0x40) is set. In V2 and V3 an open channel reports `NULL` for its resistances and `Chameleon_CHn_Open` true, so its `swt_n` stays null while the other channels keep theirs.
- **Invalid frames.** I2C missing, a timeout, or a reference reading outside 9,500 to 10,500 Ohm sets `Chameleon_Data_Invalid`. All resistances, the temperature and the array ID are then `NULL`, and the edge stores `data_invalid = 1` with no SWT. A reference between 9,980 and 10,020 Ohm is `Chameleon_Ref_OK`; one in the gaps on either side clears `Chameleon_Ref_OK` but leaves the data valid, and a reference of 0xFFFF (not read) gives `NULL` for both. A temperature or ID probe fault nulls only `Chameleon_TempC` and `Chameleon_Array_ID`.
- **Storage.** `chameleon_readings.payload_version` is 3. The reading goes through the same Normalize, insert, link and calibration backfill path as V1 and V2.
- **SWT interlock.** For `DRAGINO_LSN50` devices, the legacy threshold scheduler's SWT mean query admits only rows linked to a `chameleon_readings` row whose `payload_version` is NULL, 1 or 2; other device types are unaffected. Conditional irrigation checks the device's latest diagnostic row, linked or not, and rejects the source with `payload_version_unqualified` unless that row's version is NULL, 1 or 2; its sample window separately drops canonical samples linked to any other version. The sample filter sees the V3 version only once its diagnostic link exists (see Residuals). These checks cover SWT. V3 data is recorded and shown.
- **Field use.** Keep IM6 devices off field gateways until OSI 1.0 ships with approved automatic codec delivery. Manual codec installation is prohibited. Keep IM6 devices out of irrigated zones until a separate reviewed qualification change lifts that restriction.
- **Codec delivery.** The two profile trees carry `dragino_lsn50_im6_decoder.js` for qualification. The default `dragino_lsn50_decoder.js` is unchanged, so first boot and Gen2 provisioning continue to send the same script as before. Neither path selects the qualification file. Automatic codec delivery belongs to the 1.0 foundation plan.
- **Codec that predates V3.** The default codec interprets a 41-byte V3 frame as stock MOD3 and reads battery, temperature and humidity from the wrong bytes. For the shared test vector, it reports 19.5 V instead of 3.3 V. "Decode LSN50" and "Build Telemetry" discard these readings before storage or cloud telemetry. Their shared `isUnreadChameleonV3` guard checks FPort 2, the MOD3 mode bits, a minimum of 41 bytes, version byte 3, and the absence of numeric `Chameleon_Payload_Version` 3 in the decoded object. "Decode LSN50" logs one warning per device per hour. A correctly decoded V3 reading can be recorded and published in cloud telemetry. The third-party forward uses the raw frame shape and drops recognized V3 regardless of the codec. V1, V2, stock MOD3, frames shorter than 41 bytes and other FPorts retain their existing behavior.
- **Rollback.** A payload that predates these changes lacks the guard and interlocks. With the default codec it can store, mirror and forward incorrect stock measurements from a V3 uplink. With a V3 codec it can also treat decoded V3 SWT as eligible. The field and irrigation restrictions apply after rollback.
- **Residuals.** A V3 canonical row has no `chameleon_readings` link until the separate diagnostic write succeeds. While the link is pending or if the diagnostic write fails, conditional irrigation can admit the sample when the latest diagnostic still qualifies the source. With both sensors enabled in MOD3, a V3 uplink can also store a dendrometer sample. The SWT interlocks do not gate DENDRO decisions.
- **Proof.** `scripts/verify-lsn50-chameleon-persistence.js` runs the shared healthy V3 vector with R2 open through the codec, the shipped decode and apply nodes, the SQLite write and link, a calibration miss, the backfill and the history canonicalizer. It asserts `swt_1` and `swt_3` finite, `swt_2` null, and the nulls present in the history payload. The timeout and gross-reference frames must give no SWT at all. `scripts/verify-lsn50-chameleon-codec.js` pins the old-codec detector against the shipped codec across the frame boundaries (40, 41 and 44 bytes, other version bytes, other modes and ports, V1, V2, stock). The persistence verifier runs the real old-codec output of a V3 frame through "Decode LSN50", "Build Telemetry" and the third-party forward node and asserts that nothing is written, mirrored or forwarded. Separate cases cover valid V3 in the recording and cloud telemetry paths, the legacy frame boundaries, and a stock MOD3 frame in the third-party forward.

---

## 3. kPa Conversion Formula

```
kPa = a × ln(R_kΩ) + b × R_kΩ + c
```

Three `(a, b, c)` triples per Chameleon array — one per soil channel. Coefficients are measured on a calibration test rig by VIA at manufacturing time and stored in via.farm keyed by the DS18B20 ROM code (`array_id`).

- Input: compensated resistance in **kΩ** (`R_ohm_comp / 1000`).
- Domain: `R_kΩ > 0`. The 10 MΩ open-circuit sentinel (`Chameleon_CH*_Open`) must be filtered before conversion.
- Range: can produce negative kPa on saturated soil (down to ≈ −9 kPa). This is valid.
- `r2` (R² fit quality) is stored but not used for filtering.

---

## 4. Edge Schema

### `chameleon_calibrations`
Global calibration table keyed by array hardware ID. Shared across all devices that use the same physical array.

```sql
CREATE TABLE chameleon_calibrations (
  array_id                TEXT PRIMARY KEY,  -- 16-char uppercase hex
  sensor_id               TEXT NOT NULL,     -- chars 3-4 + 15-16 of array_id
  sensor1_a / _b / _c     REAL NOT NULL,
  sensor1_r2              REAL,
  sensor2_a / _b / _c     REAL NOT NULL,
  sensor2_r2              REAL,
  sensor3_a / _b / _c     REAL NOT NULL,
  sensor3_r2              REAL,
  test_rig_run_start_date TEXT,
  source                  TEXT NOT NULL,     -- 'via_api' | 'bundled'
  fetched_at              TEXT NOT NULL
);
```

### `chameleon_calibration_misses`
Negative-result cache. Arrays in this table are not retried for 24 hours.

```sql
CREATE TABLE chameleon_calibration_misses (
  array_id   TEXT PRIMARY KEY,
  last_tried TEXT NOT NULL,
  reason     TEXT   -- 'not_found'
);
```

### `chameleon_readings`
One row per uplink. Raw resistance values are the source of truth; kPa is derived.

Key columns: `deveui`, `recorded_at`, `array_id`, `calibration_status` (`'calibrated'` | `'default'` | `'pending'` | `'unknown'`), `comp_pending`, `data_invalid`, `r1_ohm_comp/raw`, `r2_ohm_comp/raw`, `r3_ohm_comp/raw`, `temp_c`, `i2c_missing`, `timeout`, `temp_fault`, `id_fault`.

### `device_data`
`swt_1` / `swt_2` / `swt_3` (kPa) hold the computed soil-water tension for the Chameleon's three channels. With the status `'default'` they are estimates from the default curve ([values and limits](sync/chameleon-calibration.md)). NULL when calibration is pending.

---

## 5. Calibration Pipeline

### Ingest (per uplink)
1. Decoder extracts `Chameleon_Array_ID` from the uplink object.
2. `Apply Config` looks up the array_id in `chameleon_calibrations`.
3. **Hit** → compute kPa inline, write `device_data.swt_*`, set `calibration_status='calibrated'`.
4. **Miss, healthy reading** → compute kPa with the default curve, set `calibration_status='default'`.
5. **Miss with a fault or without an array ID, or the lookup failed** → write `device_data.swt_*=NULL`, set `calibration_status='pending'`.

### Async fetch (every 30 seconds)
The sync polling cycle runs `calibration-missing-query`:

```sql
SELECT DISTINCT upper(cr.array_id)
FROM chameleon_readings cr
WHERE cr.array_id IS NOT NULL
  AND NOT EXISTS (SELECT 1 FROM chameleon_calibrations cc WHERE cc.array_id = upper(cr.array_id))
  AND NOT EXISTS (
    SELECT 1 FROM chameleon_calibration_misses cm
    WHERE cm.array_id = upper(cr.array_id)
      AND datetime(cm.last_tried) > datetime('now', '-24 hours')
  )
```

If non-empty, `calibration-batch-fetch` POSTs to osi-server:

```
POST /api/v1/sync/chameleon/calibrations/lookup
{ "array_ids": ["28DE0000000000E2", ...] }
→ { "calibrations": [...], "not_found": [...], "errors": [] }
```

Auth: `server_url` and `server_sync_token` both come from one row in `users`: the account `sync-outbox-build` selects, which is the newest link among accounts with a server address (`server_linked_at DESC, id DESC`). If that row's address or token is missing or blank, no request is sent and no older account is tried.

This differs from `sync-outbox-build` on purpose. That node fills in a missing token from `CLOUD_SYNC_TOKEN` or `SYNC_TOKEN`. Calibration never reads a token or an address from the environment, because nothing shows that an environment token belongs to the selected server. The manual refresh below follows the same rule.

### Local backfill
After a new calibration row is inserted, `calibration-local-backfill` recomputes `device_data.swt_*` for all rows of that `array_id` with the status `'default'` and for those without any value, and sets the status to `'calibrated'`. Uses the same kPa formula. Runs inside a single transaction. The edge does **not** emit sync outbox events for these updates (insert-only sync semantics); the history correction phase carries them. `calibration-missing-query` does the same once after each start of Node-RED for calibrations that were stored without a recalculation.

### Not-found
If osi-server returns an array in `not_found`: insert into `chameleon_calibration_misses`, mark matching `chameleon_readings` rows as `calibration_status='unknown'`. Retried after 24h.

### Manual refresh
The "Refresh calibration" button in the GUI calls `POST /api/devices/:deveui/chameleon/refresh-calibration` on the local Node-RED API. This bypasses the 24h miss cache and forces an immediate single-array lookup from osi-server. A calibration it finds is stored and applied to the earlier readings in one transaction.

---

## 6. osi-server Calibration

### Via.farm lookup
`ViaFarmClient` calls:

```
GET https://via.farm/api/curve_params/?temperature_id_full={array_id}
Authorization: Token {VIA_FARM_API_TOKEN}
```

`VIA_FARM_API_TOKEN` is set in `docker-compose.yml` on the VPS. It is never exposed to edge devices.

- HTTP 200 → found, parse and cache in `chameleon_calibrations`
- HTTP 302/404 → not found, insert `chameleon_calibration_misses`
- Network error / 5xx → `Unavailable` — does not write a miss row (retried next time)

### ChameleonRecomputeService
Recomputes `chameleon_readings.swt_1/2/3` on the server side from its own `chameleon_calibrations` table. Triggers on:
- A new calibration row enters the server table
- A `chameleon_readings` row arrives via sync where `swt_*` are NULL but calibration is known

Both edge and server apply the same formula to the same inputs. Values converge but may differ slightly due to floating-point rounding.

### Sync endpoints (edge auth)
```
POST /api/v1/sync/chameleon/calibrations/lookup   -- batch lookup
GET  /api/v1/sync/chameleon/calibrations/{id}     -- single lookup
```

### Admin endpoints
```
GET  /api/v1/admin/chameleon/calibrations         -- dump all (used by refresh-chameleon-calibrations.js)
POST /api/v1/admin/chameleon/calibrations/{id}/refresh  -- force re-fetch from via.farm
```

---

## 7. Sync Deduplication Fix

**Commit `de4a36a` (osi-server).** Before this fix, `DEVICE_DATA_APPENDED`, `DENDRO_READING_APPENDED`, and `CHAMELEON_READING_APPENDED` events all used only `device_eui` as the watermark key. The second reading from the same device in the same bootstrap window collided with the first and was silently dropped with `equal_version_payload_conflict`.

Fix: `resourceTypeFromOp` now dispatches these three ops to dedicated types (`DEVICE_DATA_ROW`, `DENDRO_ROW`, `CHAMELEON_ROW`) before the prefix fallbacks, and `resourceIdForType` uses the composite `aggregateKey` (`deveui|recorded_at`) as the resource ID. `EdgeOwnershipService` was updated to extract the device EUI from the composite key for these types.

---

## 8. Calibration Token Bug

**Commit `587cd866` (osi-os).** `calibration-batch-fetch` and `chameleon-refresh-fetch` were reading `env.get('SYNC_TOKEN')` — an environment variable that is never set on production devices. The sync token lives in `users.server_sync_token` in the database. This caused every calibration lookup to silently return `null` since the feature was written (commit `50f38670`). Calibrations that appeared to be working had been inserted manually in a prior session, not by the flow.

Fix: both nodes now read `server_url` and `server_sync_token` from the `users` table. The env fallback that this commit kept was removed in #893 (see "Async fetch" in section 5).

---

## 9. Bundled Seed

`database/seeds/chameleon-calibrations.sql` can be pre-populated at release time:

```bash
OSI_ADMIN_TOKEN=<token> node scripts/refresh-chameleon-calibrations.js
```

This calls `GET /api/v1/admin/chameleon/calibrations`, writes `INSERT OR IGNORE` statements sorted by `array_id`, and tags rows `source='bundled'`. Applied to all seed `farming.db` files by `scripts/apply-chameleon-calibration-seed.js`.

If the seed is empty (as it currently is), devices rely entirely on the runtime async fetch from osi-server on first contact. Any array registered in via.farm will be picked up within one 30s poll cycle of the first uplink.

---

## 10. Operational Procedures

### Simulate an uplink (testing)

1. Insert a test device:
```sql
INSERT INTO devices (name, deveui, type_id, user_id, irrigation_zone_id, chameleon_enabled, created_at, updated_at)
  SELECT 'Test', 'A840410000000001', 'DRAGINO_LSN50', id, 3, 1, datetime('now'), datetime('now')
  FROM users WHERE username='admin' LIMIT 1;
```

2. Publish via MQTT (topic `application/{app_id}/device/{deveui}/event/up`):
```json
{
  "deviceInfo": {
    "devEui": "a840410000000001",
    "deviceProfileName": "OSI DRAGINO LSN50",
    "applicationId": "..."
  },
  "fPort": 2, "fCnt": 1,
  "object": {
    "Chameleon_Payload_Version": 2,
    "Chameleon_Status_Flags": 0,
    "Chameleon_Data_Invalid": false,
    "Chameleon_I2C_Missing": false,
    "Chameleon_Timeout": false,
    "Chameleon_Temp_Fault": false,
    "Chameleon_ID_Fault": false,
    "Chameleon_CH1_Open": false, "Chameleon_CH2_Open": false, "Chameleon_CH3_Open": false,
    "Chameleon_TempC": 24.5,
    "Chameleon_R1_Ohm_Comp": 85000, "Chameleon_R2_Ohm_Comp": 91000, "Chameleon_R3_Ohm_Comp": 79000,
    "Chameleon_R1_Ohm_Raw": 87000, "Chameleon_R2_Ohm_Raw": 93000, "Chameleon_R3_Ohm_Raw": 81000,
    "Chameleon_Array_ID": "28F80000000000C1",
    "BatV": 3.6, "TempC1": 24.5, "ADC_CH0V": 0.0
  },
  "time": "2026-05-21T12:00:00.000Z"
}
```

3. Check results:
```sql
SELECT swt_1, swt_2, swt_3, recorded_at FROM device_data WHERE deveui='A840410000000001';
SELECT array_id, calibration_status, r1_ohm_comp FROM chameleon_readings WHERE deveui='A840410000000001';
```

4. Clean up: `DELETE FROM devices/device_data/chameleon_readings WHERE deveui='A840410000000001'`

### Check calibration state

```sql
-- What's calibrated on the edge
SELECT array_id, sensor_id, source, fetched_at FROM chameleon_calibrations ORDER BY fetched_at DESC;

-- What still runs on the default curve or has no value
SELECT DISTINCT array_id, calibration_status FROM chameleon_readings WHERE calibration_status IN ('default','pending');

-- Recent miss cache
SELECT array_id, last_tried, reason FROM chameleon_calibration_misses;
```

### Check server-side values

```sql
-- On osi-server Postgres
SELECT d.device_eui, cr.array_id, cr.swt_1, cr.swt_2, cr.swt_3, cr.calibration_status, cr.recorded_at
FROM chameleon_readings cr JOIN devices d ON d.id = cr.device_id
WHERE d.gateway_device_eui = '0016C001F1000001'
ORDER BY cr.recorded_at DESC LIMIT 10;
```

### Verify kPa formula manually

```js
const r_kohm = r_ohm_comp / 1000;
const kpa = a * Math.log(r_kohm) + b * r_kohm + c;
```

---

## 11. Live Devices (demo gateway, example values)

| Device | EUI | Array ID | Sensor ID | Status |
|---|---|---|---|---|
| Chameleon 1 | `A840410000000002` | `28DE0000000000E2` | DEE2 | calibrated |
| Chameleon 2 | `A840410000000003` | `28F80000000000C1` | F8C1 | calibrated |

Both devices uplink every ~5 minutes. kPa values appear in the GUI under the device's Chameleon section. Both are synced to osi-server and visible in the server's `chameleon_readings` table.

---

## 12. References

- Hardware protocol & I²C command set: [docs/hardware/chameleon-reference.md](hardware/chameleon-reference.md)
- Firmware repo: `Project-OSI/LoRa_STM32`, branch `feature/chameleon-i2c-reader`
- Edge helper module: `conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-chameleon-helper/index.js`
- Persistence test: `scripts/verify-lsn50-chameleon-persistence.js`
- Calibration seed script: `scripts/refresh-chameleon-calibrations.js`
- osi-server: `ViaFarmClient.java`, `ChameleonCalibrationsController.java`, `ChameleonRecomputeService.java`
