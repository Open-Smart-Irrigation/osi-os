'use strict';

const assert = require('node:assert/strict');
const { createHash } = require('node:crypto');
const fs = require('node:fs');
const path = require('node:path');
const test = require('node:test');
const { executeFunction, makeAuthHeader, profilePaths, seedScopedDb } = require('./lib/scoped-access-harness');
const { removeRoutes, editFunction } = require('./fixtures/release-1.0/gx4-flows.patch.json');

const EUI = 'A840410000000001';
const GATEWAY = '0016C001F1000001';
const UC512 = 'MILESIGHT_UC512';
const SECRET = 'release-fixture-secret';
const env = {
  DEVICE_EUI: GATEWAY,
  AUTH_TOKEN_SECRET: SECRET,
  CHIRPSTACK_APP_ACTUATORS: 'fixture-actuators',
  CHIRPSTACK_PROFILE_UC512: 'fixture-profile',
};
const unavailable = /(?:\/history\/(?:workspaces(?:\/|$)|.*\/advanced$)|\/analysis\/views(?:\/|$))/i;
const uc512FlowRefs = new Set([
  'post-devices-auth', 'post-devices-insert', '934bf2bc19a8ce22',
  'cs-reg-cloud-fn', 'sync-init-fn', 'cmd-type-registry', 'reject-indefinite-open',
  'write-strega-expectation', 'c571729fb2943059', '6b28e0d879808dd9', 'a2fc996126ab0cdd',
]);

function request(method, url, params = {}, query = {}, payload) {
  const authorization = makeAuthHeader({ userId: 2, username: 'res1', secret: SECRET });
  return { _msgid: 'release-fixture', req: { method, path: url, params, query, headers: { authorization }, body: payload }, payload };
}

function requestHandler(flows, method, url) {
  const parts = url.split('/');
  const registrations = flows.filter((node) => {
    if (node.type !== 'http in' || node.d || node.method.toUpperCase() !== method) return false;
    const pattern = node.url.split('/');
    return pattern.length === parts.length && pattern.every((part, i) => part.startsWith(':') || part === parts[i]);
  });
  assert.ok(registrations.length <= 1, `${method} ${url}: duplicate registration`);
  if (registrations.length === 0) return null;
  const [registration] = registrations;
  assert.equal(registration.wires[0].length, 1, registration.id);
  const handler = flows.find((node) => node.id === registration.wires[0][0]);
  assert.equal(handler?.type, 'function', registration.id);
  return handler;
}

