import { describe, expect, it } from 'vitest';

import type { Device, WatermarkChannelLatest, WatermarkLatest } from '../../types/farming';
import { SENSOR_FRESHNESS_WINDOW_MS, isSensorObservationFresh, probeDepthCm, summarizeZoneSoil, zoneHasFlowMeter } from '../zoneSoil';

const NOW = Date.parse('2026-07-08T12:00:00.000Z');
const FRESH = new Date(NOW - 30 * 60 * 1000).toISOString();
const STALE = new Date(NOW - SENSOR_FRESHNESS_WINDOW_MS - 60 * 1000).toISOString();

function device(overrides: Partial<Device>): Device {
  return {
    deveui: 'A84041A75D5E0001',
    name: 'Sensor',
    type_id: 'KIWI_SENSOR',
    latest_data: {},
    ...overrides,
  } as Device;
}

function watermarkChannel(
  overrides: Partial<WatermarkChannelLatest> & { status: WatermarkChannelLatest['status'] },
): WatermarkChannelLatest {
  return {
    status: overrides.status,
    kpa: overrides.kpa ?? null,
    kpa_upper_bound: overrides.kpa_upper_bound ?? null,
    r_solved: overrides.r_solved ?? null,
    r_upper_bound: overrides.r_upper_bound ?? null,
    offset_mv: overrides.offset_mv ?? null,
  };
}

function watermarkLatest(
  channel1: Partial<WatermarkChannelLatest> & { status: WatermarkChannelLatest['status'] },
  channel2: Partial<WatermarkChannelLatest> & { status: WatermarkChannelLatest['status'] },
): WatermarkLatest {
  return {
    recorded_at: FRESH,
    supply_mv: null,
    soil_temp_c: null,
    soil_temp_source: null,
    die_temp_c: null,
    channels: [watermarkChannel(channel1), watermarkChannel(channel2)],
  };
}

describe('summarizeZoneSoil', () => {
  it('reports no sensor for a zone that has none configured', () => {
    const status = summarizeZoneSoil([], NOW);
    expect(status.hasSensor).toBe(false);
    expect(status.quantity).toBeNull();
    expect(status.value).toBeNull();
  });

  it('does not count a valve or a rain gauge as a soil sensor', () => {
    const zone = [
      device({ type_id: 'STREGA_VALVE' }),
      device({ type_id: 'AQUASCOPE_LORAIN' }),
      device({ type_id: 'SENSECAP_S2120' }),
    ];
    expect(summarizeZoneSoil(zone, NOW).hasSensor).toBe(false);
  });

  it('does not count an LSN50 whose Chameleon array is switched off', () => {
    const zone = [device({ type_id: 'DRAGINO_LSN50', chameleon_enabled: 0, last_seen: FRESH })];
    expect(summarizeZoneSoil(zone, NOW).hasSensor).toBe(false);
  });

  it('counts an LSN50 with the Chameleon array enabled', () => {
    const zone = [device({
      type_id: 'DRAGINO_LSN50',
      chameleon_enabled: 1,
      last_seen: FRESH,
      latest_data: { swt_1: 42, swt_2: 48 },
    })];
    const status = summarizeZoneSoil(zone, NOW);
    expect(status.hasSensor).toBe(true);
    expect(status.quantity).toBe('tension');
    // The shallowest channel, not the 45 kPa mean of two different depths.
    expect(status.value).toBe(42);
    expect(status.channel).toBe('swt_1');
    expect(status.stale).toBe(false);
    expect(status.invalid).toBe(false);
    expect(status.observedAt).toBe(FRESH);
  });

  it('reads a legacy SWT alias as its canonical channel and keeps a measured zero', () => {
    const zone = [device({ last_seen: FRESH, latest_data: { swt_wm1: 0, swt_2: 20 } })];
    const status = summarizeZoneSoil(zone, NOW);
    expect(status.value).toBe(0);
    expect(status.channel).toBe('swt_1');
    expect(status.invalid).toBe(false);
  });

  it('marks a configured sensor stale once its uplink is older than the window', () => {
    const zone = [device({ last_seen: STALE, latest_data: { swt_1: 60 } })];
    const status = summarizeZoneSoil(zone, NOW);
    expect(status.hasSensor).toBe(true);
    expect(status.stale).toBe(true);
    // The last valid value survives so the card can still show it with its timestamp.
    expect(status.value).toBe(60);
    expect(status.observedAt).toBe(STALE);
  });

  it('treats a sensor that has never reported as stale with no value', () => {
    const zone = [device({ last_seen: null, latest_data: {} })];
    const status = summarizeZoneSoil(zone, NOW);
    expect(status.hasSensor).toBe(true);
    expect(status.stale).toBe(true);
    expect(status.invalid).toBe(false);
    expect(status.value).toBeNull();
    expect(status.observedAt).toBeNull();
  });

  it('flags an out-of-range tension as invalid rather than plotting it', () => {
    const zone = [device({ last_seen: FRESH, latest_data: { swt_1: 1_000_001 } })];
    const status = summarizeZoneSoil(zone, NOW);
    expect(status.invalid).toBe(true);
    expect(status.value).toBeNull();
    expect(status.observedAt).toBe(FRESH);
  });

  it('flags a non-finite tension as invalid', () => {
    const zone = [device({ last_seen: FRESH, latest_data: { swt_1: Number.NaN } })];
    expect(summarizeZoneSoil(zone, NOW).invalid).toBe(true);
  });

  it('reports SDI-12 probes as volumetric water content', () => {
    const zone = [device({
      type_id: 'DRAGINO_SDI12',
      last_seen: FRESH,
      latest_data: { vwc_1: 28, vwc_2: 32 },
    })];
    const status = summarizeZoneSoil(zone, NOW);
    expect(status.quantity).toBe('volumetric');
    expect(status.value).toBe(30);
  });

  it('prefers tension when a zone carries both kinds', () => {
    const zone = [
      device({ type_id: 'DRAGINO_SDI12', last_seen: FRESH, latest_data: { vwc_1: 28 } }),
      device({ type_id: 'KIWI_SENSOR', last_seen: FRESH, latest_data: { swt_1: 55 } }),
    ];
    const status = summarizeZoneSoil(zone, NOW);
    expect(status.quantity).toBe('tension');
    expect(status.value).toBe(55);
  });

  it('timestamps the value from the device that supplied it', () => {
    const zone = [
      device({ deveui: 'A1', last_seen: STALE, latest_data: {} }),
      device({ deveui: 'A2', last_seen: FRESH, latest_data: { swt_1: 33 } }),
    ];
    expect(summarizeZoneSoil(zone, NOW).observedAt).toBe(FRESH);
  });
});

