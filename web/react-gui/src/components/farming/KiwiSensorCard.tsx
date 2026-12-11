import React, { useEffect, useRef, useState } from 'react';
import type { Device } from '../../types/farming';
import { deviceMetadataAPI, devicesAPI, kiwiAPI } from '../../services/api';
import { useDismissOnPointerDown } from '../../hooks/useDismissOnPointerDown';
import { useTranslation } from 'react-i18next';
import { SensorMonitor } from './SensorMonitor';
import { DeviceCardFooter } from './shared/DeviceCardFooter';
import { EditableName } from './shared/EditableName';
import { DeviceRemoveConfirm, deviceRemoveButtonLabel } from './DeviceRemoveConfirm';
import { useDeviceRemoval, type DeviceRemoveContext } from './useDeviceRemoval';
import { useDisplayPreferences } from '../../utils/displayPreferences';
import { canonicalSwtChannels, classifySwtWaterStatus, formatSwtCardValue } from '../../utils/swt';
import { SwtStatusIndicator } from './shared/SwtStatusIndicator';

interface KiwiSensorCardProps {
  device: Device;
  onRemove?: () => void;
  onUpdate?: () => void;
  readOnly?: boolean;
  /** Required: 'zone' detaches from the zone only, 'farm' unlinks from the account. */
  removeContext: DeviceRemoveContext;
}

interface SensorDef {
  field: string;
  labelKey: `kiwiSensor.${'soilWaterTension1' | 'soilWaterTension2' | 'lightIntensity' | 'ambientTemperature' | 'relativeHumidity'}`;
  unit: string;
  color: string;
  decimals: number;
}

const SENSORS: SensorDef[] = [
  { field: 'swt_1',               labelKey: 'kiwiSensor.soilWaterTension1', unit: 'kPa', color: '#3b82f6', decimals: 1 },
  { field: 'swt_2',               labelKey: 'kiwiSensor.soilWaterTension2', unit: 'kPa', color: '#6366f1', decimals: 1 },
  { field: 'light_lux',           labelKey: 'kiwiSensor.lightIntensity',      unit: 'lux', color: '#f59e0b', decimals: 0 },
  { field: 'ambient_temperature', labelKey: 'kiwiSensor.ambientTemperature',  unit: '°C',  color: '#f97316', decimals: 1 },
  { field: 'relative_humidity',   labelKey: 'kiwiSensor.relativeHumidity',    unit: '%',   color: '#06b6d4', decimals: 0 },
];

const SENSOR_BY_FIELD = Object.fromEntries(SENSORS.map(s => [s.field, s]));
const MAX_KIWI_INTERVAL_MINUTES = 1440;
const MAX_KIWI_SENSOR_DEPTH_CM = 1000;

function formatDepthInput(depthCm?: number | null): string {
  return depthCm != null && Number.isFinite(depthCm) && depthCm > 0 ? String(depthCm) : '';
}

function probeDepth(device: Device, channelKey: string): number | null {
  const legacyKey = channelKey === 'swt_1' ? 'swt_wm1' : channelKey === 'swt_2' ? 'swt_wm2' : null;
  const raw = device.soilMoistureProbeDepths?.[channelKey]
    ?? device.soil_moisture_probe_depths_json?.[channelKey]
    ?? (legacyKey ? device.soilMoistureProbeDepths?.[legacyKey] : undefined)
    ?? (legacyKey ? device.soil_moisture_probe_depths_json?.[legacyKey] : undefined);
  return raw != null && Number.isFinite(Number(raw)) && Number(raw) > 0 ? Number(raw) : null;
}

function sensorLabel(device: Device, channelKey: 'swt_1' | 'swt_2', fallback: string): string {
  const depthCm = probeDepth(device, channelKey);
  return depthCm != null ? `${fallback} (${depthCm} cm)` : fallback;
}

// KIWI_SENSOR and TEKTELIC_CLOVER share this card; only the device-specific
// wording (badge, FPort 100 note, interval errors) differs.
const copyGroupFor = (device: Device) =>
  device.type_id === 'TEKTELIC_CLOVER' ? 'cloverSensor' : 'kiwiSensor';

