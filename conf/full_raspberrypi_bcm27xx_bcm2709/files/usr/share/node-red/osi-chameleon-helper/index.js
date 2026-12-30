'use strict';

const MAX_VALID_RESISTANCE_OHMS = 10000000;
const MIN_KPA = 0;
const MAX_KPA = 300;

// The curve of a Chameleon array without its own calibration: the median
// coefficients of the eleven VIA calibrations OSI has (seven in the seed
// database, four in docs/hardware/chameleon-reference.md). Between 10 and
// 60 kPa it is at most about 10 kPa off for any of them, near 100 kPa up to
// 43 kPa. Readings made with it carry the status 'default'.
const DEFAULT_CURVE = Object.freeze({ a: 9.91, b: 0.14, c: 7.13 });
const DEFAULT_CALIBRATION = Object.freeze({ swt1: DEFAULT_CURVE, swt2: DEFAULT_CURVE, swt3: DEFAULT_CURVE });

function toFiniteNumber(value) {
  if (value === null || value === undefined || value === '') return null;
  const number = Number(value);
  return Number.isFinite(number) ? number : null;
}

function toFlag(value) {
  if (value === true) return true;
  if (typeof value === 'string') return value.trim().toLowerCase() === 'true' || value.trim() === '1';
  return Number(value || 0) === 1;
}

function roundTo(value, decimals) {
  const factor = Math.pow(10, decimals);
  return Math.round(value * factor) / factor;
}

function clamp(value, min, max) {
  if (!Number.isFinite(value)) return null;
  return Math.min(Math.max(value, min), max);
}

function normalizeArrayId(arrayId) {
  if (typeof arrayId !== 'string') return null;
  const upper = arrayId.toUpperCase();
  return /^[0-9A-F]{16}$/.test(upper) ? upper : null;
}

function resistanceOhmsToKpa(ohms, coefficients) {
  const resistanceOhms = toFiniteNumber(ohms);
  if (!coefficients || resistanceOhms === null
      || resistanceOhms <= 0 || resistanceOhms >= MAX_VALID_RESISTANCE_OHMS) {
    return null;
  }
  const resistanceKOhms = resistanceOhms / 1000;
  const kpa = coefficients.a * Math.log(resistanceKOhms)
            + coefficients.b * resistanceKOhms
            + coefficients.c;
  if (!Number.isFinite(kpa)) return null;
  return roundTo(clamp(kpa, MIN_KPA, MAX_KPA), 2);
}

// Without a calibration a healthy reading gets the default curve. It needs a
// readable array id: only then can the real calibration replace the estimate.
function buildChameleonSwtMetrics(sample = {}, options = {}) {
  const { enabled = false } = options;
  const dataInvalid = toFlag(sample.i2cMissing) || toFlag(sample.timeout);
  const estimated = !options.calibration && enabled && !dataInvalid && normalizeArrayId(sample.arrayId) !== null
    && !toFlag(sample.tempFault) && !toFlag(sample.idFault) && !toFlag(sample.compPending);
  const calibration = options.calibration || (estimated ? DEFAULT_CALIBRATION : null);
  const usable = enabled && !dataInvalid && calibration !== null;
  return {
    enabled: Boolean(enabled),
    dataInvalid,
    calibrationStatus: estimated ? 'default' : calibration !== null ? 'calibrated' : 'pending',
    swt1Kpa: usable && !toFlag(sample.ch1Open)
      ? resistanceOhmsToKpa(sample.r1OhmComp, calibration.swt1) : null,
    swt2Kpa: usable && !toFlag(sample.ch2Open)
      ? resistanceOhmsToKpa(sample.r2OhmComp, calibration.swt2) : null,
    swt3Kpa: usable && !toFlag(sample.ch3Open)
      ? resistanceOhmsToKpa(sample.r3OhmComp, calibration.swt3) : null,
  };
}

// The stored calibration of an array, or null. db is a scoped reader or the
// osi-db-helper facade.
async function loadCalibration(db, arrayId) {
  const normalized = normalizeArrayId(arrayId);
  const row = normalized && await db.get(
    'SELECT sensor1_a, sensor1_b, sensor1_c, sensor2_a, sensor2_b, sensor2_c, sensor3_a, sensor3_b, sensor3_c FROM chameleon_calibrations WHERE array_id = ?',
    [normalized]
  );
  return row ? {
    swt1: { a: row.sensor1_a, b: row.sensor1_b, c: row.sensor1_c },
    swt2: { a: row.sensor2_a, b: row.sensor2_b, c: row.sensor2_c },
    swt3: { a: row.sensor3_a, b: row.sensor3_b, c: row.sensor3_c },
  } : null;
}

