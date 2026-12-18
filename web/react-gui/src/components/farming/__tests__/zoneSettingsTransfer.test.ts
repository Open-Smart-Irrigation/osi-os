import { describe, expect, it } from 'vitest';

import {
  extractTransferableZoneSettings,
  hasTransferableZoneSettings,
  transferSourceZones,
} from '../zoneSettingsTransfer';
import type { IrrigationZone } from '../../../types/farming';

function makeZone(id: number, overrides: Partial<IrrigationZone> = {}): IrrigationZone {
  return {
    id,
    name: `Zone ${id}`,
    device_count: 0,
    created_at: '2026-01-01T00:00:00Z',
    updated_at: '2026-01-01T00:00:00Z',
    schedule: null,
    ...overrides,
  };
}

describe('hasTransferableZoneSettings', () => {
  it('is false for a zone that only carries the fallback values and zone-unique data', () => {
    const blank = makeZone(1, {
      cropType: '  ',
      variety: '',
      soilType: null,
      calibrationKey: 'default',
      weatherSource: 'auto',
      timezone: 'UTC',
      phenologicalStage: null,
      areaM2: 120,
      notes: 'north gate',
      measuredFlowRateLpm: 5,
      measurementMethod: 'estimate',
      latitude: 46.5,
      longitude: 7.5,
    });
    expect(hasTransferableZoneSettings(blank)).toBe(false);
  });

  it('is false when the only weather provider is one the edge does not implement', () => {
    expect(hasTransferableZoneSettings(makeZone(1, { weatherSource: 'cloud_only_provider' }))).toBe(false);
  });

  it.each([
    ['crop', { cropType: 'tomato' }],
    ['variety', { variety: 'Roma' }],
    ['soil', { soilType: 'loam' }],
    ['irrigation method', { irrigationMethod: 'drip' }],
    ['efficiency of 0', { irrigationEfficiencyPct: 0 }],
    ['dendro calibration', { calibrationKey: 'olive' }],
    ['stage', { phenologicalStage: 'mid_season' }],
    ['legacy stage', { phenologicalStage: 'veraison' }],
    ['timezone', { timezone: 'Europe/Zurich' }],
    ['weather provider', { weatherSource: 'meteoswiss' }],
  ] as Array<[string, Partial<IrrigationZone>]>)('is true when the zone has a configured %s', (_label, overrides) => {
    expect(hasTransferableZoneSettings(makeZone(1, overrides))).toBe(true);
  });
});

describe('extractTransferableZoneSettings', () => {
  const source = makeZone(2, {
    cropType: 'tomato',
    variety: ' Roma ',
    soilType: 'silt_loam',
    irrigationMethod: 'drip',
    irrigationEfficiencyPct: 85,
    calibrationKey: 'apple',
    phenologicalStage: 'mid_season',
    stageStartedOn: '2026-05-01',
    timezone: 'Europe/Zurich',
    weatherSource: 'meteoswiss',
    latitude: 46.5,
    longitude: 7.25,
    areaM2: 900,
    notes: 'source notes',
    measuredFlowRateLpm: 12,
    measurementMethod: 'bucket_test',
  });

  it('copies the agronomic and environment defaults and never the zone-unique fields', () => {
    expect(extractTransferableZoneSettings(source)).toEqual({
      cropType: 'tomato',
      variety: 'Roma',
      soilType: 'silt_loam',
      irrigationMethod: 'drip',
      irrigationEfficiencyPct: '85',
      calibrationKey: 'apple',
      phenologicalStage: 'mid_season',
      stageStartedOn: '2026-05-01',
      timezone: 'Europe/Zurich',
      weatherSource: 'meteoswiss',
    });
  });

  it('adds both coordinates only on request', () => {
    expect(extractTransferableZoneSettings(source, { includeLocation: true })).toMatchObject({
      latitude: '46.5',
      longitude: '7.25',
    });
  });

  it('never copies half a coordinate pair', () => {
    const half = makeZone(3, { cropType: 'tomato', latitude: 46.5, longitude: null });
    const out = extractTransferableZoneSettings(half, { includeLocation: true });
    expect(out).not.toHaveProperty('latitude');
    expect(out).not.toHaveProperty('longitude');
  });

  it('normalises a legacy stage and carries its date as a pair', () => {
    expect(extractTransferableZoneSettings(makeZone(3, { phenologicalStage: 'Veraison', stageStartedOn: '2026-07-10' })))
      .toEqual({ phenologicalStage: 'mid_season', stageStartedOn: '2026-07-10' });
  });

  it('copies a valid stage with no stored date as an empty date, so the pair still moves together', () => {
    expect(extractTransferableZoneSettings(makeZone(3, { phenologicalStage: 'initial', stageStartedOn: null })))
      .toEqual({ phenologicalStage: 'initial', stageStartedOn: '' });
  });

  it('never copies a stage start date without a valid stage', () => {
    const out = extractTransferableZoneSettings(makeZone(3, { cropType: 'tomato', phenologicalStage: 'bogus', stageStartedOn: '2026-07-10' }));
    expect(out).not.toHaveProperty('phenologicalStage');
    expect(out).not.toHaveProperty('stageStartedOn');
  });

  it('copies only weather providers the edge implements, and not the auto fallback', () => {
    expect(extractTransferableZoneSettings(makeZone(3, { cropType: 'tomato', weatherSource: 'cloud_only_provider' }))).not.toHaveProperty('weatherSource');
    expect(extractTransferableZoneSettings(makeZone(3, { cropType: 'tomato', weatherSource: 'auto' }))).not.toHaveProperty('weatherSource');
    expect(extractTransferableZoneSettings(makeZone(3, { weatherSource: 'open_meteo' }))).toEqual({ weatherSource: 'open_meteo' });
    expect(extractTransferableZoneSettings(makeZone(3, { weatherSource: 'local' }))).toEqual({ weatherSource: 'local' });
  });
});

describe('transferSourceZones', () => {
  it('excludes the zone itself and unconfigured siblings', () => {
    const self = makeZone(1, { cropType: 'tomato' });
    const configured = makeZone(2, { soilType: 'loam' });
    const unconfigured = makeZone(3, { notes: 'only notes' });
    expect(transferSourceZones(self, [self, configured, unconfigured]).map((z) => z.id)).toEqual([2]);
  });
});
