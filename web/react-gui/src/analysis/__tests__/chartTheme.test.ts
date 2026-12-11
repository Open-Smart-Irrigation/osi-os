// @vitest-environment jsdom
import { afterEach, describe, expect, it } from 'vitest';
import { readChartTheme } from '../chartTheme';

afterEach(() => {
  delete document.documentElement.dataset.theme;
  document.documentElement.removeAttribute('style');
});

describe('readChartTheme', () => {
  it('is undefined in the light theme, where ECharts keeps its defaults', () => {
    document.documentElement.dataset.theme = 'light';
    expect(readChartTheme()).toBeUndefined();
  });

  it('reads the dark design tokens, with fallbacks when a token is missing', () => {
    document.documentElement.dataset.theme = 'dark';
    expect(readChartTheme()).toEqual({ text: '#C3CCC7', axisLine: '#8F9A95', gridLine: '#3A4540' });
    document.documentElement.style.setProperty('--text-secondary', '#ffffff');
    document.documentElement.style.setProperty('--border', '#222222');
    expect(readChartTheme()).toMatchObject({ text: '#ffffff', gridLine: '#222222' });
  });
});
