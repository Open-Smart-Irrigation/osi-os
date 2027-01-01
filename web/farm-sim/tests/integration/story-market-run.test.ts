import assert from 'node:assert/strict';
import test from 'node:test';
import {LABOUR, carryTripMs} from '../../src/core/labour';
import {FARM_SITES, START_TILE, STORY_SITES} from '../../src/core/map';
import {createRun, loadRun, TICK_MS, type FarmRun} from '../../src/core/replay';
import {defaultHeader, defaultStoryHeader} from '../../src/core/scenario';
import {DAY_MS, HOUR_MS, localDayStart, MINUTE_MS} from '../../src/core/time';
import type {StoryMarketCommand} from '../../src/core/story-market';
import {WATER} from '../../src/core/water';
import type {TileRef} from '../../src/core/types';
import {isClose, routeStep} from '../../src/input/mapping';
import {advanceUntil, queueWalk} from './run-replay-session';

test('Mara credits a filled can before the first line and waits for a pour on her transplant', () => {
  const run = createRun(defaultStoryHeader('story-test'));
  const tankSide = {x: 9, y: 9}, bySeedling = {x: 22, y: 8};
  queueWalk(run, START_TILE, tankSide);
  run.apply({kind: 'useTool', tool: 'can', tile: FARM_SITES.tank});
  run.step(0);
  assert.ok(run.storyOpening()?.filled);
  assert.equal(run.storyBeat('farm'), 'tank');
  run.apply({kind: 'storyRead', place: 'farm', beat: 'tank'});
  run.step(0);
  assert.equal(run.storyBeat('farm'), 'seedling');
  run.apply({kind: 'storyRead', place: 'farm', beat: 'seedling'});
  run.step(0);
  queueWalk(run, tankSide, bySeedling);
  run.apply({kind: 'useTool', tool: 'can', tile: STORY_SITES.nextTransplant});
  run.step(0);
  assert.equal(run.storyOpening()?.watered, false);
  assert.equal(run.storyBeat('farm'), undefined);
  while (run.viewModel().player.activity === 'pour') run.step(TICK_MS);
  run.apply({kind: 'useTool', tool: 'can', tile: STORY_SITES.transplant});
  run.step(0);
  assert.ok(run.storyOpening()?.watered);
  assert.equal(run.storyBeat('farm'), 'crate');
  assert.equal(loadRun(run.save()).storyBeat('farm'), 'crate');
});

test('story stock follows farm harvest and counter trades replay before a checkpoint', () => {
  const run = createRun(defaultStoryHeader('story-test'));
  const at = STORY_SITES.transplant;
  assert.equal(run.viewModel().plants.find(plant => plant.at.x === at.x && plant.at.y === at.y)?.stage, 'transplant');
  assert.equal(createRun(defaultHeader('story-test')).viewModel().plants.some(plant => plant.at.x === at.x && plant.at.y === at.y), false);

  const byBed = {x: 11, y: 8};
  queueWalk(run, START_TILE, byBed);
  run.apply({kind: 'useTool', tool: 'basket', tile: {x: 12, y: 8}});
  run.step(TICK_MS);
  const stock = run.marketView()!;
  assert.ok(stock.unsoldGrams > 0);
  const sell = {kind: 'sellProduce', grams: stock.unsoldGrams, quote: stock.quote} as const;
  run.apply(sell);
  run.step(0);
  assert.deepEqual(run.marketView(), stock, 'stock was sold away from the counter');

  const path = {x: 11, y: 13};
  queueWalk(run, byBed, path);
  queueWalk(run, path, {x: STORY_SITES.market.x, y: 13});
  run.step(0);
  assert.equal(run.storyBeat('counter'), 'scale');
  assert.equal(run.storyHasRead('crate'), false);
  run.apply({kind: 'interact', tile: STORY_SITES.market});
  run.apply({kind: 'storyRead', place: 'counter', beat: 'scale'});
  run.apply(sell);
  run.apply(sell);
  run.step(0);
  const sold = run.marketView()!;
  assert.equal(sold.unsoldGrams, 0);
  assert.equal(sold.money, stock.unsoldGrams * 10);
  assert.equal(run.viewModel().today.pickedKg, stock.unsoldGrams / 1000);

  run.apply({kind: 'buySeedlings', packs: 1, quote: sold.quote});
  run.step(0);
  assert.equal(run.marketView()!.seedlings, stock.seedlings + 4);
  assert.equal(run.eventsSince(0).filter(event => event.type === 'story_market').length, 2);
  const save = run.save();
  assert.equal(save.checkpoints.length, 0);
  const resumed = loadRun(save);
  assert.equal(resumed.storyBeat('counter'), undefined);
  assert.deepEqual(resumed.marketView(), run.marketView());
  assert.equal(resumed.hash(), run.hash());
});

