// @vitest-environment jsdom
import '@testing-library/jest-dom/vitest';
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { MemoryRouter } from 'react-router-dom';
import { SWRConfig, useSWRConfig } from 'swr';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { irrigationZonesAPI, supportRequestsAPI } from '../../services/api';
import { readDisplayPreferences } from '../../utils/displayPreferences';
import { SettingsPage } from '../SettingsPage';

const apiMocks = vi.hoisted(() => ({
  disableAllSchedules: vi.fn(),
  createSupportRequest: vi.fn(),
  getSystemSettings: vi.fn(),
  updateSystemSettings: vi.fn(),
}));

// Maintainer decision 4 (S6): SettingsPage now gates its one mutating control
// (the irrigation-schedule module toggle) on useScope()'s canWrite, fail-closed
// per D5. Without this mock, useScope() falls back to the module's CLOSED_SCOPE
// default (canWrite: false) because these tests render SettingsPage without a
// ScopeProvider, which would silently turn every scheduler-mutation test below
// into an assertion that the (now-correct) authorization gate blocks the call —
// not what those tests are about. A writable scope is the pre-existing implicit
// assumption this suite made before Settings had any scope awareness at all.
const scopeMocks = vi.hoisted(() => ({
  scopeState: {
    loading: false,
    resolved: true,
    isScoped: false,
    role: 'admin' as const,
    canWrite: true,
    isAdmin: false,
    zoneWritable: vi.fn(() => true),
    profile: null,
    error: null,
    retry: vi.fn(),
  },
}));

vi.mock('../../contexts/ScopeContext', () => ({
  useScope: () => scopeMocks.scopeState,
}));

// The app header has its own tests (B5SharedHeaders); here it is a stand-in that
// exposes the props SettingsPage hands it.
vi.mock('../../components/AppHeader', () => ({
  AppHeader: ({ username, showAdmin }: { username: string | null; showAdmin?: boolean }) => (
    <header data-testid="app-header" data-username={username ?? ''} data-admin={String(Boolean(showAdmin))}>
      <h1>Open Smart Irrigation</h1>
    </header>
  ),
}));
vi.mock('../../contexts/AuthContext', () => ({
  useAuth: () => ({ username: 'field-admin', logout: vi.fn() }),
}));

vi.mock('../../services/api', () => ({
  irrigationZonesAPI: {
    disableAllSchedules: apiMocks.disableAllSchedules,
  },
  supportRequestsAPI: {
    create: apiMocks.createSupportRequest,
  },
  systemSettingsAPI: {
    get: apiMocks.getSystemSettings,
    update: apiMocks.updateSystemSettings,
  },
  getApiErrorMessage: (error: unknown, fallback: string) => (
    error instanceof Error && error.message ? error.message : fallback
  ),
}));

const i18nMock = vi.hoisted(() => ({
  language: 'en',
  changeLanguage: vi.fn((code: string) => {
    i18nMock.language = code;
    window.localStorage.setItem('i18n_language', code);
    return Promise.resolve();
  }),
}));

vi.mock('react-i18next', () => ({
  initReactI18next: {
    type: '3rdParty',
    init: vi.fn(),
  },
  useTranslation: () => ({
    i18n: i18nMock,
    t: (key: string, options?: Record<string, unknown> | string) => {
      const map: Record<string, string> = {
        title: 'Settings',
        backToDashboard: 'Back to dashboard',
        languageTitle: 'Language',
        appearanceTitle: 'Appearance',
        theme: 'Theme',
        light: 'Light',
        dark: 'Dark',
        system: 'System',
        unitsTitle: 'Units & Display',
        swtUnit: 'Soil water tension unit',
        kpa: 'kPa',
        pf: 'pF',
        swtSample: 'SWT sample',
        timeZoneTitle: 'Time zone',
        timeZoneDescription: 'Sets the default time zone for newly created zones and the fallback used when a zone has none. Existing zones keep their own time zone unless you apply this one to all of them.',
        timeZoneLabel: 'Gateway time zone',
        timeZoneSave: 'Save',
        timeZoneSaving: 'Saving...',
        timeZoneSaved: 'Time zone saved',
        timeZoneInvalid: 'Enter a valid IANA time zone (e.g. Europe/Rome)',
        timeZoneSaveError: 'Could not save the time zone',
        timeZoneLoadError: 'Could not load the time zone setting',
        timeZoneApplyAll: 'Apply to all zones',
        timeZoneApplying: 'Applying...',
        timeZoneApplyAllConfirm: "Set every zone's time zone to {{timezone}}? Zones with a different time zone will be overridden.",
        timeZoneApplyAllSuccess_one: 'Updated {{count}} zone to {{timezone}}.',
        timeZoneApplyAllSuccess_other: 'Updated {{count}} zones to {{timezone}}.',
        timeZoneApplyAllError: 'Could not apply the time zone to all zones',
        modulesTitle: 'Modules',
        predictionAdvisory: 'Prediction advisory',
        predictionAdvisoryWarning: 'Experimental, do not use for production!',
        waterCard: 'Water balance',
        environmentCard: 'Environment & weather forecast',
        irrigationSchedule: 'Irrigation schedule',
        valveControl: 'Valve control',
        dataModule: 'Data view',
        networkModule: 'Network',
        gatewayHub: 'Gateway',
        journalModule: 'Field journal',
        journalModuleSaveError: 'Could not change the journal module',
        moduleSaveError: 'Could not change the module',
        experimentalOnly: 'Experimental only',
        schedulerDisableConfirm: 'Disable all active irrigation schedules before hiding this module?',
        schedulerDisableSuccess_one: 'Disabled {{count}} active schedule.',
        schedulerDisableSuccess_other: 'Disabled {{count}} active schedules.',
        schedulerDisableError: 'Could not disable irrigation schedules',
        dataTitle: 'Data & Refresh',
        autoRefresh: 'Auto-refresh dashboard',
        journalTitle: 'Journal',
        journalDetailLevel: 'Detail level',
        journalDetailLevelHelp: 'How much detail do you record? You can change this any time.',
        journalDetailQuick: 'Quick',
        journalDetailFull: 'Full',
        journalDetailResearch: 'Research',
        userRequestTitle: 'User request',
        requestType: 'Request type',
        bugFix: 'Bug fix',
        featureRequest: 'Feature request',
        requestTitle: 'Title',
        contactEmail: 'Email address (optional)',
        requestArea: 'Area',
        requestImpact: 'Impact',
        requestDescription: 'Description',
        requestShareConsent: 'May be shared publicly without private farm details.',
        requestIncludeDiagnostics: 'Include diagnostics',
        requestSubmit: 'Save request',
        requestSubmitting: 'Saving...',
        requestSaved: 'Saved, waiting for internet',
        requestError: 'Could not save request',
        area_dashboard: 'Dashboard',
        area_history: 'History',
        area_analysis: 'Analysis',
        area_watering: 'Watering',
        area_devices: 'Devices',
        area_sync: 'Sync',
        area_system: 'System',
        area_other: 'Other',
        impact_cant_work: 'Cannot work',
        impact_workaround: 'Workaround available',
        impact_annoying: 'Annoying',
        impact_idea: 'Idea',
        on: 'On',
        off: 'Off',
        adminOnly: 'Admin only',
      };
      let result = map[key] ?? key;
      if (typeof options === 'object' && options) {
        for (const [placeholder, value] of Object.entries(options)) {
          result = result.split(`{{${placeholder}}}`).join(String(value));
        }
      }
      return result;
    },
  }),
}));

