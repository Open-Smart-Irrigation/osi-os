import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { createRequire } from 'node:module';
import { join } from 'node:path';
import test from 'node:test';

import i18next from 'i18next';

import { axisQuantityLabel } from '../src/analysis/channelLabels';
import { enclosureAxisLabel } from '../src/analysis/enclosurePresentation';
import { germanQuantityNamer, nameEntry } from '../src/analysis/quantityNames';
import { toTidyCsv } from '../src/analysis/csv';
import type { AnalysisCatalogEntry, AnalysisSeries } from '../src/analysis/types';
import manifest from '../src/channels/channels.json';

const localesRoot = join(import.meta.dirname, '..', 'public', 'locales');
const devices = (locale: string) => JSON.parse(readFileSync(join(localesRoot, locale, 'devices.json'), 'utf8'));
// The gateway's own channel list: the names it sends are the ones translated here.
// The 1.0 image has no Node files; bcm2709 keeps the 0.9 reference.
const gateway = createRequire(import.meta.url)('../../../conf/full_raspberrypi_bcm27xx_bcm2709/files/usr/share/node-red/osi-history-helper/analysis.js') as {
  CHANNELS: Array<{ key: string; label: string }>;
  DEVICE_HEALTH_CHANNELS: Array<{ key: string; label: string }>;
};

async function namerFor(language: string) {
  const i18n = i18next.createInstance();
  await i18n.init({
    lng: language,
    fallbackLng: 'en',
    ns: ['devices'],
    defaultNS: 'devices',
    interpolation: { escapeValue: false },
    resources: { en: { devices: devices('en') }, 'de-CH': { devices: devices('de-CH') }, fr: { devices: devices('fr') } },
  });
  return germanQuantityNamer(i18n.resolvedLanguage, (key, options) => String(i18n.t(key, options)));
}

const entry = (channelKey: string, deviceName: string | null, quantity: string, enclosureName?: string) => ({
  seriesId: 's1', channelKey, deviceName, unit: '°C', enclosureName,
  displayName: [deviceName, enclosureName ? `${enclosureName} · ${quantity}` : quantity].filter(Boolean).join(' - '),
});

test('every quantity name the gateway or the manifest can send has a German name', async () => {
  const namer = (await namerFor('de-CH'))!;
  const manifestByKey = new Map((manifest as Array<{ key: string; displayName?: string }>).map((c) => [c.key, c]));
  const untranslated: string[] = [];
  for (const channel of [...gateway.CHANNELS, ...gateway.DEVICE_HEALTH_CHANNELS]) {
    for (const english of new Set([channel.label, manifestByKey.get(channel.key)?.displayName ?? channel.label])) {
      const german = namer(channel.key, english);
      assert.ok(!german.includes('ß') && !german.includes('{{'), german);
      // Acronyms read the same in German.
      if (german === english && !/^(VWC|VIC) \d+$/.test(english)) untranslated.push(`${channel.key}: ${english}`);
    }
  }
  assert.deepEqual(untranslated, []);
});

test('the German name replaces only the quantity; device and custom names stay as typed', async () => {
  const namer = (await namerFor('de-CH'))!;
  const kiwi = entry('ambient_temperature', 'Ambient temperature', 'Ambient temperature');
  assert.deepEqual(nameEntry(kiwi, namer), { ...kiwi, displayName: 'Ambient temperature - Umgebungstemperatur' });
  assert.equal(nameEntry(entry('ext_temperature_c', 'Probe', 'Soil temperature'), namer).displayName, 'Probe - Bodentemperatur');
  assert.equal(nameEntry(entry('soil_temp_2', 'Probe', 'Soil temp 2'), namer).displayName, 'Probe - Bodentemperatur 2');
  assert.equal(nameEntry(entry('rain_mm_delta', 'Gauge', 'Rainfall this interval'), namer).displayName, 'Gauge - Niederschlag dieses Intervalls');
  assert.equal(nameEntry(entry('ambient_temperature', 'Valve 1', 'Temperature', 'Ventilgehäuse'), namer).displayName, 'Valve 1 - Ventilgehäuse · Temperatur');
  assert.equal(nameEntry(entry('light_lux', null, 'Light'), namer).displayName, 'Licht');
  for (const untouched of [
    entry('ambient_temperature', 'Kiwi', 'Greenhouse bench'),
    { ...entry('ambient_temperature', 'Kiwi', 'Light'), displayName: 'Ambient temperature' },
    entry('not_a_channel', 'Kiwi', 'Light'),
  ]) {
    assert.strictEqual(nameEntry(untouched, namer), untouched);
  }
});

