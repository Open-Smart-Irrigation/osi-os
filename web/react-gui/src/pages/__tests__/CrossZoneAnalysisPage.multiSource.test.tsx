// @vitest-environment jsdom
import '@testing-library/jest-dom/vitest';
import { act, cleanup, fireEvent, render, screen, within } from '@testing-library/react';
import { MemoryRouter } from 'react-router-dom';
import { afterEach, describe, expect, it, vi } from 'vitest';
import type { AnalysisCatalogEntry, AnalysisSeriesRequest } from '../../analysis/types';
import { MAX_SELECTED_SERIES } from '../../analysis/workspaceModel';
import { writeDisplayPreferences } from '../../utils/displayPreferences';

vi.mock('react-i18next', () => ({
  useTranslation: () => ({
    t: (key: string, options?: Record<string, unknown>) => (options?.max !== undefined ? `${key}:${String(options.max)}` : key),
  }),
}));
vi.mock('../../components/AppHeader', () => ({ AppHeader: () => null }));
vi.mock('../../contexts/AuthContext', () => ({ useAuth: () => ({ username: 'farmer', logout: vi.fn() }) }));
vi.mock('../../contexts/ScopeContext', () => ({ useScope: () => ({ isAdmin: false, loading: false }) }));
vi.mock('../../hooks/useGatewayModules', () => ({ useGatewayModules: () => null }));
vi.mock('../../components/analysis/AnalysisExportMenu', () => ({ AnalysisExportMenu: () => null }));

const viewsEnabledArgs: boolean[] = [];
vi.mock('../../analysis/useAnalysisViews', () => ({
  useAnalysisViews: (enabled: boolean) => {
    viewsEnabledArgs.push(enabled);
    return { views: [], saveView: vi.fn(), deleteView: vi.fn(), error: undefined };
  },
}));

const requests: Array<AnalysisSeriesRequest | null> = [];
let catalogChannels: AnalysisCatalogEntry[] = [];
vi.mock('../../analysis/useAnalysisCatalog', () => ({
  useAnalysisCatalog: () => ({ catalog: { generatedAt: 'now', channels: catalogChannels }, isLoading: false, error: undefined }),
}));
vi.mock('../../analysis/useAnalysisSeries', () => ({
  useAnalysisSeries: (request: AnalysisSeriesRequest | null) => {
    requests.push(request);
    if (!request) return { data: undefined, isLoading: false, error: undefined };
    return {
      data: {
        range: { label: '7d', from: '2026-06-01T00:00:00Z', to: '2026-06-07T00:00:00Z' },
        aggregation: { requested: 'auto', applied: 'hourly' },
        dropped: [],
        series: request.selectors.map(({ seriesId }) => {
          const channel = catalogChannels.find((c) => c.seriesId === seriesId)!;
          return {
            seriesId,
            resolved: { hubEui: channel.hubEui, zoneId: channel.zoneId, cardType: channel.cardType, sourceKey: channel.sourceKey, channelKey: channel.channelKey },
            label: channel.displayName, unit: channel.unit, points: [], truncated: false, cadence: 'hourly', timezone: null,
          };
        }),
      },
      isLoading: false,
      error: undefined,
    };
  },
}));
vi.mock('../../components/analysis/AnalysisChartPanel', () => ({
  AnalysisChartPanel: (props: { series: Array<{ label: string }>; mode: string; layout: string; toggles: { normalize: boolean } }) => (
    <div data-testid="chart" data-mode={props.mode} data-layout={props.layout} data-normalize={String(props.toggles.normalize)}>
      {props.series.map((s: { label: string }) => <span key={s.label} data-testid="chart-series">{s.label}</span>)}
    </div>
  ),
}));

import { CrossZoneAnalysisPage } from '../CrossZoneAnalysisPage';

