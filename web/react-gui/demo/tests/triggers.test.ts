import assert from 'node:assert/strict';
import {test} from 'node:test';
import {readFileSync} from 'node:fs';
import {resolve} from 'node:path';
import {runInNewContext} from 'node:vm';
import {createRequire} from 'node:module';
import type {AxiosAdapter, AxiosResponse} from 'axios';
import {AxiosError} from 'axios';
import {api, irrigationZonesAPI} from '../../src/services/api';
import {DemoError, Simulator} from '../model';
import {VALVE_EUI} from '../fixtures';
import {dendroRuleDecision, selectDendroRecommendation, type DendroRecommendation} from '../model/triggers';

const outcomes = (sim: Simulator) => (sim.request('GET', '/api/irrigation/recent-actuations') as {
  actuations: Array<{trigger: string; status: string; commandedDurationSeconds: number; commandResultDetail: string | null}>;
}).actuations;

function installSimulator(sim: Simulator): void {
  const adapter: AxiosAdapter = async config => {
    const url = new URL(config.url ?? '', 'http://simulator.test');
    const body = typeof config.data === 'string' ? JSON.parse(config.data) : config.data ?? {};
    try {
      const data = sim.request(config.method ?? 'GET', `${url.pathname}${url.search}`, body as Record<string, unknown>);
      return {data, status: 200, statusText: 'OK', headers: {}, config} as AxiosResponse;
    } catch (error) {
      if (!(error instanceof DemoError)) throw error;
      throw new AxiosError(error.message, 'ERR_SIMULATOR', config, undefined, {
        data: error.data ?? {error: error.code, message: error.message}, status: error.status,
        statusText: 'Simulator', headers: {}, config,
      });
    }
  };
  api.defaults.adapter = adapter;
}

async function saveRule(sim: Simulator, patch: Record<string, unknown> = {}) {
  installSimulator(sim);
  return irrigationZonesAPI.updateSchedule(1, {trigger_metric: 'SWT_1', threshold_kpa: 45, enabled: true,
    duration_minutes: 5, ...patch} as Parameters<typeof irrigationZonesAPI.updateSchedule>[1]);
}

test('TR01 saves and rereads the native SWT rule, then disabling prevents its daily run', async () => {
  const sim = new Simulator({mode: 'public'});
  const saved = await saveRule(sim, {duration_minutes: 7});
  assert.equal(saved.duration_minutes, 7);
  assert.equal((await irrigationZonesAPI.getAll())[0]?.schedule?.duration_minutes, 7);
  await saveRule(sim, {enabled: false, duration_minutes: 7});
  sim.advanceTo(sim.now + 20_000);
  assert.equal(outcomes(sim).length, 0);
  assert.equal(sim.devices.find(device => device.deveui === VALVE_EUI)?.current_state, 'CLOSED');
});

test('TR02 runs at the daily event for equality, skips below threshold, and applies edits next UTC day', async () => {
  const sim = new Simulator({mode: 'public'});
  sim.readings.clear();
  sim.readings.append('00000000000000A1', sim.now, {swt_1: 45});
  await saveRule(sim, {threshold_kpa: 45});
  sim.advanceTo(sim.now + 20_000);
  const first = outcomes(sim)[0];
  assert.equal(first?.trigger, 'trigger_based');
  assert.equal(first?.status, 'RUNNING');
  assert.equal(first?.commandedDurationSeconds, 300);
  assert.equal(first?.commandResultDetail, 'daily-trigger:1');
  assert.equal(sim.state.triggerEvaluations[0]?.value, 45);
  const reread = (await irrigationZonesAPI.getAll())[0]?.schedule as (Record<string, unknown> & {last_triggered_at: string}) | null | undefined;
  assert.equal((reread?.last_evaluation as {reason: string}).reason, 'threshold_met');
  assert.equal(typeof reread?.last_triggered_at, 'string');
  sim.advanceTo(Date.parse('2026-10-10T03:05:02.000Z'));
  assert.equal(outcomes(sim)[0]?.status, 'COMPLETED');
  assert.equal(outcomes(sim)[0]?.estimatedGrossLiters, 30);

  await saveRule(sim, {threshold_kpa: 300});
  const beforeBelowThreshold = outcomes(sim).length;
  sim.advanceTo(Date.parse('2026-10-11T03:00:00.000Z'));
  assert.equal(outcomes(sim).length, beforeBelowThreshold);
  assert.equal(sim.state.triggerEvaluations[0]?.reason, 'below_threshold');
  await saveRule(sim, {threshold_kpa: 40, duration_minutes: 9});
  sim.advanceTo(Date.parse('2026-10-12T03:00:00.000Z'));
  const last = outcomes(sim)[0];
  assert.equal(last?.commandedDurationSeconds, 540);
});

