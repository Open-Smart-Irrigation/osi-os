import assert from 'node:assert/strict';
import test from 'node:test';
import type {Simulator} from '@osi-demo/model';
import {buildFarm, METER_EUI, ZONE_PATH} from '../../src/core/osi/farm-builder';
import {defaultStoryHeader, STORY_SCENARIO} from '../../src/core/scenario';
import {MINUTE_MS} from '../../src/core/time';

const meter = {deveui: METER_EUI, name: 'Rain and flow meter', type_id: 'DRAGINO_LSN50', zone_id: 1} as const;

function snapshot(sim: Simulator) {
  return structuredClone({
    now: sim.now, revision: sim.clock.revision, clock: sim.clock.ids(),
    zones: sim.zones, devices: sim.devices, samples: sim.readings.forDevice(METER_EUI),
    environment: sim.state.environmentRecords, settings: sim.state.valveSettings,
    pending: sim.state.sessions.pendingOutboxCount,
  });
}

test('a rejected weather configuration removes the failed meter sample and scheduled uplink', t => {
  const start = defaultStoryHeader('equipment-test');
  const sim = buildFarm(start, STORY_SCENARIO, {});
  const clean = buildFarm(start, STORY_SCENARIO, {});
  const next = sim.now + 30 * MINUTE_MS;
  sim.advanceTo(next);
  clean.advanceTo(next);
  const before = snapshot(sim);
  const request = sim.requestResponse.bind(sim);
  const fault = t.mock.method(sim, 'requestResponse', (method: string, path: string, body?: unknown) => {
    if (path === ZONE_PATH + '/config') {
      assert.ok(sim.devices.some(device => device.deveui === METER_EUI));
      assert.equal(sim.readings.forDevice(METER_EUI).length, 1);
      return {status: 422, headers: {}, data: {error: 'test refusal'}};
    }
    return request(method, path, body);
  });
  assert.throws(() => sim.provisionPublicDevice(meter), /422/);
  assert.deepEqual(snapshot(sim), before);
  fault.mock.restore();

  const retryAt = next + 30 * MINUTE_MS;
  sim.advanceTo(retryAt);
  clean.advanceTo(retryAt);
  sim.provisionPublicDevice(meter);
  clean.provisionPublicDevice(meter);
  assert.deepEqual(snapshot(sim), snapshot(clean));
  assert.deepEqual(sim.readings.forDevice(METER_EUI).map(reading => reading.at), [retryAt]);
});
