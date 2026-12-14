import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { register } from 'node:module';
import { join } from 'node:path';
import test from 'node:test';

import i18next from 'i18next';
import React from 'react';
import { renderToStaticMarkup } from 'react-dom/server';
import { I18nextProvider, initReactI18next } from 'react-i18next';
import { MemoryRouter } from 'react-router-dom';

import { CATALOGUE } from '../src/agronomy/cropKc';
import type { IrrigationZone } from '../src/types/farming';

// The card's import chain pulls in a stylesheet, which plain Node cannot load.
register(`data:text/javascript,export async function load(url, context, next) {
  return url.endsWith('.css') ? { format: 'module', source: '', shortCircuit: true } : next(url, context);
}`);
const { IrrigationZoneCard } = await import('../src/components/farming/IrrigationZoneCard');
const { ZoneConfigModal } = await import('../src/components/farming/ZoneConfigModal');

const localesRoot = join(import.meta.dirname, '..', 'public', 'locales');
const bundle = (locale: string, ns: string) => JSON.parse(readFileSync(join(localesRoot, locale, `${ns}.json`), 'utf8'));
const NAMESPACES = ['common', 'dashboard', 'devices', 'history'];

async function render(language: string, element: React.ReactElement): Promise<string> {
  const i18n = i18next.createInstance();
  await i18n.use(initReactI18next).init({
    lng: language,
    fallbackLng: 'en',
    ns: NAMESPACES,
    defaultNS: 'common',
    interpolation: { escapeValue: false },
    react: { useSuspense: false },
    resources: Object.fromEntries(['en', 'de-CH', 'fr'].map((locale) => [
      locale, Object.fromEntries(NAMESPACES.map((ns) => [ns, bundle(locale, ns)])),
    ])),
  });
  return renderToStaticMarkup(
    React.createElement(I18nextProvider, { i18n }, React.createElement(MemoryRouter, null, element)),
  );
}

const zone = (cropType: string, variety = '') => ({
  id: 1, name: 'North', cropType, variety, deviceCount: 0, device_count: 0,
}) as unknown as IrrigationZone;

const modal = (language: string, cropType: string, variety?: string) => render(language, React.createElement(ZoneConfigModal, {
  isOpen: true, zone: zone(cropType, variety), onClose: () => {}, onSaved: () => {},
}));

const card = (language: string, cropType: string, variety?: string) => render(language, React.createElement(IrrigationZoneCard, {
  zone: zone(cropType, variety), devices: [], unassignedDevices: [], onUpdate: () => {}, initiallyExpanded: true,
}));

test('de-CH names every catalogue crop once, by catalogue id, without ß', () => {
  const names: Record<string, string> = bundle('de-CH', 'devices').zoneConfig.cropName ?? {};
  assert.deepEqual(Object.keys(names).sort(), CATALOGUE.crops.map((crop) => crop.id).sort());
  for (const [id, name] of Object.entries(names)) assert.ok(name.trim() && !name.includes('ß'), id);
  assert.equal(new Set(Object.values(names)).size, CATALOGUE.crops.length, 'two crops share a German name');
});

test('the zone settings crop list is German in de-CH and keeps ids and the variety', async () => {
  const html = await modal('de-CH', 'potato', 'Sweet Potato');
  assert.match(html, /<option value="potato" selected="">Kartoffel<\/option>/);
  assert.match(html, /<option value="maize_sweet">\s*– Zuckermais<\/option>/);
  assert.match(html, /value="Sweet Potato"/);
  assert.doesNotMatch(html, />Potato</);
});

test('the zone settings crop list keeps the catalogue labels in English and French', async () => {
  for (const language of ['en', 'fr']) {
    const html = await modal(language, 'potato');
    assert.match(html, /<option value="potato" selected="">Potato<\/option>/);
    assert.match(html, /<option value="maize_sweet">\s*– Sweet corn<\/option>/);
  }
});

test('a stored crop outside the catalogue keeps its own text in de-CH', async () => {
  assert.match(await modal('de-CH', 'Potato field 2'), /<option value="Potato field 2" selected="">Potato field 2<\/option>/);
  assert.match(await card('de-CH', 'Potato field 2'), /Potato field 2/);
});

test('the zone card names the catalogue crop in German and leaves the variety alone', async () => {
  assert.match(await card('de-CH', 'potato', 'Sweet Potato'), /Kartoffel — Sweet Potato/);
  assert.match(await card('en', 'potato', 'Agria'), /Potato — Agria/);
  assert.match(await card('fr', 'potato', 'Agria'), /Potato — Agria/);
});

test('all locales cover crop and quantity names, with English fallbacks pending Luganda review', () => {
  const de = bundle('de-CH', 'devices');
  const en = bundle('en', 'devices');
  for (const locale of ['en', 'es', 'fr', 'it', 'lg', 'pt']) {
    const devices = bundle(locale, 'devices');
    assert.deepEqual(Object.keys(devices.zoneConfig.cropName).sort(), Object.keys(de.zoneConfig.cropName).sort(), locale);
    assert.deepEqual(Object.keys(devices.environment.channelName).sort(), Object.keys(de.environment.channelName).sort(), locale);
  }
  assert.deepEqual(bundle('lg', 'devices').zoneConfig.cropName, en.zoneConfig.cropName);
  assert.deepEqual(bundle('lg', 'devices').environment.channelName, en.environment.channelName);
});

test('Water sources show the local crop name and preserve custom crops', async () => {
  const { sourceText } = await import('../src/components/farming/environment/WaterTab');
  const i18n = i18next.createInstance();
  await i18n.init({ lng: 'de-CH', resources: { 'de-CH': { devices: bundle('de-CH', 'devices') } } });
  const t = i18n.getFixedT('de-CH', 'devices');
  const row = { demandSource: 'calculated' as const, cropType: 'potato', kc: 1.15, kcSource: 'fao56_crop', phenologicalStage: 'mid_season' };
  assert.match(sourceText(t, row) ?? '', /Kartoffel/);
  assert.match(sourceText(t, { ...row, kcSource: 'server', cropType: 'Plot A' }) ?? '', /Plot A/);
});

test('Agronomic crop coefficient uses the same German crop as the zone card', async () => {
  const { AgronomicTab } = await import('../src/components/farming/environment/AgronomicTab');
  const html = await render('de-CH', React.createElement(AgronomicTab, {
    cropType: 'potato', phenologicalStage: 'mid_season',
    agronomic: { preferredSource: 'auto', current: {
      thermodynamicSource: 'local', evapotranspirationSource: 'local', cropCoefficientSource: 'local',
      airTemperatureC: null, relativeHumidityPct: null, vpdKpa: null, dewPointC: null, heatIndexC: null,
      thi: null, referenceEt0MmDay: null, cropCoefficientKc: null, etcMmDay: null,
    } },
  }));
  assert.match(html, /Kartoffel/);
});
