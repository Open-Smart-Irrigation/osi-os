import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import '@testing-library/jest-dom';
import React from 'react';
import { MemoryRouter, useLocation } from 'react-router-dom';
import { SWRConfig } from 'swr';

import { HistoryDashboard } from '../../../pages/HistoryDashboard';
import { HistoryOverviewCard } from '../mobile/HistoryOverviewCard';
import { historyAPI, irrigationZonesAPI, systemAPI } from '../../../services/api';
import type { HistoryCardSummary } from '../../../history/types';

const { translateForTest } = vi.hoisted(() => {
  const translations: Record<string, string> = {
    'dashboard:title': 'Open Smart Irrigation',
    welcome: 'Welcome, {{username}}',
    'history.shell.title': 'History',
    'history.shell.subtitle': 'Local gateway history for {{username}}',
    'history.shell.loadingLocalCards': 'Loading local history cards...',
    'history.shell.unavailableTitle': 'History is unavailable',
    'history.shell.unavailableBody': 'Runtime feature flags keep the new history shell off until the local gateway enables it.',
    'history.shell.featureFlagFailed': 'The feature flag request failed. The legacy dashboard is still available.',
    'history.shell.zonesFailedTitle': 'History zones failed to load',
    'history.shell.noZonesTitle': 'No zones yet',
    'history.shell.noZonesBody': 'Create an irrigation zone from the legacy dashboard before opening thematic history.',
    'history.shell.cardsFailed': 'History cards failed to load.',
    'history.shell.retryCards': 'Retry cards',
    'header.menu': 'Menu',
    'header.primaryNavigation': 'Primary navigation',
    'tabs.zones': 'Zones',
    'tabs.data': 'Data',
    'tabs.journal': 'Journal',
    'settings:entryPoint': 'Settings',
    account: 'Account',
    'accountMenu.osiServer': 'OSI Server',
    logout: 'Log out',
    'history.mobile.zoneLabel': 'Zone',
    'history.overview.empty': 'No history cards are available for this zone yet.',
    'history.overview.openCard': 'Open {{title}} history',
    'history.overview.cardTypeLabel': '{{cardType}} card',
    'history.overview.pinCard': 'Pin card',
    'history.overview.unpinCard': 'Unpin card',
    'history.overview.pinCardForTitle': 'Pin {{title}} card',
    'history.overview.unpinCardForTitle': 'Unpin {{title}} card',
    'history.overview.pinned': 'Pinned',
    'history.overview.alert': 'Attention',
    'history.source.multipleNamed': '{{count}} sources: {{names}}',
    'history.source.multiple': '{{count}} sources',
    'history.cardType.soil': 'Soil',
    'history.cardType.environment': 'Environment',
    'history.cardType.gateway': 'Gateway',
    'history.metadata.coverageUnknown': 'Coverage unknown',
    'history.metadata.coverageKnown': '{{coverage}}% coverage',
    'history.metadata.syncState.local': 'Local',
    'history.metadata.syncState.synced': 'Synced',
    'history.metadata.syncState.stale': 'Stale',
    'history.metadata.syncState.degraded': 'Degraded',
    'history.metadata.syncState.unknown': 'Unknown',
    retry: 'Retry',
  };

  return {
    translateForTest: (key: string, options?: Record<string, unknown>): string => {
      const template = translations[key] ?? key;
      return template.replace(/\{\{(\w+)\}\}/g, (_, name) => String(options?.[name] ?? ''));
    },
  };
});

vi.mock('../../../contexts/AuthContext', () => ({
  useAuth: () => ({
    username: 'operator',
    logout: vi.fn(),
  }),
}));

vi.mock('../../../components/LanguageSwitcher', () => ({
  LanguageSwitcher: () => React.createElement('div', null, 'Language'),
}));

vi.mock('react-i18next', () => ({
  useTranslation: () => ({
    t: translateForTest,
  }),
}));

vi.mock('../../../utils/isDesktopBrowser', () => ({ isDesktopBrowser: () => false }));

vi.mock('../../../services/api', () => ({
  systemSettingsAPI: {
    get: vi.fn().mockResolvedValue({ dataModuleEnabled: true, journalModuleEnabled: true, networkModuleEnabled: true }),
  },
  systemAPI: {
    getFeatures: vi.fn(),
  },
  historyAPI: {
    getZoneCards: vi.fn(),
    getZoneCardData: vi.fn(),
    getGatewayCardData: vi.fn(),
    markZoneCardOpened: vi.fn(),
    setZoneCardPreference: vi.fn(),
    getWorkspaces: vi.fn(),
    createWorkspace: vi.fn(),
    updateWorkspace: vi.fn(),
    deleteWorkspace: vi.fn(),
  },
  irrigationZonesAPI: {
    getAll: vi.fn(),
  },
}));