function renderSettings() {
  render(
    <SWRConfig value={{ provider: () => new Map(), dedupingInterval: 0 }}>
      <MemoryRouter>
        <SettingsPage />
      </MemoryRouter>
    </SWRConfig>,
  );
}

// EB17: the Journal settings (the module switch and the detail level) belong to the hidden Journal
// surface. They appear only when the gateway reports its release gate open; a stored preference
// alone never shows them. Tests of those controls open the gate this way.
function openJournalGate() {
  apiMocks.getSystemSettings.mockResolvedValue({
    gatewayTimezone: 'UTC',
    dataModuleEnabled: true,
    networkModuleEnabled: true,
    gatewayHubModuleEnabled: true,
    journalModuleEnabled: true,
    journalUserSurface: true,
  });
}

beforeEach(() => {
  window.localStorage.clear();
  document.documentElement.removeAttribute('data-theme');
  i18nMock.language = 'en';
  i18nMock.changeLanguage.mockClear();
  apiMocks.disableAllSchedules.mockReset();
  apiMocks.disableAllSchedules.mockResolvedValue({ disabledSchedules: 0 });
  apiMocks.createSupportRequest.mockReset();
  apiMocks.createSupportRequest.mockResolvedValue({ request_id: 'local-1', local_status: 'QUEUED' });
  apiMocks.getSystemSettings.mockReset();
  apiMocks.getSystemSettings.mockResolvedValue({
    gatewayTimezone: 'UTC',
    dataModuleEnabled: true,
    networkModuleEnabled: true,
    gatewayHubModuleEnabled: true,
    journalModuleEnabled: true,
  });
  apiMocks.updateSystemSettings.mockReset();
  // Reset the shared useScope() mock to this suite's original default
  // (writable, non-scoped, role admin but isAdmin false — see the comment
  // above scopeMocks) so tests that mutate it for the F20 role-gating
  // matrix below don't leak state into unrelated tests.
  Object.assign(scopeMocks.scopeState, {
    loading: false,
    resolved: true,
    isScoped: false,
    role: 'admin',
    canWrite: true,
    isAdmin: false,
    error: null,
  });
});

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

