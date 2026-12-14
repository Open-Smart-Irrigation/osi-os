import React, { useState, useEffect, useId, useLayoutEffect, useRef } from 'react';
import { useTranslation } from 'react-i18next';
import type { TFunction } from 'i18next';
import type { IrrigationZone } from '../../types/farming';
import { irrigationZonesAPI, zoneRainSourceAPI } from '../../services/api';
import { initialRainGaugeChoice, type ZoneRainSource } from '../../utils/zoneRainSource';
import { useSessionFence } from '../../contexts/AuthSessionDataBoundary';
import { useModalFocus } from '../../hooks/useModalFocus';
import {
  getDeviceLocationErrorMessage,
  getDeviceLocationSupport,
  openNativeLocationSettings,
  requestDeviceLocation,
  type DeviceLocationCapture,
  type DeviceLocationSupport,
} from '../../services/deviceLocation';
import {
  CROP_OPTION_GROUPS,
  PREDICTION_CROPS,
  STAGES,
  cropById,
  formCropValue,
  normalizeStage,
  stageLengths,
  type StageId,
} from '../../agronomy/cropKc';
import { cropName, stageOptionLabel } from '../../agronomy/stageLabels';
import { HelpTip } from './shared/HelpTip';
import { DataExportSection } from './DataExportSection';
import { TimezoneInput } from './TimezoneInput';
import { ZoneRainGaugeField } from './ZoneRainGaugeField';
import { useDateFormat } from '../../utils/datetime';
import { WEATHER_SOURCES, extractTransferableZoneSettings, transferSourceZones } from './zoneSettingsTransfer';

/** Today in the browser's local time as YYYY-MM-DD (the stage start date pre-fill). */
export function localTodayIso(now: Date = new Date()): string {
  const pad = (n: number) => String(n).padStart(2, '0');
  return `${now.getFullYear()}-${pad(now.getMonth() + 1)}-${pad(now.getDate())}`;
}

/**
 * The zone's stored stage-started-on date, or '' when the zone's stored stage itself does not
 * resolve to a real stage (unset/legacy). Used both to seed/reset the form and as the baseline
 * for the "send only when changed" diff, so the two never disagree (F3).
 */
function storedStageStartedOn(zone: IrrigationZone): string {
  return normalizeStage(zone.phenologicalStage) ? (zone.stageStartedOn ?? '') : '';
}

const STAGE_STARTED_ON_HELP = "The date the current stage began (day 1). In the development and late-season stages Kc moves along the FAO-56 curve from this date; in the other stages it stays at the stage's value. The stage never advances by itself: after the typical length for this crop ({{days}} days) Kc stays at the stage's end value until you choose the next stage. After leaf fall or harvest choose Dormancy (Kc 0.25, bare soil); in spring choose Initial with the green-up date. Changes to crop, stage or start date apply to days calculated after the change. Leave empty to use the stage's table value.";

interface Props {
  isOpen: boolean;
  zone: IrrigationZone;
  onClose: () => void;
  onSaved: () => void;
  siblingZones?: IrrigationZone[];
}

type Translate = TFunction<'devices'>;
type SavedStage = 'config' | 'calibration' | 'location';

interface ResolvedStageSignatures {
  zoneId: number;
  configBaseline: string;
  calibrationBaseline: string;
  locationBaseline: string;
  config?: string;
  calibration?: string;
  location?: string;
}

/**
 * Option lists as `{ value, key, fallback }`: the value is what the API
 * stores, the key is what the seven bundles translate, and the fallback is the
 * English source text this file used to render directly.
 */
interface Option { value: string; key: string; fallback: string }

const SOIL_OPTIONS: Option[] = [
  { value: '', key: 'soil.select', fallback: '— Select soil type —' },
  { value: 'sandy', key: 'soil.sandy', fallback: 'Sandy' },
  { value: 'sandy_loam', key: 'soil.sandy_loam', fallback: 'Sandy loam' },
  { value: 'loam', key: 'soil.loam', fallback: 'Loam' },
  { value: 'clay_loam', key: 'soil.clay_loam', fallback: 'Clay loam' },
  { value: 'clay', key: 'soil.clay', fallback: 'Clay' },
  { value: 'silt_loam', key: 'soil.silt_loam', fallback: 'Silt loam' },
  { value: 'other', key: 'soil.other', fallback: 'Other' },
];

const IRRIGATION_METHODS: Option[] = [
  { value: '', key: 'method.select', fallback: '— Select method —' },
  { value: 'drip', key: 'method.drip', fallback: 'Drip / micro-drip' },
  { value: 'sprinkler', key: 'method.sprinkler', fallback: 'Sprinkler' },
  { value: 'furrow', key: 'method.furrow', fallback: 'Furrow' },
  { value: 'flood', key: 'method.flood', fallback: 'Flood / basin' },
  { value: 'subsurface', key: 'method.subsurface', fallback: 'Subsurface drip' },
  { value: 'other', key: 'method.other', fallback: 'Other' },
];

const CALIBRATION_KEYS: Option[] = [
  { value: 'default', key: 'calibration.default', fallback: 'Default (generic thresholds)' },
  { value: 'apple', key: 'calibration.apple', fallback: 'Apple' },
  { value: 'grapevine', key: 'calibration.grapevine', fallback: 'Grapevine' },
  { value: 'olive', key: 'calibration.olive', fallback: 'Olive' },
];

const MEASUREMENT_METHODS: Option[] = [
  { value: 'bucket_test', key: 'measurement.bucket_test', fallback: 'Bucket test' },
  { value: 'flow_meter', key: 'measurement.flow_meter', fallback: 'Flow meter' },
  { value: 'catch_cups', key: 'measurement.catch_cups', fallback: 'Catch cups' },
  { value: 'emitter_spec', key: 'measurement.emitter_spec', fallback: 'Emitter specification' },
  { value: 'estimate', key: 'measurement.estimate', fallback: 'Estimate' },
  { value: 'other', key: 'measurement.other', fallback: 'Other' },
];

const WEATHER_SOURCE_FALLBACK: Record<string, string> = {
  open_meteo: 'Open-Meteo',
  meteoswiss: 'MeteoSwiss',
  local: 'Local weather station only',
};

/** A variant sits under its default crop, indented and marked with an en dash. */
const VARIANT_PREFIX = '\u00A0\u00A0\u2013 ';

function optionLabel(t: Translate, option: Option): string {
  return t(`zoneConfig.${option.key}`, { defaultValue: option.fallback });
}

