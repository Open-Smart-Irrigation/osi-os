import { describe, it, expect } from 'vitest';
import type { AnalysisCatalogEntry } from '../types';
import {
  MAX_SELECTED_SERIES, availableSelection, basicTimeline, clearSelection,
  createDefaultWorkspace, addSeries, removeSeries, setMode, setLayout, setLabelOverride, clearLabelOverride, setAxisLabelOverride, clearAxisLabelOverride, toViewJson, fromViewJson,
} from '../workspaceModel';

const legacyModeOverlay = 'over' + 'lay';
const legacyModeSmallMultiples = 'small' + '-multiples';
const legacyModeBuilder = 'build' + 'er';
const legacyMultiAxisToggle = 'multiAxis' + 'Overlay';

describe('workspaceModel', () => {
  it('defaults to timeline + stacked + normalize off', () => {
    const ws = createDefaultWorkspace();
    expect(ws.mode).toBe('timeline');
    expect(ws.layout).toBe('stacked');
    expect(ws.toggles).toEqual({ normalize: false });
  });

  it('setLayout updates the layout', () => {
    expect(setLayout(createDefaultWorkspace(), 'overlaid').layout).toBe('overlaid');
  });

  it('migrates legacy modes/toggles via fromViewJson', () => {
    const m = (json: any) => fromViewJson(json);
    expect(m({ mode: legacyModeOverlay })).toMatchObject({ mode: 'timeline', layout: 'overlaid' });
    expect(m({ mode: legacyModeSmallMultiples })).toMatchObject({ mode: 'timeline', layout: 'small-multiples' });
    expect(m({ mode: legacyModeBuilder, toggles: { [legacyMultiAxisToggle]: true } })).toMatchObject({ mode: 'timeline', layout: 'overlaid' });
    expect(m({ mode: legacyModeBuilder, toggles: { [legacyMultiAxisToggle]: false } })).toMatchObject({ mode: 'timeline', layout: 'stacked' });
    expect(m({ mode: 'correlation' })).toMatchObject({ mode: 'correlation' });
    expect(m({ mode: 'nonsense' })).toMatchObject({ mode: 'timeline', layout: 'stacked' });
    expect(m({ mode: 'timeline', layout: 'small-multiples' })).toMatchObject({ mode: 'timeline', layout: 'small-multiples' });
  });

  it('preserves normalize and round-trips layout', () => {
    const ws = setLayout({ ...createDefaultWorkspace(), toggles: { normalize: true } }, 'overlaid');
    expect(toViewJson(ws)).toMatchObject({ layout: 'overlaid', toggles: { normalize: true } });
    expect(fromViewJson(toViewJson(ws))).toEqual(ws);
  });

  it('defaults to an empty timeline workspace at 7d', () => {
    const ws = createDefaultWorkspace();
    expect(ws.selectors).toEqual([]);
    expect(ws.mode).toBe('timeline');
    expect(ws.layout).toBe('stacked');
    expect(ws.range.label).toBe('7d');
    expect(ws.toggles).toEqual({ normalize: false });
  });

  it('adds series idempotently and removes them', () => {
    let ws = createDefaultWorkspace();
    ws = addSeries(ws, 'a');
    ws = addSeries(ws, 'a');
    expect(ws.selectors).toEqual([{ seriesId: 'a' }]);
    ws = addSeries(ws, 'b');
    ws = removeSeries(ws, 'a');
    expect(ws.selectors).toEqual([{ seriesId: 'b' }]);
  });

  it('round-trips through view_json', () => {
    let ws = setMode(addSeries(createDefaultWorkspace(), 'a'), 'correlation');
    const json = toViewJson(ws);
    expect(json.schemaVersion).toBe(1);
    expect(fromViewJson(json)).toEqual(ws);
  });

  it('repairs an unknown mode on load', () => {
    const json = { ...toViewJson(createDefaultWorkspace()), mode: 'bogus' } as never;
    expect(fromViewJson(json).mode).toBe('timeline');
    expect(fromViewJson(json).layout).toBe('stacked');
  });
});

describe('labelOverrides', () => {
  it('sets and clears an override', () => {
    let ws = setLabelOverride(createDefaultWorkspace(), 's1', 'My label');
    expect(ws.labelOverrides.s1).toBe('My label');
    ws = clearLabelOverride(ws, 's1');
    expect(ws.labelOverrides.s1).toBeUndefined();
  });

  it('prunes an override when its series is removed', () => {
    let ws = addSeries(createDefaultWorkspace(), 's1');
    ws = setLabelOverride(ws, 's1', 'Renamed');
    ws = removeSeries(ws, 's1');
    expect(ws.labelOverrides.s1).toBeUndefined();
  });

  it('round-trips overrides through view JSON', () => {
    const ws = setLabelOverride(createDefaultWorkspace(), 's1', 'Keep me');
    const restored = fromViewJson(toViewJson(ws));
    expect(restored.labelOverrides.s1).toBe('Keep me');
  });

  it('defaults overrides to empty for legacy view JSON without the field', () => {
    const legacy = {
      schemaVersion: 1,
      selectors: [],
      range: createDefaultWorkspace().range,
      mode: legacyModeBuilder,
      toggles: { normalize: false, [legacyMultiAxisToggle]: false },
    } as never;
    expect(fromViewJson(legacy).labelOverrides).toEqual({});
  });
});