test('the opening conversation expires even if the player leaves Mara waiting', () => {
  const run = createRun(defaultStoryHeader('story-test'));
  const start = localDayStart(run.now);
  assert.equal(run.storyBeat('farm'), 'tank');
  advanceUntil(run, start + DAY_MS + 6 * HOUR_MS);
  assert.equal(run.storyBeat('farm'), undefined);
  assert.equal(loadRun(run.save()).storyBeat('farm'), undefined);
});

function approach(run: FarmRun, tile: TileRef) {
  for (let step = 0; step < 60; step++) {
    const {map, player} = run.viewModel();
    if (isClose(player.at, tile)) return;
    const move = routeStep(map, player.at, tile, true);
    assert.ok(move);
    run.apply({kind: 'move', ...move});
    run.step(0);
  }
  assert.fail('did not reach the site');
}

function trade(run: FarmRun, action: Omit<Extract<StoryMarketCommand, {grams: number}>, 'quote'> |
  {kind: 'finishDelivery' | 'reportShortfall'}) {
  run.apply({...action, quote: run.marketView()!.quote});
  run.step(0);
}

function irrigateMornings(run: FarmRun, firstDay: number, lastDay: number) {
  const start = localDayStart(run.header.start);
  for (let day = firstDay; day <= lastDay; day++) {
    advanceUntil(run, start + (day - 1) * DAY_MS + 7 * HOUR_MS);
    approach(run, FARM_SITES.pump);
    while (run.viewModel().water.tankLiters < 300) {
      const liters = run.viewModel().water.tankLiters;
      run.apply({kind: 'interact', tile: FARM_SITES.pump});
      run.step(0);
      advanceUntil(run, run.now + MINUTE_MS);
      assert.ok(run.viewModel().water.tankLiters > liters, 'the farm well supplies the next stroke');
    }
    approach(run, FARM_SITES.tank);
    run.apply({kind: 'interact', tile: FARM_SITES.tank});
    run.step(0);
    advanceUntil(run, run.now + 40 * MINUTE_MS);
    run.apply({kind: 'interact', tile: FARM_SITES.tank});
    run.step(0);
  }
}

test('Mara’s well turn replays from the last complete checkpoint', () => {
  const run = createRun({...defaultStoryHeader('well-turn'), pace: 300});
  const meeting = localDayStart(run.now) + 6 * DAY_MS + 9 * HOUR_MS + 59 * MINUTE_MS;
  advanceUntil(run, meeting - 2 * MINUTE_MS);
  while (run.now < meeting) run.step(TICK_MS);
  assert.equal(run.now, meeting);
  approach(run, STORY_SITES.maraWell);
  assert.equal(run.storyBeat('mara'), 'well');
  const checkpoint = run.save();

  for (const choice of ['wait', 'fill'] as const) {
    const original = loadRun(checkpoint);
    assert.equal(original.storyBeat('mara'), 'well');
    const start = original.now;
    const energy = original.viewModel().player.energy;
    original.apply({kind: 'storyRead', place: 'mara', beat: 'well'});
    if (choice === 'fill') {
      approach(original, FARM_SITES.sharedWell);
      original.apply({kind: 'useTool', tool: 'can', tile: FARM_SITES.sharedWell});
      original.step(0);
      advanceUntil(original, start + carryTripMs());
      assert.equal(original.viewModel().hud.canLiters, WATER.canCapacityL);
      assert.equal(original.viewModel().player.energy, energy - LABOUR.carryEnergy);
    } else {
      while (original.now < start + 5 * MINUTE_MS) original.step(TICK_MS);
      assert.equal(original.now, start + 5 * MINUTE_MS);
      assert.equal(original.viewModel().hud.canLiters, 0);
      assert.equal(original.viewModel().player.energy, energy);
    }

    const resumed = loadRun(original.save());
    for (const current of [original, resumed]) {
      assert.equal(current.storyHasRead('well'), true);
      assert.notEqual(current.storyBeat('mara'), 'well');
      if (choice === 'fill') {
        current.apply({kind: 'useTool', tool: 'can', tile: FARM_SITES.sharedWell});
        current.step(0);
        assert.equal(current.viewModel().hud.canLiters, WATER.canCapacityL);
        assert.equal(current.viewModel().player.energy, energy - LABOUR.carryEnergy);
      }
      current.step(TICK_MS);
    }
    assert.equal(resumed.now, original.now);
    assert.deepEqual(resumed.viewModel().water, original.viewModel().water);
    assert.equal(resumed.viewModel().player.energy, original.viewModel().player.energy);
    assert.equal(resumed.hash(), original.hash());
  }
});