test('TR03 accepts offered SWT3 and DENDRO rules with their exposed response settings', async () => {
  const sim = new Simulator({mode: 'public'});
  await saveRule(sim, {trigger_metric: 'SWT_3'});
  await saveRule(sim, {trigger_metric: 'DENDRO', threshold_kpa: 2, response_mode: 'proportional'});
  const reread = (await irrigationZonesAPI.getAll())[0]?.schedule;
  assert.equal(reread?.trigger_metric, 'DENDRO');
  assert.equal(reread?.response_mode, 'proportional');
});

test('invalid schedule settings retain the previous saved rule', async () => {
  const sim = new Simulator({mode: 'public'});
  await saveRule(sim);
  await assert.rejects(saveRule(sim, {duration_minutes: 241}), (error: unknown) => error instanceof AxiosError && error.response?.status === 400);
  const reread = (await irrigationZonesAPI.getAll())[0]?.schedule;
  assert.equal(reread?.duration_minutes, 5);
});

test('SWT_AVG averages each sample row before combining rows and excludes WATERMARK evidence', async () => {
  const sim = new Simulator({mode: 'public'});
  sim.readings.clear();
  const second = sim.devices.find(device => device.deveui.endsWith('A3'))!;
  second.irrigation_zone_id = 1;
  sim.readings.append('00000000000000A1', sim.now, {swt_1: 30, swt_2: null, swt_3: 60, swt_wm1: 99});
  sim.readings.append(second.deveui, sim.now, {swt_1: 60, swt_2: 60, swt_3: null});
  await saveRule(sim, {trigger_metric: 'SWT_AVG', threshold_kpa: 53});
  sim.advanceTo(sim.now + 20_000);
  assert.equal(sim.state.triggerEvaluations[0]?.value, 52.5);
  assert.equal(sim.state.triggerEvaluations[0]?.reason, 'below_threshold');

  const next = new Simulator({mode: 'public'});
  const watermarkEui = '00000000000000E5';
  const watermarkEvidence = next.readings.latestSample(watermarkEui)?.values.watermark;
  assert.ok(watermarkEvidence);
  next.readings.clear();
  next.devices.find(device => device.deveui === watermarkEui)!.irrigation_zone_id = 1;
  next.readings.append(watermarkEui, next.now, {swt_1: 90, watermark: watermarkEvidence});
  await saveRule(next, {threshold_kpa: 45});
  next.advanceTo(next.now + 20_000);
  assert.equal(next.state.triggerEvaluations[0]?.reason, 'no_data_last_hour');
  assert.equal(outcomes(next).length, 0);
});

test('ordinary Chameleon LSN50 rows have no Watermark evidence and remain eligible', async () => {
  const sim = new Simulator({mode: 'public'});
  const chameleon = sim.devices.find(device => device.deveui === '00000000000000E3')!;
  assert.equal(sim.readings.forDevice(chameleon.deveui).some(sample => sample.values.watermark !== undefined), false);
  sim.readings.clear();
  chameleon.irrigation_zone_id = 1;
  sim.readings.append(chameleon.deveui, sim.now, {swt_1: 90, swt_2: 80, swt_3: 70});
  assert.equal(sim.readings.latestSample(chameleon.deveui)?.values.watermark, undefined);
  await saveRule(sim, {threshold_kpa: 45});
  sim.advanceTo(sim.now + 20_000);
  assert.equal(sim.state.triggerEvaluations[0]?.value, 90);
  assert.equal(sim.state.triggerEvaluations[0]?.reason, 'threshold_met');
  assert.equal(outcomes(sim).length, 1);
});

