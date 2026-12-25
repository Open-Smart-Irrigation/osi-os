import React, { useEffect, useState } from 'react';
import { irrigationZonesAPI } from '../../services/api';
import type { IrrigationZone, SchedulerType, DendroStressThreshold, TriggerMetric } from '../../types/farming';
import { useTranslation } from 'react-i18next';
import type { TFunction } from 'i18next';
import { SwtPreference } from './shared/SwtPreference';

// ── Helpers ───────────────────────────────────────────────────────────────────

/** Encode dendrometer stress threshold to/from threshold_kpa slot */
const DENDRO_STRESS_VALUES: Record<DendroStressThreshold, number> = {
  mild: 1, moderate: 2, significant: 3, severe: 4,
};
const DENDRO_STRESS_FROM_NUM: Record<number, DendroStressThreshold> = {
  1: 'mild', 2: 'moderate', 3: 'significant', 4: 'severe',
};

/** User-facing sensitivity labels — no internal metric names */
const DENDRO_STRESS_LABELS: Record<DendroStressThreshold, string> = {
  mild:        'Low sensitivity — irrigate at first signs of stress',
  moderate:    'Medium sensitivity — irrigate at moderate stress (recommended)',
  significant: 'High sensitivity — irrigate only under significant stress',
  severe:      'Conservative — irrigate only at severe stress',
};

const RESPONSE_MODE_LABELS: Record<string, string> = {
  proportional: 'Proportional — scale duration with stress level',
  fixed:        'Fixed — always irrigate for base duration',
  aggressive:   'Aggressive — extend duration strongly at high stress',
};

const SWT_METRIC_LABELS: Record<string, string> = {
  SWT_1: 'Sensor 1',
  SWT_2: 'Sensor 2',
  SWT_3: 'Sensor 3',
  SWT_AVG: 'Mean (all sensors)',
};

type Translate = TFunction<'devices'>;

function swtMetricLabel(t: Translate, metric: string): string {
  const fallback = SWT_METRIC_LABELS[metric] ?? SWT_METRIC_LABELS.SWT_AVG;
  return t(`schedule.metric.${metric in SWT_METRIC_LABELS ? metric : 'SWT_AVG'}`, { defaultValue: fallback });
}

export const EDGE_TRIGGER_METRICS = ['SWT_1', 'SWT_2', 'SWT_3', 'SWT_AVG', 'DENDRO'] as const;

export function normalizeTriggerMetric(value: string | null | undefined): TriggerMetric {
  switch (String(value ?? '').trim().toUpperCase()) {
    case 'SWT_WM1':
    case 'SWT_1': return 'SWT_1';
    case 'SWT_WM2':
    case 'SWT_2': return 'SWT_2';
    case 'SWT_WM3':
    case 'SWT_3': return 'SWT_3';
    case 'SWT_AVG': return 'SWT_AVG';
    case 'VWC': return 'VWC';
    case 'DENDRO': return 'DENDRO';
    default: return 'SWT_1';
  }
}

export function schedulerTypeFromMetric(metric: string): SchedulerType {
  if (normalizeTriggerMetric(metric) === 'DENDRO') return 'DENDRO';
  if (normalizeTriggerMetric(metric) === 'VWC') return 'VWC';
  return 'SWT';
}


function defaultMetricForType(type: SchedulerType, currentMetric: TriggerMetric): TriggerMetric {
  if (type === 'DENDRO') return 'DENDRO';
  if (type === 'VWC') return 'VWC';
  const canonicalMetric = normalizeTriggerMetric(currentMetric);
  if (canonicalMetric === 'SWT_1' || canonicalMetric === 'SWT_2' || canonicalMetric === 'SWT_3' || canonicalMetric === 'SWT_AVG') return canonicalMetric;
  return 'SWT_1';
}

// ── Scheduler type tab button ─────────────────────────────────────────────────
const TypeTab: React.FC<{ active: boolean; onClick: () => void; children: React.ReactNode }> = ({
  active, onClick, children,
}) => (
  <button
    type="button"
    onClick={onClick}
    className={`px-3 py-1.5 text-xs font-semibold rounded-lg border transition-colors whitespace-nowrap ${
      active
        ? 'bg-[var(--primary)] border-[var(--primary)] text-[var(--on-primary)]'
        : 'bg-[var(--surface)] border-[var(--border)] text-[var(--text-secondary)] hover:text-[var(--text)]'
    }`}
  >
    {children}
  </button>
);

