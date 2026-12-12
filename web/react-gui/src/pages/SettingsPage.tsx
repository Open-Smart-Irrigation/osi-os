import { useEffect, useMemo, useState } from 'react';
import type { FormEvent, ReactNode } from 'react';
import { useTranslation } from 'react-i18next';
import useSWR from 'swr';

import { AppHeader } from '../components/AppHeader';
import { LanguageSwitcher } from '../components/LanguageSwitcher';
import { ReadOnlyNotice } from '../components/ReadOnlyNotice';
import { TimezoneInput } from '../components/farming/TimezoneInput';
import { useAuth } from '../contexts/AuthContext';
import { useScope } from '../contexts/ScopeContext';
import { getApiErrorMessage, irrigationZonesAPI, supportRequestsAPI, systemSettingsAPI } from '../services/api';
import type { UpdateSystemSettingsResult } from '../services/api';
import type {
  SupportRequestArea,
  SupportRequestCreateRequest,
  SupportRequestSeverity,
  SupportRequestType,
} from '../types/farming';
import {
  applyThemePreference,
  type AnalysisChartMode,
  type DisplayPreferences,
  type JournalDetailLevel,
  type ModulePreferences,
  type ThemePreference,
  useDisplayPreferences,
  writeDisplayPreferences,
} from '../utils/displayPreferences';
import { formatSwtValue, type SwtUnit } from '../utils/swt';
import { isPublicSimulatorBuild } from '../utils/publicSimulatorDeviceDefaults';

type AutoRefreshPreference = DisplayPreferences['dashboardAutoRefresh'];
type UserRequestType = Extract<SupportRequestType, 'bug' | 'improvement'>;

interface Option<T extends string> {
  value: T;
  label: string;
}

const REQUEST_AREAS = [
  'dashboard',
  'history',
  'analysis',
  'watering',
  'devices',
  'sync',
  'system',
  'other',
] as const satisfies readonly SupportRequestArea[];

const REQUEST_IMPACTS = ['cant_work', 'workaround', 'annoying', 'idea'] as const satisfies readonly SupportRequestSeverity[];

function selectedClasses(selected: boolean): string {
  return selected
    ? 'bg-[var(--primary)] text-[var(--on-primary)]'
    : 'text-[var(--text)] hover:bg-[var(--secondary-bg)]';
}

function SegmentedControl<T extends string>({
  label,
  value,
  options,
  onChange,
}: {
  label: string;
  value: T;
  options: Array<Option<T>>;
  onChange: (value: T) => void;
}) {
  return (
    <div className="space-y-2">
      <p className="text-sm font-semibold text-[var(--text-secondary)]">{label}</p>
      <div className="inline-flex flex-wrap overflow-hidden rounded-lg border border-[var(--border)] bg-[var(--surface)]">
        {options.map((option) => {
          const selected = option.value === value;
          return (
            <button
              key={option.value}
              type="button"
              aria-pressed={selected}
              onClick={() => onChange(option.value)}
              className={`min-h-11 px-4 py-2 text-sm font-bold transition-colors ${selectedClasses(selected)}`}
            >
              {option.label}
            </button>
          );
        })}
      </div>
    </div>
  );
}

function OnOffControl({
  enabled,
  disabled,
  onChange,
  onLabel,
  offLabel,
}: {
  enabled: boolean;
  disabled?: boolean;
  onChange: (enabled: boolean) => void;
  onLabel: string;
  offLabel: string;
}) {
  return (
    <div className="inline-flex shrink-0 overflow-hidden rounded-lg border border-[var(--border)] bg-[var(--surface)]">
      <button
        type="button"
        aria-pressed={enabled}
        disabled={disabled}
        onClick={() => onChange(true)}
        className={`min-h-10 px-4 py-2 text-sm font-bold transition-colors disabled:cursor-wait disabled:opacity-70 ${selectedClasses(enabled)}`}
      >
        {onLabel}
      </button>
      <button
        type="button"
        aria-pressed={!enabled}
        disabled={disabled}
        onClick={() => onChange(false)}
        className={`min-h-10 px-4 py-2 text-sm font-bold transition-colors disabled:cursor-wait disabled:opacity-70 ${selectedClasses(!enabled)}`}
      >
        {offLabel}
      </button>
    </div>
  );
}