describe('zoneHasFlowMeter', () => {
  it('is false without an LSN50 flow-meter input', () => {
    expect(zoneHasFlowMeter([device({ type_id: 'STREGA_VALVE' })])).toBe(false);
    expect(zoneHasFlowMeter([device({ type_id: 'DRAGINO_LSN50', flow_meter_enabled: 0 })])).toBe(false);
  });

  it('is true once one device has the flow meter enabled', () => {
    expect(zoneHasFlowMeter([
      device({ type_id: 'STREGA_VALVE' }),
      device({ type_id: 'DRAGINO_LSN50', flow_meter_enabled: 1 }),
    ])).toBe(true);
  });
});

describe('summarizeZoneSoil channel selection', () => {
  it('reports the shallowest configured channel, not a cross-depth mean', () => {
    // 55.0 and 57.9 kPa at different burial depths became "56.5 kPa" on the
    // captured screen. A 20 cm and a 60 cm tensiometer answer different
    // questions and their mean answers neither.
    const zone = [device({
      type_id: 'DRAGINO_LSN50',
      chameleon_enabled: 1,
      last_seen: FRESH,
      chameleon_swt1_depth_cm: 60,
      chameleon_swt2_depth_cm: 20,
      latest_data: { swt_1: 55, swt_2: 57.9 },
    })];
    const status = summarizeZoneSoil(zone, NOW);
    expect(status.value).toBe(57.9);
    expect(status.channel).toBe('swt_2');
    expect(status.depthCm).toBe(20);
  });

  it('names the channel when no depth is configured', () => {
    const zone = [device({ last_seen: FRESH, latest_data: { swt_1: 42, swt_2: 48 } })];
    const status = summarizeZoneSoil(zone, NOW);
    expect(status.value).toBe(42);
    expect(status.channel).toBe('swt_1');
    expect(status.depthCm).toBeNull();
  });

  it('follows the channel the zone scheduler compares', () => {
    const zone = [device({
      last_seen: FRESH,
      soilMoistureProbeDepths: { swt_1: 20, swt_2: 60 },
      latest_data: { swt_1: 30, swt_2: 70 },
    })];
    const status = summarizeZoneSoil(zone, NOW, 'swt_2');
    expect(status.value).toBe(70);
    expect(status.channel).toBe('swt_2');
    expect(status.depthCm).toBe(60);
  });

  it('pools every channel when the scheduler triggers on the mean', () => {
    const zone = [device({ last_seen: FRESH, latest_data: { swt_1: 40, swt_2: 60 } })];
    const status = summarizeZoneSoil(zone, NOW, 'mean');
    expect(status.value).toBe(50);
    expect(status.channel).toBe('mean');
    expect(status.depthCm).toBeNull();
  });

  it('averages one channel across every sensor in the zone, as the scheduler does', () => {
    const zone = [
      device({ deveui: 'A1', last_seen: FRESH, latest_data: { swt_1: 40 } }),
      device({ deveui: 'A2', last_seen: FRESH, latest_data: { swt_1: 60 } }),
    ];
    const status = summarizeZoneSoil(zone, NOW, 'swt_1');
    expect(status.value).toBe(50);
  });

  it('skips a channel with no usable reading rather than reporting nothing', () => {
    const zone = [device({ last_seen: FRESH, latest_data: { swt_1: 1_000_001, swt_2: 40 } })];
    const status = summarizeZoneSoil(zone, NOW);
    expect(status.value).toBe(40);
    expect(status.channel).toBe('swt_2');
    expect(status.invalid).toBe(false);
  });

  it('falls back to the requested channel being absent', () => {
    const zone = [device({ last_seen: FRESH, latest_data: { swt_1: 35 } })];
    const status = summarizeZoneSoil(zone, NOW, 'swt_3');
    expect(status.value).toBe(35);
    expect(status.channel).toBe('swt_1');
  });
});

it('treats an SDI-12 Tensiomark as tension before and after its first sample', () => {
  const waiting = summarizeZoneSoil([device({
    type_id: 'DRAGINO_SDI12',
    sdi12_probe_profile: 'TENSIOMARK',
    last_seen: null,
    latest_data: {},
  })], NOW);
  expect(waiting).toMatchObject({ hasSensor: true, quantity: 'tension', value: null, stale: true });

  const reporting = summarizeZoneSoil([device({
    type_id: 'DRAGINO_SDI12',
    sdi12_probe_profile: 'TENSIOMARK',
    last_seen: FRESH,
    latest_data: { swt_1: 30.2, soil_temp_1: 21.5 },
  })], NOW);
  expect(reporting).toMatchObject({ quantity: 'tension', value: 30.2, channel: 'swt_1', stale: false });
});

it('keeps a non-Tensiomark SDI-12 probe volumetric', () => {
  const status = summarizeZoneSoil([device({
    type_id: 'DRAGINO_SDI12',
    sdi12_probe_profile: 'SENTEK_ENVIROSCAN',
    last_seen: FRESH,
    latest_data: { vwc_1: 28, vwc_2: 32 },
  })], NOW);
  expect(status).toMatchObject({ quantity: 'volumetric', value: 30 });
});

it('excludes stale contributors when a current reading exists', () => {
  const status = summarizeZoneSoil([
    device({ deveui: 'CURRENT', last_seen: FRESH, latest_data: { swt_1: 30 } }),
    device({ deveui: 'STALE', last_seen: STALE, latest_data: { swt_1: 90 } }),
  ], NOW, 'swt_1');
  expect(status).toMatchObject({ value: 30, observedAt: FRESH, stale: false });
});

