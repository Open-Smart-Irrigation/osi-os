import { init, use } from 'echarts/core';
import { SVGRenderer } from 'echarts/renderers';
import { describe, expect, it } from 'vitest';
// Registers exactly the chart parts the app ships with.
import '../../components/analysis/EChart';
import { buildSmallMultiplesOption, buildTimeSeriesOption } from '../echartsOptions';
import { seriesColor } from '../seriesColors';
import { groupByUnit } from '../unitGrouping';
import type { AnalysisSeries } from '../types';

use([SVGRenderer]);

type Drawn = Record<string, any>;

function mk(id: string, unit: string, values: Array<number | null>, cadence: AnalysisSeries['cadence'] = 'hourly'): AnalysisSeries {
  return {
    seriesId: id,
    resolved: { hubEui: null, zoneId: 1, cardType: 'soil', sourceKey: 's', channelKey: id },
    label: id,
    unit,
    coveragePct: 50,
    points: values.map((value, i) => ({ t: at(i), value, count: value === null ? 0 : 1, quality: value === null ? null : 'ok' })),
    truncated: false,
    cadence,
    timezone: null,
  };
}

const at = (i: number) => `2026-06-18T${String(i).padStart(2, '0')}:00:00Z`;

const VIEWPORT = { width: 900, height: 600 };

// A lone value between gaps, a measured zero between gaps, and a two-point line.
const GAPPY = [null, 12, null, 0, null, 5, 6, null];
const LONE = [{ coord: [at(1), 12] }, { coord: [at(3), 0] }];

function layouts(series: AnalysisSeries[]): Array<[string, Record<string, unknown>]> {
  const panels = groupByUnit(series);
  const base = { panels, series, normalize: false, viewport: VIEWPORT };
  return [
    ['single axis', buildTimeSeriesOption({ ...base, multiAxis: false, panels: panels.slice(0, 1) })],
    ['overlaid', buildTimeSeriesOption({ ...base, multiAxis: true })],
    ['stacked', buildTimeSeriesOption({ ...base, multiAxis: false })],
    ['export', buildTimeSeriesOption({ ...base, multiAxis: false, includeLegend: true })],
    ['small multiples', buildSmallMultiplesOption(series, false, undefined, undefined, VIEWPORT)],
  ];
}

/** How many filled shapes in the series colour the rendered chart holds: the dots, never the line. */
function dotsDrawn(option: Record<string, unknown>): number {
  const chart = init(null, null, { renderer: 'svg', ssr: true, ...VIEWPORT });
  try {
    chart.setOption({ ...option, legend: undefined, animation: false });
    const svg = chart.renderToSVGString();
    return (svg.match(new RegExp(`fill="${seriesColor(0)}"`, 'gi')) ?? []).length;
  } finally {
    chart.dispose();
  }
}

describe('isolated points', () => {
  const series = [mk('swt_1', 'kPa', GAPPY), mk('ambient_temperature', '°C', [11, 12, 13, 14, 15, 16, 17, 18])];

  it.each(layouts(series))('marks every point with a gap on both sides (%s)', (_name, option) => {
    const [gappy, dense] = option.series as Drawn[];
    expect(gappy.markPoint.data).toEqual(LONE);
    expect(gappy).toMatchObject({ showSymbol: false, connectNulls: false });
    expect(gappy.markPoint).toMatchObject({ silent: true, symbol: 'circle', symbolSize: 4, label: { show: false } });
    expect(gappy.data.map((pair: unknown[]) => pair[1])).toEqual(GAPPY);
    expect(dense.showSymbol).toBe(false);
    expect(dense.markPoint).toBeUndefined();
  });

  it.each(layouts(series))('draws the dots with the registered chart parts (%s)', (_name, option) => {
    expect(dotsDrawn(option)).toBe(2);
  });

  it('draws a series that is a single point', () => {
    const [, option] = layouts([mk('swt_1', 'kPa', [7])])[0];
    expect((option.series as Drawn[])[0].markPoint.data).toEqual([{ coord: [at(0), 7] }]);
    expect(dotsDrawn(option)).toBe(1);
  });

  it('marks the first and last value when the only neighbour is a gap', () => {
    const [, option] = layouts([mk('swt_1', 'kPa', [3, null, 4])])[0];
    expect((option.series as Drawn[])[0].markPoint.data).toEqual([{ coord: [at(0), 3] }, { coord: [at(2), 4] }]);
  });

  it('places the dot on the normalised value', () => {
    const one = [mk('swt_1', 'kPa', [10, 20, null, 30])];
    const option = buildTimeSeriesOption({ panels: groupByUnit(one), series: one, normalize: true, multiAxis: false });
    expect((option.series as Drawn[])[0].markPoint.data).toEqual([{ coord: [at(3), 100] }]);
  });

  it('leaves dense, empty and daily series as they were', () => {
    for (const values of [[1, 2, 3], [null, null], []]) {
      const [, option] = layouts([mk('swt_1', 'kPa', values)])[0];
      expect((option.series as Drawn[])[0].markPoint).toBeUndefined();
    }
    const [, daily] = layouts([mk('et0', 'mm', GAPPY, 'daily')])[0];
    expect((daily.series as Drawn[])[0]).toMatchObject({ showSymbol: true, symbolSize: 4 });
    expect((daily.series as Drawn[])[0].markPoint).toBeUndefined();
  });
});