function Section({
  title,
  children,
}: {
  title: string;
  children: ReactNode;
}) {
  return (
    <section aria-label={title} className="border-b border-[var(--border)] py-5 last:border-b-0">
      <h3 className="text-xl font-bold text-[var(--text)]">{title}</h3>
      <div className="mt-4">{children}</div>
    </section>
  );
}

function ModuleRow({
  label,
  warning,
  experimental = false,
  enabled,
  disabled,
  onChange,
  onLabel,
  offLabel,
}: {
  label: string;
  warning?: string;
  experimental?: boolean;
  enabled: boolean;
  disabled?: boolean;
  onChange: (enabled: boolean) => void;
  onLabel: string;
  offLabel: string;
}) {
  return (
    <div
      role="group"
      aria-label={label}
      data-experimental-module={experimental || undefined}
      className="flex flex-col gap-3 rounded-lg border border-[var(--border)] bg-[var(--surface)] px-4 py-3 sm:flex-row sm:items-center sm:justify-between"
    >
      <div className="flex min-w-0 flex-wrap items-center gap-2">
        <p className="font-semibold text-[var(--text)]">{label}</p>
        {warning && (
          <span
            title={warning}
            className="rounded-full border border-amber-300 bg-amber-50 px-2 py-0.5 text-xs font-bold text-amber-900"
          >
            {warning}
          </span>
        )}
      </div>
      <OnOffControl
        enabled={enabled}
        disabled={disabled}
        onChange={onChange}
        onLabel={onLabel}
        offLabel={offLabel}
      />
    </div>
  );
}

function FieldLabel({
  htmlFor,
  children,
}: {
  htmlFor: string;
  children: ReactNode;
}) {
  return (
    <label htmlFor={htmlFor} className="block text-sm font-semibold text-[var(--text)]">
      {children}
    </label>
  );
}

const systemSettingsFetcher = () => systemSettingsAPI.get();

function isValidTimeZone(value: string): boolean {
  try {
    Intl.DateTimeFormat(undefined, { timeZone: value });
    return true;
  } catch {
    return false;
  }
}

