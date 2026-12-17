import assert from 'node:assert/strict';
import test from 'node:test';
import {Simulator} from '@osi-demo/model';
import {World} from '../../src/core/world';
import {FARM_SITES, STORY_SITES} from '../../src/core/map';
import {METER_EUI, PLANS_PATH, PROBE_EUI, ZONE_PATH} from '../../src/core/osi/farm-builder';
import {createRun, loadRun, TICK_MS, type FarmRun} from '../../src/core/replay';
import {defaultStoryHeader} from '../../src/core/scenario';
import type {StoryKit} from '../../src/core/story-equipment';
import {DAY_MS, HOUR_MS, localDayStart, MINUTE_MS} from '../../src/core/time';
import type {TileRef} from '../../src/core/types';
import {isClose, routeStep} from '../../src/input/mapping';

function approach(run: FarmRun, tile: TileRef) {
  for (let step = 0; step < 60; step++) {
    const {map, player} = run.viewModel();
    if (isClose(player.at, tile)) return;
    const move = routeStep(map, player.at, tile, true);
    assert.ok(move, 'a route to the work site exists');
    run.apply({kind: 'move', ...move});
    run.step(0);
  }
  assert.fail('did not reach the work site');
}

function exactly(run: FarmRun, at: number) {
  let ticks = (at - run.now) / (TICK_MS * run.header.pace);
  assert.ok(Number.isInteger(ticks) && ticks >= 0);
  while (ticks > 0) {
    const batch = Math.min(8, ticks);
    run.step(batch * TICK_MS);
    ticks -= batch;
  }
  assert.equal(run.now, at);
}

function sellRipe(run: FarmRun) {
  const ripe = run.viewModel().plants.filter(plant => plant.ripeKg > 0);
  for (const plant of ripe) {
    approach(run, plant.at);
    run.apply({kind: 'useTool', tool: 'basket', tile: plant.at});
    run.step(0);
  }
  approach(run, STORY_SITES.market);
  const {unsoldGrams, quote} = run.marketView()!;
  run.apply({kind: 'sellProduce', grams: unsoldGrams, quote});
  run.step(0);
}

function buy(run: FarmRun, kit: StoryKit) {
  approach(run, STORY_SITES.market);
  run.apply({kind: 'buyKit', kit, quote: run.marketView()!.quote});
  run.step(0);
  const installation = run.marketView()!.equipment.installation;
  assert.equal(installation?.kit, kit);
  return installation!.at;
}

function sleep(run: FarmRun) {
  approach(run, FARM_SITES.houseDoor);
  exactly(run, localDayStart(run.now) + 18 * HOUR_MS);
  run.apply({kind: 'sleep'});
  run.step(0);
}

test('shop kits install at strict half-hours and meter data excludes earlier flow', () => {
  const run = createRun(defaultStoryHeader('equipment-test'));
  sellRipe(run);
  assert.equal(run.marketView()!.money, 17_280);
  const quote = run.marketView()!.quote;
  run.apply({kind: 'buyKit', kit: 'weather', quote});
  const order = {kind: 'buyKit', kit: 'soil', quote} as const;
  run.apply(order);
  run.apply(order);
  run.step(0);
  assert.equal(run.marketView()!.money, 11_280);
  assert.equal(run.tier, 0);
  const first = run.now + 30 * MINUTE_MS;
  assert.equal(run.marketView()!.equipment.installation?.at, first);
  assert.equal(loadRun(run.save()).hash(), run.hash());

  approach(run, FARM_SITES.tank);
  run.apply({kind: 'interact', tile: FARM_SITES.tank});
  run.step(0);
  exactly(run, first);
  assert.equal(run.tier, 1);
  assert.ok(run.viewModel().map.tiles.some(tile => tile.feature === 'probe'));
  assert.ok(run.feedback().manualTapOpen);
  run.apply({kind: 'phoneOpen'});
  run.step(0);
  assert.ok(run.isPhoneOpen());
  const devices = run.request('GET', '/api/devices').data as Array<{deveui: string}>;
  assert.deepEqual(devices.map(device => device.deveui), [PROBE_EUI]);
  run.apply({kind: 'phoneClose'});
  run.step(0);

  approach(run, STORY_SITES.market);
  run.apply({kind: 'buyKit', kit: 'weather', quote: run.marketView()!.quote});
  run.step(0);
  const second = first + 30 * MINUTE_MS;
  assert.equal(run.marketView()!.equipment.installation?.at, second);
  const before = run.viewModel().today.irrigationLiters.tap;
  exactly(run, second);
  assert.equal(run.tier, 2);
  assert.ok(run.viewModel().today.irrigationLiters.tap > before);
  run.apply({kind: 'phoneOpen'});
  run.step(0);
  const readings = run.request('GET', '/api/devices').data as Array<{deveui: string; latest_data: {flow_liters_delta?: number}}>;
  assert.equal(readings.find(device => device.deveui === METER_EUI)?.latest_data.flow_liters_delta, 0);
  assert.equal(loadRun(run.save()).hash(), run.hash());
});