const ConfigPanel: React.FC<{
  device: Device;
  onUpdate?: () => void;
  onClose: () => void;
}> = ({ device, onUpdate, onClose }) => {
  const { t } = useTranslation('devices');
  const copyGroup = copyGroupFor(device);
  const ref = useRef<HTMLDivElement>(null);
  const [busy, setBusy] = useState<'interval' | 'enable' | 'depths' | null>(null);
  const [intervalMinutesInput, setIntervalMinutesInput] = useState('');
  const [swtDepth1Input, setSwtDepth1Input] = useState(formatDepthInput(probeDepth(device, 'swt_1')));
  const [swtDepth2Input, setSwtDepth2Input] = useState(formatDepthInput(probeDepth(device, 'swt_2')));
  const [error, setError] = useState<string | null>(null);
  const [info, setInfo] = useState<string | null>(null);

  useDismissOnPointerDown(ref, onClose);

  useEffect(() => {
    setSwtDepth1Input(formatDepthInput(probeDepth(device, 'swt_1')));
    setSwtDepth2Input(formatDepthInput(probeDepth(device, 'swt_2')));
  }, [device]);

  const parseMinutes = (): number | null => {
    if (!intervalMinutesInput.trim()) return null;
    const minutes = Number(intervalMinutesInput);
    if (!Number.isInteger(minutes) || minutes < 1 || minutes > MAX_KIWI_INTERVAL_MINUTES) {
      return null;
    }
    return minutes;
  };

  const applyInterval = async () => {
    const minutes = parseMinutes();
    if (minutes == null) {
      setError(t('kiwiSensor.invalidInterval'));
      setInfo(null);
      return;
    }

    setBusy('interval');
    setError(null);
    setInfo(null);
    try {
      await kiwiAPI.setUplinkInterval(device.deveui, minutes);
      setIntervalMinutesInput(String(minutes));
      setInfo(t('kiwiSensor.intervalPending', { minutes }));
      onUpdate?.();
    } catch (err: any) {
      setError(err.response?.data?.message || t(`${copyGroup}.failedToSetInterval`));
    } finally {
      setBusy(null);
    }
  };

  const enableTemperatureHumidity = async () => {
    const minutes = parseMinutes();
    if (minutes == null) {
      setError(t('kiwiSensor.enableTempHumidityRequiresInterval', {
        defaultValue: 'Enter a whole number of minutes between 1 and 1440 before enabling ambient temperature and humidity.',
      }));
      setInfo(null);
      return;
    }

    setBusy('enable');
    setError(null);
    setInfo(null);
    try {
      await kiwiAPI.enableTemperatureHumidity(device.deveui, minutes);
      setIntervalMinutesInput(String(minutes));
      setInfo(t('kiwiSensor.enableTempHumidityPending', { minutes }));
      onUpdate?.();
    } catch (err: any) {
      setError(err.response?.data?.message || t(`${copyGroup}.failedToEnableTempHumidity`));
    } finally {
      setBusy(null);
    }
  };

  const parseDepth = (value: string): number | null | 'invalid' => {
    if (!value.trim()) return null;
    const depthCm = Number(value);
    if (!Number.isInteger(depthCm) || depthCm < 0 || depthCm > MAX_KIWI_SENSOR_DEPTH_CM) {
      return 'invalid';
    }
    return depthCm === 0 ? null : depthCm;
  };

  const saveSensorDepths = async () => {
    const swtDepth1Cm = parseDepth(swtDepth1Input);
    const swtDepth2Cm = parseDepth(swtDepth2Input);
    if (swtDepth1Cm === 'invalid' || swtDepth2Cm === 'invalid') {
      setError(t('kiwiSensor.invalidDepth', {
        max: MAX_KIWI_SENSOR_DEPTH_CM,
        defaultValue: 'Enter 0 or a whole number of centimeters between 1 and {{max}}.',
      }));
      setInfo(null);
      return;
    }

    const soilMoistureProbeDepths: Record<string, number> = {};
    if (swtDepth1Cm != null) {
      soilMoistureProbeDepths.swt_1 = swtDepth1Cm;
    }
    if (swtDepth2Cm != null) {
      soilMoistureProbeDepths.swt_2 = swtDepth2Cm;
    }

    setBusy('depths');
    setError(null);
    setInfo(null);
    try {
      const updated = await deviceMetadataAPI.setSoilMoistureDepths(device.deveui, soilMoistureProbeDepths);
      setSwtDepth1Input(formatDepthInput(probeDepth(updated, 'swt_1')));
      setSwtDepth2Input(formatDepthInput(probeDepth(updated, 'swt_2')));
      setInfo(t('kiwiSensor.depthSaved', {
        defaultValue: 'Soil moisture channel depths saved. Leave blank or enter 0 to mark a channel as not connected.',
      }));
      onUpdate?.();
    } catch (err: any) {
      setError(err.response?.data?.message || t('kiwiSensor.failedToSaveDepth', {
        defaultValue: 'Failed to save soil moisture sensor depths.',
      }));
    } finally {
      setBusy(null);
    }
  };

  return (
    <div
      ref={ref}
      className="absolute right-0 top-full mt-1 z-20 bg-[var(--surface)] border border-[var(--border)] rounded-xl shadow-xl p-3 min-w-[280px] max-w-[calc(100vw-2rem)]"
    >
      <p className="text-[var(--text-tertiary)] text-xs font-semibold mb-2 px-1">{t('kiwiSensor.settings')}</p>
      <div className="px-1">
        <label
          className="block text-[var(--text-secondary)] text-xs font-semibold mb-1"
          htmlFor={`kiwi-interval-${device.deveui}`}
        >
          {t('kiwiSensor.intervalLabel')}
        </label>
        <input
          id={`kiwi-interval-${device.deveui}`}
          type="number"
          min={1}
          max={MAX_KIWI_INTERVAL_MINUTES}
          step={1}
          inputMode="numeric"
          value={intervalMinutesInput}
          disabled={busy !== null}
          onChange={(event) => setIntervalMinutesInput(event.target.value)}
          placeholder={t('kiwiSensor.intervalPlaceholder')}
          className="w-full rounded-lg border border-[var(--border)] bg-[var(--card)] px-3 py-2 text-sm text-[var(--text)]"
        />
        <p className="text-[var(--text-tertiary)] text-xs mt-2">
          {t(`${copyGroup}.intervalNote`)}
        </p>
        <button
          type="button"
          onClick={applyInterval}
          disabled={busy !== null}
          className="mt-3 w-full rounded-lg bg-[var(--primary)] px-3 py-2 text-sm font-semibold text-[var(--on-primary)] transition-colors hover:opacity-90 disabled:cursor-not-allowed disabled:opacity-60"
        >
          {busy === 'interval' ? t('kiwiSensor.applyingInterval') : t('kiwiSensor.applyInterval')}
        </button>
      </div>
      <div className="mt-3 pt-3 border-t border-[var(--border)] px-1">
        <p className="text-[var(--text-secondary)] text-xs font-semibold mb-1">
          {t('kiwiSensor.enableTempHumidityTitle')}
        </p>
        <p className="text-[var(--text-tertiary)] text-xs">
          {t('kiwiSensor.enableTempHumidityNote', {
            defaultValue: 'Enables ambient temperature and humidity reporting using the interval entered above.',
          })}
        </p>
        <button
          type="button"
          onClick={enableTemperatureHumidity}
          disabled={busy !== null}
          className="mt-3 w-full rounded-lg bg-[var(--secondary-bg)] px-3 py-2 text-sm font-semibold text-[var(--text)] transition-colors hover:bg-[var(--border)] disabled:cursor-not-allowed disabled:opacity-60"
        >
          {busy === 'enable' ? t('kiwiSensor.enablingTempHumidity') : t('kiwiSensor.enableTempHumidity')}
        </button>
      </div>
      <div className="mt-3 pt-3 border-t border-[var(--border)] px-1">
        <p className="text-[var(--text-secondary)] text-xs font-semibold mb-1">
          {t('kiwiSensor.depthTitle', { defaultValue: 'SOIL MOISTURE SENSOR DEPTHS' })}
        </p>
        <p className="text-[var(--text-tertiary)] text-xs">
          {t('kiwiSensor.depthNote', {
            defaultValue: 'Enter installed depths in cm. Leave blank or enter 0 when a probe is not connected.',
          })}
        </p>
        <div className="mt-3 grid grid-cols-2 gap-2">
          <div>
            <label
              className="block text-[var(--text-secondary)] text-xs font-semibold mb-1"
              htmlFor={`kiwi-swt-depth-1-${device.deveui}`}
            >
              {t('kiwiSensor.depth1Label', { defaultValue: 'SWT 1 depth (cm)' })}
            </label>
            <input
              id={`kiwi-swt-depth-1-${device.deveui}`}
              type="number"
              min={0}
              max={MAX_KIWI_SENSOR_DEPTH_CM}
              step={1}
              inputMode="numeric"
              value={swtDepth1Input}
              disabled={busy !== null}
              onChange={(event) => setSwtDepth1Input(event.target.value)}
              placeholder={t('kiwiSensor.depthPlaceholder', { defaultValue: '0 = off' })}
              className="w-full rounded-lg border border-[var(--border)] bg-[var(--card)] px-3 py-2 text-sm text-[var(--text)]"
            />
          </div>
          <div>
            <label
              className="block text-[var(--text-secondary)] text-xs font-semibold mb-1"
              htmlFor={`kiwi-swt-depth-2-${device.deveui}`}
            >
              {t('kiwiSensor.depth2Label', { defaultValue: 'SWT 2 depth (cm)' })}
            </label>
            <input
              id={`kiwi-swt-depth-2-${device.deveui}`}
              type="number"
              min={0}
              max={MAX_KIWI_SENSOR_DEPTH_CM}
              step={1}
              inputMode="numeric"
              value={swtDepth2Input}
              disabled={busy !== null}
              onChange={(event) => setSwtDepth2Input(event.target.value)}
              placeholder={t('kiwiSensor.depthPlaceholder', { defaultValue: '0 = off' })}
              className="w-full rounded-lg border border-[var(--border)] bg-[var(--card)] px-3 py-2 text-sm text-[var(--text)]"
            />
          </div>
        </div>
        <button
          type="button"
          onClick={saveSensorDepths}
          disabled={busy !== null}
          className="mt-3 w-full rounded-lg bg-[var(--secondary-bg)] px-3 py-2 text-sm font-semibold text-[var(--text)] transition-colors hover:bg-[var(--border)] disabled:cursor-not-allowed disabled:opacity-60"
        >
          {busy === 'depths'
            ? t('kiwiSensor.savingDepths', { defaultValue: 'Saving depths...' })
            : t('kiwiSensor.saveDepths', { defaultValue: 'Save sensor depths' })}
        </button>
      </div>
      {info && <p className="text-[var(--text-tertiary)] text-xs mt-3 px-1">{info}</p>}
      {error && <p className="text-[var(--error-text)] text-xs mt-2 px-1">{error}</p>}
    </div>
  );
};