test('missing and stale SWT samples both produce a truthful no-data decision', async () => {
  for (const offset of [null, -60 * 60 * 1000 - 1]) {
    const sim = new Simulator({mode: 'public'});
    sim.readings.clear();
    if (offset !== null) sim.readings.append('00000000000000A1', sim.now + offset, {swt_1: 90});
    await saveRule(sim, {threshold_kpa: 45});
    sim.advanceTo(sim.now + 20_000);
    assert.equal(sim.state.triggerEvaluations[0]?.reason, 'no_data_last_hour');
    assert.equal(outcomes(sim).length, 0);
  }
});

test('a daily trigger records same-UTC-day debounce and a missing valve without an outcome', async () => {
  const sim = new Simulator({mode: 'public'});
  await saveRule(sim, {threshold_kpa: 45});
  sim.advanceTo(sim.now + 20_000);
  sim.onDailyTrigger?.(sim.now);
  assert.equal(sim.state.triggerEvaluations[0]?.reason, 'same_logical_window');
  assert.match(sim.state.triggerEvaluations[0]?.advisory ?? '', /same UTC date/i);
  const withoutValve = new Simulator({mode: 'public'});
  withoutValve.devices = withoutValve.devices.filter(device => device.type_id !== 'STREGA_VALVE' || device.irrigation_zone_id !== 1);
  await saveRule(withoutValve, {threshold_kpa: 45});
  withoutValve.advanceTo(withoutValve.now + 20_000);
  assert.equal(withoutValve.state.triggerEvaluations[0]?.reason, 'missing_valve');
  assert.equal(outcomes(withoutValve).length, 0);
});

test('daily trigger does not create a timed-close owner for an externally open valve', async () => {
  const sim = new Simulator({mode: 'public'});
  await saveRule(sim, {threshold_kpa: 45});
  const valve = sim.devices.find(device => device.deveui === VALVE_EUI)!;
  valve.current_state = 'OPEN';
  assert.equal(sim.state.activeCommands.has(VALVE_EUI), false);
  sim.advanceTo(sim.now + 20_000);
  assert.equal(sim.state.triggerEvaluations[0]?.reason, 'busy');
  assert.equal(sim.state.activeCommands.has(VALVE_EUI), false);
  assert.equal(sim.clock.ids().some(id => id.startsWith('closure:')), false);
});

test('DENDRO evaluation uses the same configured reference cohort as the recommendation read', async () => {
  const sim = new Simulator({mode: 'public'});
  sim.readings.clear();
  const first = sim.devices.find(device => device.deveui === '00000000000000E3')!;
  const reference = sim.devices.find(device => device.deveui === '00000000000000E4')!;
  first.dendro_enabled = 1;
  first.is_reference_tree = 0;
  reference.dendro_enabled = 1;
  sim.request('PUT', `/api/devices/${reference.deveui}/reference-tree`, {is_reference_tree: 1});
  sim.readings.append(first.deveui, sim.now - 60 * 60 * 1000, {dendro_position_mm: 10, dendro_valid: 1});
  sim.readings.append(first.deveui, sim.now, {dendro_position_mm: 10.5, dendro_valid: 1});
  sim.readings.append(reference.deveui, sim.now - 60 * 60 * 1000, {dendro_position_mm: 10, dendro_valid: 1});
  sim.readings.append(reference.deveui, sim.now, {dendro_position_mm: 10, dendro_valid: 1});
  const visible = sim.request('GET', '/api/irrigation-zones/2/recommendations?days=2') as Array<Record<string, unknown>>;
  assert.equal(visible.at(-1)?.zone_stress_summary, 'none');
  installSimulator(sim);
  await irrigationZonesAPI.updateSchedule(2, {trigger_metric: 'DENDRO', threshold_kpa: 3, enabled: true,
    duration_minutes: 20, response_mode: 'fixed'});
  sim.advanceTo(sim.now + 20_000);
  assert.equal(sim.state.triggerEvaluations[0]?.value, visible.at(-1)?.zone_stress_summary);
  assert.equal(sim.state.triggerEvaluations[0]?.reason, 'threshold_met');
});