it('retains stale values only when no current contributor exists', () => {
  const older = new Date(Date.parse(STALE) - 60_000).toISOString();
  const status = summarizeZoneSoil([
    device({ deveui: 'OLD-1', last_seen: STALE, latest_data: { swt_1: 60 } }),
    device({ deveui: 'OLD-2', last_seen: older, latest_data: { swt_1: 80 } }),
  ], NOW, 'swt_1');
  expect(status).toMatchObject({ value: 70, observedAt: STALE, stale: true });
});

it.each([
  new Date(NOW + 5 * 60_000 + 1).toISOString(),
  new Date(NOW + 365 * 24 * 60 * 60_000).toISOString(),
  'not-a-date',
  null,
])('excludes rejected timestamps from last-valid historical values: %s', (lastSeen) => {
  const status = summarizeZoneSoil([
    device({ deveui: 'OLD', last_seen: STALE, latest_data: { swt_1: 10 } }),
    device({ deveui: 'UNTRUSTED', last_seen: lastSeen, latest_data: { swt_1: 90 } }),
  ], NOW, 'swt_1');
  expect(status).toMatchObject({ value: 10, observedAt: STALE, stale: true, invalid: false });
  const rejectedOnly = summarizeZoneSoil([
    device({ last_seen: lastSeen, latest_data: { swt_1: 90 } }),
  ], NOW);
  expect(rejectedOnly).toMatchObject({ value: null, observedAt: null, stale: true, invalid: false });
});

it('does not establish a last-valid historical value with a non-finite clock', () => {
  expect(summarizeZoneSoil([
    device({ last_seen: STALE, latest_data: { swt_1: 10 } }),
  ], Number.NaN)).toMatchObject({ value: null, observedAt: null, stale: true, invalid: false });
});

it.each([{ swt_1: 1_000_000.1 }, { swt_1: 45, chameleon_timeout: 1 }])(
  'retains actual measurement faults even with an untrusted timestamp: %o', (latestData) => {
    expect(summarizeZoneSoil([device({
      type_id: 'DRAGINO_LSN50', chameleon_enabled: 1,
      last_seen: new Date(NOW + 24 * 60 * 60_000).toISOString(), latest_data: latestData,
    })], NOW)).toMatchObject({ value: null, observedAt: null, stale: true, invalid: true });
  },
);

describe('finite Chameleon fault values', () => {
  it.each(['chameleon_i2c_missing', 'chameleon_timeout'] as const)(
    'excludes %s readings beside a healthy current device', (flag) => {
      const status = summarizeZoneSoil([
        device({ deveui: 'FAULT', type_id: 'DRAGINO_LSN50', chameleon_enabled: 1,
          last_seen: FRESH, latest_data: { swt_1: 45, swt_2: 60, [flag]: 1 } }),
        device({ deveui: 'HEALTHY', last_seen: FRESH, latest_data: { swt_1: 80 } }),
      ], NOW, 'mean');
      expect(status).toMatchObject({ value: 80, observedAt: FRESH, stale: false, invalid: false });
    },
  );

  it('excludes an open channel from the mean without excluding its healthy sibling', () => {
    const status = summarizeZoneSoil([device({ type_id: 'DRAGINO_LSN50', chameleon_enabled: 1,
      last_seen: FRESH, latest_data: { swt_1: 30, swt_2: 0, chameleon_ch2_open: 1 },
    })], NOW, 'mean');
    expect(status).toMatchObject({ value: 30, stale: false, invalid: false });
  });

  it.each(['chameleon_i2c_missing', 'chameleon_timeout'] as const)(
    'marks %s invalid when no healthy value is available', (flag) => {
      const status = summarizeZoneSoil([device({ type_id: 'DRAGINO_LSN50', chameleon_enabled: 1,
        last_seen: FRESH, latest_data: { swt_1: 45, swt_2: 60, [flag]: 1 },
      })], NOW);
      expect(status).toMatchObject({ value: null, observedAt: FRESH, invalid: true });
    },
  );

  it('retains a healthy historical value while another device reports a current fault', () => {
    const status = summarizeZoneSoil([
      device({ deveui: 'FAULT', type_id: 'DRAGINO_LSN50', chameleon_enabled: 1,
        last_seen: FRESH, latest_data: { swt_1: 45, chameleon_timeout: 1 } }),
      device({ deveui: 'OLD', last_seen: STALE, latest_data: { swt_1: 30 } }),
    ], NOW);
    expect(status).toMatchObject({ value: 30, observedAt: STALE, stale: true, invalid: false });
  });
});

it('does not use a stale contributor to choose or label a current channel depth', () => {
  const status = summarizeZoneSoil([
    device({
      deveui: 'CURRENT',
      last_seen: FRESH,
      soilMoistureProbeDepths: { swt_1: 60, swt_2: 30 },
      latest_data: { swt_1: 60, swt_2: 30 },
    }),
    device({
      deveui: 'STALE',
      last_seen: STALE,
      soilMoistureProbeDepths: { swt_1: 10 },
      latest_data: { swt_1: 10 },
    }),
  ], NOW);
  expect(status).toMatchObject({ value: 30, channel: 'swt_2', depthCm: 30, stale: false });
});

it.each([
  { swt_1: null, chameleon_i2c_missing: 1 },
  { swt_1: null, chameleon_timeout: 1 },
  { swt_1: null, chameleon_ch1_open: 1 },
  { swt_2: null, chameleon_ch2_open: 1 },
  { swt_3: null, chameleon_ch3_open: 1 },
])('rejects a faulted LSN50 sample even when its SWT value is null: %o', (latestData) => {
  const status = summarizeZoneSoil([device({
    type_id: 'DRAGINO_LSN50',
    chameleon_enabled: 1,
    last_seen: FRESH,
    latest_data: latestData,
  })], NOW);
  expect(status).toMatchObject({ value: null, invalid: true });
});


