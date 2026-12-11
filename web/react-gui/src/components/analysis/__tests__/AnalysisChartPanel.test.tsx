// @vitest-environment jsdom
import '@testing-library/jest-dom/vitest';
import { act, render, screen, cleanup, fireEvent } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';

vi.mock('react-i18next', () => ({ useTranslation: () => ({ t: (k: string) => k }) }));
const echartSpy = vi.fn();
vi.mock('../EChart', () => ({
  EChart: ({ onAxisNameClick, ...rest }: any) => {
    echartSpy(rest.option);
    return <button data-testid="fake-axis" onClick={() => onAxisNameClick?.('swt_1', { x: 10, y: 20 })}>axis</button>;
  },
}));
vi.mock('../CorrelationPanel', () => ({ CorrelationPanel: () => <div data-testid="correlation-panel" /> }));
vi.mock('../../../analysis/echartsOptions', async (importOriginal) => ({
  ...(await importOriginal<typeof import('../../../analysis/echartsOptions')>()),
  buildTimeSeriesOption: vi.fn(() => ({ grid: [] })),
  buildSmallMultiplesOption: vi.fn(() => ({ grid: [] })),
}));

import { AnalysisChartPanel, chartMinHeight } from '../AnalysisChartPanel';
import { buildSmallMultiplesOption, buildTimeSeriesOption } from '../../../analysis/echartsOptions';
import type { AnalysisSeries } from '../../../analysis/types';

function s(id: string, unit: string): AnalysisSeries {
  return {
    seriesId: id, resolved: { hubEui: null, zoneId: 1, cardType: 'soil', sourceKey: 'root-zone', channelKey: id },
    label: id, unit, coveragePct: 100, points: [{ t: '2026-06-18T00:00:00Z', value: 1, count: 1, quality: 'ok' }], truncated: false, cadence: 'hourly', timezone: null,
  };
}

function mkSeries(id: string, channelKey: string, unit: string): AnalysisSeries {
  return {
    seriesId: id, resolved: { hubEui: null, zoneId: 1, cardType: 'soil', sourceKey: 'root-zone', channelKey },
    label: id, unit, coveragePct: 100, points: [{ t: '2026-06-18T00:00:00Z', value: 1, count: 1, quality: 'ok' }], truncated: false, cadence: 'hourly', timezone: null,
  };
}

afterEach(() => { cleanup(); vi.clearAllMocks(); });