test('DENDRO decision and advisory retain selected unknown shared evidence', () => {
  const now = Date.parse('2026-10-10T03:00:00.000Z');
  const shared = {source: 'dendro', irrigation_action: 'maintain_rain_suppression', zone_stress_summary: null,
    computed_at: new Date(now - 5 * 60 * 60 * 1000).toISOString(), action_reasoning: 'New rain: 15mm',
    zone_confidence_score: null, low_confidence_tree_count: 1, rainfall_mm: 15, rain_suppression_active: 1};
  const selected = selectDendroRecommendation(shared, null, now)!;
  const decision = dendroRuleDecision({irrigation_zone_id: 2, trigger_metric: 'DENDRO', threshold_kpa: 3,
    enabled: true, duration_minutes: 20, response_mode: 'fixed'}, selected, false, now);
  assert.equal(decision.reason, 'threshold_met');
  assert.equal((decision as typeof decision & {evidence?: typeof shared}).evidence?.source, 'dendro');
  assert.equal((decision as typeof decision & {evidence?: typeof shared}).evidence?.computedAt, shared.computed_at);
  assert.equal((decision as typeof decision & {evidence?: typeof shared}).evidence?.action, shared.irrigation_action);
  assert.match(decision.advisory, /maintain_rain_suppression/);
  assert.match(decision.advisory, /New rain: 15mm/);
  assert.match(decision.advisory, /5\.0 hours old/i);
});

test('shared unknown DENDRO evidence does not invent dry weather, no-stress history, or inactive flags', () => {
  const now = Date.parse('2026-10-10T03:00:00.000Z');
  const shared = {source: 'dendro', irrigation_action: 'maintain', zone_stress_summary: null,
    computed_at: new Date(now).toISOString(), action_reasoning: 'No reliable dendrometer data'};
  const decision = dendroRuleDecision({irrigation_zone_id: 2, trigger_metric: 'DENDRO', threshold_kpa: 2,
    enabled: true, duration_minutes: 20, response_mode: 'fixed'}, shared, false, now);
  assert.equal(decision.reason, 'threshold_met');
  assert.match(decision.advisory, /Selected dendro recommendation.*maintain — No reliable dendrometer data/);
  assert.match(decision.advisory, /rain unknown; rain suppression unknown; recovery verification unknown/i);
  assert.match(decision.advisory, /Selected source advisory: maintain — No reliable dendrometer data/);
  assert.doesNotMatch(decision.advisory, /No stress ≥2 of 3 days|dry|rain suppression inactive|recovery verification inactive/i);
});

test('shared DENDRO rain suppression keeps its supplied source advisory beside the public rule', () => {
  const now = Date.parse('2026-10-10T03:00:00.000Z');
  const shared = {source: 'dendro', irrigation_action: 'maintain_rain_suppression', zone_stress_summary: 'moderate',
    computed_at: new Date(now).toISOString(), action_reasoning: 'Rain suppression (24h/72h)', rainfall_mm: 0,
    rain_suppression_active: 1};
  const decision = dendroRuleDecision({irrigation_zone_id: 2, trigger_metric: 'DENDRO', threshold_kpa: 2,
    enabled: true, duration_minutes: 20, response_mode: 'fixed'}, shared, false, now);
  assert.equal(decision.reason, 'threshold_met');
  assert.match(decision.advisory, /Selected dendro recommendation.*maintain_rain_suppression — Rain suppression \(24h\/72h\)/);
  assert.match(decision.advisory, /fresh maintain_rain_suppression recommendation opens for 20 minutes/i);
  assert.doesNotMatch(decision.advisory, /decrease_10|No stress ≥2 of 3 days/i);
});