test('the kitchen order survives revisions, checkpoints and two weighed deliveries', () => {
  const run = createRun({...defaultStoryHeader('story-order'), pace: 300});
  const hours = run.marketHours()!;
  irrigateMornings(run, 1, 6);
  advanceUntil(run, hours.bookingOpen);
  approach(run, STORY_SITES.market);
  trade(run, {kind: 'promiseDelivery', grams: 1500});
  approach(run, STORY_SITES.maraWell);
  assert.equal(run.storyBeat('mara'), 'well');
  run.apply({kind: 'storyRead', place: 'mara', beat: 'well'});
  run.step(0);

  irrigateMornings(run, 7, 13);
  advanceUntil(run, hours.bookingClose - 2 * HOUR_MS);
  approach(run, STORY_SITES.market);
  trade(run, {kind: 'promiseDelivery', grams: 1000});
  advanceUntil(run, hours.bookingClose);
  trade(run, {kind: 'promiseDelivery', grams: 500});
  assert.equal(run.marketView()!.order.promisedGrams, 1000);
  trade(run, {kind: 'reportShortfall'});
  advanceUntil(run, hours.deliveryOpen);
  for (const plant of run.viewModel().plants.filter(plant => plant.ripeKg > 0)) {
    approach(run, plant.at);
    run.apply({kind: 'useTool', tool: 'basket', tile: plant.at});
    run.step(0);
    if (run.marketView()!.unsoldGrams >= 1000) break;
  }
  assert.ok(run.marketView()!.unsoldGrams >= 1000);
  approach(run, STORY_SITES.market);
  trade(run, {kind: 'deliverProduce', grams: 400});
  const save = run.save();
  assert.ok(save.checkpoints.length > 0);
  const resumed = loadRun(save);
  assert.deepEqual(resumed.marketView(), run.marketView());
  assert.equal(resumed.storyHasRead('well'), true);

  for (const branch of [run, resumed]) {
    trade(branch, {kind: 'deliverProduce', grams: 600});
    trade(branch, {kind: 'finishDelivery'});
    const settled = branch.marketView()!;
    assert.equal(settled.money, 11000);
    assert.equal(settled.order.receipt?.cause, 'finished');
    trade(branch, {kind: 'finishDelivery'});
    assert.deepEqual(branch.marketView(), settled);
    approach(branch, STORY_SITES.maraMarket);
    assert.equal(branch.storyBeat('mara'), 'repair');
    branch.apply({kind: 'storyRead', place: 'mara', beat: 'repair'});
    branch.step(0);
    assert.equal(branch.storyBeat('mara'), undefined);
  }
  assert.equal(resumed.hash(), run.hash());
  assert.equal(loadRun(resumed.save()).hash(), resumed.hash());
});

test('the missed order closes once even when the farmer never returns', () => {
  const run = createRun({...defaultStoryHeader('story-order'), pace: 300});
  const hours = run.marketHours()!;
  advanceUntil(run, hours.bookingOpen);
  approach(run, STORY_SITES.market);
  trade(run, {kind: 'promiseDelivery', grams: 500});
  approach(run, FARM_SITES.houseDoor);
  advanceUntil(run, hours.deliveryClose - 2 * HOUR_MS);
  run.apply({kind: 'sleep'});
  run.step(0);
  assert.ok(run.now > hours.deliveryClose);
  const receipt = run.marketView()!.order.receipt;
  assert.equal(receipt?.at, hours.deliveryClose);
  assert.equal(receipt?.cause, 'deadline');
  assert.equal(receipt?.deliveredGrams, 0);
  assert.equal(receipt?.bonus, 0);
  advanceUntil(run, run.header.start + 14 * DAY_MS);
  assert.ok(run.feedback().report);
  assert.deepEqual(run.marketView()!.order.receipt, receipt);
  assert.equal(loadRun(run.save()).hash(), run.hash());
});

test('Mara notices hand watering in the delivery morning and gives no morning line that evening', () => {
  const run = createRun({...defaultStoryHeader('story-morning'), pace: 300});
  const hours = run.marketHours()!;
  advanceUntil(run, hours.deliveryOpen);
  approach(run, FARM_SITES.tank);
  run.apply({kind: 'useTool', tool: 'can', tile: FARM_SITES.tank});
  run.step(0);
  approach(run, STORY_SITES.transplant);
  run.apply({kind: 'useTool', tool: 'can', tile: STORY_SITES.transplant});
  run.step(0);
  advanceUntil(run, run.now + MINUTE_MS);
  assert.ok(run.viewModel().today.irrigationLiters.can > 0);
  approach(run, STORY_SITES.maraMarket);
  assert.equal(run.storyBeat('mara'), 'morning-hand');
  advanceUntil(run, hours.deliveryClose - HOUR_MS);
  assert.equal(run.storyBeat('mara'), undefined);
});
