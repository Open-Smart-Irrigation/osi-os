import assert from 'node:assert/strict';
import test from 'node:test';
import {FARM_SITES, START_TILE, STORY_SITES} from '../../src/core/map';
import {createRun, loadRun, TICK_MS} from '../../src/core/replay';
import {defaultHeader, defaultStoryHeader} from '../../src/core/scenario';
import {queueWalk} from './run-replay-session';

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
