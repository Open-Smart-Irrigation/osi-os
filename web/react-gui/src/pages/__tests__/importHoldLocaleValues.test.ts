// The import-hold keys exist in every edge locale. lg ships the English source
// text until a human Luganda pass (docs/i18n/pending-luganda-translations.md):
// a wrong translation of these instructions could restart watering unnoticed.
import { describe, expect, it } from 'vitest';
import deCH from '../../../public/locales/de-CH/settings.json';
import en from '../../../public/locales/en/settings.json';
import es from '../../../public/locales/es/settings.json';
import fr from '../../../public/locales/fr/settings.json';
import itLocale from '../../../public/locales/it/settings.json';
import lg from '../../../public/locales/lg/settings.json';
import pt from '../../../public/locales/pt/settings.json';

const TRANSLATED: Record<string, unknown> = { 'de-CH': deCH, es, fr, it: itLocale, pt };
// Reviewed values that are spelled the same in English.
const IDENTICAL: Record<string, readonly string[]> = {
  es: ['minutes'],
  fr: ['minutes'],
  it: ['minutes'],
  pt: ['minutes'],
};

function leaves(value: unknown, prefix = ''): Record<string, string> {
  if (typeof value === 'string') return { [prefix]: value };
  return Object.assign({}, ...Object.entries(value as Record<string, unknown>)
    .map(([key, child]) => leaves(child, prefix ? `${prefix}.${key}` : key)));
}
const block = (resource: unknown) => leaves((resource as { importHold: unknown }).importHold);
const placeholders = (value: string) => (value.match(/{{\w+}}/g) ?? []).sort();

describe('import hold locale values', () => {
  const english = block(en);

  it('has the same keys and interpolation in all seven locales', () => {
    for (const [name, resource] of Object.entries({ ...TRANSLATED, lg })) {
      const translated = block(resource);
      expect(Object.keys(translated).sort(), name).toEqual(Object.keys(english).sort());
      for (const [key, value] of Object.entries(translated)) {
        expect(value.trim(), `${name} ${key}`).not.toBe('');
        expect(placeholders(value), `${name} ${key}`).toEqual(placeholders(english[key]));
      }
    }
  });

  it('has the same settings.json key set in all seven locales', () => {
    for (const [name, resource] of Object.entries({ ...TRANSLATED, lg })) {
      expect(Object.keys(leaves(resource)).sort(), name).toEqual(Object.keys(leaves(en)).sort());
    }
  });

  it('is translated outside lg, except for reviewed identical values', () => {
    for (const [name, resource] of Object.entries(TRANSLATED)) {
      const translated = block(resource);
      const same = Object.keys(english).filter((key) => translated[key] === english[key]);
      expect(same.sort(), name).toEqual([...(IDENTICAL[name] ?? [])].sort());
    }
    expect(Object.values(block(deCH)).filter((value) => value.includes('ß'))).toEqual([]);
  });

  it('keeps the pending lg keys byte-identical to en', () => {
    expect(block(lg)).toEqual(english);
  });
});
