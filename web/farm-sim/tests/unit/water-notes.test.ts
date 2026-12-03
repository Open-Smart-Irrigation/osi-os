import assert from 'node:assert/strict';
import test from 'node:test';
import {BED_A_ZONE} from '../../src/core/map';
import type {LogEvent} from '../../src/core/log';
import {defaultHeader, TUTORIAL_SCENARIO} from '../../src/core/scenario';
import {World} from '../../src/core/world';
import {morningDecision, pumpNote, waterTransfer} from '../../src/ui/water-notes';

const header = defaultHeader('water-notes');
const vm = new World(header, TUTORIAL_SCENARIO).viewModel(header.start);
test('the next stroke accounts for partial tank space, well supply, energy and an unfinished chore', () => {
  const supply = (space: number, wellLiters: number, energy = 1) => ({...vm,
    water: {...vm.water, tankLiters: vm.water.tankCapacityLiters - space, wellLiters},
    player: {...vm.player, energy}});
  assert.match(pumpNote(supply(2.35, 10)), /Well 10 L · Tank space 2.35 L.*up to 2.35 L/);
  assert.match(pumpNote(supply(55, 7)), /up to 7 L/);
  assert.match(pumpNote(supply(0, 100)), /tank is full/);
  assert.match(pumpNote(supply(10, 0)), /well is empty/);
  assert.match(pumpNote(supply(10, 10, 0)), /needs 1 energy/);
  assert.match(pumpNote({...vm, player: {...vm.player, activity: 'pour'}}), /Finish the current chore/);
});

test('only a recorded bed A morning evaluation can supply the latest start or skip', () => {
  const event = (patch: object = {}): LogEvent => ({seq: 2, type: 'trigger_evaluation', sim_time: 0,
    payload: {evaluatedAt: '2027-01-12T03:00:00Z', zoneId: BED_A_ZONE, metric: 'SWT_1', value: 53.73,
      threshold: 22, status: 'started', reason: 'threshold_met', durationMinutes: 10, ...patch}});
  assert.equal(morningDecision([]), undefined);
  assert.equal(morningDecision([event({zoneId: BED_A_ZONE + 1}), event({evaluatedAt: '2027-01-12T06:00:00Z'}),
    event({status: 'queued'})]), undefined);
  assert.deepEqual(morningDecision([event()]), {at: Date.parse('2027-01-12T03:00:00Z'), status: 'started', heading: '2027-01-12 06:00 · OSI trigger started',
    detail: 'SWT_1 · 20 cm · Mean 53.7 kPa · threshold 22 kPa · 10 min · threshold met'});
  assert.deepEqual(morningDecision([event(), event({status: 'skipped', reason: 'no_data_last_hour', value: null})]),
    {at: Date.parse('2027-01-12T03:00:00Z'), status: 'skipped', heading: '2027-01-12 06:00 · OSI trigger skipped', detail: 'SWT_1 · 20 cm · Mean unavailable · threshold 22 kPa · no data last hour'});
});

test('container notes use the same partial fills and pours as the working controls', () => {
  const local = {...vm, water: {...vm.water, tankLiters: 4}, hud: {...vm.hud, canLiters: 1}};
  assert.match(waterTransfer(local, 'tank', 'can').note, /Can 1 L.*Tank → can 4 L/);
  assert.match(waterTransfer(local, 'bed', 'can').note, /Can → square 1 L/);
  assert.equal(waterTransfer(vm, 'bed', 'can').reason, 'Can empty');
  const loaded = {...vm, hud: {...vm.hud, jerrycanLiters: 13}, water: {...vm.water, tankLiters: 999}};
  assert.match(waterTransfer(loaded, 'tank', 'jerrycan').note, /Jerrycan → tank 1 L/);
  const full = {...loaded, water: {...vm.water, tankLiters: vm.water.tankCapacityLiters}};
  assert.match(waterTransfer(full, 'tank', 'jerrycan').note, /Tank → jerrycan 7 L/);
  assert.equal(waterTransfer({...vm, player: {...vm.player, energy: 0}}, 'shared-well', 'can').reason, 'Low energy');
});