const BASIC_KEY = 'osi.analysis.timeline.v1';
function channel(seriesId: string, zoneId: number | null, zoneName: string | null, source: string, displayName: string, unit = 'kPa'): AnalysisCatalogEntry {
  return {
    seriesId, hubEui: 'HUB-1', zoneId, zoneName, cardType: 'soil', sourceKey: source, channelKey: 'swt_1', displayName, unit,
    availability: 'available', deviceName: source, depthCm: null, sourceKind: 'device', deviceSourceId: source,
  };
}
const northKiwi = channel('n1', 1, 'North', 'kiwi-north', 'Kiwi - SWT');
const southKiwi = channel('s1', 2, 'South', 'kiwi-south', 'Kiwi - SWT');
const southAir = channel('s2', 2, 'South', 'lsn50-south', 'LSN50 - Air temperature', '°C');
const lastRequest = () => requests.filter((r) => r !== null).slice(-1)[0] ?? null;
const renderPage = () => render(<CrossZoneAnalysisPage expandedViewsEnabled={false} />, { wrapper: MemoryRouter });
// Channel buttons live in the tray; the legend repeats their names once selected.
const tray = () => within(screen.getByRole('region', { name: 'analysis.tray.label' }));
const pick = (name: string, nth = 0) => fireEvent.click(tray().getAllByText(name)[nth]!.closest('button')!);

afterEach(() => {
  cleanup();
  localStorage.clear();
  requests.length = 0;
  viewsEnabledArgs.length = 0;
});

describe('Data view in Simple mode (1.0 default)', () => {
  it('keeps channels picked from different devices and zones', () => {
    catalogChannels = [northKiwi, southKiwi, southAir];
    renderPage();
    pick('Kiwi - SWT', 0);
    pick('Kiwi - SWT', 1);
    pick('LSN50 - Air temperature');
    expect(lastRequest()?.selectors.map((s) => s.seriesId).sort()).toEqual(['n1', 's1', 's2']);
    expect(screen.getByTestId('chart')).toHaveAttribute('data-layout', 'stacked');
  });

  it('shows no mode, layout or normalize controls and never enables saved Views', () => {
    catalogChannels = [northKiwi];
    renderPage();
    expect(screen.queryByRole('group', { name: 'analysis.mode.label' })).toBeNull();
    expect(screen.queryByRole('group', { name: 'analysis.layout.label' })).toBeNull();
    expect(screen.queryByRole('checkbox', { name: 'analysis.toggle.normalize' })).toBeNull();
    expect(viewsEnabledArgs.length).toBeGreaterThan(0);
    expect(viewsEnabledArgs.every((enabled) => enabled === false)).toBe(true);
  });

  it('prefixes labels with the zone only when the selection spans several zones', () => {
    catalogChannels = [northKiwi, southKiwi, southAir];
    renderPage();
    pick('LSN50 - Air temperature');
    expect(screen.getAllByTestId('chart-series').map((n) => n.textContent)).toEqual(['LSN50 - Air temperature']);
    pick('Kiwi - SWT', 0);
    expect(screen.getAllByTestId('chart-series').map((n) => n.textContent)).toEqual(['South · LSN50 - Air temperature', 'North · Kiwi - SWT']);
  });

  it('keeps a user rename verbatim instead of adding the zone', () => {
    catalogChannels = [northKiwi, southKiwi];
    localStorage.setItem(BASIC_KEY, JSON.stringify({
      schemaVersion: 1, mode: 'timeline', layout: 'stacked', toggles: { normalize: false },
      selectors: [{ seriesId: 'n1' }, { seriesId: 's1' }], labelOverrides: { n1: 'Block A' },
    }));
    renderPage();
    expect(screen.getAllByTestId('chart-series').map((n) => n.textContent)).toEqual(['Block A', 'South · Kiwi - SWT']);
  });

  it('clears the whole selection in one step', () => {
    catalogChannels = [northKiwi, southKiwi];
    renderPage();
    pick('Kiwi - SWT', 0);
    pick('Kiwi - SWT', 1);
    expect(lastRequest()?.selectors).toHaveLength(2);
    fireEvent.click(screen.getByRole('button', { name: 'analysis.tray.clear' }));
    expect(requests[requests.length - 1]).toBeNull();
    expect(screen.queryByTestId('chart-series')).toBeNull();
  });

  it('stops at the series limit with a visible reason and never requests more', { timeout: 30_000 }, () => {
    catalogChannels = Array.from({ length: MAX_SELECTED_SERIES + 2 }, (_, i) =>
      channel(`c${i}`, 1, 'North', `dev-${i}`, `Probe ${String(i).padStart(2, '0')}`));
    renderPage();
    for (let i = 0; i < MAX_SELECTED_SERIES; i += 1) pick(`Probe ${String(i).padStart(2, '0')}`);
    expect(lastRequest()?.selectors).toHaveLength(MAX_SELECTED_SERIES);
    expect(screen.getByRole('status')).toHaveTextContent(`analysis.tray.limit:${MAX_SELECTED_SERIES}`);
    const blocked = tray().getByText('Probe 25').closest('button')!;
    expect(blocked).toBeDisabled();
    fireEvent.click(blocked);
    expect(requests.every((r) => (r?.selectors.length ?? 0) <= MAX_SELECTED_SERIES)).toBe(true);
  });

  it('forces a stacked timeline over a stored correlation view but keeps the stored choice', () => {
    catalogChannels = [northKiwi, southKiwi];
    localStorage.setItem(BASIC_KEY, JSON.stringify({
      schemaVersion: 1, mode: 'correlation', layout: 'overlaid', toggles: { normalize: true },
      selectors: [{ seriesId: 'n1' }, { seriesId: 's1' }],
    }));
    renderPage();
    expect(screen.getByTestId('chart')).toHaveAttribute('data-mode', 'timeline');
    expect(screen.getByTestId('chart')).toHaveAttribute('data-layout', 'stacked');
    expect(screen.getByTestId('chart')).toHaveAttribute('data-normalize', 'false');
    expect(JSON.parse(localStorage.getItem(BASIC_KEY)!)).toMatchObject({ mode: 'correlation', layout: 'overlaid', toggles: { normalize: true } });
  });
});