export const KiwiSensorCard: React.FC<KiwiSensorCardProps> = ({
  device,
  onRemove,
  onUpdate,
  readOnly = false,
  removeContext,
}) => {
  const { t } = useTranslation('devices');
  const { t: tc } = useTranslation('common');

  const handleRename = async (nextName: string) => {
    await devicesAPI.rename(device.deveui, nextName);
    onUpdate?.();
  };
  const { light_lux, ambient_temperature, relative_humidity } = device.latest_data;
  const [swt1, swt2] = canonicalSwtChannels(device.latest_data);
  const { swtUnit } = useDisplayPreferences();
  const [showConfig, setShowConfig] = useState(false);
  const [monitor, setMonitor] = useState<SensorDef | null>(null);
  const removal = useDeviceRemoval({ deveui: device.deveui, removeContext, onRemove });

  const renderValue = (field: string, formatted: string | null) => {
    const sensor = SENSOR_BY_FIELD[field];
    const isSwt = field === 'swt_1' || field === 'swt_2';
    if (!sensor || (!formatted && !isSwt)) {
      return <p className="text-2xl font-bold text-[var(--text)] tabular-nums">{formatted ?? tc('na')}</p>;
    }
    return (
      <button
        onClick={() => setMonitor(sensor)}
        className="text-2xl font-bold tabular-nums text-[var(--text)] hover:text-[var(--primary)] transition-colors text-left underline decoration-dotted underline-offset-4 cursor-pointer"
        title={t('common.viewHistory', { defaultValue: 'View history' })}
      >
        {formatted ?? tc('na')}
      </button>
    );
  };

  return (
    <div className="flex h-full flex-col rounded-xl p-4 border shadow-sm transition-colors bg-[var(--surface)] border-[var(--border)] hover:border-[var(--focus)]">
      <div className="flex flex-col gap-1 mb-2">
        <EditableName
          name={device.name}
          canEdit={!readOnly}
          onSave={handleRename}
          renameLabel={t('rename.device')}
          inputLabel={t('rename.deviceInputLabel')}
          headingClassName="flex-1 text-base font-semibold text-[var(--text)] leading-snug [overflow-wrap:anywhere]"
        />
        <div className="relative flex flex-wrap items-center gap-1.5">
          <span className="mr-auto bg-emerald-100 text-emerald-800 px-2 py-0.5 rounded-md text-xs font-semibold tracking-wide">
            {t(`${copyGroupFor(device)}.badge`)}
          </span>
          {!readOnly && <button
            onClick={() => setShowConfig(v => !v)}
            className={`touch-target p-1.5 rounded-md transition-colors ${
              showConfig
                ? 'bg-[var(--primary)] text-[var(--on-primary)]'
                : 'text-[var(--text-tertiary)] hover:bg-[var(--card)] hover:text-[var(--text)]'
            }`}
            title={t('kiwiSensor.settings')}
          >
            ⚙
          </button>}
          {!readOnly && showConfig && (
            <ConfigPanel
              device={device}
              onUpdate={onUpdate}
              onClose={() => setShowConfig(false)}
            />
          )}
          {!readOnly && <button
            onClick={removal.openConfirm}
            disabled={removal.isRemoving}
            className="touch-target p-1.5 rounded-md bg-[var(--error-bg)] text-[var(--error-text)] hover:opacity-80 transition-opacity disabled:opacity-40 disabled:cursor-not-allowed"
            aria-label={deviceRemoveButtonLabel(removeContext, removal.isRemoving, t)}
            title={deviceRemoveButtonLabel(removeContext, removal.isRemoving, t)}
          >
            ✕
          </button>}
        </div>
      </div>
      <p className="text-xs text-[var(--text-tertiary)] font-mono mb-3 truncate">{device.deveui}</p>

      {removal.error && (
        <div className="bg-[var(--error-bg)] border border-[var(--error-bg)] text-[var(--error-text)] px-3 py-2 rounded-lg mb-4 text-sm">
          {removal.error}
        </div>
      )}

      {!readOnly && removal.showConfirm && (
        <DeviceRemoveConfirm
          removeContext={removeContext}
          isRemoving={removal.isRemoving}
          onConfirm={() => void removal.confirmRemove()}
          onCancel={removal.cancelConfirm}
        />
      )}

      <div className="grid grid-cols-1 gap-3">
        <div className="bg-[var(--card)] rounded-lg p-3">
          <p className="text-xs font-semibold uppercase tracking-wide text-[var(--text-tertiary)] mb-1">
            {sensorLabel(device, 'swt_1', t('kiwiSensor.soilWaterTension1'))}
          </p>
          <div className="flex flex-wrap items-center gap-2">
            {renderValue('swt_1', formatSwtCardValue(swt1, swtUnit))}
            <SwtStatusIndicator status={classifySwtWaterStatus(swt1)} />
          </div>
        </div>

        {swt2 != null && (
          <div className="bg-[var(--card)] rounded-lg p-3">
            <p className="text-xs font-semibold uppercase tracking-wide text-[var(--text-tertiary)] mb-1">
              {sensorLabel(device, 'swt_2', t('kiwiSensor.soilWaterTension2'))}
            </p>
            <div className="flex flex-wrap items-center gap-2">
              {renderValue('swt_2', formatSwtCardValue(swt2, swtUnit))}
              <SwtStatusIndicator status={classifySwtWaterStatus(swt2)} />
            </div>
          </div>
        )}

        {light_lux !== undefined && (
          <div className="bg-[var(--card)] rounded-lg p-3">
            <p className="text-xs font-semibold uppercase tracking-wide text-[var(--text-tertiary)] mb-1">
              {t('kiwiSensor.lightIntensity')}
            </p>
            {renderValue('light_lux', `${light_lux.toFixed(0)} lux`)}
          </div>
        )}

        <div className="bg-[var(--card)] rounded-lg p-3">
          <p className="text-xs font-semibold uppercase tracking-wide text-[var(--text-tertiary)] mb-1">{t('kiwiSensor.ambientTemperature')}</p>
          {renderValue(
            'ambient_temperature',
            ambient_temperature !== undefined && ambient_temperature !== null
              ? `${ambient_temperature.toFixed(1)} °C`
              : null,
          )}
        </div>

        <div className="bg-[var(--card)] rounded-lg p-3">
          <p className="text-xs font-semibold uppercase tracking-wide text-[var(--text-tertiary)] mb-1">{t('kiwiSensor.relativeHumidity')}</p>
          {renderValue(
            'relative_humidity',
            relative_humidity !== undefined && relative_humidity !== null
              ? `${relative_humidity.toFixed(0)} %`
              : null,
          )}
        </div>
      </div>

      <DeviceCardFooter lastSeen={device.last_seen} batteryPercent={device.latest_data?.bat_pct} rawBatteryVoltage={device.latest_data?.bat_v} />

      {monitor && (
        <SensorMonitor
          deveui={device.deveui}
          deviceName={device.name}
          field={monitor.field}
          label={monitor.field === 'swt_1' || monitor.field === 'swt_2' ? sensorLabel(device, monitor.field, t(monitor.labelKey)) : t(monitor.labelKey)}
          unit={monitor.unit}
          color={monitor.color}
          decimals={monitor.decimals}
          onClose={() => setMonitor(null)}
        />
      )}
    </div>
  );
};