describe('AnalysisChartPanel', () => {
  it('computes chart minimum height by mode and panel count', () => {
    expect(chartMinHeight('stacked', 3)).toBe(720);
    expect(chartMinHeight('stacked', 1)).toBe(360);
    expect(chartMinHeight('overlaid', 5)).toBe(360);
    expect(chartMinHeight('small-multiples', 5)).toBe(440);
  });

  it('stacks small multiples in one column on a phone-width frame', () => {
    expect(chartMinHeight('small-multiples', 4, 390)).toBe(880);
    expect(chartMinHeight('small-multiples', 4, 1440)).toBe(440);
  });

  it('passes the measured frame size to the option builders', () => {
    let notify: ((entries: Array<{ contentRect: { width: number; height: number } }>) => void) | null = null;
    class ResizeObserverStub {
      constructor(cb: typeof notify) { notify = cb; }
      observe() {}
      disconnect() {}
    }
    const previous = globalThis.ResizeObserver;
    globalThis.ResizeObserver = ResizeObserverStub as unknown as typeof ResizeObserver;
    try {
      render(<AnalysisChartPanel series={[s('a', 'kPa')]} mode="timeline" layout="stacked" toggles={{ normalize: false }} channelMeta={new Map()} />);
      act(() => notify?.([{ contentRect: { width: 390, height: 360 } }]));
      // Floored to the 16 px step.
      expect(buildTimeSeriesOption).toHaveBeenLastCalledWith(expect.objectContaining({ includeLegend: true, viewport: { width: 384, height: 352 } }));
      expect(buildTimeSeriesOption).toHaveBeenCalledWith(expect.objectContaining({ viewport: { width: 384, height: 352 } }));
      // A resize inside the step does not rebuild the options.
      const calls = vi.mocked(buildTimeSeriesOption).mock.calls.length;
      act(() => notify?.([{ contentRect: { width: 396, height: 362 } }]));
      expect(vi.mocked(buildTimeSeriesOption).mock.calls.length).toBe(calls);
    } finally {
      globalThis.ResizeObserver = previous;
    }
  });

  it('shows an empty state with no series', () => {
    render(<AnalysisChartPanel series={[]} mode="timeline" layout="stacked" toggles={{ normalize: false }} channelMeta={new Map()} />);
    expect(screen.queryByTestId('echart')).not.toBeInTheDocument();
    expect(screen.getByText('analysis.empty')).toBeInTheDocument();
  });

  it('renders a chart for timeline mode', async () => {
    render(<AnalysisChartPanel series={[s('a', 'kPa')]} mode="timeline" layout="stacked" toggles={{ normalize: false }} channelMeta={new Map()} />);
    expect(await screen.findByTestId('fake-axis')).toBeInTheDocument();
    expect(echartSpy).toHaveBeenCalledTimes(1);
  });

  it('routes overlaid layout to the time-series builder with multi-axis enabled', () => {
    render(<AnalysisChartPanel series={[s('a', 'kPa')]} mode="timeline" layout="overlaid" toggles={{ normalize: false }} channelMeta={new Map()} />);
    expect(buildTimeSeriesOption).toHaveBeenCalledWith(expect.objectContaining({ multiAxis: true, normalize: false }));
  });

  it('routes stacked layout to the time-series builder with multi-axis disabled', () => {
    render(<AnalysisChartPanel series={[s('a', 'kPa')]} mode="timeline" layout="stacked" toggles={{ normalize: false }} channelMeta={new Map()} />);
    expect(buildTimeSeriesOption).toHaveBeenCalledWith(expect.objectContaining({ multiAxis: false }));
  });

  it('draws the live chart with the dark-theme colours but builds the white-background export without them', () => {
    document.documentElement.dataset.theme = 'dark';
    try {
      const series = [mkSeries('a', 'swt_1', 'kPa')];
      render(<AnalysisChartPanel series={series} mode="timeline" layout="small-multiples" toggles={{ normalize: false }} channelMeta={new Map()} resolveAxisLabel={(k) => k} />);
      const themes = vi.mocked(buildSmallMultiplesOption).mock.calls.map((call) => call[5]);
      expect(themes).toContainEqual(expect.objectContaining({ text: expect.any(String), gridLine: expect.any(String) }));
      expect(themes).toContain(undefined);
      vi.mocked(buildTimeSeriesOption).mockClear();
      cleanup();
      render(<AnalysisChartPanel series={series} mode="timeline" layout="stacked" toggles={{ normalize: false }} channelMeta={new Map()} resolveAxisLabel={(k) => k} />);
      const inputs = vi.mocked(buildTimeSeriesOption).mock.calls.map((call) => call[0]);
      expect(inputs.find((input) => !input.includeLegend)?.theme).toBeDefined();
      expect(inputs.find((input) => input.includeLegend)?.theme).toBeUndefined();
    } finally {
      delete document.documentElement.dataset.theme;
    }
  });

  it('routes small-multiples layout to the small-multiples builder with normalize', () => {
    const series = [mkSeries('a', 'swt_1', 'kPa')];
    render(<AnalysisChartPanel series={series} mode="timeline" layout="small-multiples" toggles={{ normalize: true }} channelMeta={new Map()} resolveAxisLabel={(k) => k} />);
    expect(buildSmallMultiplesOption).toHaveBeenCalledWith(series, true, expect.any(Function), expect.any(Function), undefined, undefined);
    expect(buildTimeSeriesOption).not.toHaveBeenCalled();
  });

  it('applies the stacked-panel height to the chart frame', () => {
    render(<AnalysisChartPanel
      series={[s('a', 'kPa'), s('b', 'C'), s('c', '%')]}
      mode="timeline"
      layout="stacked"
      toggles={{ normalize: false }}
      channelMeta={new Map()}
    />);
    expect(screen.getByTestId('analysis-chart-frame')).toHaveStyle({ minHeight: '720px' });
  });

  it('keeps overlaid charts at the single-panel height', () => {
    render(<AnalysisChartPanel
      series={[s('a', 'kPa'), s('b', 'C'), s('c', '%')]}
      mode="timeline"
      layout="overlaid"
      toggles={{ normalize: false }}
      channelMeta={new Map()}
    />);
    expect(screen.getByTestId('analysis-chart-frame')).toHaveStyle({ minHeight: '360px' });
  });

  it('renders the correlation panel for correlation mode', async () => {
    render(<AnalysisChartPanel series={[s('a', 'kPa')]} mode="correlation" layout="stacked" toggles={{ normalize: false }} channelMeta={new Map()} />);
    expect(await screen.findByTestId('correlation-panel')).toBeInTheDocument();
  });

  it('opens an inline editor on axis-name click and commits an override', async () => {
    const onAxisRename = vi.fn();
    render(<AnalysisChartPanel series={[mkSeries('a','swt_1','kPa')]} mode="timeline" layout="stacked" toggles={{normalize:false}} channelMeta={new Map()} resolveAxisLabel={(k)=>k} onAxisRename={onAxisRename} />);
    fireEvent.click(await screen.findByTestId('fake-axis'));
    const input = screen.getByRole('textbox', { name: 'analysis.axis.rename' });
    fireEvent.change(input, { target: { value: 'Soil tension' } });
    fireEvent.keyDown(input, { key: 'Enter' });
    expect(onAxisRename).toHaveBeenCalledWith('swt_1', 'Soil tension');
  });

  it('hands the builders a partial formatter that counts hours, or days for daily agronomy', () => {
    const rain: AnalysisSeries = { ...s('rain', 'mm/d'), cadence: 'daily' };
    render(<AnalysisChartPanel series={[rain]} mode="timeline" layout="stacked" toggles={{ normalize: false }} channelMeta={new Map()} />);
    const { formatPartial } = vi.mocked(buildTimeSeriesOption).mock.calls[0][0];
    const partial = { t: '2026-09-24T22:00:00.000Z', value: 2.3, count: 23, expected: 24, quality: 'partial' };
    expect(formatPartial?.(partial, rain)).toBe('analysis.tooltip.partialHours');
    const agronomy: AnalysisSeries = { ...rain, resolved: { ...rain.resolved, sourceKey: 'agronomy-src-zone' } };
    expect(formatPartial?.({ ...partial, count: 6, expected: 7 }, agronomy)).toBe('analysis.tooltip.partialDays');
    expect(formatPartial?.({ ...partial, quality: null }, rain)).toBe('');
    const amount: AnalysisSeries = { ...rain, resolved: { ...rain.resolved, channelKey: 'rain_mm_delta' } };
    expect(formatPartial?.({ ...partial, count: 2, expected: null, quality: null }, amount)).toBe('analysis.tooltip.reportsReceived');
  });
  describe('auto-stack of a crowded overlaid chart', () => {
    let notify: ((entries: Array<{ contentRect: { width: number; height: number } }>) => void) | null = null;
    class ResizeObserverStub {
      constructor(cb: typeof notify) { notify = cb; }
      observe() {}
      disconnect() {}
    }
    const threeUnits = () => [s('a', 'kPa'), s('b', 'C'), s('c', 'um')];
    const renderAt = (width: number, onAxisRename = vi.fn()) => {
      globalThis.ResizeObserver = ResizeObserverStub as unknown as typeof ResizeObserver;
      const utils = render(<AnalysisChartPanel series={threeUnits()} mode="timeline" layout="overlaid" toggles={{ normalize: false }} channelMeta={new Map()} onAxisRename={onAxisRename} />);
      act(() => notify?.([{ contentRect: { width, height: 360 } }]));
      return utils;
    };
    const previous = globalThis.ResizeObserver;
    afterEach(() => { globalThis.ResizeObserver = previous; notify = null; });

    it('renders stacked panels on a phone, with a note, while the requested layout stays overlaid', () => {
      renderAt(390);
      expect(buildTimeSeriesOption).toHaveBeenLastCalledWith(expect.objectContaining({ multiAxis: false }));
      expect(screen.getByRole('status')).toHaveTextContent('analysis.autoStack.note');
      const frame = screen.getByTestId('analysis-chart-frame');
      expect(frame).toHaveAttribute('data-requested-layout', 'overlaid');
      expect(frame).toHaveAttribute('data-effective-layout', 'stacked');
      // Stacked panels need the stacked height.
      expect(frame).toHaveStyle({ minHeight: '720px' });
    });

    it('stacks at 320 px as well', () => {
      renderAt(320);
      expect(screen.getByTestId('analysis-chart-frame')).toHaveAttribute('data-effective-layout', 'stacked');
    });

    it('offers a session-only toggle back to overlaid without touching the saved view', () => {
      const onAxisRename = vi.fn();
      renderAt(390, onAxisRename);
      const toggle = screen.getByRole('button', { name: 'analysis.autoStack.showOverlaid' });
      expect(toggle).toHaveAttribute('aria-pressed', 'false');
      fireEvent.click(toggle);
      expect(toggle).toHaveAttribute('aria-pressed', 'true');
      expect(buildTimeSeriesOption).toHaveBeenLastCalledWith(expect.objectContaining({ multiAxis: true }));
      expect(screen.getByTestId('analysis-chart-frame')).toHaveAttribute('data-effective-layout', 'overlaid');
      // The panel has no way to write the view; nothing else was called.
      expect(onAxisRename).not.toHaveBeenCalled();
    });

    it('gives the toggle a 44 px touch target without a 44 px tall pill, and a visible pressed mark', () => {
      renderAt(390);
      const toggle = screen.getByRole('button', { name: 'analysis.autoStack.showOverlaid' });
      // min-h-11 = 44 px hit area; the negative block margin keeps the note bar compact.
      expect(toggle).toHaveClass('min-h-11', 'inline-flex', 'items-center', '-my-3');
      const pill = toggle.querySelector('[data-part="pill"]');
      expect(pill).toHaveClass('py-0.5', 'border');
      expect(toggle.querySelector('[data-part="check"]')).toBeNull();
      fireEvent.click(toggle);
      expect(toggle.querySelector('[data-part="check"]')).toHaveAttribute('aria-hidden', 'true');
    });

    it('stays overlaid without a note on a wide screen', () => {
      renderAt(1440);
      expect(buildTimeSeriesOption).toHaveBeenLastCalledWith(expect.objectContaining({ multiAxis: true }));
      expect(screen.getByTestId('analysis-chart-frame')).toHaveAttribute('data-effective-layout', 'overlaid');
      expect(screen.queryByRole('status')).not.toBeInTheDocument();
    });
  });
});
