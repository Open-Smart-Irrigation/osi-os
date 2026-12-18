import { DAILY_AGRONOMY_SOURCE_KEY, type AnalysisPoint, type AnalysisSeries } from './types';
import type { ZonePairs } from './correlation';
import type { UnitPanel } from './unitGrouping';
import { SERIES_PALETTE, seriesColor, seriesLineStyle } from './seriesColors';
import type { ChartTheme } from './chartTheme';
import { canonicalize } from '../channels/registry';
import { prettyUnit } from './channelLabels';
import { smallMultiplesColumns, type ChartViewport } from './chartGeometry';
import { fitAxisTitle, fitText } from '../charts/axisLayout';
import {
  LABEL_MARGIN,
  NAME_BAND,
  NAME_SPACING,
  OUTER_PAD,
  RIGHT_PAD_NO_AXIS,
  axisBand,
  axisValues,
  overlaidMargins,
  tickLabelWidth,
} from './axisBands';

/** Names a value axis; `axisSeries` are the series drawn on it. */
export type AxisLabelResolver = (channelKey: string, unit: string | null, axisSeries?: AnalysisSeries[]) => string;

export interface TimeSeriesOptionInput {
  panels: UnitPanel[];
  series: AnalysisSeries[];
  normalize: boolean;
  multiAxis: boolean;
  includeLegend?: boolean;
  resolveAxisLabel?: AxisLabelResolver;
  formatPartial?: PartialFormatter;
  /** Measured chart size. Margins and title fitting use it; a default stands in before the first measurement. */
  viewport?: ChartViewport;
  /** Dark-theme chart colours; omitted for the light theme and for exports. */
  theme?: ChartTheme;
}

/** Text appended to a tooltip value, e.g. " (23 of 24 h)" for a partial sum; '' for none. */
export type PartialFormatter = (point: AnalysisPoint, series: AnalysisSeries) => string;

export type PointNoteTranslate = (key: string, options: Record<string, unknown>) => string;

// Rain amounts are sparse event reports: the gateway sends `expected: null` for them
// and the tooltip states the received count, never a coverage percentage.
const RAIN_AMOUNT_KEYS = new Set(['rain_mm_delta', 'rain_tips_delta']);

/**
 * The tooltip note of one point: " · 2 reports received" for a rain amount, " (23 of 24 h)"
 * for a partial weather sum (days for a weekly agronomy bucket), '' otherwise.
 */
export function formatPointNote(point: AnalysisPoint, item: AnalysisSeries, t: PointNoteTranslate): string {
  if (RAIN_AMOUNT_KEYS.has(canonicalize(item.resolved.channelKey)) && point.expected === null) {
    return t('analysis.tooltip.reportsReceived', { count: point.count });
  }
  if (point.quality !== 'partial' || point.expected == null) return '';
  const key = item.resolved.sourceKey === DAILY_AGRONOMY_SOURCE_KEY ? 'analysis.tooltip.partialDays' : 'analysis.tooltip.partialHours';
  return t(key, { count: point.count, expected: point.expected });
}

const tooltipValueFormatter = (value: number | null | undefined, unit?: string | null) => (
  value == null || !Number.isFinite(Number(value)) ? '–' : Number(value).toFixed(unit === 'pF' ? 2 : 1)
);

const NAME_FONT_PX = 12;
const CONTEXT_LINE_PX = 14;
const DEFAULT_WIDTH = 720;
const SINGLE_DEFAULT_HEIGHT = 360;
const STACKED_DEFAULT_PANEL_HEIGHT = 240;
const SMALL_MULTIPLE_DEFAULT_CELL_HEIGHT = 220;

const NAME_TEXT_STYLE = { fontSize: NAME_FONT_PX, fontWeight: 500 as const, color: '#475569' };

// Units whose zero is not a meaningful floor: an axis forced down to 0 leaves a
// 3.6 V battery or a 1013 hPa pressure as a flat line. These axes fit the data
// (ECharts `scale: true`); every other unit keeps its zero baseline. The value is
// the smallest span an axis may zoom to, so a battery that drifts 0.02 V in a week
// is not drawn as a cliff.
const DATA_FITTED_MIN_SPAN: Record<string, number> = { C: 5, '°C': 5, V: 1, hPa: 10 };

