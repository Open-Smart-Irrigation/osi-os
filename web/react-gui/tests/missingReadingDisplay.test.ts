// Issue #815: Number(null) is 0, so a missing wind direction read as north and
// a missing stem change as 0 µm. A measured zero must still show.
import assert from 'node:assert/strict';
import test from 'node:test';

import React from 'react';
import { renderToStaticMarkup } from 'react-dom/server';

import { DraginoDendroCalibrationSection } from '../src/components/farming/DraginoDendroCalibrationSection.tsx';
import type { Device } from '../src/types/farming.ts';
import { formatWindDirection, roundWindDirectionDegrees, toCompassDirection } from '../src/utils/wind.ts';

function renderCalibration(latestData: Device['latest_data']): string {
  const device = {
    deveui: 'A840410000000001',
    name: 'Dendro',
    type_id: 'DRAGINO_LSN50',
    dendro_enabled: 1,
    latest_data: latestData,
  } as Device;
  return renderToStaticMarkup(
    React.createElement(DraginoDendroCalibrationSection, {
      device,
      dendroNeedsCalibration: false,
      onUpdate: () => {},
    }),
  );
}

for (const [label, missing] of [['null', null], ['absent', undefined]] as const) {
  test(`shows no wind direction for a ${label} reading`, () => {
    assert.equal(roundWindDirectionDegrees(missing), null);
    assert.equal(toCompassDirection(missing), null);
    assert.equal(formatWindDirection(missing), '—');
  });
}

test('shows a measured 0 degrees as north', () => {
  assert.equal(formatWindDirection(0), 'N 0°');
});

for (const [label, latestData] of [
  ['null', { dendro_stem_change_um: null }],
  ['absent', {}],
] as const) {
  test(`shows no stem change for a ${label} reading`, () => {
    assert.doesNotMatch(renderCalibration(latestData as Device['latest_data']), /µm/);
  });
}

test('shows a measured 0 µm stem change', () => {
  assert.match(renderCalibration({ dendro_stem_change_um: 0 }), />0 µm</);
});
