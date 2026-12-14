import { useMemo } from 'react';
import { useTranslation } from 'react-i18next';
import manifest from '../channels/channels.json';
import { canonicalize } from '../channels/registry';

type Translate = (key: string, options?: Record<string, unknown>) => string;

/** The German name of a catalogue quantity; the English name back for anything it does not know. */
export type QuantityNamer = (channelKey: string, english: string) => string;

// Channels that a German key elsewhere in devices.json already names. Every
// other channel has `environment.channelName.<channel>`.
const EXISTING_KEYS: Record<string, string> = {
  ambient_temperature: 'kiwiSensor.ambientTemperature',
  relative_humidity: 'kiwiSensor.relativeHumidity',
  light_lux: 'environment.metrics.light_lux',
  barometric_pressure_hpa: 'environment.metrics.pressure_hpa',
  uv_index: 'environment.metrics.uv_index',
  wind_direction_deg: 'environment.metrics.wind_direction_deg',
  rain_mm_today: 'environment.water.rainToday',
  dendro_stem_change_um: 'dendroCalibration.telemetryStemChange',
  et0_mm: 'environment.agronomic.et0',
  bat_pct: 'deviceCard.footer.battery',
};
const NUMBERED_KEYS: Record<string, string> = {
  swt: 'soilTension.channel',
  soil_temp: 'soilTension.soilTempSeries',
};

// The English names a channel arrives with: the manifest's, plus the ones that
// differ from it (a soil probe's temperature, a raw rain report, a valve housing).
const ENGLISH_NAMES = new Map<string, Set<string>>(
  (manifest as Array<{ key: string; label: string; displayName?: string }>)
    .map((c): [string, Set<string>] => [c.key, new Set([c.label, c.displayName ?? c.label])]),
);
const OTHER_NAMES: Record<string, { english: string; path: string }> = {
  ext_temperature_c: { english: 'Soil temperature', path: 'environment.soil.temperature' },
  rain_mm_delta: { english: 'Rainfall this interval', path: 'loRain.intervalRainfall' },
  ambient_temperature: { english: 'Temperature', path: 'environment.channelName.temperature' },
};

/**
 * A namer for a German screen, or undefined: every other language keeps the
 * gateway's names. `language` is the one whose texts are shown (resolvedLanguage).
 */
export function germanQuantityNamer(language: string | undefined, t: Translate): QuantityNamer | undefined {
  if (language !== 'de-CH') return undefined;
  return (channelKey, english) => {
    const key = canonicalize(channelKey);
    const other = OTHER_NAMES[key];
    if (other?.english === english) return t(other.path, { defaultValue: english });
    if (!ENGLISH_NAMES.get(key)?.has(english)) return english;
    const numbered = /^(.+)_(\d+)$/.exec(key);
    // swt_3 has its own name: the gateway calls it S3, not a third probe.
    const family = numbered && key !== 'swt_3' ? numbered[1] : null;
    const path = family
      ? NUMBERED_KEYS[family] ?? `environment.channelName.${family}_n`
      : EXISTING_KEYS[key] ?? `environment.channelName.${key}`;
    return t(path, { defaultValue: english, channel: numbered?.[2] });
  };
}

export function useQuantityNamer(): QuantityNamer | undefined {
  const { t, i18n } = useTranslation('devices');
  // Optional: some test doubles of useTranslation return only `t`.
  const language = i18n?.resolvedLanguage;
  return useMemo(() => germanQuantityNamer(language, t as unknown as Translate), [language, t]);
}

interface NamedEntry {
  channelKey: string;
  deviceName: string | null;
  sourceKind?: string;
  displayName: string;
  enclosureName?: string;
}

/**
 * Translates the quantity part of a catalogue name. The device, source and
 * enclosure names in front of it stay as they are, and so does a name that does
 * not have that shape.
 */
export function nameEntry<T extends NamedEntry>(entry: T, namer: QuantityNamer | undefined): T {
  if (!namer) return entry;
  let lead = '';
  let quantity = entry.displayName;
  if (entry.deviceName) {
    const prefix = `${entry.deviceName} - `;
    if (quantity.startsWith(prefix)) {
      lead = prefix;
      quantity = quantity.slice(prefix.length);
    } else if (entry.sourceKind !== 'zone_daily_agronomy') {
      // The demo sends bare daily agronomy quantities alongside a source name.
      return entry;
    }
  }
  const enclosure = entry.enclosureName ? `${entry.enclosureName} · ` : '';
  if (enclosure && quantity.startsWith(enclosure)) {
    lead += enclosure;
    quantity = quantity.slice(enclosure.length);
  }
  const named = namer(entry.channelKey, quantity);
  return named === quantity ? entry : { ...entry, displayName: lead + named };
}