/**
 * Value-axis options for a unit that fits its data: the data extent widened to at
 * least the unit's minimum span, rounded out to a 1/2/5 step so the end ticks are
 * round numbers (a bare `scale: true` would zoom without a minimum span).
 */
function fittedAxisOptions(units: Array<string | null | undefined>, normalize: boolean, values: number[]): Record<string, unknown> {
  if (normalize || units.length === 0) return {};
  const spans = units.map((unit) => DATA_FITTED_MIN_SPAN[unit ?? '']);
  if (spans.some((span) => span === undefined)) return {};
  const finite = values.filter((value) => Number.isFinite(value));
  if (finite.length === 0) return { scale: true };
  const minSpan = Math.max(...spans);
  let lo = Math.min(...finite);
  let hi = Math.max(...finite);
  if (hi - lo < minSpan) {
    const mid = (lo + hi) / 2;
    lo = mid - minSpan / 2;
    hi = mid + minSpan / 2;
  }
  const raw = (hi - lo) / 4;
  const pow = 10 ** Math.floor(Math.log10(raw));
  const lead = raw / pow;
  const step = (lead <= 1 ? 1 : lead <= 2 ? 2 : lead <= 5 ? 5 : 10) * pow;
  const tidy = (value: number) => Number(value.toFixed(10));
  return {
    scale: true,
    min: tidy(Math.floor(lo / step + 1e-9) * step),
    max: tidy(Math.ceil(hi / step - 1e-9) * step),
    interval: tidy(step),
  };
}

/** Axis colours for the dark theme; nothing for the light theme, which keeps the ECharts defaults. */
function axisChrome(theme?: ChartTheme): Record<string, unknown> {
  if (!theme) return {};
  return {
    axisLine: { lineStyle: { color: theme.axisLine } },
    axisTick: { lineStyle: { color: theme.axisLine } },
    axisLabel: { color: theme.text },
    splitLine: { lineStyle: { color: theme.gridLine } },
  };
}

function timeAxisLabel(theme?: ChartTheme): Record<string, unknown> {
  return theme ? { ...TIME_AXIS_LABEL, color: theme.text } : TIME_AXIS_LABEL;
}