function RouteLocation() {
  return <output aria-label="Current route">{useLocation().pathname}</output>;
}

function renderWithProviders(ui: React.ReactElement, route = '/history') {
  return render(
    <SWRConfig value={{ provider: () => new Map(), dedupingInterval: 0, focusThrottleInterval: 0 }}>
      <MemoryRouter initialEntries={[route]}>{ui}</MemoryRouter>
    </SWRConfig>,
  );
}

function setViewportWidth(width: number) {
  Object.defineProperty(window, 'innerWidth', {
    configurable: true,
    writable: true,
    value: width,
  });
  window.dispatchEvent(new Event('resize'));
}

function renderHistoryAtMobileWidth(route = '/history') {
  setViewportWidth(390);
  return renderWithProviders(<HistoryDashboard />, route);
}

function zone(id: number, name: string) {
  return {
    id,
    name,
    device_count: 0,
    created_at: '2026-01-01T00:00:00Z',
    updated_at: '2026-01-01T00:00:00Z',
    schedule: null,
  };
}

function card(overrides: Partial<HistoryCardSummary> = {}): HistoryCardSummary {
  return {
    cardId: 'soil-card:root-zone',
    cardType: 'soil',
    scope: 'zone',
    title: 'Soil Moisture',
    subtitle: 'Root-zone tension',
    defaultView: 'soil-profile',
    views: ['soil-profile', 'line-chart'],
    supportedRanges: ['24h', '7d'],
    defaultRange: '24h',
    sourceDeviceCount: 2,
    sourceLabels: ['Chameleon 1', 'Chameleon 2'],
    sourceDevices: [
      { name: 'Chameleon 1', typeId: 'DRAGINO_LSN50', role: 'soil' },
      { name: 'Chameleon 2', typeId: 'DRAGINO_LSN50', role: 'soil' },
    ],
    metadata: {
      coveragePct: null,
      coverageConfidence: 'unknown',
      syncState: 'local',
      sourceDeviceEui: 'A84041A75D5E7CFB',
    },
    availability: {
      available: true,
      reasons: [],
    },
    ordering: {
      pinned: false,
      score: 10,
      recentRank: 1,
      criticalAlert: true,
    },
    ...overrides,
  };
}