export function SettingsPage() {
  const { t } = useTranslation('settings');
  const { t: tc } = useTranslation('common');
  const { username, logout } = useAuth();
  const { loading: scopeLoading, canWrite, isAdmin, isScoped, resolved: scopeResolved } = useScope();
  // Fail closed while scope is loading (D5): a viewer is not assumed writable
  // just because the permission check hasn't resolved yet.
  const writable = canWrite && !scopeLoading;
  // F20: PUT /api/system/settings (the gateway time zone save/apply-to-all
  // controls below) is role-gated to admin only once OSI_SCOPED_ACCESS is on
  // (#244, merged) -- canWrite (admin+researcher) is too permissive there.
  // Non-scoped installs keep today's behavior unchanged.
  //
  // F51: `isScoped` reads `false` until the scope profile has actually
  // loaded (ScopeContext derives it from `profile?.features`, and `profile`
  // starts null), so gating only on `isScoped` failed OPEN on a scoped
  // install during that window. Require `scopeResolved` before trusting
  // `isScoped` at all, same fix as SystemPanel.tsx.
  const systemSettingsWritable = scopeLoading || !scopeResolved ? false : (isScoped ? isAdmin : true);
  const systemSettingsAdminOnlyTitle = systemSettingsWritable ? undefined : tc('adminOnly');
  const preferences = useDisplayPreferences();
  const publicSimulatorBuild = isPublicSimulatorBuild();
  const [moduleNotice, setModuleNotice] = useState<string | null>(null);
  const [moduleError, setModuleError] = useState<string | null>(null);
  const [schedulerBusy, setSchedulerBusy] = useState(false);
  const [gatewayModuleBusy, setGatewayModuleBusy] = useState(false);

  const { data: systemSettings, mutate: mutateSystemSettings, error: systemSettingsError } = useSWR(
    '/api/system/settings',
    systemSettingsFetcher,
    { revalidateOnFocus: false },
  );
  const [gatewayTimezoneInput, setGatewayTimezoneInput] = useState<string | null>(null);
  const [timezoneSaving, setTimezoneSaving] = useState(false);
  const [applyingAllZones, setApplyingAllZones] = useState(false);
  const [timezoneNotice, setTimezoneNotice] = useState<string | null>(null);
  const [timezoneError, setTimezoneError] = useState<string | null>(null);
  const [requestType, setRequestType] = useState<UserRequestType>('improvement');
  const [requestTitle, setRequestTitle] = useState('');
  const [contactEmail, setContactEmail] = useState('');
  const [requestArea, setRequestArea] = useState<SupportRequestArea>('dashboard');
  const [requestImpact, setRequestImpact] = useState<SupportRequestSeverity>('idea');
  const [requestDescription, setRequestDescription] = useState('');
  const [includeDiagnostics, setIncludeDiagnostics] = useState(true);
  const [shareConsent, setShareConsent] = useState(false);
  const [requestNotice, setRequestNotice] = useState<string | null>(null);
  const [requestError, setRequestError] = useState<string | null>(null);
  const [requestSubmitting, setRequestSubmitting] = useState(false);

  const themeOptions = useMemo<Array<Option<ThemePreference>>>(
    () => [
      { value: 'light', label: t('light') },
      { value: 'dark', label: t('dark') },
      { value: 'system', label: t('system') },
    ],
    [t],
  );
  const swtOptions = useMemo<Array<Option<SwtUnit>>>(
    () => [
      { value: 'kPa', label: t('kpa') },
      { value: 'pF', label: t('pf') },
    ],
    [t],
  );
  const refreshOptions = useMemo<Array<Option<AutoRefreshPreference>>>(
    () => [
      { value: 'on', label: t('on') },
      { value: 'off', label: t('off') },
    ],
    [t],
  );
  const chartModeOptions = useMemo<Array<Option<AnalysisChartMode>>>(
    () => [
      { value: 'simple', label: tc('analysis.chartMode.simple') },
      { value: 'advanced', label: tc('analysis.chartMode.advanced') },
    ],
    [tc],
  );
  const requestTypeOptions = useMemo<Array<Option<UserRequestType>>>(
    () => [
      { value: 'bug', label: t('bugFix') },
      { value: 'improvement', label: t('featureRequest') },
    ],
    [t],
  );
  // Product change (owner decision): the detail-level setting only offers
  // Quick and Full. "Research" stays reachable as a per-layout floor in the
  // capture flow (see effectiveTemplateCode), just not as a user-selectable
  // preference here. journalDetailResearch stays in the locale files
  // deliberately (see displayPreferences.ts's legacy-mapping comment) so a
  // pre-existing translation isn't churned for a key that may still be
  // referenced elsewhere.
  const journalDetailOptions = useMemo<Array<Option<JournalDetailLevel>>>(
    () => [
      { value: 'farmer_quick', label: t('journalDetailQuick') },
      { value: 'full_record', label: t('journalDetailFull') },
    ],
    [t],
  );

  const updateTheme = (theme: ThemePreference) => {
    writeDisplayPreferences({ theme });
    applyThemePreference(theme);
  };

  const updateSwtUnit = (swtUnit: SwtUnit) => writeDisplayPreferences({ swtUnit });
  const updateJournalDetailLevel = (journalDetailLevel: JournalDetailLevel) =>
    writeDisplayPreferences({ journalDetailLevel });
  const updateChartMode = (analysisChartMode: AnalysisChartMode) => writeDisplayPreferences({ analysisChartMode });
  const updateRefresh = (dashboardAutoRefresh: AutoRefreshPreference) => writeDisplayPreferences({ dashboardAutoRefresh });
  const writeModules = (modules: ModulePreferences) => writeDisplayPreferences({ modules });
  const updateModule = (key: keyof ModulePreferences, enabled: boolean) => {
    setModuleNotice(null);
    setModuleError(null);
    writeModules({ ...preferences.modules, [key]: enabled });
  };
  const updateScheduler = async (enabled: boolean) => {
    // Authorization gate: a disabled attribute on the control is a UI
    // affordance, not authorization. This check is the actual gate — it
    // must sit in the same function that performs the mutating API call
    // below, not merely somewhere in this file (maintainer decision 4 / D5).
    // Fail closed while scope is still loading, per D5.
    if (!canWrite || scopeLoading) return;
    setModuleNotice(null);
    setModuleError(null);
    if (enabled) {
      writeModules({ ...preferences.modules, schedulerUi: true });
      return;
    }

    if (!preferences.modules.schedulerUi) return;
    if (!window.confirm(t('schedulerDisableConfirm'))) return;

    setSchedulerBusy(true);
    try {
      const result = await irrigationZonesAPI.disableAllSchedules();
      writeModules({ ...preferences.modules, schedulerUi: false });
      const count = result.disabledSchedules;
      setModuleNotice(t(
        count === 1 ? 'schedulerDisableSuccess_one' : 'schedulerDisableSuccess_other',
        { count },
      ));
    } catch (error) {
      setModuleError(getApiErrorMessage(error, t('schedulerDisableError')));
    } finally {
      setSchedulerBusy(false);
    }
  };

  // Module visibility (Phil, 2026-09-17): the Data view, Network, Gateway hub
  // and Field Journal are GATEWAY-level settings, not per-browser display
  // preferences -- every user of a gateway sees the same surface, and the choice
  // survives a browser change. The Field Journal one has to work this way
  // regardless: switching it off also stops the journal-v2 replication worker
  // contacting the cloud, which localStorage could never do. All four ride the
  // same PUT /api/system/settings -- and the same F20/F51 role gate -- as the
  // gateway time zone. A gateway predating a setting reports it absent, meaning
  // enabled.
  type GatewayModuleField =
    | 'dataModuleEnabled'
    | 'networkModuleEnabled'
    | 'gatewayHubModuleEnabled'
    | 'journalModuleEnabled';
  // Literal union rather than `string`: i18next's `t` is key-typed, so a typo in
  // a label key is a compile error here instead of a raw key rendered in the UI.
  type GatewayModuleLabelKey = 'dataModule' | 'networkModule' | 'gatewayHub' | 'journalModule';

  // A module the gateway has never had switched reads as absent; what absent
  // MEANS is the gateway's own business (osi-module-defaults, reported as
  // moduleDefaults), so this page reads it from the response instead of keeping
  // a copy that a customer branch would have to flip a second time. The final
  // `true` only covers a gateway older than that contract.
  // The Journal settings (the module switch and the detail level) belong to the hidden
  // user surface: shown only while the gateway reports its release gate open.
  // A failed settings request hides them too, even when SWR still holds an earlier open answer.
  const showJournalSettings = systemSettings?.journalUserSurface === true && !systemSettingsError;

  const gatewayModuleEnabled = (field: GatewayModuleField): boolean =>
    systemSettings?.[field] ?? systemSettings?.moduleDefaults?.[field] ?? true;

  const updateGatewayModule = async (field: GatewayModuleField, enabled: boolean) => {
    // Authorization gate: the control's disabled attribute is an affordance,
    // not authorization. This check sits in the same function that performs the
    // mutating call (maintainer decision 4 / D5), and fails closed while scope
    // is still resolving.
    if (!systemSettingsWritable) return;
    if (enabled === gatewayModuleEnabled(field)) return;
    setModuleNotice(null);
    setModuleError(null);
    setGatewayModuleBusy(true);
    try {
      const result = await systemSettingsAPI.update({ [field]: enabled });
      await mutateSystemSettings(
        (current) => ({
          ...current,
          gatewayTimezone: result.gatewayTimezone ?? current?.gatewayTimezone ?? '',
          dataModuleEnabled: result.dataModuleEnabled,
          networkModuleEnabled: result.networkModuleEnabled,
          gatewayHubModuleEnabled: result.gatewayHubModuleEnabled,
          journalModuleEnabled: result.journalModuleEnabled,
          journalUserSurface: result.journalUserSurface === true,
          moduleDefaults: result.moduleDefaults ?? current?.moduleDefaults,
          [field]: result[field] ?? enabled,
        }),
        { revalidate: false },
      );
    } catch (error) {
      setModuleError(getApiErrorMessage(error, t('moduleSaveError')));
    } finally {
      setGatewayModuleBusy(false);
    }
  };

  const gatewayModuleRow = (field: GatewayModuleField, labelKey: GatewayModuleLabelKey) => (
    <ModuleRow
      label={t(labelKey)}
      // Phil, 2026-09-17: all four carry an experimental marker for now.
      warning={t('experimentalOnly')}
      experimental
      enabled={gatewayModuleEnabled(field)}
      disabled={gatewayModuleBusy || !systemSettingsWritable}
      onChange={(enabled) => {
        void updateGatewayModule(field, enabled);
      }}
      onLabel={t('on')}
      offLabel={t('off')}
    />
  );

  const gatewayTimezone = gatewayTimezoneInput ?? systemSettings?.gatewayTimezone ?? '';
  const gatewayTimezoneValid = isValidTimeZone(gatewayTimezone.trim());
  const canSaveTimezone = gatewayTimezone.trim().length > 0 && gatewayTimezoneValid && !timezoneSaving && !applyingAllZones;

  const cacheTimezoneSettings = ({ zonesUpdated: _zonesUpdated, ...settings }: UpdateSystemSettingsResult) =>
    mutateSystemSettings(
      (current) => ({
        ...current,
        ...settings,
        journalUserSurface: settings.journalUserSurface === true,
      }),
      { revalidate: false },
    );

  const saveGatewayTimezone = async () => {
    if (!canSaveTimezone || !systemSettingsWritable) return;
    setTimezoneNotice(null);
    setTimezoneError(null);
    setTimezoneSaving(true);
    try {
      const result = await systemSettingsAPI.update({ gatewayTimezone: gatewayTimezone.trim() });
      setGatewayTimezoneInput(result.gatewayTimezone);
      await cacheTimezoneSettings(result);
      setTimezoneNotice(t('timeZoneSaved'));
    } catch (error) {
      setTimezoneError(getApiErrorMessage(error, t('timeZoneSaveError')));
    } finally {
      setTimezoneSaving(false);
    }
  };

  const applyTimezoneToAllZones = async () => {
    if (!canSaveTimezone || !systemSettingsWritable) return;
    if (!window.confirm(t('timeZoneApplyAllConfirm', { timezone: gatewayTimezone.trim() }))) return;
    setTimezoneNotice(null);
    setTimezoneError(null);
    setApplyingAllZones(true);
    try {
      const result = await systemSettingsAPI.update({ gatewayTimezone: gatewayTimezone.trim(), applyToAllZones: true });
      setGatewayTimezoneInput(result.gatewayTimezone);
      await cacheTimezoneSettings(result);
      const count = result.zonesUpdated;
      setTimezoneNotice(t(
        count === 1 ? 'timeZoneApplyAllSuccess_one' : 'timeZoneApplyAllSuccess_other',
        { count, timezone: result.gatewayTimezone },
      ));
    } catch (error) {
      setTimezoneError(getApiErrorMessage(error, t('timeZoneApplyAllError')));
    } finally {
      setApplyingAllZones(false);
    }
  };

  const canSubmitRequest =
    requestTitle.trim().length >= 3
    && requestDescription.trim().length >= 10
    && shareConsent
    && !requestSubmitting;

  const resetRequestForm = () => {
    setRequestType('improvement');
    setRequestTitle('');
    setContactEmail('');
    setRequestArea('dashboard');
    setRequestImpact('idea');
    setRequestDescription('');
    setIncludeDiagnostics(true);
    setShareConsent(false);
  };

  const submitUserRequest = async (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    if (!canSubmitRequest) return;

    const payload: SupportRequestCreateRequest = {
      type: requestType,
      title: requestTitle.trim(),
      contact_email: contactEmail.trim() || null,
      description: requestDescription.trim(),
      expected: null,
      actual: null,
      steps: null,
      area: requestArea,
      severity: requestImpact,
      consent_public: true,
      consent_diagnostics: includeDiagnostics,
      route: '/settings',
      current_route: '/settings',
    };

    setRequestSubmitting(true);
    setRequestNotice(null);
    setRequestError(null);
    try {
      await supportRequestsAPI.create(payload);
      setRequestNotice(t('requestSaved'));
      resetRequestForm();
    } catch (error) {
      setRequestError(getApiErrorMessage(error, t('requestError')));
    } finally {
      setRequestSubmitting(false);
    }
  };

  useEffect(() => {
    applyThemePreference(preferences.theme);
  }, [preferences.theme]);

  return (
    <div className="min-h-screen bg-[var(--bg)] text-[var(--text)]">
      <AppHeader username={username} onLogout={logout} showAdmin={!scopeLoading && isAdmin} />
      <main className="mx-auto max-w-5xl px-4 py-6 sm:px-6 lg:px-8">
        <h2 className="border-b border-[var(--border)] pb-4 text-2xl font-bold text-[var(--text)]">{t('title')}</h2>

        <Section title={t('languageTitle')}>
          <LanguageSwitcher
            menuAlign="left"
            triggerClassName="justify-start px-5 py-3 text-base"
          />
        </Section>

        <Section title={t('appearanceTitle')}>
          <SegmentedControl
            label={t('theme')}
            value={preferences.theme}
            options={themeOptions}
            onChange={updateTheme}
          />
        </Section>

        <Section title={t('unitsTitle')}>
          <div className="grid gap-5 sm:grid-cols-[minmax(0,1fr)_12rem] sm:items-end">
            <SegmentedControl
              label={t('swtUnit')}
              value={preferences.swtUnit}
              options={swtOptions}
              onChange={updateSwtUnit}
            />
            <div className="rounded-lg border border-[var(--border)] bg-[var(--surface)] px-4 py-3">
              <p className="text-xs font-bold uppercase tracking-wide text-[var(--text-tertiary)]">{t('swtSample')}</p>
              <p className="mt-2 text-2xl font-bold text-[var(--text)]">
                {formatSwtValue(30, preferences.swtUnit)}
              </p>
            </div>
          </div>
        </Section>

        <Section title={t('timeZoneTitle')}>
          <p className="text-sm text-[var(--text-secondary)]">{t('timeZoneDescription')}</p>
          <div className="mt-4 grid gap-4 sm:grid-cols-[minmax(0,20rem)_auto_auto] sm:items-end">
            <TimezoneInput
              id="gateway-timezone"
              label={t('timeZoneLabel')}
              value={gatewayTimezone}
              onChange={setGatewayTimezoneInput}
              disabled={timezoneSaving || applyingAllZones || !systemSettingsWritable}
            />
            <button
              type="button"
              onClick={() => { void saveGatewayTimezone(); }}
              disabled={!canSaveTimezone || !systemSettingsWritable}
              aria-disabled={!canSaveTimezone || !systemSettingsWritable}
              aria-describedby={systemSettingsWritable ? undefined : 'system-settings-admin-only-hint'}
              title={systemSettingsAdminOnlyTitle}
              className="min-h-11 rounded-lg bg-[var(--primary)] px-5 py-2 text-sm font-bold text-[var(--on-primary)] transition-colors hover:bg-[var(--primary-hover)] disabled:cursor-not-allowed disabled:opacity-50"
            >
              {timezoneSaving ? t('timeZoneSaving') : t('timeZoneSave')}
            </button>
            <button
              type="button"
              onClick={() => { void applyTimezoneToAllZones(); }}
              disabled={!canSaveTimezone || !systemSettingsWritable}
              aria-disabled={!canSaveTimezone || !systemSettingsWritable}
              aria-describedby={systemSettingsWritable ? undefined : 'system-settings-admin-only-hint'}
              title={systemSettingsAdminOnlyTitle}
              className="min-h-11 rounded-lg border border-[var(--border)] bg-[var(--surface)] px-5 py-2 text-sm font-bold text-[var(--text)] transition-colors hover:bg-[var(--secondary-bg)] disabled:cursor-not-allowed disabled:opacity-50"
            >
              {applyingAllZones ? t('timeZoneApplying') : t('timeZoneApplyAll')}
            </button>
          </div>
          {!systemSettingsWritable && (
            <p id="system-settings-admin-only-hint" className="mt-3 text-xs text-[var(--text-tertiary)]">{tc('adminOnly')}</p>
          )}
          {gatewayTimezone.trim().length > 0 && !gatewayTimezoneValid && (
            <p role="alert" className="mt-3 rounded-lg border border-[var(--error-bg)] bg-[var(--error-bg)] px-4 py-3 text-sm font-semibold text-[var(--error-text)]">
              {t('timeZoneInvalid')}
            </p>
          )}
          {systemSettingsError && (
            <p role="alert" className="mt-3 rounded-lg border border-[var(--error-bg)] bg-[var(--error-bg)] px-4 py-3 text-sm font-semibold text-[var(--error-text)]">
              {t('timeZoneLoadError')}
            </p>
          )}
          {timezoneNotice && (
            <p role="status" className="mt-3 rounded-lg border border-green-200 bg-green-50 px-4 py-3 text-sm font-semibold text-green-900">
              {timezoneNotice}
            </p>
          )}
          {timezoneError && (
            <p role="alert" className="mt-3 rounded-lg border border-[var(--error-bg)] bg-[var(--error-bg)] px-4 py-3 text-sm font-semibold text-[var(--error-text)]">
              {timezoneError}
            </p>
          )}
        </Section>

        <Section title={t('modulesTitle')}>
          <div className="grid gap-3">
            {!publicSimulatorBuild && <ModuleRow
              label={t('predictionAdvisory')}
              warning={t('predictionAdvisoryWarning')}
              experimental
              enabled={preferences.modules.predictionAdvisory}
              onChange={(enabled) => updateModule('predictionAdvisory', enabled)}
              onLabel={t('on')}
              offLabel={t('off')}
            />}
            <ModuleRow
              label={t('waterCard')}
              enabled={preferences.modules.waterCard}
              onChange={(enabled) => updateModule('waterCard', enabled)}
              onLabel={t('on')}
              offLabel={t('off')}
            />
            <ModuleRow
              label={t('irrigationSchedule')}
              enabled={preferences.modules.schedulerUi}
              disabled={schedulerBusy || !writable}
              onChange={(enabled) => {
                void updateScheduler(enabled);
              }}
              onLabel={t('on')}
              offLabel={t('off')}
            />
            {!scopeLoading && !canWrite && <ReadOnlyNotice scope="section" />}
            <ModuleRow
              label={t('valveControl')}
              enabled={preferences.modules.valveControl}
              onChange={(enabled) => updateModule('valveControl', enabled)}
              onLabel={t('on')}
              offLabel={t('off')}
            />
            <ModuleRow
              label={t('environmentCard')}
              enabled={preferences.modules.environment}
              onChange={(enabled) => updateModule('environment', enabled)}
              onLabel={t('on')}
              offLabel={t('off')}
            />
            {/*
              Gateway-level module switches (Phil, 2026-09-17). Appended after
              the per-browser rows above on purpose: several tests index the
              module rows positionally, and the established order is part of
              what those tests pin.
            */}
            {!publicSimulatorBuild && <>
              {gatewayModuleRow('dataModuleEnabled', 'dataModule')}
              {gatewayModuleRow('networkModuleEnabled', 'networkModule')}
              {gatewayModuleRow('gatewayHubModuleEnabled', 'gatewayHub')}
              {showJournalSettings && gatewayModuleRow('journalModuleEnabled', 'journalModule')}
            </>}
          </div>
          {moduleNotice && (
            <p role="status" className="mt-3 rounded-lg border border-green-200 bg-green-50 px-4 py-3 text-sm font-semibold text-green-900">
              {moduleNotice}
            </p>
          )}
          {moduleError && (
            <p role="alert" className="mt-3 rounded-lg border border-[var(--error-bg)] bg-[var(--error-bg)] px-4 py-3 text-sm font-semibold text-[var(--error-text)]">
              {moduleError}
            </p>
          )}
        </Section>

        <Section title={t('dataTitle')}>
          <SegmentedControl
            label={t('autoRefresh')}
            value={preferences.dashboardAutoRefresh}
            options={refreshOptions}
            onChange={updateRefresh}
          />
          <div className="mt-5">
            <SegmentedControl
              label={tc('analysis.chartMode.label')}
              value={preferences.analysisChartMode}
              options={chartModeOptions}
              onChange={updateChartMode}
            />
            <p className="mt-3 max-w-prose text-sm text-[var(--text-secondary)]">
              {tc('analysis.chartMode.help')}
            </p>
          </div>
        </Section>

        {!publicSimulatorBuild && showJournalSettings && <Section title={t('journalTitle')}>
          <SegmentedControl
            label={t('journalDetailLevel')}
            value={preferences.journalDetailLevel}
            options={journalDetailOptions}
            onChange={updateJournalDetailLevel}
          />
          <p className="mt-3 max-w-prose text-sm text-[var(--text-secondary)]">
            {t('journalDetailLevelHelp')}
          </p>
        </Section>}

        <Section title={t('userRequestTitle')}>
          <form onSubmit={submitUserRequest} className="space-y-4 rounded-lg border border-[var(--border)] bg-[var(--card)] p-4">
            <div className="grid gap-4 lg:grid-cols-[minmax(12rem,16rem)_minmax(12rem,1fr)_minmax(12rem,1fr)]">
              <SegmentedControl
                label={t('requestType')}
                value={requestType}
                options={requestTypeOptions}
                onChange={setRequestType}
              />
              <div>
                <FieldLabel htmlFor="user-request-title">{t('requestTitle')}</FieldLabel>
                <input
                  id="user-request-title"
                  value={requestTitle}
                  onChange={(event) => setRequestTitle(event.target.value)}
                  maxLength={80}
                  required
                  className="mt-2 min-h-11 w-full rounded-lg border border-[var(--border)] bg-[var(--surface)] px-3 py-2 text-[var(--text)]"
                />
              </div>
              <div>
                <FieldLabel htmlFor="user-request-email">{t('contactEmail')}</FieldLabel>
                <input
                  id="user-request-email"
                  type="email"
                  value={contactEmail}
                  onChange={(event) => setContactEmail(event.target.value)}
                  maxLength={254}
                  className="mt-2 min-h-11 w-full rounded-lg border border-[var(--border)] bg-[var(--surface)] px-3 py-2 text-[var(--text)]"
                />
              </div>
            </div>

            <div className="grid gap-4 sm:grid-cols-2">
              <div>
                <FieldLabel htmlFor="user-request-area">{t('requestArea')}</FieldLabel>
                <select
                  id="user-request-area"
                  value={requestArea}
                  onChange={(event) => setRequestArea(event.target.value as SupportRequestArea)}
                  className="mt-2 min-h-11 w-full rounded-lg border border-[var(--border)] bg-[var(--surface)] px-3 py-2 text-[var(--text)]"
                >
                  {REQUEST_AREAS.map((area) => (
                    <option key={area} value={area}>{t(`area_${area}`)}</option>
                  ))}
                </select>
              </div>
              <div>
                <FieldLabel htmlFor="user-request-impact">{t('requestImpact')}</FieldLabel>
                <select
                  id="user-request-impact"
                  value={requestImpact}
                  onChange={(event) => setRequestImpact(event.target.value as SupportRequestSeverity)}
                  className="mt-2 min-h-11 w-full rounded-lg border border-[var(--border)] bg-[var(--surface)] px-3 py-2 text-[var(--text)]"
                >
                  {REQUEST_IMPACTS.map((impact) => (
                    <option key={impact} value={impact}>{t(`impact_${impact}`)}</option>
                  ))}
                </select>
              </div>
            </div>

            <div>
              <FieldLabel htmlFor="user-request-description">{t('requestDescription')}</FieldLabel>
              <textarea
                id="user-request-description"
                value={requestDescription}
                onChange={(event) => setRequestDescription(event.target.value)}
                rows={7}
                maxLength={4000}
                required
                className="mt-2 w-full rounded-lg border border-[var(--border)] bg-[var(--surface)] px-3 py-2 text-[var(--text)]"
              />
            </div>

            <div className="flex flex-col gap-3 sm:flex-row sm:items-center sm:justify-between">
              <div className="space-y-2">
                <label className="flex items-center gap-2 text-sm font-medium text-[var(--text)]">
                  <input
                    type="checkbox"
                    checked={includeDiagnostics}
                    onChange={(event) => setIncludeDiagnostics(event.target.checked)}
                  />
                  {t('requestIncludeDiagnostics')}
                </label>
                <label className="flex items-center gap-2 text-sm font-medium text-[var(--text)]">
                  <input
                    type="checkbox"
                    checked={shareConsent}
                    onChange={(event) => setShareConsent(event.target.checked)}
                    required
                  />
                  {t('requestShareConsent')}
                </label>
              </div>

              <button
                type="submit"
                disabled={!canSubmitRequest}
                className="min-h-11 rounded-lg bg-[var(--primary)] px-5 py-3 text-sm font-bold text-[var(--on-primary)] transition-colors hover:bg-[var(--primary-hover)] disabled:cursor-not-allowed disabled:opacity-50"
              >
                {requestSubmitting ? t('requestSubmitting') : t('requestSubmit')}
              </button>
            </div>

            {requestNotice && (
              <p role="status" className="rounded-lg border border-amber-300 bg-amber-50 px-4 py-3 text-sm font-semibold text-amber-900">
                {requestNotice}
              </p>
            )}
            {requestError && (
              <p role="alert" className="rounded-lg border border-[var(--error-bg)] bg-[var(--error-bg)] px-4 py-3 text-sm font-semibold text-[var(--error-text)]">
                {requestError}
              </p>
            )}
          </form>
        </Section>
      </main>
    </div>
  );
}
