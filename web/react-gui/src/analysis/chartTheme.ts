import { useEffect, useState } from 'react';

/** Colours the ECharts axes need on a dark surface. Light keeps the ECharts defaults. */
export interface ChartTheme {
  /** Tick labels, axis titles and legend text. */
  text: string;
  /** Axis lines and ticks. */
  axisLine: string;
  /** Horizontal grid lines: quieter than the axis line. */
  gridLine: string;
}

function cssVar(name: string, fallback: string): string {
  if (typeof window === 'undefined') return fallback;
  const value = getComputedStyle(document.documentElement).getPropertyValue(name).trim();
  return value || fallback;
}

/** The dark-theme chart colours from the design tokens; undefined in the light theme. */
export function readChartTheme(): ChartTheme | undefined {
  if (typeof document === 'undefined' || document.documentElement.dataset.theme !== 'dark') return undefined;
  const border = cssVar('--border', '#3A4540');
  return {
    text: cssVar('--text-secondary', '#C3CCC7'),
    axisLine: cssVar('--text-tertiary', '#8F9A95'),
    gridLine: border,
  };
}

/** Follows the theme switch (the app sets `data-theme` on <html>). */
export function useChartTheme(): ChartTheme | undefined {
  const [theme, setTheme] = useState<ChartTheme | undefined>(readChartTheme);
  useEffect(() => {
    if (typeof MutationObserver === 'undefined') return undefined;
    const refresh = () => setTheme((current) => {
      const next = readChartTheme();
      return current?.text === next?.text && current?.axisLine === next?.axisLine && current?.gridLine === next?.gridLine ? current : next;
    });
    const observer = new MutationObserver(refresh);
    observer.observe(document.documentElement, { attributes: true, attributeFilter: ['data-theme'] });
    refresh();
    return () => observer.disconnect();
  }, []);
  return theme;
}