// "Apply Config": the soil tension of one uplink d and the status stored with it.
async function applyCalibration(db, d, enabled) {
  const calibration = await loadCalibration(db, d.chameleonArrayId);
  const swt = buildChameleonSwtMetrics({
    i2cMissing: d.chameleonI2cMissing,
    timeout: d.chameleonTimeout,
    tempFault: d.chameleonTempFault,
    idFault: d.chameleonIdFault,
    compPending: d.chameleonCompPending,
    arrayId: d.chameleonArrayId,
    ch1Open: d.chameleonCh1Open,
    ch2Open: d.chameleonCh2Open,
    ch3Open: d.chameleonCh3Open,
    r1OhmComp: d.chameleonR1OhmComp,
    r2OhmComp: d.chameleonR2OhmComp,
    r3OhmComp: d.chameleonR3OhmComp,
  }, { enabled, calibration });
  d.swt1Kpa = swt.swt1Kpa;
  d.swt2Kpa = swt.swt2Kpa;
  d.swt3Kpa = swt.swt3Kpa;
  d.calibrationStatus = swt.calibrationStatus;
}

// Arrays seen on this gateway without a stored calibration, except those the
// server did not know within the last day.
async function missingCalibrations(db) {
  const rows = await db.all(
    'SELECT DISTINCT upper(cr.array_id) AS array_id FROM chameleon_readings cr ' +
    'WHERE cr.array_id IS NOT NULL ' +
    'AND NOT EXISTS (SELECT 1 FROM chameleon_calibrations cc WHERE cc.array_id = upper(cr.array_id)) ' +
    'AND NOT EXISTS (SELECT 1 FROM chameleon_calibration_misses cm WHERE cm.array_id = upper(cr.array_id) ' +
    "AND datetime(cm.last_tried) > datetime('now', '-24 hours'))", []);
  return rows.map((row) => row.array_id);
}

// Arrays with a stored calibration that some of their readings do not have
// yet: it came with a new version, or the power failed before the recalculation.
async function waitingCalibrations(db) {
  const rows = await db.all(
    'SELECT DISTINCT cr.array_id FROM chameleon_readings cr ' +
    'JOIN chameleon_calibrations cc ON cc.array_id = cr.array_id ' +
    "WHERE cr.calibration_status IS NOT 'calibrated'", []);
  return rows.map((row) => row.array_id);
}

// Issue #356: the "Insert Chameleon Reading" and "calibration-local-backfill"
// bodies, moved here from those function nodes. db is the osi-db-helper
// facade the node opened; the node keeps logging, status and close.

function toNum(v) { return v === null || v === undefined || v === '' || !Number.isFinite(Number(v)) ? null : Number(v); }
function toInt(v) { const n = toNum(v); return n === null ? null : Math.trunc(n); }
function toStr(v) { return v === null || v === undefined || v === '' ? null : String(v); }

const READING_INSERT_SQL = 'INSERT INTO chameleon_readings (deveui,recorded_at,payload_version,status_flags,data_invalid,comp_pending,i2c_missing,timeout,temp_fault,id_fault,ch1_open,ch2_open,ch3_open,temp_c,r1_ohm_comp,r2_ohm_comp,r3_ohm_comp,r1_ohm_raw,r2_ohm_raw,r3_ohm_raw,array_id,adc_ch0v,adc_ch1v,adc_ch4v,bat_v,payload_b64,f_port,f_cnt,calibration_status) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) RETURNING id';
const LINK_INSERT_SQL = 'INSERT INTO chameleon_reading_links (chameleon_reading_id, device_data_id) VALUES (?, ?)';