export const ZoneConfigModal: React.FC<Props> = ({ isOpen, zone, onClose, onSaved, siblingZones = [] }) => {
  const { t, i18n } = useTranslation('devices');
  const { t: tc } = useTranslation('common');
  // #378: the save is up to three writes in a row; stop it if the session
  // ends between them.
  const sessionFence = useSessionFence();
  // One id prefix per mounted modal, so a dashboard with several zone cards
  // open does not produce duplicate control ids.
  const dateFormat = useDateFormat();
  const fieldId = useId();
  const id = (name: string) => `zone-config-${name}-${fieldId}`;
  const [cropType, setCropType] = useState(formCropValue(zone.cropType));
  const [variety, setVariety] = useState(zone.variety ?? '');
  const [soilType, setSoilType] = useState(zone.soilType ?? '');
  const [irrigationMethod, setIrrigationMethod] = useState(zone.irrigationMethod ?? '');
  const [areaM2, setAreaM2] = useState(zone.areaM2 != null ? String(zone.areaM2) : '');
  const [irrigationEfficiencyPct, setIrrigationEfficiencyPct] = useState(
    zone.irrigationEfficiencyPct != null ? String(zone.irrigationEfficiencyPct) : ''
  );
  const [measuredFlowRateLpm, setMeasuredFlowRateLpm] = useState(
    zone.measuredFlowRateLpm != null ? String(zone.measuredFlowRateLpm) : ''
  );
  const [measurementMethod, setMeasurementMethod] = useState(zone.measurementMethod ?? '');
  const [copyFromId, setCopyFromId] = useState('');
  const [copyLocation, setCopyLocation] = useState(false);
  // Name of the zone whose settings were copied into this form session, or null.
  const [copiedFrom, setCopiedFrom] = useState<string | null>(null);
  const [notes, setNotes] = useState(zone.notes ?? '');
  const [timezone, setTimezone] = useState(zone.timezone ?? 'UTC');
  const [phenologicalStage, setPhenologicalStage] = useState<string>(normalizeStage(zone.phenologicalStage) ?? '');
  const [stageStartedOn, setStageStartedOn] = useState(storedStageStartedOn(zone));
  const [calibrationKey, setCalibrationKey] = useState(zone.calibrationKey ?? 'default');
  const [weatherSource, setWeatherSource] = useState(zone.weatherSource ?? 'auto');
  const [latitude, setLatitude] = useState(zone.latitude != null ? String(zone.latitude) : '');
  const [longitude, setLongitude] = useState(zone.longitude != null ? String(zone.longitude) : '');
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [partialSaveStages, setPartialSaveStages] = useState<SavedStage[]>([]);
  const configBaseline = JSON.stringify([
    formCropValue(zone.cropType), zone.variety ?? '', zone.soilType ?? '', zone.irrigationMethod ?? '',
    zone.areaM2 != null ? String(zone.areaM2) : '',
    zone.irrigationEfficiencyPct != null ? String(zone.irrigationEfficiencyPct) : '',
    zone.notes ?? '', zone.timezone ?? 'UTC', normalizeStage(zone.phenologicalStage) ?? '',
    storedStageStartedOn(zone), zone.calibrationKey ?? 'default', zone.weatherSource ?? 'auto',
  ]);
  const calibrationBaseline = JSON.stringify([
    zone.measuredFlowRateLpm != null ? String(zone.measuredFlowRateLpm) : '', zone.measurementMethod ?? '',
  ]);
  const locationBaseline = JSON.stringify([zone.latitude ?? null, zone.longitude ?? null]);
  const resolvedStageSignatures = useRef<ResolvedStageSignatures>({
    zoneId: zone.id, configBaseline, calibrationBaseline, locationBaseline,
  });
  const saveAttemptId = useRef(0);
  const modalLifecycle = useRef({ generation: 0, zoneId: zone.id, isOpen });
  const requestedIsOpen = useRef(isOpen);
  requestedIsOpen.current = isOpen;
  const [deviceLocationSupport, setDeviceLocationSupport] = useState<DeviceLocationSupport | null>(null);
  const [deviceLocationSupportLoading, setDeviceLocationSupportLoading] = useState(false);
  const [deviceLocationLoading, setDeviceLocationLoading] = useState(false);
  const [deviceLocationError, setDeviceLocationError] = useState<string | null>(null);
  const [deviceLocationMeta, setDeviceLocationMeta] = useState<DeviceLocationCapture | null>(null);
  const [rainSource, setRainSource] = useState<ZoneRainSource | null>(null);
  const [rainSourceFailed, setRainSourceFailed] = useState(false);
  const [rainGauge, setRainGauge] = useState('');

  // Focus starts on the dialog, not on a field, so a phone does not open a picker.
  const dialogRef = useRef<HTMLDivElement>(null);
  useModalFocus(dialogRef, isOpen, onClose, 'self');

  const transferSources = transferSourceZones(zone, siblingZones);
  // Fills the form only; nothing is sent until the existing Save.
  const copyZoneSettings = () => {
    const source = transferSources.find((candidate) => String(candidate.id) === copyFromId);
    if (!source) return;
    const copied = extractTransferableZoneSettings(source, { includeLocation: copyLocation });
    if (copied.cropType !== undefined) setCropType(copied.cropType);
    if (copied.variety !== undefined) setVariety(copied.variety);
    if (copied.soilType !== undefined) setSoilType(copied.soilType);
    if (copied.irrigationMethod !== undefined) setIrrigationMethod(copied.irrigationMethod);
    if (copied.irrigationEfficiencyPct !== undefined) setIrrigationEfficiencyPct(copied.irrigationEfficiencyPct);
    if (copied.calibrationKey !== undefined) setCalibrationKey(copied.calibrationKey);
    if (copied.phenologicalStage !== undefined) {
      setPhenologicalStage(copied.phenologicalStage);
      setStageStartedOn(copied.stageStartedOn ?? '');
    }
    if (copied.timezone !== undefined) setTimezone(copied.timezone);
    if (copied.weatherSource !== undefined) setWeatherSource(copied.weatherSource);
    if (copied.latitude !== undefined && copied.longitude !== undefined) {
      setLatitude(copied.latitude);
      setLongitude(copied.longitude);
      setDeviceLocationMeta(null);
    }
    setCopiedFrom(source.name);
  };
  const hasLegacyCrop = Boolean(
    cropType && cropType !== 'other' && !cropById(cropType)
  );

  // Sync when zone prop changes (e.g. after onSaved refresh)
  useEffect(() => {
    setCropType(formCropValue(zone.cropType));
    setVariety(zone.variety ?? '');
    setSoilType(zone.soilType ?? '');
    setIrrigationMethod(zone.irrigationMethod ?? '');
    setAreaM2(zone.areaM2 != null ? String(zone.areaM2) : '');
    setIrrigationEfficiencyPct(zone.irrigationEfficiencyPct != null ? String(zone.irrigationEfficiencyPct) : '');
    setMeasuredFlowRateLpm(zone.measuredFlowRateLpm != null ? String(zone.measuredFlowRateLpm) : '');
    setMeasurementMethod(zone.measurementMethod ?? '');
    setNotes(zone.notes ?? '');
    setTimezone(zone.timezone ?? 'UTC');
    setPhenologicalStage(normalizeStage(zone.phenologicalStage) ?? '');
    setStageStartedOn(storedStageStartedOn(zone));
    setCalibrationKey(zone.calibrationKey ?? 'default');
    setWeatherSource(zone.weatherSource ?? 'auto');
    setLatitude(zone.latitude != null ? String(zone.latitude) : '');
    setLongitude(zone.longitude != null ? String(zone.longitude) : '');
    setDeviceLocationError(null);
    setDeviceLocationMeta(null);
  }, [zone]);

  // The copy controls start clean in every modal session and for every zone.
  // Other unsaved edits are deliberately kept across a close and reopen
  // (a same-payload retry depends on it), so only the copy state resets here.
  useEffect(() => {
    setCopyFromId('');
    setCopyLocation(false);
    setCopiedFrom(null);
  }, [zone, isOpen]);

  useLayoutEffect(() => {
    const previous = modalLifecycle.current;
    const lifecycleChanged = previous.isOpen !== isOpen || previous.zoneId !== zone.id;
    const configChanged = resolvedStageSignatures.current.configBaseline !== configBaseline;
    const calibrationChanged = resolvedStageSignatures.current.calibrationBaseline !== calibrationBaseline;
    const locationChanged = resolvedStageSignatures.current.locationBaseline !== locationBaseline;

    if (lifecycleChanged) {
      modalLifecycle.current = { generation: previous.generation + 1, zoneId: zone.id, isOpen };
      saveAttemptId.current += 1;
      resolvedStageSignatures.current = { zoneId: zone.id, configBaseline, calibrationBaseline, locationBaseline };
      setSaving(false);
      setError(null);
      setPartialSaveStages([]);
      return;
    }

    if (configChanged || calibrationChanged || locationChanged) {
      const current = resolvedStageSignatures.current;
      resolvedStageSignatures.current = {
        zoneId: zone.id,
        configBaseline,
        calibrationBaseline,
        locationBaseline,
        ...(configChanged ? {} : current.config ? { config: current.config } : {}),
        ...(calibrationChanged ? {} : current.calibration ? { calibration: current.calibration } : {}),
        ...(locationChanged ? {} : current.location ? { location: current.location } : {}),
      };
    }
  }, [isOpen, zone.id, configBaseline, calibrationBaseline, locationBaseline]);

  useLayoutEffect(() => {
    // React StrictMode runs setup, cleanup, then setup again in development.
    // Restore the current prop in setup so that simulated cleanup is not a
    // permanent close; a real unmount leaves this instance fenced as closed.
    modalLifecycle.current = { ...modalLifecycle.current, isOpen: requestedIsOpen.current };
    return () => {
      const current = modalLifecycle.current;
      modalLifecycle.current = { ...current, generation: current.generation + 1, isOpen: false };
      saveAttemptId.current += 1;
    };
  }, []);

  const refreshDeviceLocationSupport = async () => {
    setDeviceLocationSupportLoading(true);
    try {
      const support = await getDeviceLocationSupport();
      setDeviceLocationSupport(support);
      if (support.reason !== 'permission_denied') {
        setDeviceLocationError(null);
      } else if (!deviceLocationError) {
        setDeviceLocationError(support.message);
      }
    } finally {
      setDeviceLocationSupportLoading(false);
    }
  };

  useEffect(() => {
    if (!isOpen) return;
    void refreshDeviceLocationSupport();
  }, [isOpen]);

  // The zone's rain gauge selection, read each time the modal opens.
  useEffect(() => {
    if (!isOpen) return undefined;
    let cancelled = false;
    setRainSource(null);
    setRainSourceFailed(false);
    setRainGauge('');
    zoneRainSourceAPI.get(zone.id).then(
      (source) => {
        if (cancelled) return;
        setRainSource(source);
        setRainGauge(initialRainGaugeChoice(source));
      },
      () => { if (!cancelled) setRainSourceFailed(true); },
    );
    return () => { cancelled = true; };
  }, [isOpen, zone.id]);

  if (!isOpen) return null;

  const trimmedLatitude = latitude.trim();
  const trimmedLongitude = longitude.trim();

  const buildConfigPayload = () => {
    const payload: {
      cropType?: string | null;
      variety?: string | null;
      soilType?: string | null;
      irrigationMethod?: string | null;
      areaM2?: number | null;
      irrigationEfficiencyPct?: number | null;
      notes?: string | null;
      timezone?: string | null;
      phenologicalStage?: string | null;
      stageStartedOn?: string | null;
      calibrationKey?: string | null;
      weatherSource?: string;
    } = {};

    // Compared in the form's normalised value, so a stored 'Maize' the user
    // did not touch is not written back as 'maize'.
    if (formCropValue(zone.cropType) !== cropType) payload.cropType = cropType || null;
    if ((zone.variety ?? '') !== variety) payload.variety = variety || null;
    if ((zone.soilType ?? '') !== soilType) payload.soilType = soilType || null;
    if ((zone.irrigationMethod ?? '') !== irrigationMethod) payload.irrigationMethod = irrigationMethod || null;
    if ((zone.areaM2 != null ? String(zone.areaM2) : '') !== areaM2) payload.areaM2 = areaM2.trim() ? Number(areaM2) : null;
    if ((zone.irrigationEfficiencyPct != null ? String(zone.irrigationEfficiencyPct) : '') !== irrigationEfficiencyPct) {
      payload.irrigationEfficiencyPct = irrigationEfficiencyPct.trim() ? Number(irrigationEfficiencyPct) : null;
    }
    if ((zone.notes ?? '') !== notes) payload.notes = notes || null;
    if ((zone.timezone ?? 'UTC') !== timezone) payload.timezone = timezone;
    // The stored stage is compared in its normalised form, so a legacy value
    // (`veraison`) or 'default' the user did not touch is never written back.
    // A cleared stage goes out as 'default', not null: the cloud mirror drops
    // a null stage and would keep the old one.
    const stageChanged = (normalizeStage(zone.phenologicalStage) ?? '') !== phenologicalStage;
    if (stageChanged) payload.phenologicalStage = phenologicalStage || 'default';
    // Sent whenever the stage changes (even to the same date the field already
    // shows, e.g. a second stage change on the same day) or the date itself
    // differs from the stored one; empty clears it. A payload that carries
    // phenologicalStage must carry stageStartedOn too, also as an empty value,
    // so the backend's date rule -- not a stale pre-filled date -- decides it
    // (final review E-I2/E-M-queue; cloud form osi-server 070b3f88). Baselined
    // through storedStageStartedOn, the same empty-when-unset rule the form
    // itself uses to seed and reset the field (F3), so an unset stage's
    // leftover stored date is never read as "changed" just because the raw
    // zone field is not empty.
    if (stageChanged || storedStageStartedOn(zone) !== stageStartedOn) payload.stageStartedOn = stageStartedOn || null;
    if ((zone.calibrationKey ?? 'default') !== calibrationKey) payload.calibrationKey = calibrationKey;
    // Sent only when the user picked another provider, so a save of other
    // fields never rewrites a stored value, including a cloud-only one.
    if ((zone.weatherSource ?? 'auto') !== weatherSource) payload.weatherSource = weatherSource;

    return payload;
  };

  const parseLocationPayload = () => {
    if (trimmedLatitude === '' && trimmedLongitude === '') return null;
    if (trimmedLatitude === '' || trimmedLongitude === '') {
      throw new Error(t('zoneConfig.errors.bothCoordinates', {
        defaultValue: 'Enter both latitude and longitude or leave both blank.',
      }));
    }
    const parsedLatitude = Number(trimmedLatitude);
    const parsedLongitude = Number(trimmedLongitude);
    if (!Number.isFinite(parsedLatitude) || parsedLatitude < -90 || parsedLatitude > 90) {
      throw new Error(t('zoneConfig.errors.latitudeRange', { defaultValue: 'Latitude must be between -90 and 90.' }));
    }
    if (!Number.isFinite(parsedLongitude) || parsedLongitude < -180 || parsedLongitude > 180) {
      throw new Error(t('zoneConfig.errors.longitudeRange', { defaultValue: 'Longitude must be between -180 and 180.' }));
    }
    return { latitude: parsedLatitude, longitude: parsedLongitude };
  };

  const parseCalibrationPayload = () => {
    const flowRateChanged = (zone.measuredFlowRateLpm != null ? String(zone.measuredFlowRateLpm) : '') !== measuredFlowRateLpm;
    const methodChanged = (zone.measurementMethod ?? '') !== measurementMethod;
    if (!flowRateChanged && !methodChanged) return null;

    const trimmedFlowRate = measuredFlowRateLpm.trim();
    if (!trimmedFlowRate) {
      throw new Error(t('zoneConfig.errors.flowRateRequired', {
        defaultValue: 'Flow rate (L/min) is required to save irrigation calibration.',
      }));
    }
    const parsedFlowRate = Number(trimmedFlowRate);
    if (!Number.isFinite(parsedFlowRate) || parsedFlowRate <= 0) {
      throw new Error(t('zoneConfig.errors.flowRatePositive', { defaultValue: 'Flow rate (L/min) must be greater than 0.' }));
    }
    return {
      measuredFlowRateLpm: parsedFlowRate,
      measurementMethod: measurementMethod.trim() || null,
    };
  };

  const handleSave = async () => {
    const attemptId = ++saveAttemptId.current;
    const generation = modalLifecycle.current.generation;
    const attemptZoneId = zone.id;
    const attemptBaselines = { configBaseline, calibrationBaseline, locationBaseline };
    const isCurrentAttempt = () => modalLifecycle.current.isOpen
      && modalLifecycle.current.zoneId === attemptZoneId
      && modalLifecycle.current.generation === generation
      && saveAttemptId.current === attemptId;
    setSaving(true);
    setError(null);
    setPartialSaveStages([]);
    let activeStage: 'config' | 'calibration' | 'location' | 'rain' | null = null;
    let configPayload: ReturnType<typeof buildConfigPayload> | null = null;
    let locationPayload: ReturnType<typeof parseLocationPayload> = null;
    let calibrationPayload: ReturnType<typeof parseCalibrationPayload> = null;
    let locationChanged = false;
    const resolvedStages = new Set<SavedStage>();
    try {
      configPayload = buildConfigPayload();
      locationPayload = parseLocationPayload();
      calibrationPayload = parseCalibrationPayload();
      const hasConfigChanges = Object.keys(configPayload).length > 0;
      locationChanged = locationPayload != null
        && (locationPayload.latitude !== zone.latitude || locationPayload.longitude !== zone.longitude);
      const configSignature = hasConfigChanges ? JSON.stringify(configPayload) : null;
      const calibrationSignature = calibrationPayload ? JSON.stringify(calibrationPayload) : null;
      const locationSignature = locationChanged ? JSON.stringify(locationPayload) : null;

      if (hasConfigChanges) {
        if (resolvedStageSignatures.current.config === configSignature) {
          resolvedStages.add('config');
        } else {
          if (!isCurrentAttempt()) return;
          activeStage = 'config';
          await irrigationZonesAPI.updateConfig(zone.id, configPayload);
          if (!isCurrentAttempt()) return;
          if (resolvedStageSignatures.current.configBaseline === attemptBaselines.configBaseline) {
            resolvedStageSignatures.current.config = configSignature ?? undefined;
          }
          resolvedStages.add('config');
        }
      }
      if (calibrationPayload) {
        if (resolvedStageSignatures.current.calibration === calibrationSignature) {
          resolvedStages.add('calibration');
        } else {
          if (!isCurrentAttempt()) return;
          sessionFence();
          activeStage = 'calibration';
          await irrigationZonesAPI.updateCalibration(zone.id, calibrationPayload);
          if (!isCurrentAttempt()) return;
          if (resolvedStageSignatures.current.calibrationBaseline === attemptBaselines.calibrationBaseline) {
            resolvedStageSignatures.current.calibration = calibrationSignature ?? undefined;
          }
          resolvedStages.add('calibration');
        }
      }
      if (locationChanged && locationPayload) {
        if (resolvedStageSignatures.current.location === locationSignature) {
          resolvedStages.add('location');
        } else {
          if (!isCurrentAttempt()) return;
          sessionFence();
          activeStage = 'location';
          await irrigationZonesAPI.setZoneLocation(zone.id, locationPayload);
          if (!isCurrentAttempt()) return;
          if (resolvedStageSignatures.current.locationBaseline === attemptBaselines.locationBaseline) {
            resolvedStageSignatures.current.location = locationSignature ?? undefined;
          }
          resolvedStages.add('location');
        }
      }
      // Only an operator's change is written: an untouched select never
      // confirms the suggestion by itself (D1).
      if (rainSource && rainGauge !== initialRainGaugeChoice(rainSource)) {
        if (!isCurrentAttempt()) return;
        sessionFence();
        activeStage = 'rain';
        await zoneRainSourceAPI.set(zone.id, rainGauge || null);
        if (!isCurrentAttempt()) return;
      }
      if (!isCurrentAttempt()) return;
      activeStage = null;
      onSaved();
      onClose();
    } catch (err: any) {
      if (!isCurrentAttempt()) return;
      if (activeStage === 'rain') {
        setError(t('zoneConfig.errors.rainChoiceSaveFailed', {
          defaultValue: 'Rain gauge choice was not saved. Review the selection and retry Save.',
        }));
        setPartialSaveStages(Array.from(resolvedStages));
      } else {
        setError(err.response?.data?.detail ?? err.message ?? t('zoneConfig.errors.saveFailed', { defaultValue: 'Failed to save' }));
      }
    } finally {
      if (isCurrentAttempt()) setSaving(false);
    }
  };

  const useDeviceLocation = async () => {
    setDeviceLocationLoading(true);
    setDeviceLocationError(null);
    try {
      const capture = await requestDeviceLocation();
      setLatitude(String(capture.latitude));
      setLongitude(String(capture.longitude));
      setDeviceLocationMeta(capture);
      setError(null);
    } catch (err) {
      setDeviceLocationError(getDeviceLocationErrorMessage(err));
    } finally {
      setDeviceLocationLoading(false);
      void refreshDeviceLocationSupport();
    }
  };

  const handleOpenLocationSettings = () => {
    if (!openNativeLocationSettings()) {
      setDeviceLocationError(t('zoneConfig.openSettingsHint', {
        defaultValue: 'Open the app settings and enable location permission, then try again.',
      }));
    }
  };

  const storedWeatherSource = zone.weatherSource ?? 'auto';
  const weatherSourceLabel = (value: string) => t(`zoneConfig.weatherProviderOption.${value}`, { defaultValue: WEATHER_SOURCE_FALLBACK[value] ?? value });
  const weatherSourceOptionLabel = (value: string) => (value === 'auto'
    ? t('zoneConfig.weatherProviderOption.auto', {
      provider: weatherSourceLabel(zone.weatherSourceDefault === 'meteoswiss' ? 'meteoswiss' : 'open_meteo'),
      defaultValue: 'Gateway default ({{provider}})',
    })
    : weatherSourceLabel(value));

  const stageLengthDays = phenologicalStage && phenologicalStage !== 'dormancy'
    ? stageLengths(cropType)?.[phenologicalStage as Exclude<StageId, 'dormancy'>] ?? null
    : null;

  const canRequestDeviceLocation = Boolean(deviceLocationSupport?.available && !deviceLocationLoading);
  const todayIso = new Date().toISOString().slice(0, 10);
  const deviceLocationStatusClass = deviceLocationSupport?.available
    ? 'bg-emerald-100 text-emerald-800'
    : deviceLocationSupport?.reason === 'permission_denied'
      ? 'bg-amber-100 text-amber-800'
      : 'bg-slate-100 text-slate-700';
  const deviceLocationStatusLabel = deviceLocationSupport?.available
    ? t('zoneConfig.gps.available', { defaultValue: 'Available' })
    : deviceLocationSupport?.reason === 'permission_denied'
      ? t('zoneConfig.gps.permissionNeeded', { defaultValue: 'Permission needed' })
      : deviceLocationSupportLoading
        ? t('zoneConfig.gps.checking', { defaultValue: 'Checking…' })
        : t('zoneConfig.gps.unavailable', { defaultValue: 'Unavailable' });

  return (
    <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/50">
      <div
        ref={dialogRef}
        tabIndex={-1}
        role="dialog"
        aria-modal="true"
        aria-labelledby={id('title')}
        className="bg-[var(--card)] border border-[var(--border)] rounded-xl shadow-2xl w-full max-w-lg mx-4 max-h-[90vh] overflow-y-auto"
      >
        <div className="flex items-center justify-between p-5 border-b border-[var(--border)]">
          <h2 id={id('title')} className="text-xl font-bold text-[var(--text)]">
            {t('zoneConfig.title', { zone: zone.name, defaultValue: 'Configure zone — {{zone}}' })}
          </h2>
          <button
            onClick={onClose}
            aria-label={tc('close')}
            title={tc('close')}
            className="touch-target text-[var(--text-tertiary)] hover:text-[var(--text)] text-2xl leading-none"
          >&times;</button>
        </div>

        <div className="p-5 flex flex-col gap-4">
          {transferSources.length > 0 && (
            <section className="rounded-lg border border-[var(--border)] p-3">
              <label htmlFor={id('copy-from')} className="mb-2 block text-sm font-semibold">{t('zoneConfig.copy.title', { defaultValue: 'Copy settings from another zone' })}</label>
              <div className="flex flex-wrap gap-2">
                <select id={id('copy-from')} value={copyFromId} onChange={(event) => setCopyFromId(event.target.value)} className="min-h-10 rounded border border-[var(--border)] bg-[var(--surface)] px-2 text-sm">
                  <option value="">{t('zoneConfig.copy.choose', { defaultValue: 'Choose a zone' })}</option>
                  {transferSources.map((candidate) => <option key={candidate.id} value={candidate.id}>{candidate.name}</option>)}
                </select>
                <button type="button" onClick={copyZoneSettings} disabled={!copyFromId} className="min-h-10 rounded bg-[var(--surface)] px-3 text-sm disabled:opacity-50">{t('zoneConfig.copy.action', { defaultValue: 'Copy into form' })}</button>
              </div>
              {copiedFrom !== null && <p role="status" className="mt-2 text-sm text-[var(--text-secondary)]">{t('zoneConfig.copy.review', { zone: copiedFrom, defaultValue: 'Copied settings from {{zone}}. Review them and click Save to apply.' })}</p>}
              <label className="mt-2 flex items-center gap-2 text-sm"><input type="checkbox" checked={copyLocation} onChange={(event) => setCopyLocation(event.target.checked)} />{t('zoneConfig.copy.location', { defaultValue: 'Also copy location (latitude and longitude)' })}</label>
            </section>
          )}
          <div className="rounded-xl border border-[var(--border)] bg-[var(--surface)]/70 p-4">
            <DataExportSection zoneId={zone.id} todayIso={todayIso} />
          </div>

          {/* Crop & Variety */}
          <div>
            <div className="mb-2 flex flex-wrap items-center gap-2">
              <label htmlFor={id('crop')} className="block text-xs font-semibold text-[var(--text-tertiary)] uppercase tracking-wide">
                {t('zoneConfig.crop', { defaultValue: 'Crop' })}
              </label>
              <HelpTip label={t('zoneConfig.cropHelpLabel', { defaultValue: 'About the crop list' })}>
                {t('zoneConfig.cropHelp', {
                  crops: PREDICTION_CROPS.map((crop) => i18n?.resolvedLanguage === 'de-CH' ? cropName(t, crop.code, crop.displayName) : crop.displayName).join(', '),
                  defaultValue: 'Crop coefficients follow FAO-56 Table 12. The prediction advisor supports {{crops}} only.',
                })}
              </HelpTip>
            </div>
            <div className="flex gap-2">
              <select
                id={id('crop')}
                value={cropType}
                onChange={e => setCropType(e.target.value)}
                className="flex-1 min-w-0 bg-[var(--surface)] border border-[var(--border)] text-[var(--text)] rounded-lg px-3 py-2 text-sm"
              >
                <option value="">{t('zoneConfig.selectCrop', { defaultValue: '— Select crop —' })}</option>
                {hasLegacyCrop && <option value={cropType}>{cropType}</option>}
                {CROP_OPTION_GROUPS.map(({ group, crops }) => (
                  <optgroup key={group.id} label={t(`zoneConfig.cropGroup.${group.id}`, { defaultValue: group.label })}>
                    {crops.flatMap(({ crop, variants }) => [
                      <option key={crop.id} value={crop.id}>{cropName(t, crop.id, crop.label)}</option>,
                      ...variants.map((variant) => (
                        <option key={variant.id} value={variant.id}>{VARIANT_PREFIX + cropName(t, variant.id, variant.label)}</option>
                      )),
                    ])}
                  </optgroup>
                ))}
                <option value="other">{t('zoneConfig.cropOther', { defaultValue: 'Other crop' })}</option>
              </select>
              <input
                id={id('variety')}
                aria-label={t('zoneConfig.variety', { defaultValue: 'Variety' })}
                type="text"
                value={variety}
                onChange={e => setVariety(e.target.value)}
                placeholder={t('zoneConfig.varietyPlaceholder', { defaultValue: 'Variety (optional)' })}
                className="flex-1 min-w-0 bg-[var(--surface)] border border-[var(--border)] text-[var(--text)] rounded-lg px-3 py-2 text-sm placeholder:text-[var(--text-tertiary)]"
              />
            </div>
          </div>

          {/* Soil type */}
          <div>
            <label htmlFor={id('soil')} className="block text-xs font-semibold text-[var(--text-tertiary)] uppercase tracking-wide mb-2">
              {t('zoneConfig.soilType', { defaultValue: 'Soil type' })}
            </label>
            <select
              id={id('soil')}
              value={soilType}
              onChange={e => setSoilType(e.target.value)}
              className="w-full bg-[var(--surface)] border border-[var(--border)] text-[var(--text)] rounded-lg px-3 py-2 text-sm"
            >
              {soilType && !SOIL_OPTIONS.some(o => o.value === soilType) && <option value={soilType}>{soilType}</option>}
              {SOIL_OPTIONS.map(o => <option key={o.value} value={o.value}>{optionLabel(t, o)}</option>)}
            </select>
          </div>

          {/* Irrigation method */}
          <div>
            <label htmlFor={id('method')} className="block text-xs font-semibold text-[var(--text-tertiary)] uppercase tracking-wide mb-2">
              {t('zoneConfig.irrigationMethod', { defaultValue: 'Irrigation method' })}
            </label>
            <select
              id={id('method')}
              value={irrigationMethod}
              onChange={e => setIrrigationMethod(e.target.value)}
              className="w-full bg-[var(--surface)] border border-[var(--border)] text-[var(--text)] rounded-lg px-3 py-2 text-sm"
            >
              {irrigationMethod && !IRRIGATION_METHODS.some(o => o.value === irrigationMethod) && <option value={irrigationMethod}>{irrigationMethod}</option>}
              {IRRIGATION_METHODS.map(o => <option key={o.value} value={o.value}>{optionLabel(t, o)}</option>)}
            </select>
          </div>

          <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
            <div>
              <label htmlFor={id('area')} className="block text-xs font-semibold text-[var(--text-tertiary)] uppercase tracking-wide mb-2">
                {t('zoneConfig.area', { defaultValue: 'Area (m²)' })}
              </label>
              <input
                id={id('area')}
                type="number"
                min="0"
                step="0.1"
                value={areaM2}
                onChange={e => setAreaM2(e.target.value)}
                placeholder="m²"
                className="w-full bg-[var(--surface)] border border-[var(--border)] text-[var(--text)] rounded-lg px-3 py-2 text-sm placeholder:text-[var(--text-tertiary)]"
              />
            </div>
            <div>
              <label htmlFor={id('efficiency')} className="block text-xs font-semibold text-[var(--text-tertiary)] uppercase tracking-wide mb-2">
                {t('zoneConfig.irrigationEfficiency', { defaultValue: 'Irrigation efficiency (%)' })}
              </label>
              <input
                id={id('efficiency')}
                type="number"
                min="0"
                max="100"
                step="1"
                value={irrigationEfficiencyPct}
                onChange={e => setIrrigationEfficiencyPct(e.target.value)}
                placeholder="%"
                className="w-full bg-[var(--surface)] border border-[var(--border)] text-[var(--text)] rounded-lg px-3 py-2 text-sm placeholder:text-[var(--text-tertiary)]"
              />
            </div>
          </div>

          <hr className="border-[var(--border)]" />

          {/* Calibration */}
          <div className="rounded-xl border border-[var(--border)] bg-[var(--surface)]/70 p-4">
            <p className="text-xs font-semibold text-[var(--text-tertiary)] uppercase tracking-wide mb-3">
              {t('zoneConfig.calibrationTitle', { defaultValue: 'Irrigation calibration' })}
            </p>
            <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
              <div>
                <label htmlFor={id('flow-rate')} className="block text-xs font-semibold text-[var(--text-tertiary)] uppercase tracking-wide mb-2">
                  {t('zoneConfig.flowRate', { defaultValue: 'Flow rate (L/min)' })}
                </label>
                <input
                  id={id('flow-rate')}
                  type="number"
                  min="0"
                  step="0.1"
                  value={measuredFlowRateLpm}
                  onChange={e => setMeasuredFlowRateLpm(e.target.value)}
                  placeholder="L/min"
                  className="w-full bg-[var(--surface)] border border-[var(--border)] text-[var(--text)] rounded-lg px-3 py-2 text-sm placeholder:text-[var(--text-tertiary)]"
                />
              </div>
              <div>
                <label htmlFor={id('measurement-method')} className="block text-xs font-semibold text-[var(--text-tertiary)] uppercase tracking-wide mb-2">
                  {t('zoneConfig.measurementMethod', { defaultValue: 'Measurement method' })}
                </label>
                <select
                  id={id('measurement-method')}
                  value={measurementMethod}
                  onChange={e => setMeasurementMethod(e.target.value)}
                  className="w-full bg-[var(--surface)] border border-[var(--border)] text-[var(--text)] rounded-lg px-3 py-2 text-sm placeholder:text-[var(--text-tertiary)]"
                >
                  <option value="">{t('zoneConfig.measurement.unset', { defaultValue: '— Not set —' })}</option>
                  {!MEASUREMENT_METHODS.some((option) => option.value === measurementMethod) && measurementMethod && <option value={measurementMethod}>{t('zoneConfig.measurement.legacy', { value: measurementMethod, defaultValue: 'Legacy value: {{value}}' })}</option>}
                  {MEASUREMENT_METHODS.map((option) => <option key={option.value} value={option.value}>{t(`zoneConfig.${option.key}`, { defaultValue: option.fallback })}</option>)}
                </select>
              </div>
            </div>
          </div>

          <div>
            <label htmlFor={id('calibration')} className="block text-xs font-semibold text-[var(--text-tertiary)] uppercase tracking-wide mb-2">
              {t('zoneConfig.dendroCalibration', { defaultValue: 'Dendro calibration' })}
            </label>
            <select
              id={id('calibration')}
              value={calibrationKey}
              onChange={e => setCalibrationKey(e.target.value)}
              className="w-full bg-[var(--surface)] border border-[var(--border)] text-[var(--text)] rounded-lg px-3 py-2 text-sm"
            >
              {calibrationKey && !CALIBRATION_KEYS.some(o => o.value === calibrationKey) && <option value={calibrationKey}>{calibrationKey}</option>}
              {CALIBRATION_KEYS.map(o => <option key={o.value} value={o.value}>{optionLabel(t, o)}</option>)}
            </select>
          </div>

          {/* Phenological stage */}
          <div>
            <div className="mb-2 flex flex-wrap items-center gap-2">
              <label htmlFor={id('stage')} className="block text-xs font-semibold text-[var(--text-tertiary)] uppercase tracking-wide">
                {t('zoneConfig.phenologicalStage', { defaultValue: 'Phenological stage' })}
              </label>
              <HelpTip label={t('zoneConfig.stageHelpLabel', { defaultValue: 'About growth stages' })}>
                {t('zoneConfig.stageHelp', {
                  defaultValue: 'FAO-56 growth stages set the crop coefficient Kc: initial until about 10 % ground cover, development until full cover, mid-season until maturity starts, late season until harvest or leaf fall. Dormancy (Kc 0.25) is for deciduous crops and annual rest periods; evergreens such as citrus, olive, coffee and banana keep their late-season Kc instead.',
                })}
              </HelpTip>
            </div>
            <select
              id={id('stage')}
              value={phenologicalStage}
              onChange={e => {
                const next = e.target.value;
                // A new stage starts today unless the user says otherwise; landing back on the
                // zone's stored stage restores its stored date instead of re-stamping today
                // (F1); "Not set" has no start date. Compared against the STORED stage, not the
                // live form value, so browsing away and back does not leave a stale today's-date
                // behind a stage that never actually changed.
                if (!next) setStageStartedOn('');
                else if (next === (normalizeStage(zone.phenologicalStage) ?? '')) setStageStartedOn(storedStageStartedOn(zone));
                else setStageStartedOn(localTodayIso());
                setPhenologicalStage(next);
              }}
              className="w-full bg-[var(--surface)] border border-[var(--border)] text-[var(--text)] rounded-lg px-3 py-2 text-sm"
            >
              <option value="">{t('zoneConfig.stage.unset', { defaultValue: 'Not set' })}</option>
              {STAGES.map(stage => (
                <option key={stage} value={stage}>{stageOptionLabel(t, cropType, stage)}</option>
              ))}
            </select>
          </div>

          {/* Stage start date: FAO-56 Kc curve (spec 2026-09-27-daily-agronomy-parity B5) */}
          <div>
            <div className="mb-2 flex flex-wrap items-center gap-2">
              <label htmlFor={id('stageStartedOn')} className="block text-xs font-semibold text-[var(--text-tertiary)] uppercase tracking-wide">
                {t('zoneConfig.stageStartedOn', { defaultValue: 'Stage started on' })}
              </label>
              <HelpTip label={t('zoneConfig.stageStartedOnHelpLabel', { defaultValue: 'About the stage start date' })}>
                {stageLengthDays != null
                  ? t('zoneConfig.stageStartedOnHelp', { days: stageLengthDays, defaultValue: STAGE_STARTED_ON_HELP })
                  : t('zoneConfig.stageStartedOnHelpNoLength', { defaultValue: STAGE_STARTED_ON_HELP.replace(' ({{days}} days)', '') })}
              </HelpTip>
            </div>
            <input
              id={id('stageStartedOn')}
              type="date"
              value={stageStartedOn}
              disabled={!phenologicalStage}
              onChange={e => setStageStartedOn(e.target.value)}
              className="w-full bg-[var(--surface)] border border-[var(--border)] text-[var(--text)] rounded-lg px-3 py-2 text-sm disabled:opacity-50"
            />
          </div>

          {/* Timezone */}
          <TimezoneInput
            id={id('timezone')}
            label={t('zoneConfig.timezone', { defaultValue: 'Timezone' })}
            value={timezone}
            onChange={setTimezone}
          />

          <div>
            <p className="text-xs font-semibold text-[var(--text-tertiary)] uppercase tracking-wide mb-2">
              {t('zoneConfig.zoneLocation', { defaultValue: 'Zone location' })}
            </p>
            <div className="grid grid-cols-1 sm:grid-cols-2 gap-2">
              {/* A placeholder is not a label: it disappears as soon as the
                  field has a value, and axe reports the input as unnamed. */}
              <input
                id={id('latitude')}
                aria-label={t('zoneConfig.latitude', { defaultValue: 'Latitude' })}
                type="number"
                value={latitude}
                onChange={e => setLatitude(e.target.value)}
                placeholder={t('zoneConfig.latitude', { defaultValue: 'Latitude' })}
                className="w-full bg-[var(--surface)] border border-[var(--border)] text-[var(--text)] rounded-lg px-3 py-2 text-sm placeholder:text-[var(--text-tertiary)]"
              />
              <input
                id={id('longitude')}
                aria-label={t('zoneConfig.longitude', { defaultValue: 'Longitude' })}
                type="number"
                value={longitude}
                onChange={e => setLongitude(e.target.value)}
                placeholder={t('zoneConfig.longitude', { defaultValue: 'Longitude' })}
                className="w-full bg-[var(--surface)] border border-[var(--border)] text-[var(--text)] rounded-lg px-3 py-2 text-sm placeholder:text-[var(--text-tertiary)]"
              />
            </div>
          </div>

          <div className="rounded-xl border border-[var(--border)] bg-[var(--surface)]/70 p-3">
            <div className="flex items-center justify-between gap-3">
              <div>
                <p className="text-xs font-semibold text-[var(--text-tertiary)] uppercase tracking-wide">
                  {t('zoneConfig.deviceGps', { defaultValue: 'Device GPS' })}
                </p>
              </div>
              <button
                type="button"
                onClick={() => void useDeviceLocation()}
                disabled={!canRequestDeviceLocation}
                className="rounded-lg border border-[var(--accent)] px-3 py-1.5 text-xs font-semibold text-[var(--accent)] disabled:opacity-50"
              >
                {deviceLocationLoading
                  ? t('zoneConfig.locating', { defaultValue: 'Locating…' })
                  : t('zoneConfig.useDeviceLocation', { defaultValue: 'Use device location' })}
              </button>
            </div>

            <div className="mt-3 space-y-2 text-sm text-[var(--text)]">
              <div className="flex flex-wrap items-center gap-2">
                <span className={`rounded-full px-2 py-0.5 text-xs font-semibold ${deviceLocationStatusClass}`}>{deviceLocationStatusLabel}</span>
                {deviceLocationSupport?.permissionState && deviceLocationSupport.permissionState !== 'unknown' && (
                  <span className="text-[var(--text-tertiary)]">
                    {t('zoneConfig.permissionState', {
                      state: deviceLocationSupport.permissionState,
                      defaultValue: 'Permission {{state}}',
                    })}
                  </span>
                )}
              </div>
              <p>{deviceLocationSupport?.message
                ?? t('zoneConfig.checkingGps', { defaultValue: 'Checking whether device GPS is available…' })}</p>
              {deviceLocationMeta && (
                <div className="space-y-1">
                  <p>
                    {trimmedLatitude && trimmedLongitude
                      ? `${Number(trimmedLatitude).toFixed(6)}, ${Number(trimmedLongitude).toFixed(6)}`
                      : t('zoneConfig.locationCaptured', { defaultValue: 'Device location captured.' })}
                  </p>
                  <p className="text-xs text-[var(--text-tertiary)]">
                    {t('zoneConfig.captured', {
                      time: dateFormat.dateTime(deviceLocationMeta.capturedAt) ?? deviceLocationMeta.capturedAt,
                      defaultValue: 'Captured {{time}}',
                    })}
                    {deviceLocationMeta.accuracyM != null
                      ? t('zoneConfig.capturedAccuracy', {
                          meters: deviceLocationMeta.accuracyM.toFixed(1),
                          defaultValue: ', accuracy ~{{meters}} m',
                        })
                      : ''}
                    {deviceLocationMeta.source === 'native-app'
                      ? t('zoneConfig.capturedViaApp', { defaultValue: ', via mobile app' })
                      : t('zoneConfig.capturedViaBrowser', { defaultValue: ', via browser' })}
                  </p>
                </div>
              )}
              {deviceLocationSupport?.canOpenSettings && deviceLocationSupport.reason === 'permission_denied' && (
                <button
                  type="button"
                  onClick={handleOpenLocationSettings}
                  className="rounded-lg border border-[var(--border)] px-3 py-1.5 text-xs font-medium text-[var(--text)]"
                >
                  {t('zoneConfig.openAppSettings', { defaultValue: 'Open app settings' })}
                </button>
              )}
            </div>

            {deviceLocationError && (
              <p className="mt-3 text-xs text-red-700">{deviceLocationError}</p>
            )}
          </div>

          {/* Weather provider */}
          <div>
            <div className="mb-2 flex flex-wrap items-center gap-2">
              <label htmlFor={id('weatherSource')} className="block text-xs font-semibold text-[var(--text-tertiary)] uppercase tracking-wide">
                {t('zoneConfig.weatherProvider', { defaultValue: 'Weather provider' })}
              </label>
              <HelpTip label={t('zoneConfig.weatherProviderHelpLabel', { defaultValue: 'About the weather provider' })}>
                {t('zoneConfig.weatherProviderHelp', {
                  defaultValue: 'Sets where this zone\'s hourly weather history comes from, and its daily ET0 unless an assigned weather station has a complete day, which takes precedence. MeteoSwiss covers Switzerland. With Local weather station only, the gateway downloads no weather history for this zone, so without an assigned station it gets no ET0. The weather forecast does not change.',
                })}
              </HelpTip>
            </div>
            <select
              id={id('weatherSource')}
              value={weatherSource}
              onChange={e => setWeatherSource(e.target.value)}
              className="w-full bg-[var(--surface)] border border-[var(--border)] text-[var(--text)] rounded-lg px-3 py-2 text-sm"
            >
              {WEATHER_SOURCES.map(value => (
                <option key={value} value={value}>{weatherSourceOptionLabel(value)}</option>
              ))}
              {/* A value only the cloud implements stays visible and selected;
                  once the user picks another it cannot be chosen again here. */}
              {!WEATHER_SOURCES.includes(storedWeatherSource) && (
                <option value={storedWeatherSource} disabled>
                  {t('zoneConfig.weatherProviderCloud', { value: storedWeatherSource, defaultValue: '{{value}} (cloud provider)' })}
                </option>
              )}
            </select>
          </div>

          {/* Rain gauge */}
          <ZoneRainGaugeField
            id={id('rainGauge')}
            source={rainSource}
            loadFailed={rainSourceFailed}
            value={rainGauge}
            onChange={setRainGauge}
          />

          <hr className="border-[var(--border)]" />

          {/* Notes */}
          <div>
            <label htmlFor={id('notes')} className="block text-xs font-semibold text-[var(--text-tertiary)] uppercase tracking-wide mb-2">
              {t('zoneConfig.notes', { defaultValue: 'Notes' })}
            </label>
            <textarea
              id={id('notes')}
              value={notes}
              onChange={e => setNotes(e.target.value)}
              rows={3}
              placeholder={t('zoneConfig.notesPlaceholder', { defaultValue: 'Any additional info about this zone…' })}
              className="w-full bg-[var(--surface)] border border-[var(--border)] text-[var(--text)] rounded-lg px-3 py-2 text-sm placeholder:text-[var(--text-tertiary)] resize-none"
            />
          </div>
        </div>

        {/* A save error sits with the Save button and pins to the bottom edge, so it
            is in view wherever the form is scrolled. */}
        <div
          data-testid="zone-config-footer"
          className={`p-5 border-t border-[var(--border)] ${error ? 'sticky bottom-0 bg-[var(--card)]' : ''}`}
        >
          {error && (
            <div role="alert" className="mb-3 max-h-[30vh] overflow-y-auto bg-red-50 border border-red-200 text-red-800 rounded-lg px-3 py-2 text-sm">
              <p>{error}</p>
              {partialSaveStages.length > 0 && (
                <p className="mt-1">
                  {t('zoneConfig.partialSave.saved', { defaultValue: 'Saved:' })}{' '}
                  {partialSaveStages.map((stage) => t(`zoneConfig.partialSave.${stage}`, {
                    defaultValue: stage === 'config'
                      ? 'Zone settings'
                      : stage === 'calibration' ? 'Irrigation calibration' : 'Zone location',
                  })).join(', ')}
                </p>
              )}
            </div>
          )}
          <div className="flex gap-2 justify-end">
            <button
              onClick={onClose}
              className="bg-[var(--secondary-bg)] hover:bg-[var(--border)] text-[var(--text)] px-5 py-2 rounded-lg text-sm font-semibold"
            >
              {tc('cancel')}
            </button>
            <button
              onClick={handleSave}
              disabled={saving}
              className="bg-[var(--primary)] hover:bg-[var(--primary-hover)] disabled:opacity-60 text-[var(--on-primary)] px-5 py-2 rounded-lg text-sm font-semibold"
            >
              {saving
                ? t('zoneConfig.saving', { defaultValue: 'Saving…' })
                : t('zoneConfig.save', { defaultValue: 'Save' })}
            </button>
          </div>
        </div>
      </div>
    </div>
  );
};
