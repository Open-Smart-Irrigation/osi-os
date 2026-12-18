import assert from 'node:assert/strict';
import fs from 'node:fs';
import test from 'node:test';

/**
 * On the phone History detail page the view-mode pill ("Line Chart - 24h")
 * floats in the top-left corner of the visualization surface. Environment
 * and legacy soil line charts start with their series legend, so at 390 px the pill covered the
 * first legend chip. The surface has to keep a row free for it.
 *
 * Source check only: it reads the classes, it does not measure a rendered page.
 */
const source = fs.readFileSync(new URL('../src/pages/HistoryCardDetailPage.tsx', import.meta.url), 'utf8');

// top-1 (4 px) + one 10 px text line at 1.5 (15 px) + py-0.5 (4 px)
const PILL_BOTTOM_PX = 23;

test('the mobile chart surface keeps the floating view label clear of the legend', () => {
  const start = source.indexOf('<HistoryVisualizationSurface');
  assert.ok(start >= 0, 'HistoryCardDetailPage no longer renders HistoryVisualizationSurface');
  const end = source.indexOf('\n        >', start);
  assert.ok(end > start);
  const openingTag = source.slice(start, end);
  const reserved = openingTag.match(/className=\{[^}]+\? 'pt-(\d+)' : ''\}/);
  assert.ok(reserved, 'the chart surface reserves no top padding for the view label');
  assert.ok(Number(reserved[1]) * 4 >= PILL_BOTTOM_PX, `pt-${reserved[1]} is shorter than the view label`);
});

test('the view label still floats at the top of the surface', () => {
  assert.match(source, /data-testid="view-mode-label"\s+className="pointer-events-none absolute left-1 top-1 /);
});
