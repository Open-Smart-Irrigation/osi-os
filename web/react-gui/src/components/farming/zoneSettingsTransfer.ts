import { formCropValue, normalizeStage } from '../../agronomy/cropKc';
import type { IrrigationZone } from '../../types/farming';

/** The providers the edge implements (osi-weather-provider resolveProvider). */
export const WEATHER_SOURCES = ['auto', 'open_meteo', 'meteoswiss', 'local'];

/**
 * Form values a sibling zone can hand to the zone being configured. Every key
 * is optional: a key is present only when the source has a real, configured
 * value for it, so applying the result never blanks an existing field.
 *
 * Never transferred (zone-unique): name, area, notes, measured flow rate and
 * method, rain gauge, devices and schedules.
 */
export interface TransferableZoneSettings {
  cropType?: string;
  variety?: string;
  soilType?: string;
  irrigationMethod?: string;
  irrigationEfficiencyPct?: string;
  calibrationKey?: string;
  /** Moves together with stageStartedOn, never alone. */
  phenologicalStage?: string;
  stageStartedOn?: string;
  timezone?: string;
  weatherSource?: string;
  /** Present only when includeLocation is set and the source has both coordinates. */
  latitude?: string;
  longitude?: string;
}

function text(value: string | null | undefined): string | null {
  const trimmed = (value ?? '').trim();
  return trimmed === '' ? null : trimmed;
}

/**
 * The values to copy from `source`. The fallback values a zone shows when
 * nothing is configured ('default' dendro calibration, 'auto' weather
 * provider, 'UTC' timezone) do not count as configured, so they are neither
 * copied nor make a zone eligible as a source. A weather provider the edge
 * does not implement (cloud-only) is never copied.
 */
export function extractTransferableZoneSettings(
  source: IrrigationZone,
  options: { includeLocation?: boolean } = {},
): TransferableZoneSettings {
  const out: TransferableZoneSettings = {};

  const crop = text(source.cropType);
  if (crop) out.cropType = formCropValue(crop);
  const variety = text(source.variety);
  if (variety) out.variety = variety;
  const soil = text(source.soilType);
  if (soil) out.soilType = soil;
  const method = text(source.irrigationMethod);
  if (method) out.irrigationMethod = method;
  if (source.irrigationEfficiencyPct != null) out.irrigationEfficiencyPct = String(source.irrigationEfficiencyPct);

  const calibration = text(source.calibrationKey);
  if (calibration && calibration !== 'default') out.calibrationKey = calibration;

  // The stage and its start date are one fact: copied together or not at all.
  const stage = normalizeStage(source.phenologicalStage);
  if (stage) {
    out.phenologicalStage = stage;
    out.stageStartedOn = source.stageStartedOn ?? '';
  }

  const timezone = text(source.timezone);
  if (timezone && timezone !== 'UTC') out.timezone = timezone;

  const weather = text(source.weatherSource);
  if (weather && weather !== 'auto' && WEATHER_SOURCES.includes(weather)) out.weatherSource = weather;

  if (options.includeLocation && source.latitude != null && source.longitude != null) {
    out.latitude = String(source.latitude);
    out.longitude = String(source.longitude);
  }
  return out;
}

/** Whether `source` has anything worth copying (coordinates excluded: they are opt-in). */
export function hasTransferableZoneSettings(source: IrrigationZone): boolean {
  return Object.keys(extractTransferableZoneSettings(source)).length > 0;
}

/** Sibling zones the operator can copy from: not this zone, and configured. */
export function transferSourceZones(zone: IrrigationZone, siblings: readonly IrrigationZone[]): IrrigationZone[] {
  return siblings.filter((candidate) => candidate.id !== zone.id && hasTransferableZoneSettings(candidate));
}