describe('Data view in Advanced mode (Settings preference)', () => {
  it('unlocks mode, layout and normalize, restores the stored choice, and still keeps Views off', () => {
    catalogChannels = [northKiwi, southKiwi];
    localStorage.setItem(BASIC_KEY, JSON.stringify({
      schemaVersion: 1, mode: 'timeline', layout: 'overlaid', toggles: { normalize: true },
      selectors: [{ seriesId: 'n1' }, { seriesId: 's1' }],
    }));
    renderPage();
    expect(screen.getByTestId('chart')).toHaveAttribute('data-layout', 'stacked');

    act(() => writeDisplayPreferences({ analysisChartMode: 'advanced' }));
    expect(screen.getByRole('group', { name: 'analysis.mode.label' })).toBeInTheDocument();
    expect(screen.getByRole('group', { name: 'analysis.layout.label' })).toBeInTheDocument();
    expect(screen.getByRole('checkbox', { name: 'analysis.toggle.normalize' })).toBeChecked();
    expect(screen.getByTestId('chart')).toHaveAttribute('data-layout', 'overlaid');
    expect(screen.getByRole('button', { name: 'analysis.layout.smallMultiples' })).toBeInTheDocument();

    fireEvent.click(screen.getByRole('button', { name: 'analysis.layout.smallMultiples' }));
    expect(screen.getByTestId('chart')).toHaveAttribute('data-layout', 'small-multiples');
    expect(viewsEnabledArgs.every((enabled) => enabled === false)).toBe(true);

    act(() => writeDisplayPreferences({ analysisChartMode: 'simple' }));
    expect(screen.queryByRole('group', { name: 'analysis.layout.label' })).toBeNull();
    expect(screen.getByTestId('chart')).toHaveAttribute('data-layout', 'stacked');
    expect(JSON.parse(localStorage.getItem(BASIC_KEY)!).layout).toBe('small-multiples');
  });
});
