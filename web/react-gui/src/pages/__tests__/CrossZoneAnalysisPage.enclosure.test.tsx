// @vitest-environment jsdom
import '@testing-library/jest-dom/vitest';
import { cleanup, render, screen } from '@testing-library/react';
import { MemoryRouter } from 'react-router-dom';
import { afterEach, describe, expect, it, vi } from 'vitest';
import type { AnalysisSeries } from '../../analysis/types';

vi.mock('react-i18next', async (importOriginal) => ({
  ...await importOriginal<typeof import('react-i18next')>(),
  useTranslation: () => ({
    t: (k: string) => (k === 'enclosure' ? 'Valve enclosure' : k),
    i18n: { language: 'en', changeLanguage: vi.fn() },
  }),
}));
vi.mock('../../contexts/AuthContext', () => ({ useAuth: () => ({ username: 'farmer' }) }));
vi.mock('../../analysis/useAnalysisViews', () => ({
  useAnalysisViews: () => ({ views: [], saveView: vi.fn(), deleteView: vi.fn() }),
}));
vi.mock('../../analysis/useAnalysisCatalog', () => {
  const catalog = {
    channels: [{
      seriesId: 'vt', hubEui: null, zoneId: 1, zoneName: 'North', cardType: 'environment', sourceKey: 'valve',
      channelKey: 'ambient_temperature', displayName: 'Valve 1 - Ambient temperature', unit: '°C',
      availability: 'available', deviceName: 'Valve 1', depthCm: null, sourceKind: 'device', deviceSourceId: 'valve',
    }],
    sources: [{
      id: 'valve', hubEui: null, zoneId: 1, zoneName: 'North', name: 'Valve 1', typeId: 'STREGA_VALVE',
      channelIds: ['vt'], presentation: 'timeseries', destination: null, limitation: 'valve_events',
    }],
  };
  return { useAnalysisCatalog: () => ({ catalog, isLoading: false, error: undefined }) };
});
vi.mock('../../analysis/useAnalysisSeries', () => {
  const data = {
    series: [{
      seriesId: 'vt',
      resolved: { hubEui: null, zoneId: 1, cardType: 'environment', sourceKey: 'valve', channelKey: 'ambient_temperature' },
      label: 'Valve 1 - Ambient temperature', unit: '°C', points: [], truncated: false, cadence: 'hourly', timezone: null,
    }],
    dropped: [],
    aggregation: { applied: 'hourly' },
  };
  return { useAnalysisSeries: () => ({ data, isLoading: false, error: undefined }) };
});
vi.mock('../../components/analysis/AnalysisChartPanel', () => ({
  AnalysisChartPanel: ({ series, resolveAxisLabel }: {
    series: AnalysisSeries[];
    resolveAxisLabel: (channelKey: string, unit: string | null, axisSeries: AnalysisSeries[]) => string;
  }) => <div data-testid="axis">{resolveAxisLabel('ambient_temperature', '°C', series)}</div>,
}));

import { CrossZoneAnalysisPage } from '../CrossZoneAnalysisPage';

afterEach(() => { cleanup(); localStorage.clear(); });

describe('CrossZoneAnalysisPage valve enclosure readings', () => {
  it('names them for the enclosure in the tray, the legend and the axis', () => {
    render(<CrossZoneAnalysisPage />, { wrapper: MemoryRouter });
    expect(screen.getByText('Valve enclosure · Temperature')).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Valve 1 - Valve enclosure · Temperature' })).toBeInTheDocument();
    expect(screen.getByTestId('axis')).toHaveTextContent('Valve enclosure · Temperature (°C)');
    expect(screen.queryByText(/Ambient temperature/)).not.toBeInTheDocument();
  });
});