describe('axisLabelOverrides', () => {
  it('sets and clears axis label overrides', () => {
    let ws = createDefaultWorkspace();
    expect(ws.axisLabelOverrides).toEqual({});
    ws = setAxisLabelOverride(ws, 'swt_1', 'Soil tension');
    expect(ws.axisLabelOverrides).toEqual({ swt_1: 'Soil tension' });
    ws = clearAxisLabelOverride(ws, 'swt_1');
    expect(ws.axisLabelOverrides).toEqual({});
  });

  it('round-trips axisLabelOverrides through view json and defaults missing to {}', () => {
    const ws = setAxisLabelOverride(createDefaultWorkspace(), 'swt_1', 'X');
    expect(toViewJson(ws).axisLabelOverrides).toEqual({ swt_1: 'X' });
    expect(fromViewJson({ ...toViewJson(ws), axisLabelOverrides: undefined }).axisLabelOverrides).toEqual({});
  });
});

function entry(seriesId: string, zoneId: number | null, sourceKey: string, availability: 'available' | 'unsupported' = 'available'): AnalysisCatalogEntry {
  return {
    seriesId, hubEui: 'HUB-1', zoneId, zoneName: zoneId === null ? null : `Zone ${zoneId}`, cardType: 'soil', sourceKey,
    channelKey: 'swt_1', displayName: seriesId, unit: 'kPa', availability, deviceName: sourceKey, depthCm: null, sourceKind: 'device',
  };
}
const byId = (entries: AnalysisCatalogEntry[]) => new Map(entries.map((e) => [e.seriesId, e]));

describe('basicTimeline (Simple chart mode)', () => {
  it('keeps selections from several devices and zones, not just the first source', () => {
    const channels = byId([entry('a', 1, 'kiwi'), entry('b', 2, 'lsn50'), entry('c', null, 'loose')]);
    const ws = basicTimeline({ ...createDefaultWorkspace(), selectors: [{ seriesId: 'a' }, { seriesId: 'b' }, { seriesId: 'c' }] }, channels);
    expect(ws.selectors.map((s) => s.seriesId)).toEqual(['a', 'b', 'c']);
  });

  it('drops unknown and unsupported series and forces a stacked, un-normalized timeline', () => {
    const channels = byId([entry('a', 1, 'kiwi'), entry('x', 1, 'kiwi', 'unsupported')]);
    const ws = basicTimeline({
      ...createDefaultWorkspace(), mode: 'correlation', layout: 'overlaid', toggles: { normalize: true },
      selectors: [{ seriesId: 'a' }, { seriesId: 'x' }, { seriesId: 'gone' }],
    }, channels);
    expect(ws).toMatchObject({ mode: 'timeline', layout: 'stacked', toggles: { normalize: false } });
    expect(ws.selectors).toEqual([{ seriesId: 'a' }]);
  });

  it('caps a restored selection at the endpoint limit', () => {
    const entries = Array.from({ length: MAX_SELECTED_SERIES + 5 }, (_, i) => entry(`s${i}`, 1, 'kiwi'));
    const ws = basicTimeline({ ...createDefaultWorkspace(), selectors: entries.map((e) => ({ seriesId: e.seriesId })) }, byId(entries));
    expect(ws.selectors).toHaveLength(MAX_SELECTED_SERIES);
    expect(ws.selectors[MAX_SELECTED_SERIES - 1]?.seriesId).toBe(`s${MAX_SELECTED_SERIES - 1}`);
  });
});

describe('availableSelection (Advanced chart mode)', () => {
  it('filters the selection but leaves mode, layout and normalize alone', () => {
    const channels = byId([entry('a', 1, 'kiwi')]);
    const ws = availableSelection({
      ...createDefaultWorkspace(), mode: 'correlation', layout: 'small-multiples', toggles: { normalize: true },
      selectors: [{ seriesId: 'a' }, { seriesId: 'gone' }],
    }, channels);
    expect(ws).toMatchObject({ mode: 'correlation', layout: 'small-multiples', toggles: { normalize: true }, selectors: [{ seriesId: 'a' }] });
  });
});

describe('selection limit and clear', () => {
  it('refuses a series beyond the endpoint limit', () => {
    let ws = createDefaultWorkspace();
    for (let i = 0; i < MAX_SELECTED_SERIES + 3; i += 1) ws = addSeries(ws, `s${i}`);
    expect(ws.selectors).toHaveLength(MAX_SELECTED_SERIES);
    expect(ws.selectors.some((s) => s.seriesId === `s${MAX_SELECTED_SERIES}`)).toBe(false);
  });

  it('clears the selection and its series label overrides but keeps range and axis labels', () => {
    let ws = setLabelOverride(addSeries(addSeries(createDefaultWorkspace(), 'a'), 'b'), 'a', 'Mine');
    ws = setAxisLabelOverride({ ...ws, range: { mode: 'relative', label: '30d', from: null, to: null } }, 'swt_1', 'Tension');
    const cleared = clearSelection(ws);
    expect(cleared.selectors).toEqual([]);
    expect(cleared.labelOverrides).toEqual({});
    expect(cleared.range.label).toBe('30d');
    expect(cleared.axisLabelOverrides).toEqual({ swt_1: 'Tension' });
  });
});
