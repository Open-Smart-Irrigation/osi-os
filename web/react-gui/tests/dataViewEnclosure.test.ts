import assert from 'node:assert/strict';
import test from 'node:test';
import { toTidyCsv } from '../src/analysis/csv';
import { buildTimeSeriesOption } from '../src/analysis/echartsOptions';
import { enclosureAxisLabel, presentEnclosureCatalog } from '../src/analysis/enclosurePresentation';
import type { AnalysisCatalogEntry, AnalysisSeries, DeviceSource } from '../src/analysis/types';

function entry(seriesId: string, deviceSourceId: string, deviceName: string, channelKey: string, unit: string, label: string): AnalysisCatalogEntry {
  return {
    seriesId, hubEui: 'HUB-1', zoneId: 1, zoneName: 'North', cardType: 'environment', sourceKey: deviceSourceId,
    channelKey, displayName: `${deviceName} - ${label}`, unit, availability: 'available', deviceName, depthCm: null,
    sourceKind: 'device', deviceSourceId,
  };
}

function source(id: string, typeId: string): DeviceSource {
  return { id, hubEui: 'HUB-1', zoneId: 1, zoneName: 'North', name: id, typeId, channelIds: [], presentation: 'timeseries', destination: null, limitation: null };
}

const valveTemp = entry('vt', 'valve', 'Valve 1', 'ambient_temperature', '°C', 'Ambient temperature');
const valveHum = entry('vh', 'valve', 'Valve 1', 'relative_humidity', '%', 'Relative humidity');
const valveBattery = entry('vb', 'valve', 'Valve 1', 'bat_pct', '%', 'Battery percent');
const kiwiTemp = entry('kt', 'kiwi', 'Kiwi', 'ambient_temperature', '°C', 'Ambient temperature');
const entries = [valveTemp, valveHum, valveBattery, kiwiTemp];
const sources = [source('valve', 'STREGA_VALVE'), source('kiwi', 'KIWI_SENSOR')];

function series(item: AnalysisCatalogEntry): AnalysisSeries {
  return {
    seriesId: item.seriesId,
    resolved: { hubEui: item.hubEui, zoneId: item.zoneId, cardType: item.cardType, sourceKey: item.sourceKey, channelKey: item.channelKey },
    label: item.displayName, unit: item.unit, enclosureName: item.enclosureName,
    points: [{ t: '2026-12-01T00:00:00Z', value: 12, count: 1, quality: 'ok' }],
    truncated: false, cadence: 'hourly', timezone: null,
  };
}

test('a STREGA climate reading is named for the valve enclosure and nothing else changes', () => {
  const presented = presentEnclosureCatalog(entries, sources, 'Valve enclosure');
  assert.deepEqual(presented.map((item) => item.displayName), [
    'Valve 1 - Valve enclosure · Temperature',
    'Valve 1 - Valve enclosure · Relative humidity',
    'Valve 1 - Battery percent',
    'Kiwi - Ambient temperature',
  ]);
  for (const [index, item] of presented.entries()) {
    const { displayName: _shown, enclosureName: _name, ...identity } = item;
    const { displayName: _original, ...expected } = entries[index]!;
    assert.deepEqual(identity, expected);
  }
  assert.strictEqual(presented[3], kiwiTemp);
});

test('a catalog without sources, or without the channel source, keeps its names', () => {
  assert.strictEqual(presentEnclosureCatalog(entries, undefined, 'Valve enclosure'), entries);
  const detached = [{ ...valveTemp, deviceSourceId: null }];
  assert.deepEqual(presentEnclosureCatalog(detached, sources, 'Valve enclosure'), detached);
});

test('an axis is named for the enclosure, neutrally when mixed, and left alone without one', () => {
  const [temp, hum, battery, kiwi] = presentEnclosureCatalog(entries, sources, 'Valve enclosure').map(series);
  assert.equal(enclosureAxisLabel([temp!], '°C'), 'Valve enclosure · Temperature (°C)');
  assert.equal(enclosureAxisLabel([hum!], '%'), 'Valve enclosure · Relative humidity (%)');
  assert.equal(enclosureAxisLabel([kiwi!, temp!], '°C'), 'Temperature (°C)');
  assert.equal(enclosureAxisLabel([battery!, hum!], '%'), '%');
  assert.equal(enclosureAxisLabel([kiwi!], '°C'), null);
  assert.equal(enclosureAxisLabel([], '°C'), null);
});

test('the chart hands each axis its own series, so only a mixed axis turns neutral', () => {
  const [temp, , , kiwi] = presentEnclosureCatalog(entries, sources, 'Valve enclosure').map(series);
  const names = (items: AnalysisSeries[]) => {
    const option = buildTimeSeriesOption({
      panels: [{ unit: '°C', seriesIds: items.map((item) => item.seriesId) }],
      series: items, normalize: false, multiAxis: true, viewport: { width: 900, height: 600 },
      resolveAxisLabel: (_key, unit, axisSeries = []) => enclosureAxisLabel(axisSeries, unit) ?? 'Ambient temperature (°C)',
    }) as { yAxis: Array<{ name: string }> };
    return option.yAxis.map((axis) => axis.name);
  };
  assert.deepEqual(names([temp!]), ['Valve enclosure · Temperature (°C)']);
  assert.deepEqual(names([temp!, kiwi!]), ['Temperature (°C)']);
  assert.deepEqual(names([kiwi!]), ['Ambient temperature (°C)']);
});

test('the CSV names the enclosure series and keeps its keys and unit', () => {
  const presented = presentEnclosureCatalog(entries, sources, 'Valve enclosure');
  const csv = toTidyCsv([series(presented[0]!)], new Map(presented.map((item) => [item.seriesId, item])));
  assert.equal(csv.split('\n')[1], '2026-12-01T00:00:00Z,HUB-1,North,Valve 1 - Valve enclosure · Temperature,environment,valve,ambient_temperature,,,°C,12,');
});