// The chameleon_readings row for one formattedData message, as "Apply
// Config" leaves it. Pure: no database access.
function buildReadingRow(d) {
  const statusFlags = toInt(d.chameleonStatusFlags);
  const dataInvalid = toInt(d.chameleonDataInvalid) === 1 || toInt(d.chameleonI2cMissing) === 1 || toInt(d.chameleonTimeout) === 1;
  const dataInvalidFlag = dataInvalid ? 1 : 0;
  const tempInvalid = dataInvalid || toInt(d.chameleonTempFault) === 1;
  const tempC = tempInvalid ? null : toNum(d.chameleonTempC);
  const arrayId = dataInvalid ? null : (normalizeArrayId(d.chameleonArrayId) || null);
  const r1OhmComp = dataInvalid ? null : toInt(d.chameleonR1OhmComp);
  const r2OhmComp = dataInvalid ? null : toInt(d.chameleonR2OhmComp);
  const r3OhmComp = dataInvalid ? null : toInt(d.chameleonR3OhmComp);
  const r1OhmRaw = dataInvalid ? null : toInt(d.chameleonR1OhmRaw);
  const r2OhmRaw = dataInvalid ? null : toInt(d.chameleonR2OhmRaw);
  const r3OhmRaw = dataInvalid ? null : toInt(d.chameleonR3OhmRaw);
  const deveui = String(d.devEui || '').trim().toUpperCase();
  // "LSN50 Normalize + Write" sets d.deviceDataId from its own
  // INSERT ... RETURNING id for this uplink. That id is the only association this
  // diagnostic gets; without it the diagnostic stays unlinked and the scheduler
  // ignores the canonical row. Timestamps never link the two.
  const deviceDataId = Number.isSafeInteger(d.deviceDataId) && d.deviceDataId > 0 ? d.deviceDataId : null;
  return {
    deveui,
    statusFlags,
    deviceDataId,
    params: [
      deveui,
      toStr(d.timestamp),
      toInt(d.chameleonPayloadVersion),
      statusFlags,
      dataInvalidFlag,
      toInt(d.chameleonCompPending),
      toInt(d.chameleonI2cMissing),
      toInt(d.chameleonTimeout),
      toInt(d.chameleonTempFault),
      toInt(d.chameleonIdFault),
      toInt(d.chameleonCh1Open),
      toInt(d.chameleonCh2Open),
      toInt(d.chameleonCh3Open),
      tempC,
      r1OhmComp,
      r2OhmComp,
      r3OhmComp,
      r1OhmRaw,
      r2OhmRaw,
      r3OhmRaw,
      arrayId,
      toNum(d.adcV),
      toNum(d.adcCh1V),
      toNum(d.adcCh4V),
      toNum(d.batV),
      // rawPayloadB64 is ChirpStack data.data: base64 LoRaWAN FRMPayload for offline replay.
      toStr(d.rawPayloadB64),
      toInt(d.fPort),
      toInt(d.fCnt),
      toStr(d.calibrationStatus)
    ],
  };
}

// Writes the diagnostic of buildReadingRow and, when the row carries a
// device_data id, its link. Resolves { readingId, linkError }; readingId is
// null when the insert returned no id. Rejects when the transaction fails.
//
// The diagnostic and its link are one queued transaction on the shared
// connection: no other statement or rollback can fall between them, so the
// returned id is never reused for another reading before it is linked. If
// another node holds a manual transaction, the helper retries the whole
// transaction for a few seconds; only if that fails is nothing written, and
// the canonical row then stays unlinked and the scheduler ignores it.
async function insertReadingWithLink(db, row) {
  return db.transaction(async (t) => {
    const inserted = await t.get(READING_INSERT_SQL, row.params);
    const readingId = inserted && Number.isSafeInteger(Number(inserted.id)) ? Number(inserted.id) : null;
    if (readingId === null || row.deviceDataId === null) return { readingId, linkError: null };
    try {
      await t.run(LINK_INSERT_SQL, [readingId, row.deviceDataId]);
      return { readingId, linkError: null };
    } catch (linkError) {
      // A refused link keeps the diagnostic; the canonical row stays unlinked.
      return { readingId, linkError };
    }
  });
}