describe('summarizeZoneSoil WATERMARK channels', () => {
  it('counts a WATERMARK LSN50 as a tension sensor and reports its one valid channel', () => {
    const zone = [device({
      type_id: 'DRAGINO_LSN50',
      chameleon_enabled: 0,
      last_seen: FRESH,
      latest_data: {
        swt_1: 30,
        swt_2: null,
        watermark: watermarkLatest({ status: 'ok', kpa: 30 }, { status: 'open', kpa: null }),
      },
    })];
    const status = summarizeZoneSoil(zone, NOW);
    expect(status.hasSensor).toBe(true);
    expect(status.quantity).toBe('tension');
    expect(status.value).toBe(30);
    // One valid channel: the invalid-reading flag stays false, matching the
    // Chameleon semantics pinned at line 306 (an open sibling channel does
    // not invalidate a healthy one).
    expect(status.invalid).toBe(false);
  });

  it('counts an unsettled WATERMARK value like any other: the flag is not a fault (#415)', () => {
    const zone = [device({
      type_id: 'DRAGINO_LSN50',
      chameleon_enabled: 0,
      last_seen: FRESH,
      latest_data: {
        swt_1: 26.8,
        swt_2: 54.7,
        watermark: watermarkLatest({ status: 'unsettled', kpa: 26.8 }, { status: 'ok', kpa: 54.7 }),
      },
    })];
    const status = summarizeZoneSoil(zone, NOW);
    // The default selection is channel 1, the flagged one.
    expect(status.value).toBe(26.8);
    expect(status.invalid).toBe(false);
  });

  it('flags every-channel-faulted WATERMARK as invalid, as an all-open Chameleon device is', () => {
    const zone = [device({
      type_id: 'DRAGINO_LSN50',
      chameleon_enabled: 0,
      last_seen: FRESH,
      latest_data: {
        watermark: watermarkLatest({ status: 'open', kpa: null }, { status: 'short', kpa: null }),
      },
    })];
    const status = summarizeZoneSoil(zone, NOW);
    expect(status.value).toBeNull();
    expect(status.invalid).toBe(true);
  });

  it('does not count an LSN50 with neither Chameleon enabled nor a WATERMARK reading', () => {
    const zone = [device({
      type_id: 'DRAGINO_LSN50',
      chameleon_enabled: 0,
      last_seen: FRESH,
      latest_data: {},
    })];
    expect(summarizeZoneSoil(zone, NOW).hasSensor).toBe(false);
  });

  it('ignores a stale Chameleon fault flag once the latest observation is a WATERMARK reading', () => {
    // After a Chameleon->WATERMARK board swap, the device row still carries
    // its last Chameleon fault flags (chameleon_i2c_missing here) alongside
    // the new watermark observation. Those stale flags must not fault a
    // healthy current WATERMARK channel.
    const zone = [device({
      type_id: 'DRAGINO_LSN50',
      chameleon_enabled: 1,
      last_seen: FRESH,
      latest_data: {
        swt_1: 30,
        swt_2: null,
        chameleon_i2c_missing: 1,
        watermark: watermarkLatest({ status: 'ok', kpa: 30 }, { status: 'open', kpa: null }),
      },
    })];
    const status = summarizeZoneSoil(zone, NOW);
    expect(status.value).toBe(30);
    expect(status.invalid).toBe(false);
  });
});

describe('channel depth after a Chameleon/WATERMARK board swap', () => {
  const watermarkNow = watermarkLatest({ status: 'ok', kpa: 100 }, { status: 'ok', kpa: 5 });

  it('picks the reading at the recorded shallow depth, not the one a stale Chameleon depth points at', () => {
    // The external review's reproduction: a WATERMARK board with only swt_1's
    // depth recorded, on a device row that still carries the Chameleon array's
    // swt_2 depth. Mixing the two made swt_2 "shallowest" and reported 5 kPa
    // instead of the 100 kPa at the one depth the operator recorded.
    const zone = [device({
      type_id: 'DRAGINO_LSN50',
      chameleon_enabled: 1,
      last_seen: FRESH,
      soil_moisture_probe_depths_json: { swt_1: 20 },
      chameleon_swt1_depth_cm: 60,
      chameleon_swt2_depth_cm: 10,
      latest_data: { swt_1: 100, swt_2: 5, watermark: watermarkNow },
    })];
    const status = summarizeZoneSoil(zone, NOW);
    expect(status.value).toBe(100);
    expect(status.channel).toBe('swt_1');
    expect(status.depthCm).toBe(20);
  });

  it('ignores stale Chameleon depths on a WATERMARK board with blank depths', () => {
    const board = device({
      type_id: 'DRAGINO_LSN50',
      chameleon_enabled: 0,
      last_seen: FRESH,
      soil_moisture_probe_depths_json: {},
      chameleon_swt1_depth_cm: 60,
      chameleon_swt2_depth_cm: 10,
      latest_data: { swt_1: 100, swt_2: 5, watermark: watermarkNow },
    });
    expect(probeDepthCm(board, 'swt_1')).toBeNull();
    expect(probeDepthCm(board, 'swt_2')).toBeNull();
    const status = summarizeZoneSoil([board], NOW);
    // No depth on either channel: channel order decides, and no depth is shown.
    expect(status.channel).toBe('swt_1');
    expect(status.value).toBe(100);
    expect(status.depthCm).toBeNull();
  });

  it('shows no depth once the WATERMARK depths are cleared', () => {
    const board = device({
      type_id: 'DRAGINO_LSN50',
      chameleon_enabled: 1,
      last_seen: FRESH,
      soil_moisture_probe_depths_json: null,
      soilMoistureProbeDepths: undefined,
      chameleon_swt1_depth_cm: 30,
      chameleon_swt2_depth_cm: 15,
      latest_data: { swt_1: 100, swt_2: 5, watermark: watermarkNow },
    });
    expect(probeDepthCm(board, 'swt_1')).toBeNull();
    expect(probeDepthCm(board, 'swt_2')).toBeNull();
    expect(summarizeZoneSoil([board], NOW).depthCm).toBeNull();
  });

  it('lets the Chameleon columns win over depths a WATERMARK board left behind', () => {
    // Swapped back to a Chameleon array: the generic map still says swt_1 is
    // the shallow one, but the array's own columns put swt_2 at 20 cm.
    const board = device({
      type_id: 'DRAGINO_LSN50',
      chameleon_enabled: 1,
      last_seen: FRESH,
      soil_moisture_probe_depths_json: { swt_1: 10, swt_2: 80 },
      chameleon_swt1_depth_cm: 60,
      chameleon_swt2_depth_cm: 20,
      latest_data: { swt_1: 5, swt_2: 100 },
    });
    expect(probeDepthCm(board, 'swt_1')).toBe(60);
    expect(probeDepthCm(board, 'swt_2')).toBe(20);
    const status = summarizeZoneSoil([board], NOW);
    expect(status.value).toBe(100);
    expect(status.channel).toBe('swt_2');
    expect(status.depthCm).toBe(20);
  });

  it('falls back to the generic map for a Chameleon channel without its own depth', () => {
    const board = device({
      type_id: 'DRAGINO_LSN50',
      chameleon_enabled: 1,
      soil_moisture_probe_depths_json: { swt_3: 45 },
      chameleon_swt3_depth_cm: null,
      latest_data: { swt_3: 30 },
    });
    expect(probeDepthCm(board, 'swt_3')).toBe(45);
  });

  it('keeps the generic-first order for every other device', () => {
    const kiwi = device({
      type_id: 'KIWI_SENSOR',
      soilMoistureProbeDepths: { swt_wm1: 25 },
      chameleon_swt1_depth_cm: 70,
    });
    expect(probeDepthCm(kiwi, 'swt_1')).toBe(25);
    const kiwiNoMap = device({ type_id: 'KIWI_SENSOR', chameleon_swt1_depth_cm: 70 });
    expect(probeDepthCm(kiwiNoMap, 'swt_1')).toBe(70);
  });
});

