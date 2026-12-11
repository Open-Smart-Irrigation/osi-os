import { describe, expect, it } from 'vitest';
import { buildCorrelationOption, buildSmallMultiplesOption, buildTimeSeriesOption } from '../echartsOptions';
import { SERIES_PALETTE, seriesColor, seriesDash } from '../seriesColors';
import { groupByUnit } from '../unitGrouping';
import type { ChartTheme } from '../chartTheme';
import type { AnalysisSeries } from '../types';

function mk(id: string, unit: string, values: Array<number | null>, label = id): AnalysisSeries {
  return {
    seriesId: id,
    resolved: { hubEui: null, zoneId: 1, cardType: 'soil', sourceKey: 's', channelKey: id.split('@')[0] },
    label,
    unit,
    coveragePct: 100,
    points: values.map((value, i) => ({ t: `2026-06-18T0${i}:00:00Z`, value, count: value === null ? 0 : 1, quality: value === null ? null : 'ok' })),
    truncated: false,
    cadence: 'hourly',
    timezone: null,
  };
}

const DARK: ChartTheme = { text: '#C3CCC7', axisLine: '#91A09A', gridLine: '#3A4540' };
type Axis = Record<string, any>;

function stacked(series: AnalysisSeries[], theme?: ChartTheme) {
  return buildTimeSeriesOption({ panels: groupByUnit(series), series, normalize: false, multiAxis: false, viewport: { width: 900, height: 700 }, theme });
}

describe('dark theme axes', () => {
  const series = [mk('swt_1', 'kPa', [10, 40]), mk('ambient_temperature', '°C', [12, 21])];

  it('draws readable axis titles, ticks and quiet grid lines on the dark surface', () => {
    const opt = stacked(series, DARK);
    for (const axis of opt.yAxis as Axis[]) {
      expect(axis.nameTextStyle.color).toBe(DARK.text);
      expect(axis.axisLabel.color).toBe(DARK.text);
      expect(axis.splitLine.lineStyle.color).toBe(DARK.gridLine);
    }
    for (const axis of opt.xAxis as Axis[]) expect(axis.axisLabel.color).toBe(DARK.text);
  });

  it('leaves the light theme on the ECharts defaults', () => {
    const opt = stacked(series);
    for (const axis of opt.yAxis as Axis[]) {
      expect(axis.splitLine).toBeUndefined();
      expect(axis.axisLabel).toBeUndefined();
      expect(axis.nameTextStyle.color).toBe('#475569');
    }
  });

  it('themes the small multiples cells and the correlation axes and legend', () => {
    const cells = buildSmallMultiplesOption(series, false, undefined, undefined, { width: 900, height: 480 }, DARK);
    for (const axis of cells.yAxis as Axis[]) {
      expect(axis.nameTextStyle.color).toBe(DARK.text);
      expect(axis.splitLine.lineStyle.color).toBe(DARK.gridLine);
    }
    const scatter = buildCorrelationOption({
      zonePairs: [{ groupId: 'zone:1', zoneId: 1, label: 'Zone 1', points: [[1, 2]] }],
      channelXLabel: 'X', channelYLabel: 'Y', theme: DARK,
    });
    expect((scatter.legend as Axis).textStyle.color).toBe(DARK.text);
    expect((scatter.yAxis as Axis[])[0].nameTextStyle.color).toBe(DARK.text);
    expect((scatter.xAxis as Axis[])[0].splitLine.lineStyle.color).toBe(DARK.gridLine);
  });
});