test('a late soil-kit purchase installs during either sleep path and replays once', () => {
  const run = createRun({...defaultStoryHeader('equipment-sleep'), pace: 300});
  sellRipe(run);
  const evening = localDayStart(run.now) + 18 * HOUR_MS;
  exactly(run, evening + 5 * MINUTE_MS);
  run.apply({kind: 'buyKit', kit: 'soil', quote: run.marketView()!.quote});
  run.step(0);
  approach(run, FARM_SITES.houseDoor);
  const before = run.save();
  const unsliced = loadRun(before);
  for (const _ of run.sleepSteps()) { /* Yield at the same boundaries as the game. */ }
  unsliced.apply({kind: 'sleep'});
  unsliced.step(0);
  assert.equal(run.tier, 1);
  assert.equal(run.hash(), unsliced.hash());
  assert.equal(run.hash(), loadRun(run.save()).hash());
  const installs = run.eventsSince(0).filter(event => event.type === 'story_installation');
  assert.deepEqual(installs.map(event => [event.sim_time, event.payload.kit]), [[evening + 30 * MINUTE_MS, 'soil']]);
});

test('a paid kit survives a rejected registration, reload and no-cost retry', t => {
  const run = createRun(defaultStoryHeader('equipment-retry'));
  sellRipe(run);
  const at = buy(run, 'soil');
  const balance = run.marketView()!.money;
  const request = Simulator.prototype.requestResponse;
  const fault = t.mock.method(Simulator.prototype, 'requestResponse', function (
    this: Simulator, method: string, path: string, body?: unknown,
  ) {
    if (method === 'POST' && path === '/api/devices') return {status: 422, headers: {}, data: {}};
    return request.call(this, method, path, body);
  });
  exactly(run, at);
  fault.mock.restore();
  assert.equal(run.tier, 0);
  assert.equal(run.marketView()!.money, balance);
  assert.equal(run.marketView()!.equipment.installation?.status, 'failed');
  const resumed = loadRun(run.save());
  assert.equal(resumed.hash(), run.hash());
  resumed.apply({kind: 'retryKit', kit: 'soil', quote: resumed.marketView()!.quote});
  resumed.step(0);
  exactly(resumed, at + 30 * MINUTE_MS);
  assert.equal(resumed.tier, 1);
  assert.equal(resumed.marketView()!.money, balance);
  assert.equal(loadRun(resumed.save()).hash(), resumed.hash());
});