describe('SettingsPage', () => {
  it('uses the shared app header and titles the page with an h2 inside main', () => {
    renderSettings();
    const header = screen.getByTestId('app-header');
    expect(header).toHaveAttribute('data-username', 'field-admin');
    expect(screen.getAllByRole('heading', { level: 1 })).toHaveLength(1);
    const title = screen.getByRole('heading', { name: 'Settings', level: 2 });
    expect(screen.getByRole('main')).toContainElement(title);
    expect(screen.getByRole('heading', { name: 'Language', level: 3 })).toBeInTheDocument();
    expect(screen.getByRole('heading', { name: 'Appearance', level: 3 })).toBeInTheDocument();
    expect(screen.getByRole('main')).not.toContainElement(header);
    expect(screen.queryByRole('link', { name: 'Back to dashboard' })).not.toBeInTheDocument();
  });

  it('offers admin destinations in the header only to a resolved admin', () => {
    scopeMocks.scopeState.isAdmin = true;
    const { unmount } = render(<SWRConfig value={{ provider: () => new Map(), dedupingInterval: 0 }}><MemoryRouter><SettingsPage /></MemoryRouter></SWRConfig>);
    expect(screen.getByTestId('app-header')).toHaveAttribute('data-admin', 'true');
    unmount();
    scopeMocks.scopeState.loading = true;
    render(<SWRConfig value={{ provider: () => new Map(), dedupingInterval: 0 }}><MemoryRouter><SettingsPage /></MemoryRouter></SWRConfig>);
    expect(screen.getByTestId('app-header')).toHaveAttribute('data-admin', 'false');
  });

  it('stores the Data chart mode per browser, Simple by default', () => {
    renderSettings();
    const simple = screen.getByRole('button', { name: 'analysis.chartMode.simple' });
    const advanced = screen.getByRole('button', { name: 'analysis.chartMode.advanced' });
    expect(simple).toHaveAttribute('aria-pressed', 'true');
    expect(advanced).toHaveAttribute('aria-pressed', 'false');
    expect(screen.getByText('analysis.chartMode.help')).toBeInTheDocument();

    fireEvent.click(advanced);
    expect(window.localStorage.getItem('osi.display.analysisChartMode')).toBe('advanced');
    expect(readDisplayPreferences().analysisChartMode).toBe('advanced');
    expect(screen.getByRole('button', { name: 'analysis.chartMode.advanced' })).toHaveAttribute('aria-pressed', 'true');

    fireEvent.click(screen.getByRole('button', { name: 'analysis.chartMode.simple' }));
    expect(readDisplayPreferences().analysisChartMode).toBe('simple');
  });

  it('renders the Stage A settings sections and controls', () => {
    renderSettings();

    expect(screen.getByRole('heading', { name: 'Language' })).toBeInTheDocument();
    expect(screen.getByRole('heading', { name: 'Appearance' })).toBeInTheDocument();
    expect(screen.getByRole('heading', { name: 'Units & Display' })).toBeInTheDocument();
    expect(screen.getByRole('heading', { name: 'Time zone' })).toBeInTheDocument();
    expect(screen.getByRole('heading', { name: 'Modules' })).toBeInTheDocument();
    expect(screen.getByRole('heading', { name: 'Data & Refresh' })).toBeInTheDocument();
    expect(screen.getByRole('heading', { name: 'User request' })).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Light' })).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Dark' })).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'System' })).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'kPa' })).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'pF' })).toBeInTheDocument();
    expect(screen.getAllByRole('button', { name: 'On' }).length).toBeGreaterThan(0);
    expect(screen.getAllByRole('button', { name: 'Off' }).length).toBeGreaterThan(0);
    expect(screen.queryByText('Dashboard density')).not.toBeInTheDocument();
    expect(screen.queryByText('Gateway-wide display and operational defaults.')).not.toBeInTheDocument();
    expect(screen.queryByText('Choose the language for this browser. The saved language continues to use the existing i18next setting.')).not.toBeInTheDocument();
    expect(screen.queryByText('Dark mode updates the application shell and dashboard surfaces in this browser.')).not.toBeInTheDocument();
    expect(screen.queryByText('Show dendrometer irrigation recommendation banners.')).not.toBeInTheDocument();
    expect(screen.queryByText('Controls only dashboard refresh behavior in this browser. It does not change sensor uplink intervals or irrigation scheduler cadence.')).not.toBeInTheDocument();
    expect(screen.queryByText('Field requests')).not.toBeInTheDocument();
  });

  it('changes language through the settings page switcher', () => {
    renderSettings();

    fireEvent.click(screen.getByRole('button', { name: 'English' }));
    fireEvent.click(screen.getByRole('menuitem', { name: 'Deutsch' }));

    expect(i18nMock.changeLanguage).toHaveBeenCalledWith('de-CH');
    expect(window.localStorage.getItem('i18n_language')).toBe('de-CH');
  });

  it('persists SWT display unit and updates the visible sample', () => {
    renderSettings();

    expect(screen.getByText('30.0 kPa')).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'pF' }));

    expect(readDisplayPreferences().swtUnit).toBe('pF');
    expect(screen.getByText('2.48 pF')).toBeInTheDocument();

    fireEvent.click(screen.getByRole('button', { name: 'kPa' }));
    expect(readDisplayPreferences().swtUnit).toBe('kPa');
    expect(screen.getByText('30.0 kPa')).toBeInTheDocument();
  });

  it('persists theme selection and reapplies it across a reload simulation', () => {
    renderSettings();

    fireEvent.click(screen.getByRole('button', { name: 'Dark' }));

    expect(document.documentElement.dataset.theme).toBe('dark');
    expect(readDisplayPreferences().theme).toBe('dark');

    cleanup();
    document.documentElement.removeAttribute('data-theme');
    renderSettings();

    expect(document.documentElement.dataset.theme).toBe('dark');
  });

  it('renders the journal detail level control with exactly Quick and Full (no Research)', async () => {
    openJournalGate();
    renderSettings();

    const journal = await screen.findByRole('region', { name: 'Journal' });
    expect(within(journal).getByRole('button', { name: 'Quick' })).toBeInTheDocument();
    expect(within(journal).getByRole('button', { name: 'Full' })).toBeInTheDocument();
    expect(within(journal).queryByRole('button', { name: 'Research' })).not.toBeInTheDocument();
    expect(within(journal).getByRole('button', { name: 'Quick' })).toHaveAttribute('aria-pressed', 'true');
    expect(within(journal).getByText('How much detail do you record? You can change this any time.'))
      .toBeInTheDocument();
  });

  it('persists the selected journal detail level preference', async () => {
    openJournalGate();
    renderSettings();

    const journal = await screen.findByRole('region', { name: 'Journal' });
    fireEvent.click(within(journal).getByRole('button', { name: 'Full' }));

    expect(readDisplayPreferences().journalDetailLevel).toBe('full_record');
    expect(window.localStorage.getItem('osi.journal.detailLevel')).toBe('full_record');
    expect(within(journal).getByRole('button', { name: 'Full' })).toHaveAttribute('aria-pressed', 'true');
    expect(within(journal).getByRole('button', { name: 'Quick' })).toHaveAttribute('aria-pressed', 'false');
  });

  // Research was dropped as a selectable setting, but a pre-existing install
  // may still have it stored — it must resolve to Full (the closest
  // surviving option), never crash or leave nothing selected.
  it('maps a legacy stored research_observation preference to Full', async () => {
    openJournalGate();
    window.localStorage.setItem('osi.journal.detailLevel', 'research_observation');
    renderSettings();

    const journal = await screen.findByRole('region', { name: 'Journal' });
    expect(within(journal).getByRole('button', { name: 'Full' })).toHaveAttribute('aria-pressed', 'true');
    expect(within(journal).getByRole('button', { name: 'Quick' })).toHaveAttribute('aria-pressed', 'false');
  });

  // EB17: a stored opt-in does not bring the Journal settings back. The gateway's release gate decides,
  // and the stored preference row is left alone (this page never writes it unless the switch is shown).
  it('hides the journal switch and the detail level for a stored opt-in while the release gate is closed', async () => {
    apiMocks.getSystemSettings.mockResolvedValue({
      gatewayTimezone: 'UTC',
      dataModuleEnabled: true,
      networkModuleEnabled: true,
      gatewayHubModuleEnabled: true,
      journalModuleEnabled: true,
      journalUserSurface: false,
    });
    renderSettings();
    await waitFor(() => expect(apiMocks.getSystemSettings).toHaveBeenCalled());
    // Let the settings response settle before judging absence.
    await new Promise((resolve) => setTimeout(resolve, 0));

    expect(screen.queryByRole('region', { name: 'Journal' })).not.toBeInTheDocument();
    const moduleRows = within(screen.getByRole('region', { name: 'Modules' })).getAllByRole('group');
    expect(moduleRows).toHaveLength(8);
    expect(moduleRows.some((row) => row.textContent?.includes('Field journal'))).toBe(false);
    expect(apiMocks.updateSystemSettings).not.toHaveBeenCalled();
  });

  // SWR keeps the last successful answer next to a later error. A cached open gate must not keep the
  // Journal settings on screen once a revalidation has failed.
  it('hides the journal switch and the detail level when a revalidation fails after an open answer', async () => {
    function RevalidateSettings() {
      const { mutate } = useSWRConfig();
      return <button type="button" onClick={() => { void mutate('/api/system/settings').catch(() => undefined); }}>revalidate-settings</button>;
    }
    openJournalGate();
    render(
      <SWRConfig value={{ provider: () => new Map(), dedupingInterval: 0 }}>
        <MemoryRouter>
          <SettingsPage />
          <RevalidateSettings />
        </MemoryRouter>
      </SWRConfig>,
    );
    await screen.findByRole('region', { name: 'Journal' });
    expect(within(screen.getByRole('region', { name: 'Modules' })).getAllByRole('group')).toHaveLength(9);

    apiMocks.getSystemSettings.mockReset();
    apiMocks.getSystemSettings.mockRejectedValue(new Error('gateway unreachable'));
    fireEvent.click(screen.getByRole('button', { name: 'revalidate-settings' }));

    await waitFor(() => expect(screen.queryByRole('region', { name: 'Journal' })).not.toBeInTheDocument());
    expect(within(screen.getByRole('region', { name: 'Modules' })).getAllByRole('group')).toHaveLength(8);
  });

  it('shows the journal switch only when the gateway reports the release gate open', async () => {
    openJournalGate();
    renderSettings();

    await waitFor(() => {
      const moduleRows = within(screen.getByRole('region', { name: 'Modules' })).getAllByRole('group');
      expect(moduleRows).toHaveLength(9);
      expect(moduleRows[8].textContent).toContain('Field journal');
    });
  });

  it('exposes the intended module defaults and warning copy', () => {
    renderSettings();

    const modules = screen.getByRole('region', { name: 'Modules' });

    expect(within(modules).getByText('Prediction advisory')).toBeInTheDocument();
    expect(within(modules).getByText('Experimental, do not use for production!')).toBeInTheDocument();
    const moduleRows = within(modules).getAllByRole('group');
    expect(moduleRows).toHaveLength(8);
    expect(moduleRows.map((row) => row.textContent)).toEqual([
      expect.stringContaining('Prediction advisory'),
      expect.stringContaining('Water balance'),
      expect.stringContaining('Irrigation schedule'),
      expect.stringContaining('Valve control'),
      expect.stringContaining('Environment & weather forecast'),
      expect.stringContaining('Data view'),
      expect.stringContaining('Network'),
      expect.stringContaining('Gateway'),
    ]);
    expect(within(moduleRows[0]).getByRole('button', { name: 'Off' })).toHaveAttribute('aria-pressed', 'true');
    expect(within(moduleRows[1]).getByRole('button', { name: 'On' })).toHaveAttribute('aria-pressed', 'true');
    expect(within(moduleRows[2]).getByRole('button', { name: 'On' })).toHaveAttribute('aria-pressed', 'true');
    expect(within(moduleRows[3]).getByRole('button', { name: 'On' })).toHaveAttribute('aria-pressed', 'true');
    expect(within(moduleRows[4]).getByRole('button', { name: 'On' })).toHaveAttribute('aria-pressed', 'true');
    // Defaults on main: everything visible. Customer branches flip these.
    expect(within(moduleRows[5]).getByRole('button', { name: 'On' })).toHaveAttribute('aria-pressed', 'true');
    expect(within(moduleRows[6]).getByRole('button', { name: 'On' })).toHaveAttribute('aria-pressed', 'true');
    expect(within(moduleRows[7]).getByRole('button', { name: 'On' })).toHaveAttribute('aria-pressed', 'true');
  });

  // Phil, 2026-09-17: each of the gateway-level modules carries an
  // "experimental only" marker, styled like the prediction-advisory badge.
  it('marks the three gateway-level modules shown by default experimental and no others', () => {
    renderSettings();

    const moduleRows = within(screen.getByRole('region', { name: 'Modules' })).getAllByRole('group');
    for (const index of [5, 6, 7]) {
      expect(within(moduleRows[index]).getByText('Experimental only')).toBeInTheDocument();
    }
    for (const index of [0, 1, 2, 3, 4]) {
      expect(within(moduleRows[index]).queryByText('Experimental only')).not.toBeInTheDocument();
    }
    // The prediction advisory keeps its own, stronger warning.
    expect(within(moduleRows[0]).getByText('Experimental, do not use for production!')).toBeInTheDocument();
  });

  it('persists display-only module toggles locally', () => {
    renderSettings();

    const modules = screen.getByRole('region', { name: 'Modules' });
    const moduleRows = within(modules).getAllByRole('group');
    fireEvent.click(within(moduleRows[0]).getByRole('button', { name: 'On' }));
    fireEvent.click(within(moduleRows[1]).getByRole('button', { name: 'Off' }));
    fireEvent.click(within(moduleRows[4]).getByRole('button', { name: 'Off' }));

    expect(readDisplayPreferences().modules).toEqual({
      predictionAdvisory: true,
      waterCard: false,
      environment: false,
      schedulerUi: true,
      valveControl: true,
    });
    expect(irrigationZonesAPI.disableAllSchedules).not.toHaveBeenCalled();
  });

  // Promoted from per-browser preferences to gateway settings (Phil,
  // 2026-09-17): every user of a gateway sees the same surface.
  it.each([
    [5, 'dataModuleEnabled'],
    [6, 'networkModuleEnabled'],
    [7, 'gatewayHubModuleEnabled'],
  ])('writes module row %i through the gateway settings API, not localStorage', async (index, field) => {
    apiMocks.updateSystemSettings.mockResolvedValueOnce({
      gatewayTimezone: 'UTC',
      zonesUpdated: 0,
      dataModuleEnabled: true,
      networkModuleEnabled: true,
      gatewayHubModuleEnabled: true,
      journalModuleEnabled: true,
      [field]: false,
    });
    renderSettings();

    const moduleRows = within(screen.getByRole('region', { name: 'Modules' })).getAllByRole('group');
    fireEvent.click(within(moduleRows[index as number]).getByRole('button', { name: 'Off' }));

    await waitFor(() => expect(apiMocks.updateSystemSettings).toHaveBeenCalledWith({ [field as string]: false }));
    expect(window.localStorage.getItem('osi.modules.data')).toBeNull();
    expect(window.localStorage.getItem('osi.modules.network')).toBeNull();
    expect(window.localStorage.getItem('osi.modules.gatewayHub')).toBeNull();
    expect(window.localStorage.getItem('osi.modules.journal')).toBeNull();
    // A gateway-level write must not disturb the per-browser module prefs.
    expect(readDisplayPreferences().modules.waterCard).toBe(true);
    expect(irrigationZonesAPI.disableAllSchedules).not.toHaveBeenCalled();
  });

  it('writes the journal switch through the gateway settings API only while the release gate is open', async () => {
    openJournalGate();
    apiMocks.updateSystemSettings.mockResolvedValueOnce({
      gatewayTimezone: 'UTC',
      zonesUpdated: 0,
      dataModuleEnabled: true,
      networkModuleEnabled: true,
      gatewayHubModuleEnabled: true,
      journalModuleEnabled: false,
      journalUserSurface: true,
    });
    renderSettings();

    await waitFor(() => expect(within(screen.getByRole('region', { name: 'Modules' })).getAllByRole('group')).toHaveLength(9));
    const moduleRows = within(screen.getByRole('region', { name: 'Modules' })).getAllByRole('group');
    fireEvent.click(within(moduleRows[8]).getByRole('button', { name: 'Off' }));

    await waitFor(() => expect(apiMocks.updateSystemSettings).toHaveBeenCalledWith({ journalModuleEnabled: false }));
    expect(window.localStorage.getItem('osi.modules.journal')).toBeNull();
  });

  it('hides the journal when a successful module write omits the release gate', async () => {
    openJournalGate();
    apiMocks.updateSystemSettings.mockResolvedValueOnce({
      gatewayTimezone: 'UTC',
      zonesUpdated: 0,
      dataModuleEnabled: false,
      networkModuleEnabled: true,
      gatewayHubModuleEnabled: true,
      journalModuleEnabled: true,
    });
    renderSettings();

    await screen.findByRole('region', { name: 'Journal' });
    const modules = screen.getByRole('region', { name: 'Modules' });
    const rows = within(modules).getAllByRole('group');
    const dataOff = within(rows[5]).getByRole('button', { name: 'Off' });
    fireEvent.click(dataOff);

    await waitFor(() => expect(dataOff).toHaveAttribute('aria-pressed', 'true'));
    expect(screen.queryByRole('region', { name: 'Journal' })).not.toBeInTheDocument();
    expect(within(modules).getAllByRole('group')).toHaveLength(8);
    expect(apiMocks.updateSystemSettings).toHaveBeenCalledWith({ dataModuleEnabled: false });
  });

  it('reflects modules already switched off on the gateway', async () => {
    apiMocks.getSystemSettings.mockResolvedValue({
      gatewayTimezone: 'UTC',
      dataModuleEnabled: false,
      networkModuleEnabled: false,
      gatewayHubModuleEnabled: false,
      journalModuleEnabled: false,
    });
    renderSettings();

    await waitFor(() => {
      const moduleRows = within(screen.getByRole('region', { name: 'Modules' })).getAllByRole('group');
      for (const index of [5, 6, 7]) {
        expect(within(moduleRows[index]).getByRole('button', { name: 'Off' })).toHaveAttribute('aria-pressed', 'true');
      }
    });
  });

  it('treats a gateway that predates the module settings as everything on', async () => {
    apiMocks.getSystemSettings.mockResolvedValue({ gatewayTimezone: 'UTC' });
    renderSettings();

    await waitFor(() => {
      const moduleRows = within(screen.getByRole('region', { name: 'Modules' })).getAllByRole('group');
      for (const index of [5, 6, 7]) {
        expect(within(moduleRows[index]).getByRole('button', { name: 'On' })).toHaveAttribute('aria-pressed', 'true');
      }
    });
  });

  it('blocks every gateway module switch for a non-admin on a scoped install', () => {
    Object.assign(scopeMocks.scopeState, { isScoped: true, isAdmin: false, canWrite: true });
    renderSettings();

    const moduleRows = within(screen.getByRole('region', { name: 'Modules' })).getAllByRole('group');
    for (const index of [5, 6, 7]) {
      fireEvent.click(within(moduleRows[index]).getByRole('button', { name: 'Off' }));
    }

    expect(apiMocks.updateSystemSettings).not.toHaveBeenCalled();
  });

  it('does not hide irrigation schedules when the disable confirmation is cancelled', () => {
    vi.spyOn(window, 'confirm').mockReturnValue(false);
    renderSettings();

    const modules = screen.getByRole('region', { name: 'Modules' });
    const schedulerRow = within(modules).getAllByRole('group')[2];
    fireEvent.click(within(schedulerRow).getByRole('button', { name: 'Off' }));

    expect(irrigationZonesAPI.disableAllSchedules).not.toHaveBeenCalled();
    expect(readDisplayPreferences().modules.schedulerUi).toBe(true);
    expect(within(schedulerRow).getByRole('button', { name: 'On' })).toHaveAttribute('aria-pressed', 'true');
  });

  it('disables all active schedules before hiding the irrigation schedule module', async () => {
    vi.spyOn(window, 'confirm').mockReturnValue(true);
    apiMocks.disableAllSchedules.mockResolvedValueOnce({ disabledSchedules: 3 });
    renderSettings();

    const modules = screen.getByRole('region', { name: 'Modules' });
    const schedulerRow = within(modules).getAllByRole('group')[2];
    fireEvent.click(within(schedulerRow).getByRole('button', { name: 'Off' }));

    await waitFor(() => expect(irrigationZonesAPI.disableAllSchedules).toHaveBeenCalledTimes(1));
    expect(await screen.findByText('Disabled 3 active schedules.')).toBeInTheDocument();
    expect(readDisplayPreferences().modules.schedulerUi).toBe(false);
    expect(within(schedulerRow).getByRole('button', { name: 'Off' })).toHaveAttribute('aria-pressed', 'true');
  });

  it('keeps the irrigation schedule module visible when backend deactivation fails', async () => {
    vi.spyOn(window, 'confirm').mockReturnValue(true);
    apiMocks.disableAllSchedules.mockRejectedValueOnce(new Error('edge offline'));
    renderSettings();

    const modules = screen.getByRole('region', { name: 'Modules' });
    const schedulerRow = within(modules).getAllByRole('group')[2];
    fireEvent.click(within(schedulerRow).getByRole('button', { name: 'Off' }));

    expect(await screen.findByText('edge offline')).toBeInTheDocument();
    expect(readDisplayPreferences().modules.schedulerUi).toBe(true);
    expect(within(schedulerRow).getByRole('button', { name: 'On' })).toHaveAttribute('aria-pressed', 'true');
  });

  it('reenables the irrigation schedule module without touching schedules', () => {
    window.localStorage.setItem('osi.modules.schedulerUi', 'false');
    renderSettings();

    const modules = screen.getByRole('region', { name: 'Modules' });
    const schedulerRow = within(modules).getAllByRole('group')[2];
    fireEvent.click(within(schedulerRow).getByRole('button', { name: 'On' }));

    expect(irrigationZonesAPI.disableAllSchedules).not.toHaveBeenCalled();
    expect(readDisplayPreferences().modules.schedulerUi).toBe(true);
    expect(within(schedulerRow).getByRole('button', { name: 'On' })).toHaveAttribute('aria-pressed', 'true');
  });

  it('keeps a module on and surfaces the error when the gateway write fails', async () => {
    apiMocks.updateSystemSettings.mockRejectedValueOnce(new Error('gateway offline'));
    renderSettings();

    const moduleRows = within(screen.getByRole('region', { name: 'Modules' })).getAllByRole('group');
    fireEvent.click(within(moduleRows[5]).getByRole('button', { name: 'Off' }));

    expect(await screen.findByText('gateway offline')).toBeInTheDocument();
    const stillThere = within(screen.getByRole('region', { name: 'Modules' })).getAllByRole('group')[5];
    expect(within(stillThere).getByRole('button', { name: 'On' })).toHaveAttribute('aria-pressed', 'true');
  });

  it('submits user requests through the improvement request API with all required fields', async () => {
    renderSettings();

    const userRequest = screen.getByRole('region', { name: 'User request' });
    fireEvent.click(within(userRequest).getByRole('button', { name: 'Bug fix' }));
    fireEvent.change(within(userRequest).getByLabelText('Title'), {
      target: { value: 'Water balance layout breaks' },
    });
    fireEvent.change(within(userRequest).getByLabelText('Email address (optional)'), {
      target: { value: 'farmer@example.com' },
    });
    fireEvent.change(within(userRequest).getByLabelText('Area'), {
      target: { value: 'dashboard' },
    });
    fireEvent.change(within(userRequest).getByLabelText('Impact'), {
      target: { value: 'annoying' },
    });
    fireEvent.change(within(userRequest).getByLabelText('Description'), {
      target: { value: 'The water card shifts in dark mode on desktop.' },
    });
    fireEvent.click(within(userRequest).getByLabelText('Include diagnostics'));
    fireEvent.click(within(userRequest).getByLabelText('May be shared publicly without private farm details.'));

    fireEvent.click(within(userRequest).getByRole('button', { name: 'Save request' }));

    await waitFor(() => expect(supportRequestsAPI.create).toHaveBeenCalledWith({
      type: 'bug',
      title: 'Water balance layout breaks',
      contact_email: 'farmer@example.com',
      description: 'The water card shifts in dark mode on desktop.',
      expected: null,
      actual: null,
      steps: null,
      area: 'dashboard',
      severity: 'annoying',
      consent_public: true,
      consent_diagnostics: false,
      route: '/settings',
      current_route: '/settings',
    }));
    expect(await within(userRequest).findByText('Saved, waiting for internet')).toBeInTheDocument();
  });

  it('loads the gateway time zone into the field', async () => {
    apiMocks.getSystemSettings.mockResolvedValue({ gatewayTimezone: 'Europe/Zurich' });
    renderSettings();

    const timeZone = screen.getByRole('region', { name: 'Time zone' });
    await waitFor(() => {
      expect((within(timeZone).getByLabelText('Gateway time zone') as HTMLInputElement).value).toBe('Europe/Zurich');
    });
  });

  it('saves the gateway time zone and shows success feedback', async () => {
    apiMocks.updateSystemSettings.mockResolvedValueOnce({ gatewayTimezone: 'Europe/Zurich', zonesUpdated: 0 });
    renderSettings();

    const timeZone = screen.getByRole('region', { name: 'Time zone' });
    const input = await within(timeZone).findByLabelText('Gateway time zone');
    fireEvent.change(input, { target: { value: 'Europe/Zurich' } });
    fireEvent.click(within(timeZone).getByRole('button', { name: 'Save' }));

    await waitFor(() => expect(apiMocks.updateSystemSettings).toHaveBeenCalledWith({ gatewayTimezone: 'Europe/Zurich' }));
    expect(await within(timeZone).findByText('Time zone saved')).toBeInTheDocument();
  });

  it('shows a validation message for a malformed time zone instead of saving', async () => {
    renderSettings();

    const timeZone = screen.getByRole('region', { name: 'Time zone' });
    const input = await within(timeZone).findByLabelText('Gateway time zone');
    fireEvent.change(input, { target: { value: 'Not/A_Real_Zone' } });

    expect(await within(timeZone).findByText('Enter a valid IANA time zone (e.g. Europe/Rome)')).toBeInTheDocument();
    expect(within(timeZone).getByRole('button', { name: 'Save' })).toBeDisabled();
    expect(apiMocks.updateSystemSettings).not.toHaveBeenCalled();
  });

  it('shows the save error message when the backend rejects the update', async () => {
    apiMocks.updateSystemSettings.mockRejectedValueOnce(new Error('edge offline'));
    renderSettings();

    const timeZone = screen.getByRole('region', { name: 'Time zone' });
    const input = await within(timeZone).findByLabelText('Gateway time zone');
    fireEvent.change(input, { target: { value: 'Europe/Zurich' } });
    fireEvent.click(within(timeZone).getByRole('button', { name: 'Save' }));

    expect(await within(timeZone).findByText('edge offline')).toBeInTheDocument();
  });

  it('does not apply to all zones when the confirmation is cancelled', async () => {
    vi.spyOn(window, 'confirm').mockReturnValue(false);
    renderSettings();

    const timeZone = screen.getByRole('region', { name: 'Time zone' });
    const input = await within(timeZone).findByLabelText('Gateway time zone');
    fireEvent.change(input, { target: { value: 'Europe/Zurich' } });
    fireEvent.click(within(timeZone).getByRole('button', { name: 'Apply to all zones' }));

    expect(window.confirm).toHaveBeenCalledWith("Set every zone's time zone to Europe/Zurich? Zones with a different time zone will be overridden.");
    expect(apiMocks.updateSystemSettings).not.toHaveBeenCalled();
  });

  it('applies the time zone to all zones after confirmation and reports the count', async () => {
    vi.spyOn(window, 'confirm').mockReturnValue(true);
    apiMocks.updateSystemSettings.mockResolvedValueOnce({ gatewayTimezone: 'Europe/Zurich', zonesUpdated: 3 });
    renderSettings();

    const timeZone = screen.getByRole('region', { name: 'Time zone' });
    const input = await within(timeZone).findByLabelText('Gateway time zone');
    fireEvent.change(input, { target: { value: 'Europe/Zurich' } });
    fireEvent.click(within(timeZone).getByRole('button', { name: 'Apply to all zones' }));

    await waitFor(() => expect(apiMocks.updateSystemSettings).toHaveBeenCalledWith({
      gatewayTimezone: 'Europe/Zurich',
      applyToAllZones: true,
    }));
    expect(await within(timeZone).findByText('Updated 3 zones to Europe/Zurich.')).toBeInTheDocument();
  });

  it.each([
    ['Save', { journalUserSurface: true }, 'Time zone saved'],
    ['Apply to all zones', { journalUserSurface: true }, 'Updated 3 zones to Europe/Zurich.'],
    ['Save', {}, 'Time zone saved'],
    ['Apply to all zones', {}, 'Updated 3 zones to Europe/Zurich.'],
  ] as const)('%s uses the Journal gate from the time zone response %j', async (action, gate, notice) => {
    openJournalGate();
    vi.spyOn(window, 'confirm').mockReturnValue(true);
    apiMocks.updateSystemSettings.mockResolvedValueOnce({
      gatewayTimezone: 'Europe/Zurich',
      zonesUpdated: 3,
      ...gate,
    });
    renderSettings();

    await screen.findByRole('region', { name: 'Journal' });
    const timeZone = screen.getByRole('region', { name: 'Time zone' });
    fireEvent.change(within(timeZone).getByLabelText('Gateway time zone'), { target: { value: 'Europe/Zurich' } });
    fireEvent.click(within(timeZone).getByRole('button', { name: action }));

    expect(await within(timeZone).findByText(notice)).toBeInTheDocument();
    const journal = screen.queryByRole('region', { name: 'Journal' });
    if ('journalUserSurface' in gate) {
      expect(journal).toBeInTheDocument();
    } else {
      expect(journal).not.toBeInTheDocument();
    }
  });
});