const shippedProfiles = [];
for (const profile of ['bcm2712', 'bcm2709']) {
  const { flowsPath, nodeRedModules } = profilePaths(profile);
  const source = fs.readFileSync(flowsPath, 'utf8');
  const flows = JSON.parse(source);
  const run = (node, db, msg, overrides = {}) => executeFunction(node, { db, msg, env, nodeRedModules, ...overrides });
  const node = (id) => flows.find((candidate) => candidate.id === id);
  shippedProfiles.push(source);
  async function http(db, msg) {
    const handler = requestHandler(flows, msg.req.method, msg.req.path);
    if (!handler) return { statusCode: 404 }; // No registered Node-RED HTTP input.
    const { result, errors } = await run(handler, db, msg);
    assert.deepEqual(errors, []);
    return Array.isArray(result) ? result[0] : result;
  }

  test(`${profile}: UC512 registers no outlet routes, executor or capability`, () => {
    for (const entry of flows) {
      if (entry.type === 'http in') assert.doesNotMatch(entry.url, /uc512|\/outlets?(?:\/|$)/i);
      const runtime = [entry.name, entry.topic, entry.func, entry.initialize, entry.finalize].join('\n');
      if (/uc512/i.test(runtime)) {
        assert.ok(uc512FlowRefs.has(entry.id), `${entry.id}: review new UC512 wiring (${entry.name})`);
      }
      assert.doesNotMatch(runtime, /uc512[^\n]{0,80}capabilit|capabilit[^\n]{0,80}uc512/i, entry.id);
    }
    // A UC512-specific runtime directory currently contains only the uplink
    // normalizer. Existing registration, history projection, and codec are shared.
    const dirs = fs.readdirSync(nodeRedModules).filter((name) => /uc512/i.test(name));
    assert.deepEqual(dirs, ['osi-uc512-normalize']);
    const inlet = flows.find((entry) => entry.type === 'mqtt in' && entry.name === 'UC512 IN');
    assert.equal(inlet.topic, 'application/+/device/+/event/up');
    const [writerId] = inlet.wires[0];
    assert.equal(node(writerId).name, 'UC512 Normalize + Write');
    assert.ok(node(writerId).wires.flat().every((id) => node(id).type === 'debug'));
  });

  test(`${profile}: timed UC512 pending command reaches permanent rejection only`, async () => {
    const db = seedScopedDb(EUI);
    try {
      db.prepare('UPDATE devices SET type_id = ? WHERE deveui = ?').run(UC512, EUI);
      const command = {
        commandType: 'UC512_OPEN_FOR_DURATION',
        commandId: '561',
        payload: { device_eui: EUI, actor_user_uuid: 'u-res1', duration_seconds: 600 },
      };
      const { result: replayed } = await run(node('sync-pending-split'), db, { statusCode: 200, payload: [command] });
      const msg = replayed[0][0];
      const registry = await run(node('cmd-type-registry'), db, {});
      assert.deepEqual(
        Object.keys(registry.flowState.command_types).filter((type) => type.startsWith('UC512_')),
        ['UC512_OPEN_FOR_DURATION'],
      );
      const { result: accepted } = await run(node('reject-indefinite-open'), db, msg, { flowState: registry.flowState });
      assert.equal(accepted._commandTypeRecognized, true);
      assert.equal(accepted.payload.duration_seconds, 600);
      const route = flows.find((entry) => entry.name === 'Route Command');
      const { result: output } = await run(route, db, accepted);
      assert.deepEqual(output.flatMap((item, index) => item ? route.wires[index] : []), [
        'account-cloud-guard-9d5e3035c3d069c4', 'command-ack-queue-rest',
      ], 'only the ACK output is wired');
      assert.deepEqual(node('account-cloud-guard-9d5e3035c3d069c4').wires, [['9d5e3035c3d069c4']],
        'the account guard forwards only to the original cloud MQTT target');
      const [ack] = output.filter(Boolean);
      assert.deepEqual(JSON.parse(ack.payload), {
        commandId: '561',
        eventUuid: null,
        aggregateType: null,
        aggregateKey: null,
        commandType: 'UC512_OPEN_FOR_DURATION',
        result: 'REJECTED_PERMANENT',
        reason: 'no_dispatcher_on_gateway',
        appliedSyncVersion: null,
      });
      const persisted = await run(node('command-ack-queue-rest'), db, ack);
      assert.deepEqual(persisted.errors, []);
      const durableAck = db.prepare('SELECT payload_json FROM command_ack_outbox WHERE command_id = ?').get('561');
      assert.equal(JSON.parse(durableAck.payload_json).result, 'REJECTED_PERMANENT');
      assert.equal(db.prepare('SELECT count(*) AS n FROM valve_actuation_expectations').get().n, 0);
    } finally {
      db.close();
    }
  });

  test(`${profile}: ordinary local valve control and schedules refuse a registered UC512`, async () => {
    const db = seedScopedDb(EUI);
    try {
      db.prepare('UPDATE devices SET type_id = ? WHERE deveui = ?').run(UC512, EUI);
      const valvePath = `/api/valve/${EUI}`;
      const handler = requestHandler(flows, 'POST', valvePath);
      const { result: [authorized] } = await run(handler, db, request('POST', valvePath, { deveui: EUI }, {}, {
        action: 'OPEN_FOR_DURATION', duration_minutes: 2,
      }));
      const userLookup = node(handler.wires[0][0]);
      authorized.payload = db.prepare(authorized.topic).all();
      const ownership = node(userLookup.wires[0][0]);
      const { result: [deviceQuery] } = await run(ownership, db, authorized);
      deviceQuery.payload = db.prepare(deviceQuery.topic).all();
      const deviceLookup = node(ownership.wires[0][0]);
      const { result: manual } = await run(node(deviceLookup.wires[0][0]), db, deviceQuery);
      assert.equal(manual[0], null, 'no actuator output');
      assert.match(manual[2].payload.message, /not a STREGA_VALVE/);

      const url = `/api/valves/${EUI}/schedules`;
      const schedules = requestHandler(flows, 'GET', url);
      const { result: [response, dispatch] } = await run(schedules, db, request('GET', url, { deveui: EUI }), {
        libOverrides: { chirpstack: { createProvisioningClientFromEnv: assert.fail } },
      });
      assert.equal(response.statusCode, 409);
      assert.equal(dispatch?.length ?? 0, 0);
    } finally {
      db.close();
    }
  });

  test(`${profile}: Add device only offers types with farm cards`, async () => {
    const { result } = await run(node('catalog-response'), null, {});
    const offered = result.payload.map(({ id }) => id);
    assert.ok(!offered.includes(UC512), 'UC512 has no farm card');
    for (const file of ['pages/FarmingDashboard.tsx', 'components/farming/IrrigationZoneCard.tsx']) {
      const source = fs.readFileSync(path.join(__dirname, '../web/react-gui/src', file), 'utf8');
      const types = new Set(Array.from(source.matchAll(/\.type_id === '([A-Z0-9_]+)'/g), m => m[1]));
      for (const id of offered) assert.ok(types.has(id), `${file} has no card for ${id}`);
    }
  });

  test(`${profile}: UC512 registration and uplink keep their Actuators profile and six readings`, async () => {
    const db = seedScopedDb();
    try {
      const body = { deveui: EUI, name: 'Valve fixture', type_id: UC512, appkey: 'A'.repeat(32) };
      const route = requestHandler(flows, 'POST', '/api/devices');
      const { result: [claim] } = await run(route, db, request('POST', '/api/devices', {}, {}, body));
      const { result: [userQuery], flowState } = await run(node(route.wires[0][0]), db, claim);
      const user = db.prepare(userQuery.topic).get();
      assert.equal(user.id, 2);
      const { result: [insert] } = await run(node('post-devices-insert'), db, { payload: [] }, {
        flowState: { ...flowState, new_device_user_id: user.id },
      });
      assert.equal(insert.deviceRegistration.applicationId, env.CHIRPSTACK_APP_ACTUATORS);
      assert.equal(insert.deviceRegistration.deviceProfileId, env.CHIRPSTACK_PROFILE_UC512);
      db.exec(insert.topic);
      const vector = require('./fixtures/device-integration/uc512/golden-vectors.json')[2];
      const codecSource = fs.readFileSync(path.join(nodeRedModules, 'codecs/milesight_uc512_decoder.js'), 'utf8');
      const codec = require('node:vm').runInNewContext(codecSource + '\n({ decodeUplink, encodeValveTask });');
      assert.equal(typeof codec.encodeValveTask, 'function');
      const { data } = codec.decodeUplink({ bytes: vector.bytes, fPort: 1 });
      const uplink = await run(node('6b28e0d879808dd9'), db, {
        payload: {
          deviceInfo: { devEui: EUI, deviceProfileId: env.CHIRPSTACK_PROFILE_UC512 },
          object: data,
          time: '2026-11-20T08:00:00.000Z',
          fCnt: 1,
        },
      }, { globals: { fs: { readFileSync: () => fs.readFileSync(path.join(nodeRedModules, 'edge-channels.json')) } } });
      assert.deepEqual(uplink.errors, []);
      const readings = db.prepare('SELECT bat_pct, valve_1_state, valve_2_state, valve_1_pulse, valve_2_pulse, pipe_pressure_kpa FROM device_data WHERE deveui = ?').get(EUI);
      assert.deepEqual(Object.values(readings), [92, 'close', 'open', 100, 200, 30]);
    } finally {
      db.close();
    }
  });

  test(`${profile}: basic card summaries and preference writes protect a stored Advanced view`, async () => {
    const db = seedScopedDb(EUI);
    try {
      db.prepare('UPDATE irrigation_zones SET gateway_device_eui = ? WHERE id = 1').run(GATEWAY);
      const scopes = [
        { scope: 'zone', base: '/api/history/zones/1', zoneId: 1, params: { zoneId: '1' }, gatewayEui: null },
        { scope: 'gateway', base: `/api/history/gateways/${GATEWAY}`, zoneId: null, params: { gatewayEui: GATEWAY }, gatewayEui: GATEWAY },
      ];

      for (const { scope, base, zoneId, params, gatewayEui } of scopes) {
        const summary = await http(db, request('GET', `${base}/cards`, params));
        assert.equal(summary.statusCode, 200);
        assert.ok(summary.payload.cards.length);
        for (const card of summary.payload.cards) {
          assert.ok(card.views.includes(card.defaultView), card.cardId);
          assert.ok(!card.views.includes('advanced'), card.cardId);
        }
        const [card] = summary.payload.cards;
        const cardParams = { ...params, cardId: card.cardId };
        const cardPath = `${base}/cards/${card.cardId}`;

        // A new mixed write applies the pin while ignoring the deferred view.
        const newPin = await http(db, request('PUT', `${cardPath}/preferences`, cardParams, {},
          { pinned: true, last_view_mode: 'advanced' }));
        assert.equal(newPin.statusCode, 200);
        assert.equal(newPin.payload.pinned, true);
        assert.equal(newPin.payload.lastViewMode, null);

        const getPreference = db.prepare(`
          SELECT pinned, open_count, last_view_mode FROM history_card_preferences
          WHERE user_id = 2 AND scope_type = ? AND card_id = ?
        `);
        assert.equal(getPreference.get(scope, card.cardId).last_view_mode, null);
        db.prepare(`
          UPDATE history_card_preferences SET last_view_mode = 'advanced'
          WHERE user_id = 2 AND scope_type = ? AND zone_id IS ? AND gateway_eui IS ? AND card_id = ?
        `).run(scope, zoneId, gatewayEui, card.cardId);

        const pin = await http(db, request('PUT', `${cardPath}/preferences`, cardParams, {},
          { pinned: false, lastViewMode: ' advanced ' }));
        assert.equal(pin.statusCode, 200);
        assert.equal(pin.payload.pinned, false);
        assert.equal(pin.payload.lastViewMode, null);
        const opened = await http(db, request('POST', `${cardPath}/opened`, cardParams, {},
          { last_view_mode: card.defaultView }));
        assert.equal(opened.statusCode, 200);
        assert.equal(opened.payload.openCount, 1);
        assert.ok(opened.payload.lastOpenedAt);
        assert.equal(opened.payload.lastViewMode, null);
        assert.deepEqual({ ...getPreference.get(scope, card.cardId) },
          { pinned: 0, open_count: 1, last_view_mode: 'advanced' });

        const updatedSummary = await http(db, request('GET', `${base}/cards`, params));
        const updatedCard = updatedSummary.payload.cards.find((item) => item.cardId === card.cardId);
        assert.equal(updatedCard.ordering.pinned, false);
        assert.ok(!updatedCard.views.includes('advanced'));
      }
    } finally {
      db.close();
    }
  });

  test(`${profile}: shipped GX4 cut refuses deferred HTTP requests and keeps the ordinary paths`, async () => {
    assert.equal(flows.find((entry) => entry.id === editFunction.id).type, 'function');
    for (const entry of flows.filter((candidate) => candidate.type === 'http in')) {
      assert.doesNotMatch(entry.url, unavailable);
    }
    const db = seedScopedDb(EUI);
    try {
      db.exec(`
        INSERT INTO history_workspaces (id, user_id, zone_id, name, workspace_json)
        VALUES (1, 2, 1, 'Existing workspace', '{"layout":"stacked"}');
        INSERT INTO analysis_views (id, user_id, name, view_json)
        VALUES (1, 2, 'Existing view', '{"mode":"correlation"}');
        INSERT INTO irrigation_events (user_id, irrigation_zone_id, action, duration_minutes, created_at)
        VALUES (2, 1, 'OPEN_FOR_DURATION', 2, '2026-11-19T08:00:00.000Z');
      `);
      const soilEui = 'A840410000000002';
      db.prepare(`
        INSERT INTO devices (deveui, name, type_id, user_id, irrigation_zone_id, created_at, updated_at)
        VALUES (?, 'Soil fixture', 'KIWI_SENSOR', 2, 1, '2026-11-19', '2026-11-19')
      `).run(soilEui);
      const soilSourceKey = 'soil-src-' + createHash('sha256').update(soilEui).digest('hex').slice(0, 12);
      db.prepare(`
        INSERT INTO history_channel_rollups (
          zone_id, card_type, logical_source_key, channel_id, bucket_level, bucket_start, bucket_end,
          min_value, max_value, mean_value, median_value, latest_value, coverage_pct, coverage_confidence, sample_count, unit
        ) VALUES (1, 'soil', ?, 'swt_1', 'daily', '2026-11-19T00:00:00.000Z', '2026-11-20T00:00:00.000Z',
          32, 32, 32, 32, 32, 100, 'configured', 1, 'kPa')
      `).run(soilSourceKey);
      for (const route of removeRoutes) {
        const url = route.url.replaceAll(/:[a-zA-Z]+/g, '1');
        const result = await http(db, request(route.method.toUpperCase(), url, {}, {}, {
          name: 'Existing view', workspace: { layout: 'stacked' }, viewJson: { mode: 'correlation' },
        }));
        assert.equal(result.statusCode, 404, `${route.method} ${url}`);
      }
      assert.equal(db.prepare('SELECT workspace_json FROM history_workspaces WHERE id = 1').get().workspace_json, '{"layout":"stacked"}');
      assert.equal(db.prepare('SELECT view_json FROM analysis_views WHERE id = 1').get().view_json, '{"mode":"correlation"}');
      const card = { zoneId: '1', cardId: 'z-1:soil:root-zone' };
      const url = `/api/history/zones/1/cards/${card.cardId}/data`;
      const denied = await http(db, request('GET', url, card, { view: ' advanced ' }));
      assert.equal(denied.statusCode, 404);
      assert.equal(denied.payload.error, 'Not found');
      const gatewayCard = { gatewayEui: GATEWAY, cardId: 'gateway-hub' };
      const gateway = `/api/history/gateways/${GATEWAY}/cards/${gatewayCard.cardId}/data`;
      const gatewayDenied = await http(db, request('GET', gateway, gatewayCard, { view: 'advanced' }));
      assert.equal(gatewayDenied.statusCode, 404);
      assert.equal(gatewayDenied.payload.error, 'Not found');

      const cards = await http(db, request('GET', '/api/history/zones/1/cards', { zoneId: '1' }));
      assert.equal(cards.statusCode, 200);
      assert.ok(cards.payload.cards.length);
      const range = { range: 'custom', from: '2026-11-19T00:00:00Z', to: '2026-11-20T00:00:00Z' };
      const irrigation = cards.payload.cards.find((entry) => entry.cardType === 'irrigation');
      const events = await http(db, request('GET', `/api/history/zones/1/cards/${irrigation.cardId}/data`,
        { zoneId: '1', cardId: irrigation.cardId }, { ...range, view: 'event-timeline' }));
      assert.equal(events.statusCode, 200);
      assert.deepEqual(events.payload.events.map((entry) => [entry.label, entry.metadata.durationMinutes]), [['OPEN_FOR_DURATION', 2]]);
      const soil = cards.payload.cards.find((entry) => entry.cardType === 'soil');
      const rollups = await http(db, request('GET', `/api/history/zones/1/cards/${soil.cardId}/data`,
        { zoneId: '1', cardId: soil.cardId }, { ...range, view: 'line-chart', aggregation: 'daily' }));
      assert.equal(rollups.statusCode, 200);
      assert.equal(rollups.payload.series.find((entry) => entry.channelKey === 'swt_1').points[0].mean, 32);

      const catalog = await http(db, request('GET', '/api/analysis/channels'));
      assert.equal(catalog.statusCode, 200);
      assert.ok(Array.isArray(catalog.payload.channels));
      const series = await http(db, request('POST', '/api/analysis/series', {}, {}, {
        selectors: [{ seriesId: catalog.payload.channels.find((entry) => entry.availability === 'available').seriesId }],
        range: { mode: 'relative', label: '24h', from: '2026-11-19T00:00:00Z', to: '2026-11-20T00:00:00Z' }, aggregation: 'auto',
      }));
      assert.equal(series.statusCode, 200, JSON.stringify(series.payload));
      assert.equal(series.payload.series.length, 1);
      for (const exportUrl of ['/api/history/zones/1/export.csv', '/api/history/export.csv']) {
        const exported = await http(db, request('GET', exportUrl, { zoneId: '1' }, {
          from: '2026-11-20', to: '2026-11-20', scope: 'allZones',
        }));
        assert.equal(exported.statusCode, 200, JSON.stringify(exported.payload));
        assert.match(exported.payload, /timestamp,site,zone/);
      }
    } finally {
      db.close();
    }
  });
}

test('the two shipped flows remain byte-identical', () => {
  assert.equal(shippedProfiles[0], shippedProfiles[1]);
});
