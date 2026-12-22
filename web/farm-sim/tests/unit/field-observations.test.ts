import assert from 'node:assert/strict';
import test from 'node:test';
import type {LogEvent} from '../../src/core/log';
import {DAY_MS, HOUR_MS, localDate, localDayStart} from '../../src/core/time';
import {deepComparison, observeLeaves, rainChoice, ValveNotes} from '../../src/ui/field-observations';
import {atHour, buildAdapter, environment, openFor} from '../integration/osi-fixture';

test('pending, flowing and cutoff use real valve events and delivered litres', () => {
  const {adapter} = buildAdapter(3, {tank: 6});
  const notes = new ValveNotes();
  function inspect() {
    const events = adapter.drain().map((p, i): LogEvent => p.kind === 'cutoff'
      ? {type: 'cutoff', payload: p, sim_time: p.closedAt, seq: i}
      : {type: 'irrigation', payload: p, sim_time: p.at, seq: i});
    notes.receive(events);
    return notes.currentNote(adapter.viewModel()) ?? '';
  }
  const start = adapter.now;
  openFor(adapter, start, 10);
  assert.match(inspect(), /Command pending/);
  adapter.advance(start + 15_000);
  assert.match(inspect(), /Flow confirmed/);
  adapter.advance(start + 65_000);
  assert.match(inspect(), /Dry-tank cutoff · 6 L delivered/);
  assert.equal(notes.notes(adapter.viewModel()).morning, undefined);
});

test('a later manual command cannot supply the morning trigger delivery', () => {
  const at = atHour(3, 6), notes = new ValveNotes();
  const base = {at, zoneId: 1, valveEui: 'test', expectationId: 'morning'};
  const cmd = {kind: 'commanded' as const, trigger: 'trigger_based', durationSeconds: 600};
  notes.receive([
    {seq: 1, sim_time: at, type: 'irrigation', payload: {...base, ...cmd}},
    {seq: 2, sim_time: at + 2_000, type: 'irrigation', payload: {...base, at: at + 2_000, kind: 'opened', flowRateLpm: 8}},
    {seq: 3, sim_time: at + 60_000, type: 'irrigation', payload: {...base, kind: 'closed', status: 'CANCELLED', grossLiters: 8}},
    {seq: 4, sim_time: at + 70_000, type: 'irrigation', payload: {...base, ...cmd, at: at + 70_000, expectationId: 'later', trigger: 'manual'}},
  ], at - DAY_MS);
  const vm = buildAdapter(4).adapter.viewModel();
  assert.match(notes.currentNote(vm) ?? '', /pending/);
  assert.equal(notes.deepRunAt, at + 2_000);
  const decision = {at, status: 'started' as const, heading: 'Morning', detail: 'Threshold met'};
  assert.match(notes.notes(vm, decision).morning?.detail ?? '', /Run cancelled/);
  assert.equal(notes.notes(vm, decision).morning?.summary, 'The run ended without a confirmed delivery.');
  notes.receive([{
    seq: 5, sim_time: at + 60_000, type: 'irrigation',
    payload: {...base, kind: 'closed', status: 'CANCELLED', grossLiters: 8, deliveredLiters: 0},
  }]);
  assert.equal(notes.notes(vm, decision).morning?.summary, 'No water reached the bed.');
  assert.equal(notes.notes(vm, {...decision, status: 'skipped'}).morning?.detail, decision.detail);
});

test('the 40 cm pair requires actual dated samples before the run and on the next morning', () => {
  const open = atHour(4, 6), next = localDayStart(open) + DAY_MS;
  const row = (at: number, value: number | null) => ({t: new Date(at).toISOString(), value});
  const rows = [row(open - HOUR_MS, 62), row(open + HOUR_MS, 60), row(next, 75), row(next + 7 * HOUR_MS, null)];
  assert.equal(deepComparison(rows, open), undefined);
  rows.push(row(next + 7 * HOUR_MS, 59), row(next + 13 * HOUR_MS, 65));
  assert.match(deepComparison(rows, open) ?? '', /05:00 · 62 kPa → .*07:00 · 59 kPa/);
});

test('T2 keeps forecast, measured rain and daily demand from the dated phone response', () => {
  const {adapter} = buildAdapter(2);
  const date = localDate(adapter.now), summary = environment(adapter);
  const choice = rainChoice(summary, date);
  assert.equal(choice?.forecast, summary.water.next24hRainMm);
  assert.equal(choice?.demand, summary.water.waterNeededTodayMm);
  assert.equal(choice?.rain, 0);
  assert.equal(rainChoice({water: {...summary.water, rainTodayMm: null}}, date)?.rain, null);
  assert.equal(rainChoice(summary, '2027-01-01'), undefined);
});

test('bed B notes keep the first sighting of each posture on one visible plant', () => {
  const vm = buildAdapter(1).adapter.viewModel();
  const tile = {x: 22, y: 4}, frame = {originX: 300, originY: 0, view: {width: 200, height: 200}};
  const plant = {...vm.plants[0], at: tile, stress: 'rolling' as const};
  const rolled = {...vm, sky: {...vm.sky, hour: 14.5}, plants: [plant]};
  const open = {...vm, sky: {...vm.sky, hour: 18}, plants: [{...plant, stress: 'turgid' as const}]};
  assert.equal(observeLeaves(rolled, tile, {...frame, originX: 0}), undefined);
  assert.equal(observeLeaves(open, tile, frame), undefined);
  const note = observeLeaves(rolled, tile, frame);
  assert.deepEqual(note, {rolledAt: '14:30'});
  assert.equal(observeLeaves(open, {x: 23, y: 4}, frame, note), note);
  assert.deepEqual(observeLeaves(open, tile, frame, note), {rolledAt: '14:30', openedAt: '18:00'});
});