// F20: PUT /api/system/settings (the gateway time zone save/apply-to-all
// controls) is role-gated to admin only once OSI_SCOPED_ACCESS is on (#244,
// merged). canWrite (admin+researcher) is too permissive for this specific
// route, so the client now checks isAdmin whenever isScoped is true, and
// falls back to today's unchanged (ungated) behavior when isScoped is false.
describe('SettingsPage time zone role gating (F20)', () => {
  it.each([
    ['viewer', false, true],
    ['researcher', false, true],
    ['admin', false, true],
    ['viewer', true, false],
    ['researcher', true, false],
    ['admin', true, true],
  ] as const)(
    'role=%s, scoped=%s -> time zone controls writable=%s',
    async (role, isScoped, expectWritable) => {
      Object.assign(scopeMocks.scopeState, {
        role,
        isScoped,
        canWrite: role !== 'viewer',
        isAdmin: role === 'admin',
      });
      renderSettings();

      const timeZone = screen.getByRole('region', { name: 'Time zone' });
      const input = await within(timeZone).findByLabelText('Gateway time zone') as HTMLInputElement;
      const saveButton = within(timeZone).getByRole('button', { name: 'Save' });
      const applyAllButton = within(timeZone).getByRole('button', { name: 'Apply to all zones' });

      expect(input.disabled).toBe(!expectWritable);
      // canSaveTimezone also requires a non-empty, valid value; the seeded
      // 'UTC' fetch response already satisfies that, so any residual
      // disabled state here is attributable to the role gate.
      expect(saveButton.hasAttribute('disabled')).toBe(!expectWritable);
      expect(applyAllButton.hasAttribute('disabled')).toBe(!expectWritable);

      if (expectWritable) {
        expect(saveButton).not.toHaveAttribute('title');
        expect(applyAllButton).not.toHaveAttribute('title');
      } else {
        expect(saveButton).toHaveAttribute('title', 'Admin only');
        expect(applyAllButton).toHaveAttribute('title', 'Admin only');
      }
    },
  );

  it('does not call the backend when a scoped non-admin forces a save via a direct click', async () => {
    Object.assign(scopeMocks.scopeState, { role: 'researcher', isScoped: true, canWrite: true, isAdmin: false });
    renderSettings();

    const timeZone = screen.getByRole('region', { name: 'Time zone' });
    await within(timeZone).findByLabelText('Gateway time zone');
    fireEvent.click(within(timeZone).getByRole('button', { name: 'Save' }));

    expect(apiMocks.updateSystemSettings).not.toHaveBeenCalled();
  });

  // F51: ScopeContext derives `isScoped` from `profile?.features`, and
  // `profile` starts null -- so `isScoped` reads `false` for the entire
  // window before the scope profile resolves, on BOTH scoped and non-scoped
  // installs. Gating only on `isScoped` (without also requiring `resolved`)
  // therefore failed OPEN on a scoped install for that whole window.
  it.each([
    ['scoped install, still resolving', true],
    ['non-scoped install, still resolving', false],
  ] as const)('fails closed while loading (%s)', async (_label, isScoped) => {
    Object.assign(scopeMocks.scopeState, {
      role: 'admin',
      isScoped,
      canWrite: true,
      isAdmin: true,
      loading: true,
      resolved: false,
    });
    renderSettings();

    const timeZone = screen.getByRole('region', { name: 'Time zone' });
    const input = within(timeZone).getByLabelText('Gateway time zone') as HTMLInputElement;
    expect(input.disabled).toBe(true);
    expect(within(timeZone).getByRole('button', { name: 'Save' }).hasAttribute('disabled')).toBe(true);
    expect(within(timeZone).getByRole('button', { name: 'Apply to all zones' }).hasAttribute('disabled')).toBe(true);
  });

  it('exposes admin-only gating to assistive tech via aria-disabled and a visible, describedby-linked hint', async () => {
    Object.assign(scopeMocks.scopeState, { role: 'researcher', isScoped: true, canWrite: true, isAdmin: false });
    renderSettings();

    const timeZone = screen.getByRole('region', { name: 'Time zone' });
    await within(timeZone).findByLabelText('Gateway time zone');
    const saveButton = within(timeZone).getByRole('button', { name: 'Save' });
    const applyAllButton = within(timeZone).getByRole('button', { name: 'Apply to all zones' });

    expect(saveButton).toHaveAttribute('aria-disabled', 'true');
    expect(applyAllButton).toHaveAttribute('aria-disabled', 'true');

    const hintId = saveButton.getAttribute('aria-describedby');
    expect(hintId).toBeTruthy();
    expect(applyAllButton).toHaveAttribute('aria-describedby', hintId as string);
    expect(document.getElementById(hintId as string)?.textContent).toBe('Admin only');
  });
});
