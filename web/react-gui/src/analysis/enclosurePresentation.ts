import { canonicalize } from '../channels/registry';
import { prettyUnit } from './channelLabels';
import type { AnalysisCatalogEntry, AnalysisSeries, DeviceSource } from './types';

// A STREGA valve measures the air inside its own housing. The gateway sends these
// readings on the ambient channel keys, so only the names shown here change.
const ENCLOSURE_QUANTITIES: Record<string, string> = {
  ambient_temperature: 'Temperature',
  relative_humidity: 'Relative humidity',
};

/** Names a valve's climate channels for its enclosure; keys, units and ids are untouched. */
export function presentEnclosureCatalog(
  entries: AnalysisCatalogEntry[],
  sources: DeviceSource[] | undefined,
  enclosureName: string,
): AnalysisCatalogEntry[] {
  const valves = new Set(sources?.filter((source) => source.typeId === 'STREGA_VALVE').map((source) => source.id));
  if (valves.size === 0) return entries;
  return entries.map((entry) => {
    const quantity = ENCLOSURE_QUANTITIES[canonicalize(entry.channelKey)];
    if (!quantity || !entry.deviceSourceId || !valves.has(entry.deviceSourceId)) return entry;
    const displayName = [entry.deviceName, `${enclosureName} · ${quantity}`].filter(Boolean).join(' - ');
    return { ...entry, enclosureName, displayName };
  });
}

/**
 * Title of a value axis that draws an enclosure reading, or null when none does.
 * An axis it shares with other readings gets a title that claims neither.
 */
export function enclosureAxisLabel(series: AnalysisSeries[], unit: string | null): string | null {
  const enclosureName = series.find((item) => item.enclosureName)?.enclosureName;
  if (!enclosureName) return null;
  const shownUnit = prettyUnit(unit);
  const keys = new Set(series.map((item) => canonicalize(item.resolved.channelKey)));
  const quantity = shownUnit === '°C'
    ? 'Temperature'
    : keys.size === 1 ? ENCLOSURE_QUANTITIES[[...keys][0]] : undefined;
  if (!quantity) return shownUnit;
  const title = shownUnit ? `${quantity} (${shownUnit})` : quantity;
  return series.every((item) => item.enclosureName) ? `${enclosureName} · ${title}` : title;
}