test('local DENDRO advisory keeps confidence and reports unavailable shipped policy inputs', async () => {
  const sim = new Simulator({mode: 'public'});
  sim.devices.find(device => device.deveui === '00000000000000E3')!.dendro_enabled = 1;
  sim.readings.clear();
  sim.readings.append('00000000000000E3', sim.now - 60 * 60 * 1000, {dendro_position_mm: 10, dendro_valid: 1});
  sim.readings.append('00000000000000E3', sim.now, {dendro_position_mm: 10.35, dendro_valid: 1});
  sim.readings.append('00000000000000E2', sim.now, {rain_mm_delta: 15});
  installSimulator(sim);
  await irrigationZonesAPI.updateSchedule(2, {trigger_metric: 'DENDRO', threshold_kpa: 3, enabled: true,
    duration_minutes: 20, response_mode: 'fixed'});
  sim.advanceTo(sim.now + 20_000);
  const evaluation = sim.state.triggerEvaluations[0]!;
  assert.equal(evaluation.value, 'significant');
  assert.equal(evaluation.dendroEvidence?.source, 'local');
  assert.equal(evaluation.dendroEvidence?.action, 'increase_10');
  assert.equal(evaluation.dendroEvidence?.lowConfidenceTreeCount, 1);
  assert.equal(evaluation.dendroEvidence?.zoneConfidenceScore, 0.7);
  assert.match(evaluation.advisory, /rain 15 mm/);
  assert.match(evaluation.advisory, /Source analytics advisory unavailable/);
  assert.match(evaluation.advisory, /Tree stress: significant; 1 reference-cohort tree\(s\), 2 readings, 15 mm rain and 0 L irrigation\./);
});

test('deleting the final enabled trigger removes its queued daily event', async () => {
  const sim = new Simulator({mode: 'public'});
  await saveRule(sim, {threshold_kpa: 45});
  assert.ok(sim.clock.ids().some(id => id.startsWith('daily-trigger:')));
  sim.request('DELETE', '/api/irrigation-zones/1');
  assert.equal(sim.clock.ids().some(id => id.startsWith('daily-trigger:')), false);
  assert.equal(sim.jumpToNextEvent(), false);
  assert.equal(sim.state.triggerEvaluations.length, 0);
});

test('DENDRO follows fresh recommendation actions and main duration multipliers', () => {
  const recommendation = (stress: string, action = 'maintain'): DendroRecommendation => ({source: 'local',
    irrigation_action: action, zone_stress_summary: stress, computed_at: new Date(0).toISOString()});
  const schedule = (threshold_kpa: number, duration_minutes = 20) => ({
    irrigation_zone_id: 1, trigger_metric: 'DENDRO' as const, threshold_kpa, enabled: true, response_mode: 'aggressive', duration_minutes,
  });
  assert.equal(dendroRuleDecision(schedule(3), recommendation('moderate')).durationMinutes, 20);
  assert.equal(dendroRuleDecision(schedule(1), recommendation('moderate', 'increase_10')).durationMinutes, 22);
  assert.equal(dendroRuleDecision(schedule(1), recommendation('moderate', 'increase_20')).durationMinutes, 24);
  assert.equal(dendroRuleDecision(schedule(1), recommendation('moderate', 'emergency_irrigate')).durationMinutes, 30);
  assert.equal(dendroRuleDecision(schedule(1, 240), recommendation('severe', 'emergency_irrigate')).durationMinutes, 240);
  assert.equal(dendroRuleDecision(schedule(3), recommendation('unknown')).reason, 'threshold_met');
  assert.equal(dendroRuleDecision(schedule(1), recommendation('moderate', '')).reason, 'no_dendro_recommendation');
});