it('accepts the three-hour age and five-minute skew boundaries only', () => {
  const oldestCurrent = new Date(NOW - SENSOR_FRESHNESS_WINDOW_MS).toISOString();
  const oneMsTooOld = new Date(NOW - SENSOR_FRESHNESS_WINDOW_MS - 1).toISOString();
  const furthestCurrent = new Date(NOW + 5 * 60_000).toISOString();
  const oneMsTooFarAhead = new Date(NOW + 5 * 60_000 + 1).toISOString();
  const farFuture = new Date(NOW + 24 * 60 * 60_000).toISOString();
  expect(isSensorObservationFresh(FRESH, NOW)).toBe(true);
  expect(isSensorObservationFresh(oldestCurrent, NOW)).toBe(true);
  expect(isSensorObservationFresh(oneMsTooOld, NOW)).toBe(false);
  expect(isSensorObservationFresh(furthestCurrent, NOW)).toBe(true);
  expect(isSensorObservationFresh(oneMsTooFarAhead, NOW)).toBe(false);
  expect(isSensorObservationFresh(farFuture, NOW)).toBe(false);
  expect(isSensorObservationFresh(null, NOW)).toBe(false);
  expect(isSensorObservationFresh('not-a-date', NOW)).toBe(false);
  expect(isSensorObservationFresh(FRESH, Number.NaN)).toBe(false);
  expect(isSensorObservationFresh(FRESH, Number.POSITIVE_INFINITY)).toBe(false);
});

describe('canonical soil tension across sources', () => {
  it.each(['wet_offset_clipped', 'unsettled', 'saturated', 'open'] as const)('uses finite canonical SWT without gating on diagnostic status %s', status => {
    const result = summarizeZoneSoil([device({type_id: 'DRAGINO_LSN50', chameleon_enabled: 0, last_seen: FRESH, latest_data: { swt_1: 30, watermark: watermarkLatest({ status, kpa: 30 }, { status: 'ok', kpa: null }) }})], NOW);
    expect(result.value).toBe(30);
    expect(result.invalid).toBe(false);
  });
  it.each([0, 500, 1_000_000])('gives KIWI and Tensiomark the same domain and weight at %s kPa', value => {
    const result = summarizeZoneSoil([
      device({ type_id: 'KIWI_SENSOR', last_seen: FRESH, latest_data: { swt_1: value } }),
      device({ type_id: 'DRAGINO_SDI12', sdi12_probe_profile: 'TENSIOMARK', last_seen: FRESH, latest_data: { swt_1: value } }),
    ], NOW);
    expect(result.value).toBe(value);
    expect(result.invalid).toBe(false);
    expect(result.sensorCount).toBe(2);
  });
});