function escapeHtml(value: string): string {
  return value
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;')
    .replace(/'/g, '&#39;');
}

// The markup of ECharts 5.6's default axis tooltip (component/tooltip/tooltipMarkup.js
// with the default text style): a grey header, then per series the marker, the name
// on the left and the value in bold on the right. The formatter below replaces the
// ECharts default for every series of a chart that passes formatPartial — device
// series do not keep their stock look either, they get the same rebuilt rows. On
// the stacked layout, `drawn` lists series panel-then-series (see buildTimeSeriesOption
// below), so a merged tooltip across the linked grids shows one time header and the
// rows top panel first.
const TOOLTIP_NAME_STYLE = 'font-size:12px;color:#6e7079;font-weight:400';
const TOOLTIP_VALUE_STYLE = 'font-size:14px;color:#464646;font-weight:900';

function tooltipBlock(content: string, topGap: number): string {
  return `<div style="margin: ${topGap}px 0 0;line-height:1;">${content}<div style="clear:both"></div></div>`;
}

function tooltipRow(marker: string, name: string, value: string, topGap: number): string {
  return tooltipBlock(
    `${marker}<span style="${TOOLTIP_NAME_STYLE};margin-left:2px">${escapeHtml(name)}</span>`
      + `<span style="float:right;margin-left:20px;${TOOLTIP_VALUE_STYLE}">${escapeHtml(value)}</span>`,
    topGap,
  );
}

interface AxisTooltipParam {
  seriesIndex?: number;
  dataIndex?: number;
  marker?: string;
  seriesName?: string;
  value?: unknown;
  axisValueLabel?: string;
}

// `drawn` lists the series in ECharts series order, so a hovered
// (seriesIndex, dataIndex) finds its AnalysisPoint and the partial marker.
function axisTooltip(drawn: AnalysisSeries[], formatPartial?: PartialFormatter): Record<string, unknown> {
  // Callers without formatPartial (the builder tests) keep ECharts' own tooltip.
  if (!formatPartial) return {
    trigger: 'axis',
    valueFormatter: (value: number | null | undefined) => tooltipValueFormatter(value, drawn.length === 1 ? drawn[0]?.unit : null),
  };
  return {
    trigger: 'axis',
    valueFormatter: tooltipValueFormatter,
    formatter: (params: unknown) => {
      const list = (Array.isArray(params) ? params : [params]) as AxisTooltipParam[];
      const rows = list.map((param, index) => {
        const item = drawn[param.seriesIndex ?? -1];
        const point = item?.points[param.dataIndex ?? -1];
        const raw = Array.isArray(param.value) ? param.value[1] : param.value;
        const text = tooltipValueFormatter(typeof raw === 'number' ? raw : null, item?.unit);
        const suffix = item && point ? formatPartial(point, item) : '';
        return tooltipRow(param.marker ?? '', param.seriesName ?? '', `${text}${suffix}`, index > 0 ? 10 : 0);
      }).join('');
      const header = list[0]?.axisValueLabel;
      return header
        ? tooltipBlock(`<div style="${TOOLTIP_NAME_STYLE};line-height:1;">${escapeHtml(header)}</div>${tooltipBlock(rows, 10)}`, 0)
        : tooltipBlock(rows, 0);
    },
  };
}

// A value with a gap (or the range edge) on both sides has no line to either side,
// so something else must keep it visible. Daily series show every symbol. Hourly and
// device series keep the plain line and mark only those lone values: a markPoint
// leaves the hover symbol and the dense rendering as they are.
function symbolSpec(s: AnalysisSeries, data: [string, number | null][]): Record<string, unknown> {
  if (s.cadence === 'daily') return { showSymbol: true, symbolSize: 4 };
  const lone = data.filter(([, value], i) => (
    value !== null && (data[i - 1]?.[1] ?? null) === null && (data[i + 1]?.[1] ?? null) === null
  ));
  if (lone.length === 0) return { showSymbol: false };
  return {
    showSymbol: false,
    markPoint: { silent: true, symbol: 'circle', symbolSize: 4, label: { show: false }, data: lone.map((coord) => ({ coord })) },
  };
}

interface AxisTitle {
  full: string;
  /** Unit-only fallback for a cramped axis. */
  short: string | null;
  /** Channel key of an editable (renameable) title. */
  editableKey?: string;
}

function axisTitle(
  axisSeries: AnalysisSeries[],
  normalize: boolean,
  resolveAxisLabel?: AxisLabelResolver,
): AxisTitle {
  if (normalize) return { full: '%', short: null };
  if (axisSeries.length === 0) return { full: '', short: null };
  const units = Array.from(new Set(axisSeries.map((s) => s.unit ?? '').filter(Boolean)));
  if (units.length > 1) {
    return { full: units.map((u) => prettyUnit(u)).join(', '), short: null };
  }
  const key = canonicalize(axisSeries[0]?.resolved.channelKey ?? '');
  const unit = axisSeries[0]?.unit ?? null;
  const full = resolveAxisLabel ? resolveAxisLabel(key, unit, axisSeries) : (unit ? `${key} (${prettyUnit(unit)})` : key);
  return { full, short: unit ? prettyUnit(unit) : null, editableKey: key };
}

/**
 * Name options for one value axis. `parallel` draws the title rotated along the
 * axis, `top` draws it horizontally above the plot (small-multiple cells).
 * A title longer than `maxPx` falls back to its unit, then to an ellipsis; the
 * full title then shows as a tooltip on hover.
 */
function axisNameOptions(
  title: AxisTitle,
  placement: 'parallel' | 'top',
  maxPx: number,
  labelWidth: number,
  axisIndex: number,
  theme?: ChartTheme,
  /** Small multiples: which series this cell draws, on a first line above the channel title. */
  context?: string,
): Record<string, unknown> {
  const fitted = fitAxisTitle(title.full, { maxPx: Math.max(0, maxPx), short: title.short, fontPx: NAME_FONT_PX });
  const contextText = placement === 'top' && context ? fitText(context, Math.max(0, maxPx), NAME_FONT_PX) : '';
  const nameColor = theme ? { color: theme.text } : {};
  const base: Record<string, unknown> = placement === 'parallel'
    ? {
      name: fitted.text,
      nameLocation: 'middle',
      nameRotate: 90,
      nameGap: labelWidth + LABEL_MARGIN + NAME_SPACING,
      nameTextStyle: { ...NAME_TEXT_STYLE, ...nameColor },
    }
    : {
      name: contextText ? `${contextText}\n${fitted.text}` : fitted.text,
      nameLocation: 'end',
      nameRotate: 0,
      nameGap: 8,
      nameTextStyle: { ...NAME_TEXT_STYLE, ...nameColor, align: 'left', ...(contextText ? { lineHeight: CONTEXT_LINE_PX } : {}) },
    };
  if (title.editableKey) {
    base.id = `${title.editableKey}#${axisIndex}`;
    base.triggerEvent = true;
  }
  if (fitted.shortened || (contextText && contextText !== context)) {
    const full = escapeHtml(contextText && context ? `${context} · ${fitted.full}` : fitted.full);
    // ECharts 5.6 hands this axis tooltip to the name and to every tick label; only a tick
    // label's params carry `tickIndex`, and it keeps its own text.
    base.tooltip = {
      show: true,
      formatter: (params?: { name?: unknown; tickIndex?: unknown }) => (
        params && params.tickIndex != null ? escapeHtml(String(params.name ?? '')) : full
      ),
    };
  }
  return base;
}

const TIME_AXIS_LABEL = {
  formatter: {
    year: '{yyyy}',
    month: '{MMM}',
    day: '{dd}.{MM}.',
    hour: '{HH}:{mm}',
    minute: '{HH}:{mm}',
    second: '{HH}:{mm}:{ss}',
  },
};

const EXPORT_LEGEND = { bottom: 8, type: 'scroll' as const };

interface DisplayLabelItem {
  identity: string;
  label: string;
}

/** ECharts uses series.name as the legend key, so duplicate labels need stable display names. */
function uniqueDisplayLabels(items: DisplayLabelItem[]): Map<string, string> {
  const byLabel = new Map<string, DisplayLabelItem[]>();
  for (const item of items) {
    const group = byLabel.get(item.label) ?? [];
    group.push(item);
    byLabel.set(item.label, group);
  }

  const used = new Set(
    Array.from(byLabel.entries())
      .filter(([, group]) => group.length === 1)
      .map(([label]) => label),
  );
  const displayLabels = new Map<string, string>();
  for (const [label, group] of byLabel) {
    if (group.length === 1) {
      displayLabels.set(group[0].identity, label);
      continue;
    }
    let suffix = 1;
    for (const item of [...group].sort((a, b) => a.identity.localeCompare(b.identity))) {
      let candidate = `${label} (${suffix})`;
      while (used.has(candidate)) {
        suffix += 1;
        candidate = `${label} (${suffix})`;
      }
      displayLabels.set(item.identity, candidate);
      used.add(candidate);
      suffix += 1;
    }
  }
  return displayLabels;
}

function seriesData(series: AnalysisSeries, normalize: boolean): [string, number | null][] {
  if (!normalize) return series.points.map((p) => [p.t, p.value]);
  const values = series.points.map((p) => p.value).filter((v): v is number => v !== null);
  if (values.length === 0) return series.points.map((p) => [p.t, null]);
  const min = Math.min(...values);
  const max = Math.max(...values);
  const span = max - min;
  return series.points.map((p) => [
    p.t,
    p.value === null ? null : span === 0 ? 50 : ((p.value - min) / span) * 100,
  ]);
}

function lineSeries(
  s: AnalysisSeries,
  normalize: boolean,
  axisIndex: number,
  stacked: boolean,
  order: number,
  displayName: string,
): Record<string, unknown> {
  const data = seriesData(s, normalize);
  return {
    name: displayName,
    type: 'line',
    color: seriesColor(order),
    ...seriesLineStyle(order),
    ...symbolSpec(s, data),
    // A series at the axis floor (rain at 0, lux at night) keeps its full stroke.
    clip: false,
    connectNulls: false,
    xAxisIndex: stacked ? axisIndex : 0,
    yAxisIndex: axisIndex,
    tooltip: { valueFormatter: (value: number | null | undefined) => tooltipValueFormatter(value, s.unit) },
    data,
  };
}

export function buildTimeSeriesOption(input: TimeSeriesOptionInput): Record<string, unknown> {
  const { panels, series, normalize, multiAxis, includeLegend } = input;
  const displayLabels = uniqueDisplayLabels(series.map((item) => ({ identity: item.seriesId, label: item.label })));
  const byId = new Map(series.map((s) => [s.seriesId, s]));
  const indexById = new Map(series.map((s, i) => [s.seriesId, i]));
  const singleGrid = panels.length <= 1 || multiAxis;

  if (singleGrid) {
    const height = input.viewport?.height ?? SINGLE_DEFAULT_HEIGHT;
    const top = 24;
    const bottom = includeLegend ? 88 : 56;
    const titleMax = height - top - bottom - 8;
    const axisGroups = multiAxis && !normalize
      ? panels.map((panel) => series.filter((s) => panel.seriesIds.includes(s.seriesId)))
      : [series];
    let rightOffset = 0;
    const bands: number[] = [];
    const yAxis = axisGroups.map((axisSeries, i) => {
      const title = axisTitle(axisSeries, normalize, input.resolveAxisLabel);
      const labelWidth = tickLabelWidth(axisValues(axisSeries, normalize));
      const band = axisBand(labelWidth, title.full !== '');
      bands.push(band);
      const placement = i === 0
        ? { position: 'left' }
        : { position: 'right', offset: rightOffset };
      if (i > 0) rightOffset += band;
      return {
        type: 'value',
        ...placement,
        ...fittedAxisOptions(axisSeries.map((item) => item.unit), normalize, axisValues(axisSeries, normalize)),
        ...axisChrome(input.theme),
        ...axisNameOptions(title, 'parallel', titleMax, labelWidth, i, input.theme),
      };
    });
    const echSeries = series.map((s, i) => {
      const panelIndex = panels.findIndex((p) => p.seriesIds.includes(s.seriesId));
      const yIndex = multiAxis && !normalize ? Math.max(0, panelIndex) : 0;
      return lineSeries(s, normalize, yIndex, false, i, displayLabels.get(s.seriesId) ?? s.label);
    });
    return {
      color: SERIES_PALETTE,
      tooltip: axisTooltip(series, input.formatPartial),
      ...(includeLegend ? { legend: EXPORT_LEGEND } : {}),
      grid: [{ ...overlaidMargins(bands), top, bottom }],
      xAxis: [{ type: 'time', ...axisChrome(input.theme), axisLabel: timeAxisLabel(input.theme) }],
      yAxis,
      series: echSeries,
    };
  }

  // Stacked: one grid per unit. Pixel geometry with a fixed gap for each
  // panel's own time labels; percentage gaps grew with the panel count and
  // left 100 px plots under five units.
  const gridCount = panels.length;
  const height = input.viewport?.height ?? gridCount * STACKED_DEFAULT_PANEL_HEIGHT;
  const top = 16;
  const gap = 40;
  const bottom = includeLegend ? 72 : 32;
  const panelHeight = Math.max(40, Math.floor((height - top - bottom - gap * (gridCount - 1)) / gridCount));
  const axes = panels.map((panel) => {
    const axisSeries = series.filter((s) => panel.seriesIds.includes(s.seriesId));
    const title = axisTitle(axisSeries, normalize, input.resolveAxisLabel);
    const labelWidth = tickLabelWidth(axisValues(axisSeries, normalize));
    return { title, labelWidth, fitted: fittedAxisOptions(axisSeries.map((item) => item.unit), normalize, axisValues(axisSeries, normalize)) };
  });
  // One shared left edge keeps the time axes of all panels aligned, and one
  // shared title distance keeps the rotated titles in a column.
  const sharedLabelWidth = Math.max(...axes.map((a) => a.labelWidth));
  const left = axisBand(sharedLabelWidth, axes.some((a) => a.title.full !== '')) + OUTER_PAD;
  const grid = panels.map((_, i) => ({
    left,
    right: RIGHT_PAD_NO_AXIS,
    top: top + i * (panelHeight + gap),
    height: panelHeight,
  }));
  const xAxis = panels.map((_, i) => ({ type: 'time', gridIndex: i, ...axisChrome(input.theme), axisLabel: timeAxisLabel(input.theme) }));
  const yAxis = axes.map(({ title, fitted }, i) => ({
    type: 'value',
    gridIndex: i,
    ...fitted,
    ...axisChrome(input.theme),
    ...axisNameOptions(title, 'parallel', panelHeight - 8, sharedLabelWidth, i, input.theme),
  }));
  const echSeries = panels.flatMap((panel, i) =>
    panel.seriesIds.map((id) => lineSeries(
      byId.get(id) as AnalysisSeries,
      normalize,
      i,
      true,
      indexById.get(id) ?? 0,
      displayLabels.get(id) ?? byId.get(id)?.label ?? id,
    )),
  );
  const drawn = panels.flatMap((panel) => panel.seriesIds.map((id) => byId.get(id) as AnalysisSeries));
  return {
    color: SERIES_PALETTE,
    tooltip: axisTooltip(drawn, input.formatPartial),
    ...(includeLegend ? { legend: EXPORT_LEGEND } : {}),
    axisPointer: { link: [{ xAxisIndex: 'all' }] },
    grid,
    xAxis,
    yAxis,
    series: echSeries,
  };
}

/** A series label without its trailing " - channel" part: "Zone · Device" for "Zone · Device - Soil tension 1". */
function cellContext(label: string, displayLabel: string): string {
  const cut = label.lastIndexOf(' - ');
  return (cut > 0 ? label.slice(0, cut) : label) + displayLabel.slice(label.length);
}

export function buildSmallMultiplesOption(
  series: AnalysisSeries[],
  normalize: boolean,
  resolveAxisLabel?: AxisLabelResolver,
  formatPartial?: PartialFormatter,
  viewport?: ChartViewport,
  theme?: ChartTheme,
): Record<string, unknown> {
  const displayLabels = uniqueDisplayLabels(series.map((item) => ({ identity: item.seriesId, label: item.label })));
  const count = series.length;
  const cols = smallMultiplesColumns(count, viewport?.width);
  const rows = count === 0 ? 0 : Math.ceil(count / cols);
  const width = viewport?.width ?? DEFAULT_WIDTH;
  const height = viewport?.height ?? rows * SMALL_MULTIPLE_DEFAULT_CELL_HEIGHT;
  const cellW = width / cols;
  const cellH = rows === 0 ? 0 : height / rows;
  // Cells that would share a channel title (two zones' "Soil tension 1 (kPa)") get
  // the series they draw on a first line, so the cell reads without the legend.
  const cellTitles = series.map((s) => axisTitle([s], normalize, resolveAxisLabel));
  const titleCount = new Map<string, number>();
  for (const title of cellTitles) titleCount.set(title.full, (titleCount.get(title.full) ?? 0) + 1);
  const contexts = series.map((s, i) => ((titleCount.get(cellTitles[i].full) ?? 0) > 1 ? cellContext(s.label, displayLabels.get(s.seriesId) ?? s.label) : undefined));
  const titleBand = contexts.some(Boolean) ? 44 : 28;
  const timeLabelBand = 32;
  const cellRightPad = 16;

  const cells = series.map((s, i) => {
    const col = i % cols;
    const row = Math.floor(i / cols);
    // A short cell draws fewer ticks, so ECharts rounds the top up to a coarser
    // step ("10" for data ending at 8.4); size the band for that wider label too.
    const values = axisValues([s], normalize);
    const labelWidth = Math.max(tickLabelWidth(values), tickLabelWidth(values, 3));
    const plotLeft = Math.round(col * cellW + labelWidth + LABEL_MARGIN + OUTER_PAD);
    const grid = {
      left: plotLeft,
      width: Math.max(40, Math.floor(cellW - (plotLeft - col * cellW) - cellRightPad)),
      top: Math.round(row * cellH + titleBand),
      height: Math.max(40, Math.floor(cellH - titleBand - timeLabelBand)),
    };
    // The title starts at the plot's left edge and may run to the cell's right edge.
    const titleMax = Math.floor((col + 1) * cellW - plotLeft - 8);
    return { s, grid, labelWidth, titleMax };
  });

  const grid = cells.map((c) => c.grid);
  // A cell is a few hundred px wide: thin the date ticks so neighbours never touch.
  const xAxis = cells.map((c, i) => ({
    type: 'time',
    gridIndex: i,
    splitNumber: Math.max(2, Math.floor(c.grid.width / 80)),
    ...axisChrome(theme),
    axisLabel: { ...timeAxisLabel(theme), hideOverlap: true },
  }));
  const yAxis = cells.map((c, i) => ({
    type: 'value',
    gridIndex: i,
    ...fittedAxisOptions([c.s.unit], normalize, axisValues([c.s], normalize)),
    ...axisChrome(theme),
    ...axisNameOptions(cellTitles[i], 'top', c.titleMax, c.labelWidth, i, theme, contexts[i]),
  }));
  const echSeries = series.map((s, i) => {
    const data = seriesData(s, normalize);
    return {
      name: displayLabels.get(s.seriesId) ?? s.label,
      type: 'line',
      color: seriesColor(i),
      ...seriesLineStyle(i),
      ...symbolSpec(s, data),
      clip: false,
      connectNulls: false,
      xAxisIndex: i,
      yAxisIndex: i,
      tooltip: { valueFormatter: (value: number | null | undefined) => tooltipValueFormatter(value, s.unit) },
      data,
    };
  });
  return {
    color: SERIES_PALETTE,
    tooltip: axisTooltip(series, formatPartial),
    grid,
    xAxis,
    yAxis,
    series: echSeries,
  };
}

export interface CorrelationOptionInput {
  zonePairs: ZonePairs[];
  channelXLabel: string;
  channelYLabel: string;
  channelXUnit?: string | null;
  channelYUnit?: string | null;
  viewport?: ChartViewport;
  theme?: ChartTheme;
}

export function buildCorrelationOption(input: CorrelationOptionInput): Record<string, unknown> {
  const width = input.viewport?.width ?? DEFAULT_WIDTH;
  const height = input.viewport?.height ?? SINGLE_DEFAULT_HEIGHT;
  const xs: number[] = [];
  const ys: number[] = [];
  for (const zone of input.zonePairs) {
    for (const [x, y] of zone.points) {
      if (Number.isFinite(x)) xs.push(x);
      if (Number.isFinite(y)) ys.push(y);
    }
  }
  const yLabelWidth = tickLabelWidth(ys);
  const left = axisBand(yLabelWidth, input.channelYLabel !== '') + OUTER_PAD;
  const right = RIGHT_PAD_NO_AXIS;
  const top = 40; // room for the scrolling legend
  const xNameGap = 28;
  const bottom = xNameGap + NAME_BAND + 8;
  const xTitle: AxisTitle = { full: input.channelXLabel, short: input.channelXUnit ? prettyUnit(input.channelXUnit) : null };
  const yTitle: AxisTitle = { full: input.channelYLabel, short: input.channelYUnit ? prettyUnit(input.channelYUnit) : null };
  const xName = axisNameOptions(xTitle, 'parallel', width - left - right, 0, 0, input.theme);
  const displayLabels = uniqueDisplayLabels(input.zonePairs.map((zone) => ({ identity: zone.groupId, label: zone.label })));
  const correlationTooltip = input.channelXUnit === 'pF' || input.channelYUnit === 'pF'
    ? {
      trigger: 'item',
      formatter: (param: { value?: unknown; seriesName?: unknown }) => {
        const value = Array.isArray(param.value) ? param.value : [];
        const name = typeof param.seriesName === 'string' ? `${escapeHtml(param.seriesName)}<br/>` : '';
        return `${name}${escapeHtml(input.channelXLabel)}: ${tooltipValueFormatter(value[0] as number | null, input.channelXUnit)}<br/>${escapeHtml(input.channelYLabel)}: ${tooltipValueFormatter(value[1] as number | null, input.channelYUnit)}`;
      },
    }
    : { trigger: 'item', valueFormatter: tooltipValueFormatter };
  return {
    color: SERIES_PALETTE,
    tooltip: correlationTooltip,
    legend: { type: 'scroll', ...(input.theme ? { textStyle: { color: input.theme.text } } : {}) },
    grid: [{ left, right, top, bottom }],
    xAxis: [{
      type: 'value',
      ...fittedAxisOptions(input.channelXUnit ? [input.channelXUnit] : [], false, xs),
      ...axisChrome(input.theme),
      ...xName,
      nameRotate: 0,
      nameGap: xNameGap,
    }],
    yAxis: [{
      type: 'value',
      ...fittedAxisOptions(input.channelYUnit ? [input.channelYUnit] : [], false, ys),
      ...axisChrome(input.theme),
      ...axisNameOptions(yTitle, 'parallel', height - top - bottom - 8, yLabelWidth, 0, input.theme),
    }],
    series: input.zonePairs.map((zone) => ({
      id: zone.groupId,
      name: displayLabels.get(zone.groupId) ?? zone.label,
      type: 'scatter',
      symbolSize: 7,
      data: zone.points,
    })),
  };
}