// ── Sub-forms ─────────────────────────────────────────────────────────────────
interface SwtFormProps {
  metric: TriggerMetric;
  threshold: number;
  duration: number;
  zoneId: number;
  onMetric: (v: TriggerMetric) => void;
  onThreshold: (v: number) => void;
  onDuration: (v: number) => void;
}
const SwtForm: React.FC<SwtFormProps> = ({ metric, threshold, duration, zoneId, onMetric, onThreshold, onDuration }) => {
  // Its own `useTranslation`: this is a separate function component, and the
  // parent's `t` never reached it.
  const { t } = useTranslation('devices');
  const ids = { sensor: `swt-sensor-${zoneId}`, duration: `swt-duration-${zoneId}` };
  return (
    <div className="grid grid-cols-1 sm:grid-cols-3 gap-4">
      <div>
        <label htmlFor={ids.sensor} className="block text-[var(--text-secondary)] text-sm font-semibold mb-2">
          {t('schedule.sensor', { defaultValue: 'Sensor' })}
        </label>
        <select
          id={ids.sensor}
          value={metric}
          onChange={e => onMetric(e.target.value as TriggerMetric)}
          className="w-full px-3 py-2 bg-[var(--card)] border-2 border-[var(--border)] rounded-lg text-[var(--text)] focus:outline-none focus:border-[var(--focus)] focus:ring-2 focus:ring-[var(--focus)]"
        >
          {(Object.keys(SWT_METRIC_LABELS) as Array<keyof typeof SWT_METRIC_LABELS>).map(key => (
            <option key={key} value={key}>{swtMetricLabel(t, key)}</option>
          ))}
        </select>
      </div>
      <div>
        <div className="block text-[var(--text-secondary)] text-sm font-semibold mb-2">
          {t('schedule.thresholdKpa', { defaultValue: 'Threshold (kPa)' })}
        </div>
        <SwtPreference value={threshold} onChange={onThreshold} />
      </div>
      <div>
        <label htmlFor={ids.duration} className="block text-[var(--text-secondary)] text-sm font-semibold mb-2">
          {t('schedule.durationMin', { defaultValue: 'Duration (min)' })}
        </label>
        <input
          id={ids.duration}
          type="number"
          value={Number.isNaN(duration) ? '' : duration}
          onChange={e => onDuration(e.target.valueAsNumber)}
          min="1" max="240" step="1"
          className="w-full px-3 py-2 bg-[var(--card)] border-2 border-[var(--border)] rounded-lg text-[var(--text)] focus:outline-none focus:border-[var(--focus)] focus:ring-2 focus:ring-[var(--focus)]"
        />
      </div>
    </div>
  );
};

