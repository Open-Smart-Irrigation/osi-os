import assert from 'node:assert/strict';
import test from 'node:test';
import {BED_A_TOP_LEFT, BED_B_TOP_LEFT, FARM_SITES, HOUSE_TOP_LEFT} from '../../src/core/map';
import {defaultHeader, TUTORIAL_SCENARIO} from '../../src/core/scenario';
import {Tutorial} from '../../src/core/tutorial';
import {World} from '../../src/core/world';
import {facingTile} from '../../src/input/mapping';
import {harvestAim, nearbySite, pointerMark, toolMark} from '../../src/ui/field-guide';
import {tutorialAdvice} from '../../src/ui/hints';
import {HOUR_MS, localDayStart} from '../../src/core/time';

const header = defaultHeader('field-guide');
const world = () => new World(header, TUTORIAL_SCENARIO);
test('opening advice marks a pickable plant, then prefers soil the player already tilled in B', () => {
  const farm = world(), tutorial = new Tutorial(header.start, true, 0);
  const advice = () => tutorialAdvice(farm.viewModel(header.start), {tutorial: tutorial.state(), notice: undefined,
    manualTapOpen: false, report: undefined, sleepCount: 0, bedtime: undefined}, undefined);
  const pick = advice();
  assert.ok(typeof pick === 'object' && pick.mark);
  assert.ok(farm.harvest(header.start, pick.mark.tile) > 0);
  for (const decision of ['pick', 'feel', 'can', 'pump', 'tap'] as const) tutorial.action({decision, text: ''}, header.start);
  const untilled = advice();
  assert.ok(typeof untilled === 'object');
  assert.deepEqual(untilled.mark?.tile, BED_B_TOP_LEFT);
  const worked = {x: BED_B_TOP_LEFT.x + 2, y: BED_B_TOP_LEFT.y};
  assert.ok(farm.till(header.start, worked));
  const ready = advice();
  assert.ok(typeof ready === 'object');
  assert.deepEqual(ready.mark, {tile: worked, label: 'B · Plant', action: 'seedling'});
});

test('pointer, facing and contextual targets can differ at the bed edge', () => {
  const base = world().viewModel(header.start);
  const vm = {...base, player: {...base.player, at: BED_A_TOP_LEFT, facing: 'west' as const}};
  const clicked = {x: BED_A_TOP_LEFT.x + 1, y: BED_A_TOP_LEFT.y};
  assert.deepEqual(pointerMark(vm, clicked, 'basket', true), {tile: clicked, label: 'Feel soil'});
  assert.deepEqual(nearbySite(vm)?.at, BED_A_TOP_LEFT);
  assert.equal(toolMark(vm, facingTile(vm.player), 'basket').invalid, true);
  assert.equal(pointerMark(vm, {x: 0, y: 0}, 'can', false).invalid, true);
  assert.equal(toolMark(vm, clicked, 'can').label, 'Can empty');
});

test('the painted farmhouse routes to the door before and after bedtime', () => {
  const farm = world();
  const day = farm.viewModel(header.start);
  const bedtime = localDayStart(header.start) + 19 * HOUR_MS;
  farm.stepTo(bedtime);
  const evening = farm.viewModel(bedtime);
  for (const tile of [HOUSE_TOP_LEFT, {x: 4, y: 4}, {x: 4, y: 5}, {x: 5, y: 5}, FARM_SITES.houseDoor]) {
    assert.deepEqual(pointerMark(day, tile, 'can', false), {tile: FARM_SITES.houseDoor, label: 'Sleep at 18:00'});
    assert.deepEqual(pointerMark(evening, tile, 'can', false), {tile: FARM_SITES.houseDoor, label: 'Sleep'});
  }
  assert.deepEqual(pointerMark(evening, {x: 4, y: 7}, 'can', false), {tile: {x: 4, y: 7}, label: 'Walk'});
});

test('the opening marker follows the crop, container and water stations', () => {
  const farm = world(), tutorial = new Tutorial(header.start, true, 0);
  const mark = () => {
    const advice = tutorialAdvice(farm.viewModel(header.start), {tutorial: tutorial.state(), notice: undefined,
      manualTapOpen: false, report: undefined, sleepCount: 0, bedtime: undefined}, undefined);
    return typeof advice === 'object' && advice.mark?.tile;
  };
  const finish = (decision: 'pick' | 'feel' | 'can' | 'pump') => tutorial.action({text: '', decision}, header.start);
  finish('pick');
  assert.deepEqual(mark(), FARM_SITES.firstBed);
  finish('feel');
  assert.deepEqual(mark(), FARM_SITES.tank);
  farm.fill(header.start, 'can');
  assert.deepEqual(mark(), FARM_SITES.firstBed);
  finish('can');
  assert.deepEqual(mark(), FARM_SITES.pump);
  finish('pump');
  assert.deepEqual(mark(), FARM_SITES.tank);
});

test('the just-cleared cluster shows its harvest credit while other empty baskets still explain the block', () => {
  const aim = {tile: FARM_SITES.firstBed, invalid: true, label: 'Space · No ripe fruit'};
  assert.deepEqual(harvestAim(aim, {tile: aim.tile, kg: .027}), {tile: aim.tile, label: '+27 g'});
  assert.equal(harvestAim(aim, {tile: BED_B_TOP_LEFT, kg: .027}), aim);
  assert.equal(harvestAim(aim), aim);
});