describe('more than eight series', () => {
  it('keeps the first eight solid and dashes the repeats so no two of 25 lines look alike', () => {
    const many = Array.from({ length: 25 }, (_, i) => mk(`ch${i}`, 'kPa', [i, i + 1]));
    const opt = stacked(many);
    const drawn = opt.series as Axis[];
    expect(drawn.slice(0, 8).every((s) => s.lineStyle === undefined)).toBe(true);
    expect(drawn[8].lineStyle.type).toEqual(seriesDash(8));
    expect(drawn[16].lineStyle.type).not.toEqual(drawn[8].lineStyle.type);
    const looks = drawn.map((s) => `${s.color}|${JSON.stringify(s.lineStyle?.type ?? null)}`);
    expect(new Set(looks).size).toBe(25);
    expect(drawn[8].color).toBe(SERIES_PALETTE[0]);
    expect(seriesColor(8)).toBe(SERIES_PALETTE[0]);
  });

  it('applies the same pattern in small multiples', () => {
    const many = Array.from({ length: 10 }, (_, i) => mk(`ch${i}`, 'kPa', [i, i + 1]));
    const drawn = buildSmallMultiplesOption(many, false).series as Axis[];
    expect(drawn[7].lineStyle).toBeUndefined();
    expect(drawn[9].lineStyle.type).toEqual(seriesDash(9));
  });
});

describe('temperature, battery and pressure axes', () => {
  const temp = mk('ambient_temperature', '°C', [11, 24]);
  const volt = mk('bat_v', 'V', [3.58, 3.64]);
  const kpa = mk('swt_1', 'kPa', [12, 40]);
  const rain = mk('rain_mm_per_hour', 'mm/h', [0, 0, 3.2]);

  it('fits the axis to the data for °C, V and hPa, never for zero-based quantities', () => {
    const opt = stacked([temp, volt, kpa, rain, mk('barometric_pressure_hpa', 'hPa', [1006, 1019])]);
    const byUnit = Object.fromEntries(groupByUnit([temp, volt, kpa, rain, mk('p', 'hPa', [1])]).map((p, i) => [p.unit, (opt.yAxis as Axis[])[i]]));
    expect(byUnit['°C'].scale).toBe(true);
    expect(byUnit.V.scale).toBe(true);
    expect(byUnit.hPa.scale).toBe(true);
    expect(byUnit.kPa.scale).toBeUndefined();
    expect(byUnit['mm/h'].scale).toBeUndefined();
  });

  it('rounds a fitted axis out to round ticks and never zooms tighter than its minimum span', () => {
    const t = (stacked([mk('ambient_temperature', '°C', [10.43, 25.29])]).yAxis as Axis[])[0];
    expect([t.min, t.max, t.interval]).toEqual([10, 30, 5]);
    // A battery that drifts 0.02 V in a week is not drawn as a cliff.
    const v = (stacked([mk('bat_v', 'V', [3.6, 3.62])]).yAxis as Axis[])[0];
    expect(v.max - v.min).toBeGreaterThanOrEqual(1);
    expect(v.min).toBeLessThanOrEqual(3.6);
    expect(v.max).toBeGreaterThanOrEqual(3.62);
    const neg = (stacked([mk('ambient_temperature', '°C', [-2, 3])]).yAxis as Axis[])[0];
    expect(neg.min).toBeLessThanOrEqual(-2);
    expect(neg.max).toBeGreaterThanOrEqual(3);
    // No readings yet: just the data fit, nothing to round.
    expect((stacked([mk('ambient_temperature', '°C', [null, null])]).yAxis as Axis[])[0]).toMatchObject({ scale: true });
  });

  it('does not fit a normalized axis and fits each overlaid axis on its own unit', () => {
    const series = [temp, kpa];
    const normalized = buildTimeSeriesOption({ panels: groupByUnit(series), series, normalize: true, multiAxis: false, viewport: { width: 900, height: 400 } });
    expect((normalized.yAxis as Axis[])[0].scale).toBeUndefined();
    const overlaid = buildTimeSeriesOption({ panels: groupByUnit(series), series, normalize: false, multiAxis: true, viewport: { width: 900, height: 400 } });
    expect((overlaid.yAxis as Axis[]).map((axis) => axis.scale)).toEqual([true, undefined]);
  });

  it('keeps legitimate zero readings and gaps in the data and never clips a line at the axis floor', () => {
    const opt = stacked([mk('swt_1', 'kPa', [0, null, 5]), rain]);
    const drawn = opt.series as Axis[];
    expect(drawn[0].data.map(([, v]: [string, number | null]) => v)).toEqual([0, null, 5]);
    expect(drawn[0].connectNulls).toBe(false);
    expect(drawn[1].data.map(([, v]: [string, number | null]) => v)).toEqual([0, 0, 3.2]);
    for (const s of drawn) expect(s.clip).toBe(false);
  });

  it('fits a temperature scatter axis too and keeps a soil-tension axis at zero', () => {
    const scatter = buildCorrelationOption({
      zonePairs: [{ groupId: 'zone:1', zoneId: 1, label: 'Zone 1', points: [[20, 11]] }],
      channelXLabel: 'Soil tension (kPa)', channelYLabel: 'Air temperature (°C)', channelXUnit: 'kPa', channelYUnit: '°C',
    });
    expect((scatter.xAxis as Axis[])[0].scale).toBeUndefined();
    expect((scatter.yAxis as Axis[])[0].scale).toBe(true);
  });
});