// Owner decision 2026-10-21: current probes win over a stale trigger probe, the
// stale trigger probe is reported on its own, and the figure names its depth or,
// when no depth is recorded, the probe it came from.
describe('summarizeZoneSoil stale trigger probe and probe naming', () => {
  it('lets a current probe win over a stale probe that alone carries the trigger channel', () => {
    const status = summarizeZoneSoil([
      device({ deveui: 'CURRENT', name: 'North probe', last_seen: FRESH, latest_data: { swt_1: 18 } }),
      device({ deveui: 'OLD', name: 'South probe', last_seen: STALE, latest_data: { swt_2: 70 } }),
    ], NOW, 'swt_2');
    expect(status.value).toBe(18);
    expect(status.channel).toBe('swt_1');
    expect(status.stale).toBe(false);
    expect(status.staleTrigger).toEqual({ channel: 'swt_2', observedAt: STALE });
  });

  it('reports no stale trigger probe when the trigger channel itself is current', () => {
    const status = summarizeZoneSoil([
      device({ deveui: 'CURRENT', last_seen: FRESH, latest_data: { swt_2: 30 } }),
      device({ deveui: 'OLD', last_seen: STALE, latest_data: { swt_2: 70 } }),
    ], NOW, 'swt_2');
    expect(status.channel).toBe('swt_2');
    expect(status.value).toBe(30);
    expect(status.staleTrigger).toBeNull();
  });

  it('reports no separate stale trigger probe when every probe is stale', () => {
    const status = summarizeZoneSoil([
      device({ deveui: 'OLD', last_seen: STALE, latest_data: { swt_1: 18, swt_2: 70 } }),
    ], NOW, 'swt_2');
    expect(status.stale).toBe(true);
    expect(status.channel).toBe('swt_2');
    expect(status.staleTrigger).toBeNull();
  });

  it('reports no stale trigger probe for a mean trigger or no schedule', () => {
    const zone = [
      device({ deveui: 'CURRENT', last_seen: FRESH, latest_data: { swt_1: 18 } }),
      device({ deveui: 'OLD', last_seen: STALE, latest_data: { swt_2: 70 } }),
    ];
    expect(summarizeZoneSoil(zone, NOW, 'mean').staleTrigger).toBeNull();
    expect(summarizeZoneSoil(zone, NOW, null).staleTrigger).toBeNull();
  });

  // A current fault on the trigger channel outranks an older valid reading of it:
  // the card reports the fault, not the historical reading's age.
  it('reports a current trigger-channel fault instead of stale history for that channel', () => {
    const status = summarizeZoneSoil([
      device({ deveui: 'CURRENT', type_id: 'DRAGINO_LSN50', chameleon_enabled: 1, last_seen: FRESH,
        latest_data: { swt_1: 18, swt_2: 0, chameleon_ch2_open: 1 } }),
      device({ deveui: 'OLD', last_seen: STALE, latest_data: { swt_2: 70 } }),
    ], NOW, 'swt_2');
    expect(status.value).toBe(18);
    expect(status.channel).toBe('swt_1');
    expect(status.invalid).toBe(false);
    expect(status.staleTrigger).toBeNull();
    expect(status.invalidTrigger).toEqual({ channel: 'swt_2', observedAt: FRESH });
  });

  it('reports a current trigger-channel fault when no other probe ever carried that channel', () => {
    const status = summarizeZoneSoil([
      device({ deveui: 'CURRENT', last_seen: FRESH, latest_data: { swt_1: 18, swt_2: -5 } }),
    ], NOW, 'swt_2');
    expect(status.channel).toBe('swt_1');
    expect(status.invalidTrigger).toEqual({ channel: 'swt_2', observedAt: FRESH });
  });

  it('reports no trigger fault when the trigger channel also has a current usable reading', () => {
    const status = summarizeZoneSoil([
      device({ deveui: 'GOOD', last_seen: FRESH, latest_data: { swt_2: 30 } }),
      device({ deveui: 'BAD', last_seen: FRESH, latest_data: { swt_2: -5 } }),
    ], NOW, 'swt_2');
    expect(status.channel).toBe('swt_2');
    expect(status.invalidTrigger).toBeNull();
    expect(status.staleTrigger).toBeNull();
  });

  it('keeps reporting stale history when the trigger channel has no current fault', () => {
    const status = summarizeZoneSoil([
      device({ deveui: 'CURRENT', last_seen: FRESH, latest_data: { swt_1: 18 } }),
      device({ deveui: 'OLD', last_seen: STALE, latest_data: { swt_2: 70 } }),
    ], NOW, 'swt_2');
    expect(status.invalidTrigger).toBeNull();
    expect(status.staleTrigger).toEqual({ channel: 'swt_2', observedAt: STALE });
  });

  it('names the probes behind a single-channel figure, current contributors only', () => {
    const status = summarizeZoneSoil([
      device({ deveui: 'A', name: 'North probe', last_seen: FRESH, latest_data: { swt_1: 20 } }),
      device({ deveui: 'B', name: 'South probe', last_seen: FRESH, latest_data: { swt_1: 30 } }),
      device({ deveui: 'C', name: 'Old probe', last_seen: STALE, latest_data: { swt_1: 90 } }),
    ], NOW);
    expect(status.probeNames).toEqual(['North probe', 'South probe']);
  });

  it('names no probe for a pooled mean or a blank name', () => {
    expect(summarizeZoneSoil([
      device({ name: 'North probe', last_seen: FRESH, latest_data: { swt_1: 20, swt_2: 30 } }),
    ], NOW, 'mean').probeNames).toEqual([]);
    expect(summarizeZoneSoil([
      device({ name: '  ', last_seen: FRESH, latest_data: { swt_1: 20 } }),
    ], NOW).probeNames).toEqual([]);
  });
});

