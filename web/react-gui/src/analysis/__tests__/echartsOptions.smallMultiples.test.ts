import { describe, it, expect } from 'vitest';
import { buildSmallMultiplesOption } from '../echartsOptions';
import { SERIES_PALETTE } from '../seriesColors';
import type { AnalysisSeries } from '../types';

function series(id: string): AnalysisSeries {
  return {
    seriesId: id,
    resolved: { hubEui: null, zoneId: 1, cardType: 'soil', sourceKey: 'root-zone', channelKey: 'swt_1' },
    label: id, unit: 'kPa', coveragePct: 100,
    points: [{ t: '2026-06-18T00:00:00Z', value: 1, count: 1, quality: 'ok' }],
    truncated: false, cadence: 'hourly', timezone: null,
  };
}

describe('buildSmallMultiplesOption', () => {
  it('renders one grid, x-axis, y-axis and line series per series', () => {
    const option = buildSmallMultiplesOption([series('a'), series('b'), series('c')], false);
    expect(option.color).toEqual(SERIES_PALETTE);
    expect((option.grid as unknown[])).toHaveLength(3);
    expect((option.xAxis as unknown[])).toHaveLength(3);
    expect((option.yAxis as unknown[])).toHaveLength(3);
    expect((option.series as Array<Record<string, unknown>>)).toHaveLength(3);
    expect((option.series as Array<Record<string, unknown>>)[2].xAxisIndex).toBe(2);
    expect((option.series as Array<Record<string, unknown>>)[0].connectNulls).toBe(false);
  });

  it('handles an empty selection', () => {
    const option = buildSmallMultiplesOption([], false);
    expect((option.grid as unknown[])).toHaveLength(0);
    expect((option.series as unknown[])).toHaveLength(0);
  });

  it('thins the date ticks of each cell so labels in a narrow cell cannot touch', () => {
    const option = buildSmallMultiplesOption([series('a'), series('b'), series('c')], false, undefined, undefined, { width: 852, height: 683 });
    const grids = option.grid as Array<{ width: number }>;
    for (const [i, axis] of (option.xAxis as Array<{ splitNumber: number; axisLabel: { hideOverlap: boolean } }>).entries()) {
      expect(axis.axisLabel.hideOverlap).toBe(true);
      expect(axis.splitNumber).toBeLessThanOrEqual(Math.floor(grids[i]!.width / 80));
      expect(axis.splitNumber).toBeGreaterThanOrEqual(2);
    }
  });

  it('reserves room for a two-digit top tick when the data ends at one digit', () => {
    const wind = { ...series('w'), points: [2.1, 8.4].map((value, i) => ({ t: `2026-06-18T0${i}:00:00Z`, value, count: 1, quality: 'ok' })) };
    const twoDigit = { ...series('f'), points: [10, 18].map((value, i) => ({ t: `2026-06-18T0${i}:00:00Z`, value, count: 1, quality: 'ok' })) };
    const left = (item: AnalysisSeries) => ((buildSmallMultiplesOption([item], false, undefined, undefined, { width: 852, height: 240 }).grid as Array<{ left: number }>)[0]!.left);
    expect(left(wind)).toBeGreaterThanOrEqual(left(twoDigit));
  });
});
