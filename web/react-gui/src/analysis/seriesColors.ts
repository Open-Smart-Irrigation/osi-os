export const SERIES_PALETTE = [
  '#0072B2',
  '#E69F00',
  '#009E73',
  '#CC79A7',
  '#56B4E9',
  '#D55E00',
  '#117733',
  '#882255',
];

export function seriesColor(index: number): string {
  return SERIES_PALETTE[((index % SERIES_PALETTE.length) + SERIES_PALETTE.length) % SERIES_PALETTE.length];
}

// Past the eighth series the palette repeats. The repeat keeps the colour and
// changes the stroke, so series 9-16 draw dashed, 17-24 dotted and 25-32
// dash-dot: with the 25-series cap no two lines share both. The legend swatch
// reads the same pattern.
const SERIES_DASH: Array<number[] | null> = [null, [6, 3], [2, 3], [8, 3, 2, 3]];

/** Dash pattern in px for the series at `index`, or null for a solid line. */
export function seriesDash(index: number): number[] | null {
  const cycle = Math.floor(Math.max(0, index) / SERIES_PALETTE.length);
  return SERIES_DASH[cycle % SERIES_DASH.length];
}

/** ECharts `lineStyle` for the series at `index`; empty for a solid line. */
export function seriesLineStyle(index: number): { lineStyle?: { type: number[] } } {
  const dash = seriesDash(index);
  return dash ? { lineStyle: { type: dash } } : {};
}