// Gives the device_data rows of each calibrated array id their soil tension
// from the diagnostics: rows that have none and rows made with the default
// curve. The diagnostics are then 'calibrated'. t is the caller's transaction.
async function recalculateSwt(t, arrayIds) {
  for (const rawArrayId of arrayIds) {
    const arrayId = normalizeArrayId(rawArrayId);
    if (!arrayId) continue;
    const cal = await loadCalibration(t, arrayId);
    if (!cal) continue;

    // A linked row takes values only from its own linked diagnostic.
    const linked = await t.all(
      'SELECT dd.id, cr.r1_ohm_comp, cr.r2_ohm_comp, cr.r3_ohm_comp ' +
      'FROM chameleon_reading_links l ' +
      'JOIN device_data dd ON dd.id = l.device_data_id ' +
      'JOIN chameleon_readings cr ON cr.id = l.chameleon_reading_id AND cr.deveui = dd.deveui ' +
      "WHERE cr.array_id = ? AND (cr.calibration_status = 'default' OR (dd.swt_1 IS NULL AND dd.swt_2 IS NULL AND dd.swt_3 IS NULL)) " +
      'ORDER BY dd.id',
      [arrayId]
    );
    // Rows stored before links existed keep the device and time fill for
    // history. They stay unlinked, so the scheduler never uses them. A
    // linked row or a linked diagnostic never takes part.
    const unlinked = await t.all(
      'SELECT dd.id, cr.r1_ohm_comp, cr.r2_ohm_comp, cr.r3_ohm_comp ' +
      'FROM device_data dd ' +
      'JOIN chameleon_readings cr ON cr.deveui = dd.deveui AND cr.recorded_at = dd.recorded_at ' +
      "WHERE cr.array_id = ? AND (cr.calibration_status = 'default' OR (dd.swt_1 IS NULL AND dd.swt_2 IS NULL AND dd.swt_3 IS NULL)) " +
      'AND NOT EXISTS (SELECT 1 FROM chameleon_reading_links l WHERE l.device_data_id = dd.id) ' +
      'AND NOT EXISTS (SELECT 1 FROM chameleon_reading_links l WHERE l.chameleon_reading_id = cr.id) ' +
      'ORDER BY dd.id, cr.id',
      [arrayId]
    );

    for (const row of linked.concat(unlinked)) {
      const k1 = resistanceOhmsToKpa(row.r1_ohm_comp, cal.swt1);
      const k2 = resistanceOhmsToKpa(row.r2_ohm_comp, cal.swt2);
      const k3 = resistanceOhmsToKpa(row.r3_ohm_comp, cal.swt3);
      // By row id: device_data has no unique device/time key.
      await t.run(
        'UPDATE device_data SET swt_1 = ?, swt_2 = ?, swt_3 = ? WHERE id = ?',
        [k1, k2, k3, row.id]
      );
    }
    await t.run(
      "UPDATE chameleon_readings SET calibration_status = 'calibrated' WHERE array_id = ? AND calibration_status IS NOT 'calibrated'",
      [arrayId]
    );
  }
}

// The same in a transaction of its own, so no other node's statement runs
// inside it and a failed BEGIN never rolls back another node's work. Rejects
// when it fails; nothing is then written. An empty list opens no transaction.
async function backfillLocalCalibration(db, arrayIds) {
  if (!arrayIds.length) return;
  await db.transaction((t) => recalculateSwt(t, arrayIds));
}

// Value normalizers for the codec object that "Decode LSN50" maps into
// msg._chameleonDecoded. They moved here, unchanged, from that node so the
// node stays within its size ratchet; the codec's "NULL" marker reads as null.
function asNumber(value) {
  if (value === null || value === undefined || value === '' || value === 'NULL') return null;
  const numeric = Number(value);
  return Number.isFinite(numeric) ? numeric : null;
}

function asInteger(value) {
  const numeric = asNumber(value);
  return numeric === null ? null : Math.trunc(numeric);
}

function asFlag(value) {
  if (value === true) return 1;
  if (value === false) return 0;
  if (value === 1 || value === '1') return 1;
  if (value === 0 || value === '0') return 0;
  return null;
}

function asString(value) {
  if (value === null || value === undefined || value === '' || value === 'NULL') return null;
  return String(value);
}

module.exports = {
  asNumber,
  asInteger,
  asFlag,
  asString,
  MAX_VALID_RESISTANCE_OHMS,
  normalizeArrayId,
  resistanceOhmsToKpa,
  buildChameleonSwtMetrics,
  applyCalibration,
  missingCalibrations,
  waitingCalibrations,
  toFiniteNumber,
  buildReadingRow,
  insertReadingWithLink,
  recalculateSwt,
  backfillLocalCalibration,
};