interface DendroFormProps {
  stressThreshold: DendroStressThreshold;
  duration: number;
  responseMode: string;
  zoneId: number;
  onStress: (v: DendroStressThreshold) => void;
  onDuration: (v: number) => void;
  onResponseMode: (v: string) => void;
  onAdvanced: () => void;
}
const DendroForm: React.FC<DendroFormProps> = ({
  stressThreshold, duration, responseMode, zoneId,
  onStress, onDuration, onResponseMode, onAdvanced,
}) => {
  const { t } = useTranslation('devices');
  const ids = {
    sensitivity: `dendro-sensitivity-${zoneId}`,
    duration: `dendro-duration-${zoneId}`,
    mode: `dendro-mode-${zoneId}`,
  };
  return (
    <div className="flex flex-col gap-4">
      <div className="grid grid-cols-1 sm:grid-cols-3 gap-4">
        <div className="sm:col-span-1">
          <label htmlFor={ids.sensitivity} className="block text-[var(--text-secondary)] text-sm font-semibold mb-2">
            {t('schedule.triggerSensitivity', { defaultValue: 'Trigger sensitivity' })}
          </label>
          <select
            id={ids.sensitivity}
            value={stressThreshold}
            onChange={e => onStress(e.target.value as DendroStressThreshold)}
            className="w-full px-3 py-2 bg-[var(--card)] border-2 border-[var(--border)] rounded-lg text-[var(--text)] focus:outline-none focus:border-[var(--focus)] focus:ring-2 focus:ring-[var(--focus)] text-sm"
          >
            {(Object.keys(DENDRO_STRESS_LABELS) as DendroStressThreshold[]).map(k => (
              <option key={k} value={k}>{t(`schedule.stress.${k}`, { defaultValue: DENDRO_STRESS_LABELS[k] })}</option>
            ))}
          </select>
        </div>
        <div>
          <label htmlFor={ids.duration} className="block text-[var(--text-secondary)] text-sm font-semibold mb-2">
            {t('schedule.baseDurationMin', { defaultValue: 'Base duration (min)' })}
          </label>
          <input
            id={ids.duration}
            type="number"
            value={Number.isNaN(duration) ? '' : duration}
            onChange={e => onDuration(e.target.valueAsNumber)}
            min="1" max="240" step="1"
            className="w-full px-3 py-2 bg-[var(--card)] border-2 border-[var(--border)] rounded-lg text-[var(--text)] focus:outline-none focus:border-[var(--focus)] focus:ring-2 focus:ring-[var(--focus)]"
          />
        </div>
        <div>
          <label htmlFor={ids.mode} className="block text-[var(--text-secondary)] text-sm font-semibold mb-2">
            {t('schedule.responseMode', { defaultValue: 'Response mode' })}
          </label>
          <select
            id={ids.mode}
            value={responseMode}
            onChange={e => onResponseMode(e.target.value)}
            className="w-full px-3 py-2 bg-[var(--card)] border-2 border-[var(--border)] rounded-lg text-[var(--text)] focus:outline-none focus:border-[var(--focus)] focus:ring-2 focus:ring-[var(--focus)] text-sm"
          >
            {Object.entries(RESPONSE_MODE_LABELS).map(([value, label]) => (
              <option key={value} value={value}>{t(`schedule.mode.${value}`, { defaultValue: label })}</option>
            ))}
          </select>
        </div>
      </div>
      <div className="flex justify-end">
        <button
          type="button"
          onClick={onAdvanced}
          className="text-xs text-[var(--primary)] hover:underline"
        >
          {t('schedule.advancedSettings', { defaultValue: 'Advanced settings →' })}
        </button>
      </div>
    </div>
  );
};

// ── Main component ────────────────────────────────────────────────────────────
interface ScheduleSectionProps {
  zoneId: number;
  zoneName: string;
  onScheduleSaved?: () => void;
  onAdvancedOpen?: () => void;
  onOpenPolicyEditor?: () => void;
  openRequest?: number;
}