test('DENDRO model dispatch matches the current flow decision node for action boundaries', async () => {
  const flowPath = resolve(process.cwd(), '../../conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/flows.json');
  const flowNodes = JSON.parse(readFileSync(flowPath, 'utf8')) as Array<{name: string; func?: string}>;
  const flowFunction = flowNodes.find(node => node.name === 'Decide + build actuator cmd + build DB logs')?.func;
  assert.ok(flowFunction, 'current canonical flow decision function exists');
  // The node delegates to helper modules through osiLib.require(name); resolve
  // names with osi-lib's own registry against the canonical profile's modules.
  const nodeRedDir = resolve(process.cwd(), '../../conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red');
  const requireFromNodeRed = createRequire(resolve(nodeRedDir, 'package.json'));
  const {NAME_TO_PATH} = requireFromNodeRed('./osi-lib') as {NAME_TO_PATH: Record<string, string>};
  // The node saves a watering before it answers. Nothing is saved here.
  const saved = {isolatedFarmingTransaction: async (save: (tx: unknown) => Promise<unknown>) =>
    save({get: async () => ({last_triggered_at: null}), run: async () => undefined})};
  // It also holds a zone for 12 hours after a watering, so each case has its own zone.
  let zoneId = 0;
  const osiLib = {require: (name: string) => {
    if (name === 'osi-db-helper') return {ok: true, value: saved};
    const rel = NAME_TO_PATH[name];
    if (!rel) return {ok: false, error: `unknown osi-lib module: ${name}`};
    return {ok: true, value: requireFromNodeRed(`./${rel}`)};
  }};
  const now = Date.parse('2026-10-10T03:00:00.000Z');
  const runMainDecision = async (action: string, sharedAgeMs: number | null = null, localAgeMs = 1000) => {
    const sharedReceivedAt = sharedAgeMs === null ? null : new Date(now - sharedAgeMs).toISOString();
    const sharedBundle = sharedAgeMs === null ? null : JSON.stringify({
      display: {sharedGeneratedAt: sharedReceivedAt},
      water: {action: {code: 'increase_10', source: 'dendro', reasoning: 'synthetic shared action'}},
    });
    const FakeDate = class extends Date {
      constructor(...args: ConstructorParameters<typeof Date>) {super(...(args.length ? args : [now]));}
      static now() {return now;}
    };
    const context = {msg: {zone: {user_id: 1, zone_id: ++zoneId, trigger_metric: 'DENDRO', threshold_kpa: 3,
      duration_minutes: 20, enabled: 1, scheduling_mode: sharedAgeMs === null ? 'local' : 'server_preferred', valve_deveui: '0000000000000001',
      shared_environment_json: sharedBundle, shared_environment_received_at: sharedReceivedAt, last_triggered_at: null},
      payload: [{irrigation_action: action, zone_stress_summary: 'moderate', action_reasoning: 'synthetic',
        analytics_date: '2026-10-10', analytics_computed_at: new Date(now - localAgeMs).toISOString()}]},
      Date: FakeDate, env: {get: () => ''}, node: {warn: () => {}, error: (message: unknown) => {throw new Error(String(message));}}, osiLib, isFinite, Number, String, JSON, Math};
    const result = await (runInNewContext(`(function(){${flowFunction}\n})()`, context) as Promise<Array<{payload: {data: {duration_minutes: number; recommendation_action: string; recommendation_source: string}}} | null>>);
    return result?.[0]?.payload?.data ?? null;
  };
  const cases = [['decrease_20', 16], ['decrease_10', 18], ['maintain', 20], ['maintain_rain_suppression', 20],
    ['maintain_recovery_hold', 20], ['increase_10', 22], ['increase_20', 24], ['emergency_irrigate', 30]] as const;
  for (const [action, duration] of cases) {
    const source = await runMainDecision(action);
    const simulated = dendroRuleDecision({irrigation_zone_id: 1, trigger_metric: 'DENDRO', threshold_kpa: 3,
      enabled: true, duration_minutes: 20, response_mode: 'fixed'}, {
      source: 'local', irrigation_action: action, zone_stress_summary: 'moderate',
      computed_at: new Date(now - 1000).toISOString(),
    }, false, now);
    assert.equal(source?.recommendation_action, action);
    assert.equal(source?.duration_minutes, duration);
    assert.equal(simulated.reason, 'threshold_met');
    assert.equal(simulated.durationMinutes, source?.duration_minutes);
  }
  const sharedAtBoundary = await runMainDecision('maintain', 6 * 60 * 60 * 1000);
  assert.equal(sharedAtBoundary?.recommendation_source, 'server_shared_bundle');
  assert.equal(sharedAtBoundary?.recommendation_action, 'increase_10');
  assert.equal(sharedAtBoundary?.duration_minutes, 22);
  const sharedExpired = await runMainDecision('maintain', 6 * 60 * 60 * 1000 + 1);
  assert.equal(sharedExpired?.recommendation_source, 'local_dendro');
  assert.equal(sharedExpired?.recommendation_action, 'maintain');
  const localAtBoundary = await runMainDecision('maintain', null, 36 * 60 * 60 * 1000);
  assert.equal(localAtBoundary?.recommendation_source, 'local_dendro');
  assert.equal(localAtBoundary?.duration_minutes, 20);
  assert.equal((await runMainDecision('maintain', null, -1))?.duration_minutes, 20);
  assert.equal(await runMainDecision('maintain', null, 36 * 60 * 60 * 1000 + 1), null);
});

