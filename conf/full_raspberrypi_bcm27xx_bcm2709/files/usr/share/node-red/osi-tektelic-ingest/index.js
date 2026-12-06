'use strict';

function readCloverSoil(uplink, node, osiLib) {
  if (uplink?.fPort !== 10 || typeof uplink.data !== 'string' || !uplink.data) return {};
  const bytes = Buffer.from(uplink.data, 'base64');
  if (bytes.toString('base64') !== uplink.data) return {};

  try {
    const decoder = osiLib.require('clover-soil');
    if (!decoder.ok) {
      node.warn(`Clover soil decoder unavailable: ${decoder.error}`);
      return {};
    }
    const result = decoder.value.decodeSoilUplink({ fPort: uplink.fPort, bytes });
    if (result.ok) return result;
  } catch (error) {
    node.warn(`Clover soil decoder failed: ${error instanceof Error ? error.message : String(error)}`);
  }
  return {};
}

function numberOrNull(value) {
  if (value === undefined || value === null || value === '') return null;
  const number = Number(value);
  return Number.isFinite(number) ? number : null;
}

function buildInsert(msg, { node, osiLib, clampRecordedAt }) {
  const data = msg.formattedData;
  const rawUplink = typeof msg.payload === 'string' ? JSON.parse(msg.payload) : msg.payload;
  const keyLoad = osiLib.require('uplink-dedup');
  const uplinkKey = keyLoad.ok && typeof keyLoad.value.eventKey === 'function'
    ? keyLoad.value.eventKey('kiwi', rawUplink)
    : null;

  const devEui = String(data.devEui || '').toUpperCase().trim();
  if (!devEui) {
    node.error('devEui is empty after normalization', msg);
    return null;
  }
  const { recordedAt, clamped } = clampRecordedAt(data.timestamp, Date.now());
  if (clamped) {
    node.warn(`timestamp_clamped: implausible device timestamp '${data.timestamp}' for ${devEui} clamped to ${recordedAt}`);
  }
  const readings = data.readings;
  const swt_wm1 = numberOrNull(readings.swt_wm1);
  const swt_wm2 = numberOrNull(readings.swt_wm2);
  const ambient_temperature = numberOrNull(readings.ambient_temperature);
  const relative_humidity = numberOrNull(readings.relative_humidity);
  const lightLux = numberOrNull(readings.light_lux ?? readings.light_intensity);
  // A decoder fault still permits ambient data. Replay keeps the original observation.
  const soil = data.cloverRoute === true ? readCloverSoil(rawUplink, node, osiLib) : {};
  const gwc = Number.isFinite(soil.gwcMassRatio) ? soil.gwcMassRatio : null;
  const category = gwc === null && (soil.moistureCategory === 'Dry' || soil.moistureCategory === 'Wet')
    ? soil.moistureCategory
    : null;
  const soilTemp = Number.isFinite(soil.soilTemperatureC) ? soil.soilTemperatureC : null;

  // Resolve registration in the same statement that writes the observation.
  msg.topic = `
WITH candidate(deveui, confirmed_kiwi_route, wm1, wm2, light_lux, ambient_temperature,
               relative_humidity, recorded_at, uplink_key, soil_temp_1,
               clover_gwc_mass_ratio, clover_gwc_category) AS (
  VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
), guarded AS (
  SELECT candidate.*, EXISTS (
    SELECT 1 FROM devices AS d
    WHERE d.deveui = candidate.deveui
      AND d.type_id = 'TEKTELIC_CLOVER'
      AND d.deleted_at IS NULL
  ) AS active_clover
  FROM candidate
)
INSERT INTO device_data
(deveui, swt_wm1, swt_wm2, swt_1, swt_2, light_lux, ambient_temperature, relative_humidity,
 recorded_at, uplink_key, soil_temp_1, clover_gwc_mass_ratio, clover_gwc_category)
SELECT deveui,
  CASE WHEN confirmed_kiwi_route AND NOT active_clover THEN wm1 END,
  CASE WHEN confirmed_kiwi_route AND NOT active_clover THEN wm2 END,
  CASE WHEN confirmed_kiwi_route AND NOT active_clover THEN wm1 END,
  CASE WHEN confirmed_kiwi_route AND NOT active_clover THEN wm2 END,
  light_lux, ambient_temperature, relative_humidity, recorded_at, uplink_key,
  CASE WHEN active_clover THEN soil_temp_1 END,
  CASE WHEN active_clover THEN clover_gwc_mass_ratio END,
  CASE WHEN active_clover THEN clover_gwc_category END
FROM guarded WHERE 1
ON CONFLICT(deveui, uplink_key) WHERE uplink_key IS NOT NULL DO NOTHING;
`.trim();
  // The SQLite node's msg.topic mode binds one array entry per $N parameter.
  msg.payload = [
    devEui,
    data.confirmedKiwiRoute === true ? 1 : 0,
    swt_wm1,
    swt_wm2,
    lightLux,
    ambient_temperature,
    relative_humidity,
    recordedAt,
    uplinkKey || null,
    soilTemp,
    gwc,
    category,
  ];
  msg.insert_debug = {
    source: 'kiwi_insert_bound_device_data',
    deveui: devEui,
    recorded_at: recordedAt,
    swt_wm1,
    swt_wm2,
    light_lux: lightLux,
    ambient_temperature,
    relative_humidity
  };
  node.status({ fill: 'green', shape: 'dot', text: `SQL insert deveui=${devEui}` });
  return msg;
}

module.exports = { buildInsert };