describe('History mobile overview', () => {
  beforeEach(() => {
    vi.clearAllMocks();
    setViewportWidth(1024);
    vi.mocked(systemAPI.getFeatures).mockResolvedValue({
      historyUxEnabled: true,
      historyComparisonEnabled: true,
      historyWorkspacesEnabled: true,
      historyAdvancedOverlaysEnabled: false,
      historyCloudAiEnabled: false,
    });
    vi.mocked(irrigationZonesAPI.getAll).mockResolvedValue([
      zone(1, 'North Block'),
      zone(2, 'South Block'),
    ]);
    vi.mocked(historyAPI.getZoneCards).mockResolvedValue({
      zoneId: 1,
      generatedAt: '2026-06-01T14:20:31.473Z',
      cards: [card()],
    });
    vi.mocked(historyAPI.getZoneCardData).mockResolvedValue({
      cardId: 'soil-card:root-zone',
      cardType: 'soil',
      view: 'soil-profile',
      range: {
        label: '24h',
        from: '2026-06-01T00:00:00.000Z',
        to: '2026-06-02T00:00:00.000Z',
        timezone: 'UTC',
      },
      aggregation: {
        level: 'raw',
        bucketSizeSeconds: null,
        coveragePct: null,
        coverageConfidence: 'unknown',
        pointCount: 0,
      },
      limits: {
        maxPointsPerSeries: 1000,
        maxEvents: 100,
        maxInterpretations: 20,
        truncated: false,
      },
      series: [],
      profiles: [],
      events: [],
      calendar: null,
      interpretations: [],
      freshness: { dataAsOf: null, syncState: 'local' },
      advancedFields: {},
    });
    vi.mocked(historyAPI.markZoneCardOpened).mockResolvedValue({
      cardId: 'soil-card:root-zone',
      scope: 'zone',
      pinned: false,
      manualOrder: null,
      openCount: 1,
      lastOpenedAt: '2026-06-01T14:21:00.000Z',
      lastViewMode: null,
      hidden: false,
      updatedAt: '2026-06-01T14:21:00.000Z',
    });
    vi.mocked(historyAPI.setZoneCardPreference).mockResolvedValue({
      cardId: 'soil-card:root-zone',
      scope: 'zone',
      pinned: true,
      manualOrder: null,
      openCount: 1,
      lastOpenedAt: null,
      lastViewMode: null,
      hidden: false,
      updatedAt: '2026-06-01T14:21:00.000Z',
    });
    vi.mocked(historyAPI.getWorkspaces).mockResolvedValue({
      generatedAt: '2026-06-01T14:20:31.473Z',
      workspaces: [],
    });
  });

  afterEach(() => {
    setViewportWidth(1024);
  });

  it('shows title, source, freshness, coverage, and status without chart controls', () => {
    renderWithProviders(
      <HistoryOverviewCard zoneId={12} card={card()} onTogglePinned={vi.fn()} />,
    );

    expect(screen.getByRole('link', { name: /Soil Moisture/i })).toHaveAttribute(
      'href',
      '/history/zones/12/cards/soil-card%3Aroot-zone',
    );
    expect(screen.getByText('2 sources: Chameleon 1, Chameleon 2')).toBeInTheDocument();
    expect(screen.getByText('Coverage unknown')).toBeInTheDocument();
    expect(screen.getByText('Local')).toBeInTheDocument();
    expect(screen.getByText('Attention')).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Pin Soil Moisture card' })).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: /Line Chart/i })).not.toBeInTheDocument();
    expect(screen.queryByText(/[A-F0-9]{16}/)).not.toBeInTheDocument();
  });

  it('does not expose an EUI-like source label in normal overview', () => {
    renderWithProviders(
      <HistoryOverviewCard
        zoneId={12}
        card={card({
          sourceDeviceCount: undefined,
          sourceLabels: [],
          sourceDevices: [],
          sourceLabel: 'A84041A75D5E7CFB',
        })}
        onTogglePinned={vi.fn()}
      />,
    );

    expect(screen.getByRole('link', { name: /Soil Moisture/i })).toBeInTheDocument();
    expect(screen.queryByText('A84041A75D5E7CFB')).not.toBeInTheDocument();
  });

  it('uses a display-safe route slug for gateway cards in the normal overview', () => {
    renderWithProviders(
      <HistoryOverviewCard
        zoneId={12}
        card={card({
          cardId: 'AABBCCDDEEFF0004:gateway:hub',
          cardType: 'gateway',
          scope: 'gateway',
          title: 'Gateway',
          subtitle: 'Hub status',
          sourceLabels: [],
          sourceDevices: [],
          sourceDeviceCount: undefined,
          metadata: {
            coveragePct: 100,
            coverageConfidence: 'unknown',
            gatewayDeviceEui: 'AABBCCDDEEFF0004',
            syncState: 'synced',
          },
        })}
        onTogglePinned={vi.fn()}
      />,
    );

    expect(screen.getByRole('link', { name: /Gateway/i })).toHaveAttribute(
      'href',
      '/history/zones/12/cards/gateway-hub',
    );
    expect(screen.queryByText('AABBCCDDEEFF0004')).not.toBeInTheDocument();
  });

  it('keeps the overview card pin button from navigating', () => {
    const onTogglePinned = vi.fn();
    renderWithProviders(
      <HistoryOverviewCard zoneId={12} card={card()} onTogglePinned={onTogglePinned} />,
    );

    fireEvent.click(screen.getByRole('button', { name: 'Pin Soil Moisture card' }));

    expect(onTogglePinned).toHaveBeenCalledWith('soil-card:root-zone', true);
  });

  it('renders compact mobile cards linking to encoded detail routes without inline full history detail', async () => {
    renderHistoryAtMobileWidth('/history');

    await screen.findByRole('heading', { name: 'Open Smart Irrigation', level: 1 });
    expect(screen.getByRole('main')).toContainElement(screen.getByRole('heading', { name: 'History', level: 2 }));
    expect(await screen.findByRole('link', { name: /Soil Moisture/i })).toHaveAttribute(
      'href',
      '/history/zones/1/cards/soil-card%3Aroot-zone',
    );
    expect(screen.queryByRole('region', { name: 'Timeline viewport' })).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Soil Profile' })).not.toBeInTheDocument();
    expect(screen.queryByText(/[A-F0-9]{16}/)).not.toBeInTheDocument();
  });

  it('shows the brand title with the signed-in user in the shared header', async () => {
    renderHistoryAtMobileWidth('/history');

    expect(await screen.findByRole('heading', { name: 'Open Smart Irrigation', level: 1 })).toBeInTheDocument();
    expect(screen.getByText('Welcome, operator')).toBeInTheDocument();
  });

  it('opens a phone on the first zone that has devices and fetches cards only for it', async () => {
    vi.mocked(irrigationZonesAPI.getAll).mockResolvedValue([
      zone(1, 'North Block'),
      { ...zone(2, 'South Block'), device_count: 3 },
    ]);

    renderHistoryAtMobileWidth('/history');

    await screen.findByRole('link', { name: /Soil Moisture/i });
    expect(screen.getByRole('combobox')).toHaveValue('2');
    expect(historyAPI.getZoneCards).toHaveBeenCalledWith(2);
    expect(historyAPI.getZoneCards).not.toHaveBeenCalledWith(1);
  });

  it('falls back to the first zone on a phone when none has devices', async () => {
    renderHistoryAtMobileWidth('/history');

    await screen.findByRole('link', { name: /Soil Moisture/i });
    expect(screen.getByRole('combobox')).toHaveValue('1');
  });

  it('keeps a deliberately chosen empty zone when the zone list updates', async () => {
    const populated = { ...zone(2, 'South Block'), device_count: 3 };
    vi.mocked(irrigationZonesAPI.getAll).mockResolvedValue([zone(1, 'North Block'), populated]);
    renderHistoryAtMobileWidth('/history');
    await screen.findByRole('link', { name: /Soil Moisture/i });

    fireEvent.change(screen.getByRole('combobox'), { target: { value: '1' } });
    vi.mocked(irrigationZonesAPI.getAll).mockResolvedValue([zone(1, 'North Renamed'), populated]);
    fireEvent.focus(window);

    await screen.findByRole('option', { name: /North Renamed/ });
    expect(screen.getByRole('combobox')).toHaveValue('1');
  });

  it('does not mark the first card opened when mobile overview renders', async () => {
    renderHistoryAtMobileWidth('/history');

    await screen.findByRole('link', { name: /Soil Moisture/i });

    expect(historyAPI.markZoneCardOpened).not.toHaveBeenCalled();
  });

  it('does not show workspace or comparison controls on mobile overview', async () => {
    renderHistoryAtMobileWidth('/history');

    await screen.findByRole('heading', { name: 'Open Smart Irrigation', level: 1 });
    expect(screen.queryByRole('button', { name: 'Single' })).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Comparison' })).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Save workspace' })).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Update workspace' })).not.toBeInTheDocument();
  });

  it('keeps utility actions in the shared phone menu and navigates through its account link', async () => {
    setViewportWidth(390);
    renderWithProviders(<><HistoryDashboard /><RouteLocation /></>);

    await screen.findByRole('heading', { name: 'Open Smart Irrigation', level: 1 });
    const menu = screen.getByRole('button', { name: 'Menu' });
    const panel = document.getElementById(menu.getAttribute('aria-controls')!);
    expect(menu).toHaveAttribute('aria-expanded', 'false');
    // JSDOM does not apply Tailwind media queries; the disclosure controls this panel's hidden class.
    expect(panel).toHaveClass('hidden');
    expect(screen.getByRole('link', { name: 'Zones' })).toHaveAttribute('href', '/dashboard');
    const data = await screen.findByRole('link', { name: 'Data' });
    expect(data).toHaveAttribute('href', '/history');
    expect(data).toHaveAttribute('aria-current', 'page');
    expect(screen.queryByRole('link', { name: 'Journal' })).not.toBeInTheDocument();

    fireEvent.click(menu);
    expect(menu).toHaveAttribute('aria-expanded', 'true');
    expect(panel).not.toHaveClass('hidden');
    expect(screen.getByRole('link', { name: 'Settings' })).toHaveAttribute('href', '/settings');
    expect(screen.getByText('Language')).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Account' }));
    expect(screen.getByRole('menuitem', { name: 'Log out' })).toBeInTheDocument();
    const serverLink = screen.getByRole('menuitem', { name: 'OSI Server' });
    expect(serverLink).toHaveAttribute('href', '/account-link');
    fireEvent.click(serverLink);
    expect(screen.getByRole('status', { name: 'Current route' })).toHaveTextContent('/account-link');
    expect(menu).toHaveAttribute('aria-expanded', 'false');
  });

  it('toggles pinned card preference through the existing history API path', async () => {
    renderHistoryAtMobileWidth('/history');

    fireEvent.click(await screen.findByRole('button', { name: 'Pin Soil Moisture card' }));

    await waitFor(() => {
      expect(historyAPI.setZoneCardPreference).toHaveBeenCalledWith(
        1,
        'soil-card:root-zone',
        { pinned: true },
      );
    });
  });

  it('refreshes mobile overview cards on pull down outside card controls', async () => {
    renderHistoryAtMobileWidth('/history');

    const shell = await screen.findByTestId('history-mobile-shell');
    await screen.findByRole('link', { name: /Soil Moisture/i });
    vi.mocked(historyAPI.getZoneCards).mockClear();

    fireEvent.pointerDown(shell, {
      pointerId: 1,
      pointerType: 'touch',
      clientX: 160,
      clientY: 12,
    });
    fireEvent.pointerUp(shell, {
      pointerId: 1,
      pointerType: 'touch',
      clientX: 164,
      clientY: 132,
    });

    await waitFor(() => {
      expect(historyAPI.getZoneCards).toHaveBeenCalledWith(1);
    });
  });
});