export const ScheduleSection: React.FC<ScheduleSectionProps> = ({
  zoneId, onScheduleSaved, onAdvancedOpen, onOpenPolicyEditor, openRequest,
}) => {
  const { t } = useTranslation('devices');
  const { t: valveT } = useTranslation('valves');
  const [collapsed, setCollapsed] = useState(true);
  const [loading, setLoading]   = useState(true);
  const [saving, setSaving]     = useState(false);
  const [error, setError]       = useState('');
  const [success, setSuccess]   = useState('');

  const [enabled, setEnabled]               = useState(true);
  const [schedulerType, setSchedulerType]   = useState<SchedulerType>('SWT');
  const [triggerMetric, setTriggerMetric]   = useState<TriggerMetric>('SWT_1');
  const [threshold, setThreshold]           = useState(30);
  const [swtDuration, setSwtDuration]       = useState(20);
  const [dendroDuration, setDendroDuration] = useState(20);
  const [swtThreshold, setSwtThreshold]     = useState(30);
  const [stressThreshold, setStressThreshold] = useState<DendroStressThreshold>('moderate');
  const [responseMode, setResponseMode]     = useState('proportional');

  // ── Load ──────────────────────────────────────────────────────────────────
  const applySchedule = (s: any) => {
    if (!s) return;
    const metric = normalizeTriggerMetric(s.trigger_metric ?? s.triggerMetric ?? 'SWT_1');
    const type = schedulerTypeFromMetric(metric);
    const mins = s.duration_minutes ?? s.durationMinutes;
    setSchedulerType(type);
    setTriggerMetric(metric);
    if (type === 'DENDRO') {
      const kpa = s.threshold_kpa ?? s.thresholdKpa;
      setStressThreshold(DENDRO_STRESS_FROM_NUM[Number(kpa)] ?? 'moderate');
      setDendroDuration(typeof mins === 'number' ? mins : 20);
    } else {
      const kpa = s.threshold_kpa ?? s.thresholdKpa;
      const loaded = typeof kpa === 'number' ? kpa : 30;
      setThreshold(loaded);
      setSwtThreshold(loaded);
      setSwtDuration(typeof mins === 'number' ? mins : 20);
    }
    if (typeof s.enabled === 'boolean') setEnabled(s.enabled);
    else if (s.enabled === 0 || s.enabled === 1) setEnabled(Boolean(s.enabled));
    if (s.responseMode) setResponseMode(s.responseMode);
  };

  const loadSchedule = () => {
    let cancelled = false;
    setLoading(true);
    setError('');
    setSuccess('');
    irrigationZonesAPI.getAll().then((zones: any[]) => {
      if (cancelled) return;
      const z = zones.find((x: any) => Number(x.id) === Number(zoneId)) as IrrigationZone | undefined;
      if (z?.schedule) applySchedule(z.schedule);
    }).catch((err: any) => {
      if (!cancelled) setError(err?.response?.data?.message || t('schedule.loadFailed'));
    }).finally(() => {
      if (!cancelled) setLoading(false);
    });
    return () => { cancelled = true; };
  };
  useEffect(() => {
    const cleanup = loadSchedule();
    return cleanup;
  // The zone id is the API identity; loadSchedule intentionally reads the current zone snapshot.
  // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [zoneId]);
  const initialOpenRequest = React.useRef(openRequest);
  useEffect(() => {
    if (openRequest != null && openRequest !== initialOpenRequest.current) {
      setCollapsed(false);
      loadSchedule();
    }
  // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [openRequest]);
  // ── Scheduler type switch ─────────────────────────────────────────────────
  const handleTypeChange = (type: SchedulerType) => {
    setSchedulerType(type);
    setTriggerMetric(defaultMetricForType(type, triggerMetric));
    if (type === 'SWT') setThreshold(swtThreshold);
  };

  // ── Save ──────────────────────────────────────────────────────────────────
  const saveSchedule = async () => {
    setSaving(true);
    setError('');
    setSuccess('');
    try {
      const thresholdPayload = schedulerType === 'DENDRO'
        ? DENDRO_STRESS_VALUES[stressThreshold]
        : threshold;
      const payload = {
        trigger_metric: triggerMetric,
        threshold_kpa: thresholdPayload,
        enabled,
        duration_minutes: schedulerType === 'DENDRO' ? dendroDuration : swtDuration,
        response_mode: schedulerType === 'DENDRO' ? responseMode : undefined,
      };
      await irrigationZonesAPI.updateSchedule(zoneId, payload);
      setSuccess(t('schedule.saved'));
      if (onScheduleSaved) onScheduleSaved();
    } catch (err: any) {
      setError(err?.response?.data?.message || t('schedule.saveFailed'));
    } finally {
      setSaving(false);
    }
  };

  // A blank number field holds NaN, which fails these checks.
  const activeDuration = schedulerType === 'DENDRO' ? dendroDuration : swtDuration;
  const canSave = Number.isFinite(activeDuration) && Number.isInteger(activeDuration) && activeDuration >= 1 && activeDuration <= 240
    && (schedulerType === 'DENDRO' || (Number.isFinite(threshold) && threshold > 0 && threshold <= 300));

  const reload = () => {
    setLoading(true);
    setError('');
    setSuccess('');
    irrigationZonesAPI.getAll().then((zones: any[]) => {
      const z = zones.find((x: any) => Number(x.id) === Number(zoneId)) as any;
      if (z?.schedule) applySchedule(z.schedule);
    }).catch((err: any) => setError(err?.response?.data?.message || t('schedule.reloadFailed')))
      .finally(() => setLoading(false));
  };

  return (
    <div className="mt-6 border-t border-[var(--border)] pt-5">
      <button
        className="w-full flex items-center justify-between text-left group"
        aria-expanded={!collapsed}
        onClick={() => setCollapsed(c => !c)}
      >
        <span className="text-xs font-bold uppercase tracking-widest text-[var(--text-tertiary)] group-hover:text-[var(--text)] transition-colors">
          {t('schedule.irrigationSchedule')}
        </span>
        <span className="text-[var(--text-tertiary)] text-xl transition-transform duration-200" style={{ display: 'inline-block', transform: collapsed ? 'rotate(-90deg)' : 'rotate(0deg)' }}>
          ▾
        </span>
      </button>

      {!collapsed && (
        <div className="mt-3 bg-[var(--card)] rounded-lg p-4">
          {onOpenPolicyEditor && (
            <button
              type="button"
              onClick={onOpenPolicyEditor}
              className="mb-4 min-h-11 rounded-lg border border-[var(--primary)] px-3 py-2 text-sm font-semibold text-[var(--primary)] transition-colors hover:bg-[var(--secondary-bg)]"
            >
              {valveT('irrigationPolicy.openEditor', { defaultValue: 'Configure conditional irrigation' })}
            </button>
          )}
          {/* Enabled toggle row */}
          <div className="flex items-center justify-end gap-2 mb-4">
            <span className="text-[var(--text-secondary)] text-sm font-semibold">{t('schedule.enabled')}</span>
            <button
              type="button"
              onClick={() => setEnabled(v => !v)}
              className={`px-3 py-1 rounded-lg text-sm font-bold border-2 transition-colors ${
                enabled
                  ? 'bg-[var(--toggle-on)] border-[var(--toggle-on)] text-[var(--on-success)]'
                  : 'bg-[var(--toggle-off)] border-[var(--field-border)] text-[var(--text-secondary)]'
              }`}
            >
              {enabled ? t('schedule.on') : t('schedule.off')}
            </button>
          </div>

          {error && (
            <div className="mb-3 bg-[var(--error-bg)] border border-[var(--error-bg)] text-[var(--error-text)] px-3 py-2 rounded-lg text-sm">{error}</div>
          )}
          {success && (
            <div className="mb-3 bg-[var(--success-bg)] border border-[var(--success-border)] text-[var(--success-text)] px-3 py-2 rounded-lg text-sm">{success}</div>
          )}

          {loading ? (
            <div className="text-[var(--text-tertiary)] text-sm">{t('schedule.loadingSchedule')}</div>
          ) : (
            <>
              {!canSave && <p role="alert" className="mb-3 text-sm text-[var(--error-text)]">{valveT('irrigationPreference.invalidSchedule')}</p>}
              {/* Scheduler type selector */}
              <div className="mb-4">
                <p className="text-xs font-semibold text-[var(--text-tertiary)] uppercase tracking-wide mb-2">
                  {t('schedule.triggerMethod', { defaultValue: 'Trigger method' })}
                </p>
                <div className="flex flex-wrap gap-2">
                  <TypeTab active={schedulerType === 'SWT'} onClick={() => handleTypeChange('SWT')}>
                    {t('schedule.methodSwt', { defaultValue: 'Soil moisture SWT' })}
                  </TypeTab>
                  <TypeTab active={schedulerType === 'DENDRO'} onClick={() => handleTypeChange('DENDRO')}>
                    {t('schedule.methodDendro', { defaultValue: 'Dendrometer' })}
                  </TypeTab>
                </div>
              </div>

              {/* Conditional form */}
              {schedulerType === 'SWT' && (
                <SwtForm
                  metric={triggerMetric}
                  threshold={swtThreshold}
                  duration={swtDuration}
                  zoneId={zoneId}
                  onMetric={setTriggerMetric}
                  onThreshold={(value) => { setThreshold(value); setSwtThreshold(value); }}
                  onDuration={setSwtDuration}
                />
              )}
              {schedulerType === 'DENDRO' && (
                <DendroForm
                  stressThreshold={stressThreshold}
                  duration={dendroDuration}
                  responseMode={responseMode}
                  zoneId={zoneId}
                  onStress={setStressThreshold}
                  onDuration={setDendroDuration}
                  onResponseMode={setResponseMode}
                  onAdvanced={onAdvancedOpen ?? (() => {})}
                />
              )}

              <div className="flex gap-3 mt-4">
                <button
                  type="button"
                  disabled={!canSave || saving}
                  onClick={saveSchedule}
                  className="bg-[var(--primary)] hover:bg-[var(--primary-hover)] disabled:bg-[var(--border)] disabled:text-[var(--text-disabled)] text-[var(--on-primary)] font-bold text-sm px-4 py-2 rounded-lg transition-colors disabled:cursor-not-allowed"
                >
                  {saving ? t('schedule.saving') : t('schedule.saveSchedule')}
                </button>
                <button
                  type="button"
                  disabled={saving}
                  onClick={reload}
                  className="bg-[var(--secondary-bg)] hover:bg-[var(--border)] text-[var(--text)] font-bold text-sm px-4 py-2 rounded-lg transition-colors disabled:cursor-not-allowed disabled:text-[var(--text-disabled)]"
                >
                  {t('schedule.reload')}
                </button>
              </div>
            </>
          )}
        </div>
      )}
    </div>
  );
};