test('axis titles are German with their units, and a shared housing axis stays neutral', async () => {
  const namer = (await namerFor('de-CH'))!;
  assert.equal(axisQuantityLabel('ambient_temperature', '°C', undefined, namer), 'Umgebungstemperatur (°C)');
  assert.equal(axisQuantityLabel('swt_1', 'pF', undefined, namer), 'Bodenspannung 1 (pF)');
  assert.equal(axisQuantityLabel('swt_3', 'kPa', undefined, namer), 'Bodenspannung (kPa)');
  assert.equal(axisQuantityLabel('rain_mm_delta', 'mm', 'raw', namer), 'Niederschlag dieses Intervalls (mm)');
  assert.equal(axisQuantityLabel('rain_mm_delta', 'mm', 'daily', namer), 'Niederschlagsmenge (mm)');
  const series = (channelKey: string, enclosureName?: string) => ({ resolved: { channelKey }, enclosureName }) as unknown as AnalysisSeries;
  assert.equal(enclosureAxisLabel([series('ambient_temperature', 'Ventilgehäuse')], '°C', namer), 'Ventilgehäuse · Temperatur (°C)');
  assert.equal(enclosureAxisLabel([series('ambient_temperature', 'Ventilgehäuse'), series('ext_temperature_c')], '°C', namer), 'Temperatur (°C)');
  assert.equal(enclosureAxisLabel([series('relative_humidity', 'Ventilgehäuse')], '%', namer), 'Ventilgehäuse · Relative Luftfeuchtigkeit (%)');
  assert.equal(enclosureAxisLabel([series('bat_pct'), series('relative_humidity', 'Ventilgehäuse')], '%', namer), '%');
});

test('other languages, including a plain German browser tag, get no namer and keep the gateway names', async () => {
  for (const language of ['en', 'fr', 'de', 'de-DE']) assert.equal(await namerFor(language), undefined, language);
  assert.equal(germanQuantityNamer(undefined, (key) => key), undefined);
  const kiwi = entry('ambient_temperature', 'Kiwi', 'Ambient temperature');
  assert.strictEqual(nameEntry(kiwi, undefined), kiwi);
  assert.equal(axisQuantityLabel('ambient_temperature', '°C'), 'Ambient temperature (°C)');
});

// The page cannot be rendered without the browser test tools, so this pins the one
// wiring fact that keeps the CSV unchanged: the export menu takes the untranslated catalogue.
test('the Data page hands the German names to the screen and not to the CSV export', () => {
  const page = readFileSync(join(import.meta.dirname, '..', 'src', 'pages', 'CrossZoneAnalysisPage.tsx'), 'utf8');
  assert.match(page, /channels=\{namedCatalog\}[\s\S]*channels=\{namedCatalog\}/);
  assert.match(page, /catalogById=\{catalogById\}/);
  assert.match(page, /const catalogById = useMemo\(\s*\(\) => new Map\(displayedCatalog\.map/);
});

test('flow volume does not claim a single reporting interval for summed buckets', async () => {
  const namer = (await namerFor('de-CH'))!;
  for (const period of ['raw', 'hourly', 'daily', 'weekly']) {
    assert.equal(axisQuantityLabel('flow_liters_delta', 'L', period, namer), 'Durchflussmenge (L)');
  }
});

test('daily agronomy quantities can arrive without a device prefix in the demo', async () => {
  const namer = (await namerFor('de-CH'))!;
  const daily = { sourceKind: 'zone_daily_agronomy', deviceName: 'Weather data' };
  for (const [channelKey, displayName, expected] of [
    ['et0_mm', 'Reference ET (ET0)', 'Referenz-ET₀'],
    ['etc_mm', 'Crop water demand (ETc)', 'Pflanzenwasserbedarf (ETc)'],
    ['etc_mm', 'My field', 'My field'],
  ]) {
    const named = nameEntry({ ...daily, channelKey, displayName }, namer);
    assert.equal(named.displayName, expected);
    assert.equal(named.deviceName, daily.deviceName);
  }
});

test('CSV uses the original catalogue label even when the chart is in German', async () => {
  const original = entry('ambient_temperature', 'Kiwi', 'Ambient temperature') as AnalysisCatalogEntry;
  const label = nameEntry(original, await namerFor('de-CH')).displayName;
  assert.equal(label, 'Kiwi - Umgebungstemperatur');
  const series = {
    seriesId: original.seriesId, label, unit: original.unit,
    resolved: { channelKey: original.channelKey, zoneId: 1, cardType: 'environment', sourceKey: 'kiwi' },
    points: [{ t: '2026-07-01T00:00:00Z', value: 0, count: 1 }],
  } as AnalysisSeries;
  const csv = toTidyCsv([series], new Map([[original.seriesId, original]]));
  assert.match(csv, /,Kiwi - Ambient temperature,environment,kiwi,ambient_temperature,,,°C,0,/);
});