describe('summarizeZoneSoil WATERMARK provenance', () => {
  const watermark = (recordedAt: string, channel1: number | null, channel2: number | null) => ({
    recorded_at: recordedAt,
    supply_mv: null,
    soil_temp_c: null,
    soil_temp_source: null,
    die_temp_c: null,
    channels: [
      watermarkChannel({ status: 'ok', kpa: channel1 }),
      watermarkChannel({ status: 'ok', kpa: channel2 }),
    ] as WatermarkLatest['channels'],
  });

  it('marks a value that a Chameleon read with the default curve', () => {
    const estimated = device({ deveui: 'CHAMELEON', type_id: 'DRAGINO_LSN50', chameleon_enabled: 1,
      calibration_status: 'default', last_seen: FRESH, latest_data: { swt_1: 40, swt_2: 30 } });
    const kiwi = device({ deveui: 'KIWI', last_seen: FRESH, latest_data: { swt_1: 20 } });
    const marked = (devices: Device[], channel: 'swt_1' | 'swt_2' | 'mean') => summarizeZoneSoil(devices, NOW, channel).includesEstimate;
    expect(marked([estimated, kiwi], 'swt_1')).toBe(true);
    expect(marked([estimated, kiwi], 'mean')).toBe(true);
    expect(marked([kiwi], 'swt_1')).toBe(false);
    expect(marked([{ ...estimated, calibration_status: 'calibrated' }], 'swt_1')).toBe(false);
    // An older estimate beside a current reading does not count.
    expect(marked([{ ...estimated, last_seen: STALE }, kiwi], 'swt_1')).toBe(false);
    // After a change to the WATERMARK board the status is that of the old one.
    expect(marked([{ ...estimated, latest_data: { swt_1: 70, watermark: watermark(FRESH, 70, null) } }], 'swt_1')).toBe(false);
  });

  it('marks only the selected channel and selected mean contributors', () => {
    const zone = [
      device({ deveui: 'CHAMELEON', last_seen: FRESH, latest_data: { swt_1: 10, swt_2: 30 } }),
      device({ deveui: 'WATERMARK', type_id: 'DRAGINO_LSN50', chameleon_enabled: 0, last_seen: FRESH,
        latest_data: { swt_1: 70, swt_2: null, watermark: watermark(FRESH, 70, null) } }),
    ];

    expect(summarizeZoneSoil(zone, NOW, 'swt_1')).toMatchObject({
      hasSensor: true, quantity: 'tension', sensorCount: 2, value: 40, channel: 'swt_1',
      depthCm: null, observedAt: FRESH, stale: false, invalid: false, probeNames: ['Sensor'],
      staleTrigger: null, invalidTrigger: null, includesWatermark: true,
    });
    expect(summarizeZoneSoil(zone, NOW, 'swt_2')).toMatchObject({
      hasSensor: true, quantity: 'tension', sensorCount: 2, value: 30, channel: 'swt_2',
      depthCm: null, observedAt: FRESH, stale: false, invalid: false, probeNames: ['Sensor'],
      staleTrigger: null, invalidTrigger: null, includesWatermark: false,
    });
    expect(summarizeZoneSoil(zone, NOW, 'mean')).toMatchObject({
      hasSensor: true, quantity: 'tension', sensorCount: 2, value: 110 / 3, channel: 'mean',
      depthCm: null, observedAt: FRESH, stale: false, invalid: false, probeNames: [],
      staleTrigger: null, invalidTrigger: null, includesWatermark: true,
    });
  });

  it('does not mark WATERMARK provenance on a non-selected channel', () => {
    const status = summarizeZoneSoil([
      device({ deveui: 'CHAMELEON', last_seen: FRESH, latest_data: { swt_1: 20 } }),
      device({ deveui: 'WATERMARK', type_id: 'DRAGINO_LSN50', chameleon_enabled: 0, last_seen: FRESH,
        latest_data: { swt_1: null, swt_2: 70, watermark: watermark(FRESH, null, 70) } }),
    ], NOW, 'swt_1');
    expect(status).toMatchObject({
      hasSensor: true, quantity: 'tension', sensorCount: 2, value: 20, channel: 'swt_1',
      depthCm: null, observedAt: FRESH, stale: false, invalid: false, probeNames: ['Sensor'],
      staleTrigger: null, invalidTrigger: null, includesWatermark: false,
    });
  });

  it('uses the fresh bucket when deciding provenance and retains WATERMARK provenance for stale fallback', () => {
    const freshChameleonAndStaleWatermark = summarizeZoneSoil([
      device({ deveui: 'CURRENT', last_seen: FRESH, latest_data: { swt_1: 30 } }),
      device({ deveui: 'OLD-WATERMARK', type_id: 'DRAGINO_LSN50', last_seen: STALE,
        latest_data: { swt_1: 90, watermark: watermark(STALE, 90, null) } }),
    ], NOW, 'swt_1');
    expect(freshChameleonAndStaleWatermark).toMatchObject({
      value: 30, channel: 'swt_1', observedAt: FRESH, stale: false,
      invalid: false, includesWatermark: false,
    });

    const staleWatermarkOnly = summarizeZoneSoil([device({
      type_id: 'DRAGINO_LSN50', last_seen: STALE,
      latest_data: { swt_1: 90, watermark: watermark(STALE, 90, null) },
    })], NOW, 'swt_1');
    expect(staleWatermarkOnly).toMatchObject({
      hasSensor: true, quantity: 'tension', sensorCount: 1, value: 90, channel: 'swt_1',
      observedAt: STALE, stale: true, invalid: false, includesWatermark: true,
    });
  });

  it('marks provenance when a fresh WATERMARK reading outranks a stale Chameleon one', () => {
    const status = summarizeZoneSoil([
      device({ deveui: 'WATERMARK', type_id: 'DRAGINO_LSN50', chameleon_enabled: 0, last_seen: FRESH,
        latest_data: { swt_1: 90, watermark: watermark(FRESH, 90, null) } }),
      device({ deveui: 'OLD-CHAMELEON', last_seen: STALE, latest_data: { swt_1: 30 } }),
    ], NOW, 'swt_1');
    expect(status).toMatchObject({
      hasSensor: true, quantity: 'tension', sensorCount: 2, value: 90, channel: 'swt_1',
      depthCm: null, observedAt: FRESH, stale: false, invalid: false, probeNames: ['Sensor'],
      staleTrigger: null, invalidTrigger: null, includesWatermark: true,
    });
  });

  it('keeps stale WATERMARK provenance off a current fallback channel and preserves the trigger warning', () => {
    const status = summarizeZoneSoil([
      device({ deveui: 'CURRENT', last_seen: FRESH, latest_data: { swt_1: 30 } }),
      device({ deveui: 'OLD-WATERMARK', type_id: 'DRAGINO_LSN50', last_seen: STALE,
        latest_data: { swt_2: 90, watermark: watermark(STALE, null, 90) } }),
    ], NOW, 'swt_2');
    expect(status).toMatchObject({
      hasSensor: true, quantity: 'tension', sensorCount: 2, value: 30, channel: 'swt_1',
      depthCm: null, observedAt: FRESH, stale: false, invalid: false, probeNames: ['Sensor'],
      staleTrigger: { channel: 'swt_2', observedAt: STALE }, invalidTrigger: null, includesWatermark: false,
    });
  });

  it('follows the fallback contributors and preserves the invalid-trigger warning when the requested channel is invalid', () => {
    const watermarkFallback = summarizeZoneSoil([
      device({ deveui: 'CHAMELEON', last_seen: FRESH, latest_data: { swt_1: 30 } }),
      device({ deveui: 'WATERMARK', type_id: 'DRAGINO_LSN50', chameleon_enabled: 0, last_seen: FRESH,
        latest_data: { swt_1: 70, swt_2: 1_000_001, watermark: watermark(FRESH, 70, 1_000_001) } }),
    ], NOW, 'swt_2');
    expect(watermarkFallback).toMatchObject({
      hasSensor: true, quantity: 'tension', sensorCount: 2, value: 50, channel: 'swt_1',
      depthCm: null, observedAt: FRESH, stale: false, invalid: false, probeNames: ['Sensor'],
      staleTrigger: null, invalidTrigger: { channel: 'swt_2', observedAt: FRESH }, includesWatermark: true,
    });

    const chameleonFallback = summarizeZoneSoil([
      device({ deveui: 'CHAMELEON', last_seen: FRESH, latest_data: { swt_1: 30 } }),
      device({ deveui: 'WATERMARK', type_id: 'DRAGINO_LSN50', chameleon_enabled: 0, last_seen: FRESH,
        latest_data: { swt_1: null, swt_2: 1_000_001, watermark: watermark(FRESH, null, 1_000_001) } }),
    ], NOW, 'swt_2');
    expect(chameleonFallback).toMatchObject({
      hasSensor: true, quantity: 'tension', sensorCount: 2, value: 30, channel: 'swt_1',
      depthCm: null, observedAt: FRESH, stale: false, invalid: false, probeNames: ['Sensor'],
      staleTrigger: null, invalidTrigger: { channel: 'swt_2', observedAt: FRESH }, includesWatermark: false,
    });
  });

  it('keeps measured zero and range endpoints valid without inventing WATERMARK provenance', () => {
    expect(summarizeZoneSoil([device({ last_seen: FRESH, latest_data: { swt_1: 0 } })], NOW, 'swt_1'))
      .toMatchObject({ value: 0, channel: 'swt_1', stale: false, invalid: false, includesWatermark: false });
    expect(summarizeZoneSoil([device({ last_seen: FRESH, latest_data: { swt_1: 1_000_000 } })], NOW, 'swt_1'))
      .toMatchObject({ value: 1_000_000, channel: 'swt_1', stale: false, invalid: false, includesWatermark: false });
    expect(summarizeZoneSoil([device({ last_seen: FRESH, latest_data: { swt_1: 1_000_001 } })], NOW, 'swt_1'))
      .toMatchObject({ value: null, channel: null, stale: true, invalid: true, includesWatermark: false });
  });

  it('defaults provenance off for absent, invalid and volumetric summaries', () => {
    expect(summarizeZoneSoil([], NOW).includesWatermark).toBe(false);
    expect(summarizeZoneSoil([device({ type_id: 'DRAGINO_SDI12', last_seen: FRESH,
      latest_data: { vwc_1: 28 } })], NOW).includesWatermark).toBe(false);
    expect(summarizeZoneSoil([device({ type_id: 'DRAGINO_LSN50', last_seen: FRESH,
      latest_data: { swt_1: null, watermark: watermark(FRESH, 70, null) } })], NOW)).toMatchObject({
      value: null, channel: null, invalid: false, includesWatermark: false,
    });
    const faultedWithPeer = summarizeZoneSoil([
      device({ deveui: 'FAULTED-WATERMARK', type_id: 'DRAGINO_LSN50', last_seen: FRESH, latest_data: {
        swt_1: null, watermark: watermarkLatest(watermarkChannel({ status: 'open' }), watermarkChannel({ status: 'ok' })),
      } }),
      device({ deveui: 'CHAMELEON', last_seen: FRESH, latest_data: { swt_1: 30 } }),
    ], NOW, 'swt_1');
    expect(faultedWithPeer).toMatchObject({
      value: 30, channel: 'swt_1', stale: false, invalid: false, includesWatermark: false,
    });
  });

  it('does not mark provenance for non-finite or out-of-range WATERMARK samples, with a peer and without one', () => {
    const nonFiniteWithPeer = summarizeZoneSoil([
      device({ deveui: 'WATERMARK-NAN', type_id: 'DRAGINO_LSN50', chameleon_enabled: 0, last_seen: FRESH,
        latest_data: { swt_1: Number.NaN, watermark: watermark(FRESH, Number.NaN, null) } }),
      device({ deveui: 'CHAMELEON', last_seen: FRESH, latest_data: { swt_1: 30 } }),
    ], NOW, 'swt_1');
    expect(nonFiniteWithPeer).toMatchObject({
      value: 30, channel: 'swt_1', observedAt: FRESH, stale: false, invalid: false,
      invalidTrigger: null, includesWatermark: false,
    });
    expect(summarizeZoneSoil([device({ deveui: 'WATERMARK-NAN', type_id: 'DRAGINO_LSN50', chameleon_enabled: 0, last_seen: FRESH,
      latest_data: { swt_1: Number.NaN, watermark: watermark(FRESH, Number.NaN, null) } })], NOW, 'swt_1'))
      .toMatchObject({ value: null, channel: null, invalid: true, includesWatermark: false });

    const outOfRangeWithPeer = summarizeZoneSoil([
      device({ deveui: 'CHAMELEON', last_seen: FRESH, latest_data: { swt_1: 30 } }),
      device({ deveui: 'WATERMARK-HIGH', type_id: 'DRAGINO_LSN50', chameleon_enabled: 0, last_seen: FRESH,
        latest_data: { swt_1: 1_000_001, watermark: watermark(FRESH, 1_000_001, null) } }),
    ], NOW, 'swt_1');
    expect(outOfRangeWithPeer).toMatchObject({
      value: 30, channel: 'swt_1', observedAt: FRESH, stale: false, invalid: false,
      invalidTrigger: null, includesWatermark: false,
    });
    expect(summarizeZoneSoil([device({ deveui: 'WATERMARK-HIGH', type_id: 'DRAGINO_LSN50', chameleon_enabled: 0, last_seen: FRESH,
      latest_data: { swt_1: 1_000_001, watermark: watermark(FRESH, 1_000_001, null) } })], NOW, 'swt_1'))
      .toMatchObject({ value: null, channel: null, invalid: true, includesWatermark: false });
  });
});