test('buying all three kits from farm income gives the valve ownership at 06:00', () => {
  const run = createRun({...defaultStoryHeader('equipment-valve'), pace: 75});
  sellRipe(run);
  exactly(run, buy(run, 'soil'));
  exactly(run, buy(run, 'weather'));
  for (let day = 2; day <= 4 && run.marketView()!.money < 22_000; day++) {
    sleep(run);
    sellRipe(run);
  }
  assert.ok(run.marketView()!.money >= 22_000, 'three starter harvests fund the simulated valve');
  sleep(run);
  const beforeValve = run.save();
  for (const liters of [39, 40, 41]) {
    const trial = loadRun(beforeValve);
    approach(trial, FARM_SITES.tank);
    trial.apply({kind: 'interact', tile: FARM_SITES.tank});
    trial.step(0);
    const drawMinutes = (trial.viewModel().water.tankLiters - liters) / 8;
    exactly(trial, trial.now + drawMinutes * MINUTE_MS);
    trial.apply({kind: 'interact', tile: FARM_SITES.tank});
    trial.step(0);
    assert.equal(trial.viewModel().water.tankLiters, liters);
    exactly(trial, buy(trial, 'valve'));
    trial.apply({kind: 'phoneOpen'});
    trial.step(0);
    assert.equal(trial.request('PUT', ZONE_PATH + '/schedule', {
      trigger_metric: 'SWT_1', threshold_kpa: 1, duration_minutes: 5, enabled: true,
    }).status, 200);
    trial.apply({kind: 'phoneClose'});
    trial.step(0);
    const check = localDayStart(trial.now) + DAY_MS + 6 * HOUR_MS;
    assert.equal(trial.nextSoilTriggerLiters(), 40);
    exactly(trial, check + 10 * MINUTE_MS);
    const cutoff = trial.eventsSince(0).find(event => event.type === 'cutoff');
    assert.equal(!!cutoff, liters <= 40);
    assert.equal(trial.viewModel().water.tankLiters, Math.max(0, liters - 40));
    assert.ok(trial.viewModel().today.irrigationLiters.valve > 0);
  }
  const dawn = localDayStart(run.now) + 6 * HOUR_MS;
  approach(run, FARM_SITES.tank);
  run.apply({kind: 'interact', tile: FARM_SITES.tank});
  run.step(0);
  assert.ok(run.feedback().manualTapOpen);
  assert.equal(buy(run, 'valve'), dawn);
  exactly(run, dawn);
  assert.equal(run.tier, 4);
  assert.equal(run.feedback().manualTapOpen, false);
  assert.equal(run.viewModel().today.irrigationLiters.tap, 80);
  assert.equal(run.eventsSince(0).filter(event => event.type === 'trigger_evaluation').length, 0);
  assert.equal(run.viewModel().valve, 'closed');
  assert.equal(run.nextSoilTriggerLiters(), undefined);
  assert.equal(loadRun(run.save()).hash(), run.hash());

  run.apply({kind: 'phoneOpen'});
  run.step(0);
  assert.equal(run.request('POST', '/api/devices', {deveui: '0000000000001234'}).status, 403);
  assert.equal(run.request('PUT', ZONE_PATH + '/schedule', {
    trigger_metric: 'SWT_1', threshold_kpa: 1, duration_minutes: 5, enabled: true,
  }).status, 200);
  assert.equal(run.nextSoilTriggerLiters(), 40);
  const competing = loadRun(run.save());
  assert.equal(competing.request('PUT', ZONE_PATH + '/schedule', {
    trigger_metric: 'SWT_AVG', threshold_kpa: 1, duration_minutes: 5, enabled: true,
  }).status, 200);
  assert.equal(competing.nextSoilTriggerLiters(), 40);
  assert.equal(competing.request('POST', PLANS_PATH + '/schedules', {
    kind: 'WEEKLY', enabled: true, weekdays_mask: 127, start_time: '05:30', duration_minutes: 8,
  }).status, 201);
  assert.equal(competing.nextSoilTriggerLiters(), undefined);
  run.apply({kind: 'phoneClose'});
  run.step(0);
  exactly(run, dawn + DAY_MS);
  const checks = run.eventsSince(0).filter(event => event.type === 'trigger_evaluation');
  assert.equal(checks.length, 1);
  assert.equal(checks[0].sim_time, dawn + DAY_MS);
  const deliveryOpen = run.marketHours()!.deliveryOpen;
  exactly(run, deliveryOpen - 20 * MINUTE_MS);
  const skipped = loadRun(run.save());
  skipped.apply({kind: 'phoneOpen'});
  skipped.step(0);
  assert.equal(skipped.request('PUT', ZONE_PATH + '/schedule', {
    trigger_metric: 'SWT_1', threshold_kpa: 300, duration_minutes: 5, enabled: true,
  }).status, 200);
  skipped.apply({kind: 'phoneClose'});
  skipped.step(0);
  exactly(skipped, deliveryOpen + MINUTE_MS);
  approach(skipped, STORY_SITES.maraMarket);
  assert.equal(skipped.storyBeat('mara'), 'morning-skipped');

  exactly(run, deliveryOpen + MINUTE_MS);
  approach(run, STORY_SITES.maraMarket);
  assert.equal(run.storyBeat('mara'), 'morning-started');
  const morning = run.eventsSince(0).find(event => event.type === 'cutoff' && event.payload.at === run.marketHours()!.deliveryOpen);
  assert.equal(morning?.type, 'cutoff');
  if (morning?.type === 'cutoff') assert.equal(morning.payload.liters.delivered, 0);
  run.apply({kind: 'storyRead', place: 'mara', beat: 'morning-started'});
  run.step(0);
  const resumed = loadRun(run.save());
  assert.ok(resumed.storyHasRead('morning-started'));
  assert.equal(resumed.hash(), run.hash());
});

test('a failed valve handoff restores the tap and simulator before a free retry', t => {
  const run = createRun({...defaultStoryHeader('equipment-handoff'), pace: 300});
  sellRipe(run);
  exactly(run, buy(run, 'soil'));
  exactly(run, buy(run, 'weather'));
  for (let day = 2; day <= 4 && run.marketView()!.money < 22_000; day++) {
    sleep(run);
    sellRipe(run);
  }
  sleep(run);
  approach(run, FARM_SITES.tank);
  run.apply({kind: 'interact', tile: FARM_SITES.tank});
  run.step(0);
  const due = buy(run, 'valve');
  const balance = run.marketView()!.money;
  const handoff = World.prototype.installKitAt;
  const fault = t.mock.method(World.prototype, 'installKitAt', function (this: World, ...args: Parameters<typeof handoff>) {
    handoff.apply(this, args);
    if (args[1] === 4) throw new Error('test failure after valve handoff');
  });
  exactly(run, due);
  fault.mock.restore();
  assert.equal(run.tier, 2);
  assert.equal(run.feedback().manualTapOpen, true);
  assert.equal(run.marketView()!.equipment.installation?.status, 'failed');
  assert.equal(run.marketView()!.money, balance);
  const saved = run.save();
  const resumed = loadRun(saved);
  assert.equal(resumed.hash(), run.hash());
  resumed.apply({kind: 'retryKit', kit: 'valve', quote: resumed.marketView()!.quote});
  resumed.step(0);
  exactly(resumed, due + 30 * MINUTE_MS);
  assert.equal(resumed.tier, 4);
  assert.equal(resumed.feedback().manualTapOpen, false);
  assert.equal(resumed.marketView()!.money, balance);
  assert.equal(loadRun(resumed.save()).hash(), resumed.hash());
});