describe('small multiples cell titles', () => {
  const zoneA = mk('swt_1@A', 'kPa', [10, 40], 'Tomato · Kiwi Row 3 - Soil tension 1');
  const zoneB = mk('swt_1@B', 'kPa', [12, 44], 'Cabbage · Kiwi Cabbage - Soil tension 1');
  const air = mk('ambient_temperature@A', '°C', [12, 21], 'Tomato · Kiwi Row 3 - Air temperature');
  const viewport = { width: 1000, height: 480 };
  const names: Record<string, string> = { swt_1: 'Soil tension 1 (kPa)', ambient_temperature: 'Air temperature (°C)' };
  const resolve = (key: string) => names[key] ?? key;
  const cells = (list: AnalysisSeries[], size = viewport) => buildSmallMultiplesOption(list, false, resolve, undefined, size);

  it('names the zone and device of cells that would share a channel title', () => {
    const axes = cells([zoneA, zoneB, air]).yAxis as Axis[];
    expect(axes[0].name).toBe('Tomato · Kiwi Row 3\nSoil tension 1 (kPa)');
    expect(axes[1].name).toBe('Cabbage · Kiwi Cabbage\nSoil tension 1 (kPa)');
    expect(axes[0].name).not.toBe(axes[1].name);
    // The unique cell stays one line.
    expect(axes[2].name).toBe('Air temperature (°C)');
  });

  it('leaves room for the second title line only when a title collides', () => {
    const top = (list: AnalysisSeries[]) => ((cells(list).grid as Axis[])[0].top as number);
    expect(top([zoneA, zoneB])).toBeGreaterThan(top([zoneA, air]));
  });

  it('shortens a long device label with an ellipsis and keeps the full text for the hover tooltip', () => {
    const longA = { ...zoneA, label: 'Lysimeter 1 — north-east terrace station · Dragino LSN50 Chameleon array lysimeter east - Soil tension 1' };
    const axes = cells([longA, zoneB], { width: 600, height: 480 }).yAxis as Axis[];
    expect(axes[0].name.split('\n')[0].endsWith('…')).toBe(true);
    expect(axes[0].tooltip.show).toBe(true);
    expect(axes[0].tooltip.formatter()).toContain('Dragino LSN50 Chameleon array lysimeter east');
  });
});

describe('correlation titles', () => {
  it('uses the labels it is given, with the unit fallback for a cramped axis', () => {
    const scatter = buildCorrelationOption({
      zonePairs: [{ groupId: 'zone:1', zoneId: 1, label: 'Zone 1', points: [[1, 2]] }],
      channelXLabel: 'Soil tension (kPa)', channelYLabel: 'Air temperature (°C)', channelXUnit: 'kPa', channelYUnit: '°C',
      viewport: { width: 900, height: 500 },
    });
    expect((scatter.yAxis as Axis[])[0].name).toBe('Air temperature (°C)');
  });
});