test('DENDRO selection accepts the shared six-hour boundary and falls back to fresh local data', () => {
  const now = Date.parse('2026-10-10T03:00:00.000Z');
  const row = (computedAt: number, source: string, action: string, stress: string): DendroRecommendation => ({
    source, irrigation_action: action, zone_stress_summary: stress, computed_at: new Date(computedAt).toISOString(),
  });
  const local = row(now, 'local', 'maintain', 'mild');
  const shared = row(now - 6 * 60 * 60 * 1000, 'dendro', 'increase_10', 'moderate');
  assert.equal(selectDendroRecommendation(shared, local, now), shared);
  assert.equal(selectDendroRecommendation(row(now - 6 * 60 * 60 * 1000 - 1, 'dendro', 'increase_10', 'moderate'), local, now), local);
  assert.equal(selectDendroRecommendation(row(now, 'wrong-source', 'increase_10', 'severe'), local, now), local);
  assert.equal(selectDendroRecommendation(row(now, 'dendro', 'unsupported', 'severe'), local, now), local);
  assert.equal(selectDendroRecommendation(row(now + 1, 'dendro', 'increase_10', 'severe'), local, now), local);
  assert.equal(selectDendroRecommendation({...row(now - 3 * 86400000, 'dendro', 'increase_10', 'moderate'),
    received_at: new Date(now - 6 * 60 * 60 * 1000).toISOString()}, local, now)?.source, 'dendro');
  assert.equal(selectDendroRecommendation({...row(now - 3 * 86400000, 'dendro', 'increase_10', 'moderate'),
    received_at: new Date(now - 6 * 60 * 60 * 1000 - 1).toISOString()}, local, now), local);
  assert.equal(selectDendroRecommendation(null, row(now - 36 * 60 * 60 * 1000, 'local', 'maintain', 'moderate'), now)?.zone_stress_summary, 'moderate');
  assert.equal(selectDendroRecommendation(null, row(now - 36 * 60 * 60 * 1000 - 1, 'local', 'maintain', 'moderate'), now), null);
  assert.equal(selectDendroRecommendation(null, row(now + 1, 'local', 'maintain', 'moderate'), now)?.zone_stress_summary, 'moderate');
});

test('DENDRO stale recommendation is distinguished from no recommendation in evaluation history', async () => {
  const sim = new Simulator({mode: 'public'});
  sim.devices.find(device => device.deveui === '00000000000000E3')!.dendro_enabled = 1;
  sim.readings.clear();
  sim.readings.append('00000000000000E3', sim.now - 36 * 60 * 60 * 1000 - 1,
    {dendro_position_mm: 12, dendro_valid: 1});
  installSimulator(sim);
  await irrigationZonesAPI.updateSchedule(2, {trigger_metric: 'DENDRO', threshold_kpa: 1, enabled: true,
    duration_minutes: 20, response_mode: 'fixed'});
  sim.advanceTo(sim.now + 20_000);
  assert.equal(sim.state.triggerEvaluations[0]?.reason, 'stale_dendro_recommendation');
});

test('a fresh significant local DENDRO recommendation dispatches with the main action factor', async () => {
  const sim = new Simulator({mode: 'public'});
  sim.devices.find(device => device.deveui === '00000000000000E3')!.dendro_enabled = 1;
  sim.readings.clear();
  sim.readings.append('00000000000000E3', sim.now - 60 * 60 * 1000,
    {dendro_position_mm: 10, dendro_valid: 1});
  sim.readings.append('00000000000000E3', sim.now,
    {dendro_position_mm: 10.35, dendro_valid: 1});
  installSimulator(sim);
  await irrigationZonesAPI.updateSchedule(2, {trigger_metric: 'DENDRO', threshold_kpa: 3,
    enabled: true, duration_minutes: 20, response_mode: 'proportional'});
  sim.advanceTo(sim.now + 20_000);
  const decision = sim.state.triggerEvaluations[0];
  assert.equal(decision?.value, 'significant');
  assert.equal(decision?.durationMinutes, 22);
  assert.match(decision?.advisory ?? '', /fresh increase_10 recommendation opens for 22 minutes/);
  assert.equal(outcomes(sim)[0]?.trigger, 'trigger_based');
});

test('an automatic trigger records busy when a manual command already owns the valve', async () => {
  const sim = new Simulator({mode: 'public'});
  assert.equal(sim.startActuation(VALVE_EUI, 60, 'manual', 2000, true), true);
  await saveRule(sim, {threshold_kpa: 45});
  sim.advanceTo(sim.now + 20_000);
  assert.equal(sim.state.triggerEvaluations[0]?.reason, 'busy');
  assert.equal(outcomes(sim).filter(row => row.deviceEui === VALVE_EUI).length, 1);
});

test('SWT3 reads Chameleon canonical channel and SWT_WM1 reads the legacy alias', async () => {
  const chameleon = new Simulator({mode: 'public'});
  chameleon.readings.clear();
  chameleon.readings.append('00000000000000E3', chameleon.now, {swt_3: 66});
  installSimulator(chameleon);
  await irrigationZonesAPI.updateSchedule(2, {trigger_metric: 'SWT_3', threshold_kpa: 66, enabled: true, duration_minutes: 5});
  chameleon.advanceTo(chameleon.now + 20_000);
  assert.equal(chameleon.state.triggerEvaluations[0]?.value, 66);
  assert.equal(chameleon.state.triggerEvaluations[0]?.reason, 'threshold_met');

  const legacy = new Simulator({mode: 'public'});
  legacy.readings.clear();
  legacy.readings.append('00000000000000A1', legacy.now, {swt_1: null, swt_wm1: 47});
  await saveRule(legacy, {trigger_metric: 'SWT_WM1', threshold_kpa: 47});
  legacy.advanceTo(legacy.now + 20_000);
  assert.equal(legacy.state.triggerEvaluations[0]?.value, 47);
  assert.equal(legacy.state.triggerEvaluations[0]?.reason, 'threshold_met');
});

test('a plain LSN50 SWT row is excluded and the oldest created assigned valve receives the run', async () => {
  const sim = new Simulator({mode: 'public'});
  sim.readings.clear();
  const kiwi = sim.devices.find(device => device.deveui.endsWith('A1'))!;
  kiwi.irrigation_zone_id = null;
  sim.readings.append('00000000000000E1', sim.now, {swt_1: 90});
  await saveRule(sim, {threshold_kpa: 45});
  sim.advanceTo(sim.now + 20_000);
  assert.equal(sim.state.triggerEvaluations[0]?.reason, 'no_data_last_hour');

  const ordered = new Simulator({mode: 'public'});
  ordered.readings.clear();
  ordered.readings.append('00000000000000A1', ordered.now, {swt_1: 50});
  const valve = ordered.devices.find(device => device.deveui === VALVE_EUI)!;
  valve.created_at = new Date(ordered.now).toISOString();
  const older = {...structuredClone(valve), deveui: '00000000000000D0', name: 'Older valve', created_at: new Date(ordered.now - 1000).toISOString()};
  ordered.devices.push(older);
  await saveRule(ordered, {threshold_kpa: 45});
  ordered.advanceTo(ordered.now + 20_000);
  assert.equal(ordered.state.triggerEvaluations[0]?.valveEui, older.deveui);
  assert.equal(outcomes(ordered)[0]?.deviceEui, older.deveui);
});

test('weekly valve ownership blocks the same-time automatic start; repeat evaluation does not duplicate it', async () => {
  const sim = new Simulator({mode: 'public'});
  sim.request('POST', `/api/valves/${VALVE_EUI}/schedules`, {kind: 'WEEKLY', weekdays_mask: 64,
    start_time: '06:00', duration_minutes: 15, label: 'At the trigger'});
  await saveRule(sim, {threshold_kpa: 45});
  sim.advanceTo(sim.now + 20_000);
  assert.equal(sim.state.triggerEvaluations[0]?.reason, 'busy');
  assert.equal(outcomes(sim).filter(row => row.deviceEui === VALVE_EUI).length, 1);
  sim.onDailyTrigger?.(sim.now);
  assert.equal(sim.state.triggerEvaluations[0]?.reason, 'busy');
  assert.equal(outcomes(sim).filter(row => row.deviceEui === VALVE_EUI).length, 1);
});
