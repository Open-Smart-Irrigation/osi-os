#!/usr/bin/env node
// WS1 verification: STREGA actuation expectations, calibration, dispatch rejection,
// reconciliation monitor, and explicit cancel path.
// DD17 (refactor-program item 3.0): generic actuator duration-bound CI gate.
// Registry-shape assertions are the ENTRY gate only; per-device-path assertions
// (like the existing STREGA checks) are mandatory in the device's spec (e.g. 3.1).
// Profile-parity (verify-profile-parity.js in codecs.yml) guarantees bcm2709
// flows.json is byte-identical to bcm2712, so we only parse bcm2712 here.
// bcm2708 is a legacy/non-shipping profile with a divergent flows.json (no
// command-type registry) and is outside this gate's scope.
const fs = require('fs');
const path = require('path');
const vm = require('vm');
const { execFileSync } = require('child_process');

const REPO = path.resolve(__dirname, '..');
const SEED_DB_PATHS = [
    path.join(REPO, 'conf/base_raspberrypi_bcm27xx_bcm2709/files/usr/share/db/farming.db'),
    path.join(REPO, 'conf/base_raspberrypi_bcm27xx_bcm2712/files/usr/share/db/farming.db'),
    path.join(REPO, 'conf/full_raspberrypi_bcm27xx_bcm2708/files/usr/share/db/farming.db'),
    path.join(REPO, 'conf/full_raspberrypi_bcm27xx_bcm2709/files/usr/share/db/farming.db'),
    path.join(REPO, 'conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/db/farming.db'),
    path.join(REPO, 'database/farming.db'),
    path.join(REPO, 'web/react-gui/farming.db'),
];
const FLOWS = path.join(REPO, 'conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/flows.json');
// final fix wave (C2, "one ValveTile everywhere") deleted StregaValveCard.tsx and
// ValveCancelButton.tsx; a follow-on operator ruling then restored them as the devices-tab
// card (zone card + unassigned grid) while the tile stays the Valve control panel's control
// surface. Both surfaces are DD17-relevant, so both are asserted below.
const VALVE_OPEN_DIALOG = path.join(REPO, 'web/react-gui/src/components/farming/valves/ValveOpenDialog.tsx');
const VALVE_CONTROL_PANEL = path.join(REPO, 'web/react-gui/src/components/farming/valves/ValveControlPanel.tsx');
const VALVE_TILE = path.join(REPO, 'web/react-gui/src/components/farming/valves/ValveTile.tsx');
const VALVE_SETTINGS_DIALOG = path.join(REPO, 'web/react-gui/src/components/farming/valves/ValveSettingsDialog.tsx');
const STREGA_CARD = path.join(REPO, 'web/react-gui/src/components/farming/StregaValveCard.tsx');
const VALVE_CANCEL_BUTTON = path.join(REPO, 'web/react-gui/src/components/farming/ValveCancelButton.tsx');
const FARMING_TYPES = path.join(REPO, 'web/react-gui/src/types/farming.ts');
const CHIRPSTACK_HELPER = path.join(REPO, 'conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-chirpstack-helper/index.js');
const CANCEL_JS = path.join(REPO, 'conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-valve-control/cancel.js');
const VALVE_CONTROL_ROOT = path.join(REPO, 'conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-valve-control');
const STREGA_AUTHORIZE_JS = path.join(VALVE_CONTROL_ROOT, 'live-authorize.js');
const STREGA_TRANSPORT_JS = path.join(VALVE_CONTROL_ROOT, 'live-transport.js');
const STREGA_DISPATCH_JS = path.join(VALVE_CONTROL_ROOT, 'dispatch.js');
const STREGA_CLOUD_COMMANDS_JS = path.join(VALVE_CONTROL_ROOT, 'cloud-commands.js');

function readFlows() {
    return JSON.parse(fs.readFileSync(FLOWS, 'utf8'));
}

function findFunctionNode(flows, name) {
    return flows.find(n => n.type === 'function' && n.name === name);
}

function assertFunctionNode(name) {
    const node = findFunctionNode(readFlows(), name);
    if (!node) throw new Error(`Missing function node "${name}"`);
    return require('./lib/valve-ingress-x2-source').resolvedNode(node);
}

function assertNodeLib(node, varName, moduleName) {
    const libs = Array.isArray(node.libs) ? node.libs : [];
    const found = libs.some(lib => lib.var === varName && lib.module === moduleName);
    if (!found) throw new Error(`"${node.name}" must declare ${varName} from ${moduleName}`);
}

function assertAsyncOsiDb(node) {
    assertNodeLib(node, 'osiDb', 'osi-db-helper');
    if (!node.func.includes('new osiDb.Database')) {
        throw new Error(`"${node.name}" must use the async osi-db-helper Database`);
    }
    if (node.func.includes("flow.get('db')") || node.func.includes('flow.get("db")') || node.func.includes('.prepare(')) {
        throw new Error(`"${node.name}" must not use a synchronous flow DB/.prepare API`);
    }
}

function assertTable(dbPath, name, requiredColumns) {
    const output = execFileSync('sqlite3', [dbPath, `pragma table_info(${name});`], { encoding: 'utf8' });
    const cols = output.trim().split('\n').filter(l => l).map(l => l.split('|')[1]);
    if (cols.length === 0) throw new Error(`Missing required table: ${name}`);
    for (const col of requiredColumns) {
        if (!cols.includes(col)) throw new Error(`Table ${name} missing column: ${col}`);
    }
    console.log(`  ok ${name} has required columns`);
}

function checkSchema() {
    for (const dbPath of SEED_DB_PATHS) {
        const relative = path.relative(REPO, dbPath);
        assertTable(dbPath, 'valve_actuation_expectations', [
            'expectation_id', 'device_eui', 'zone_id', 'command_id', 'effect_key',
            'commanded_at', 'commanded_duration_seconds', 'expected_close_at',
            'flow_rate_lpm', 'flow_rate_source', 'estimated_gross_liters', 'volume_source',
            'observed_open_at', 'observed_close_at', 'reconciliation_state',
            'cancel_reason', 'created_at',
        ]);
        assertTable(dbPath, 'zone_irrigation_calibration', [
            'zone_id', 'valve_device_eui', 'measured_flow_rate_lpm',
            'measurement_method', 'measured_at', 'created_at', 'updated_at',
        ]);
        console.log(`  ok ${relative} has STREGA safety tables`);
    }
}

function assertIndefiniteOpenRejection() {
    const node = assertFunctionNode('Reject Indefinite Open');
    if (!node.func.includes('requires_duration')) {
        throw new Error('"Reject Indefinite Open" must check requires_duration from the command-type registry');
    }
    if (!node.func.includes("command_type === 'OPEN'")) {
        throw new Error('"Reject Indefinite Open" must explicitly reject command_type === "OPEN"');
    }
    if (node.func.indexOf("command_type === 'OPEN'") > node.func.indexOf('const entry = types')) {
        throw new Error('"Reject Indefinite Open" must reject OPEN before registry lookup so the explicit safety log is reachable');
    }
    // #427: a VALVE_COMMAND reaches the STREGA builder with its action verbatim, so the gate
    // admits only the timed open, and every refusal is answered on a second output wired to
    // the durable ACK queue instead of being dropped.
    for (const required of ["cmd.command_type === 'VALVE_COMMAND'", "!== 'OPEN_FOR_DURATION'", "refuse('valve_action_not_allowed')", "result: 'REJECTED_PERMANENT'"]) {
        if (!node.func.includes(required)) {
            throw new Error(`"Reject Indefinite Open" must refuse VALVE_COMMAND actions other than OPEN_FOR_DURATION with a REJECTED_PERMANENT ACK (${required})`);
        }
    }
    if (node.outputs !== 2 || !Array.isArray(node.wires) || !(node.wires[1] || []).includes('command-ack-queue-rest')) {
        throw new Error('"Reject Indefinite Open" must answer refusals on a second output wired to command-ack-queue-rest');
    }
    // Fix round F1: a cloud SET_STREGA_TIMED_ACTION is sent as a timed open; its close is refused.
    if (!node.func.includes("timedAction && String(cmd.action || cmd.valveAction || '').trim().toUpperCase() !== 'OPEN'")) {
        throw new Error('"Reject Indefinite Open" must refuse a SET_STREGA_TIMED_ACTION that does not open');
    }
    console.log('  ok Indefinite-open rejection node present; VALVE_COMMAND admits only OPEN_FOR_DURATION; refusals are answered');
}

function assertStregaBuilderHasNoBareOpen() {
    const node = assertFunctionNode('Build STREGA downlink + emit log ctx');
    if (/case\s+'OPEN'\s*:/.test(node.func)) {
        throw new Error('"Build STREGA downlink" must not encode a bare OPEN (0x31 on fPort 1): a STREGA valve opens only for a duration');
    }
    console.log('  ok STREGA downlink builder has no bare OPEN');
}

function assertValveRestRejectsIndefiniteOpen() {
    const node = assertFunctionNode('Auth + Validate + Normalize');
    if (!node.func.includes('duration_seconds')) {
        throw new Error('"Auth + Validate + Normalize" must accept duration_seconds from the GUI/API request');
    }
    if (!node.func.includes("finalAction === 'OPEN'")) {
        throw new Error('"Auth + Validate + Normalize" must explicitly handle plain OPEN');
    }
    if (!node.func.includes('Indefinite OPEN')) {
        throw new Error('"Auth + Validate + Normalize" must reject plain OPEN when no duration is provided');
    }
    if (!node.func.includes("finalAction = 'OPEN_FOR_DURATION'")) {
        throw new Error('"Auth + Validate + Normalize" must normalize timed OPEN requests to OPEN_FOR_DURATION');
    }
    console.log('  ok REST valve endpoint rejects indefinite OPEN and accepts duration_seconds');
}

function assertRouteHandlesSafeValveCommands() {
    const node = assertFunctionNode('Route Command');
    for (const required of ["cmd.command_type", "commandType === 'OPEN_FOR_DURATION'", "commandType === 'CLOSE'", '_stregaExpectationCommand']) {
        if (!node.func.includes(required)) {
            throw new Error(`"Route Command" must preserve and route registry valve commands (${required})`);
        }
    }
    const valveBranch = node.func.slice(node.func.indexOf("if (commandType === 'VALVE_COMMAND')"), node.func.indexOf("if (commandType === 'SET_LSN50_MODE')"));
    if (!valveBranch.includes("action: 'OPEN_FOR_DURATION'") || valveBranch.includes('action: cmd.action')) {
        throw new Error('"Route Command" must send a VALVE_COMMAND only as OPEN_FOR_DURATION, never with the cloud action verbatim');
    }
    // A partial opening or flushing ([0x31, pct]) on fPort 2 would be an open: the ports are pinned.
    for (const [type, next, port] of [['SET_STREGA_PARTIAL_OPENING', 'SET_STREGA_FLUSHING', 27], ['SET_STREGA_FLUSHING', 'SET_SDI12_IDENTIFY', 28]]) {
        const branch = node.func.slice(node.func.indexOf(`if (commandType === '${type}')`), node.func.indexOf(`if (commandType === '${next}')`));
        if (!branch.includes(`fPort: ${port},`) || branch.includes('cmd.fPort')) {
            throw new Error(`"Route Command" must send ${type} on fPort ${port} whatever the command names`);
        }
    }
    const timedBranch = node.func.slice(node.func.indexOf("if (commandType === 'SET_STREGA_TIMED_ACTION')"), node.func.indexOf("if (commandType === 'SET_STREGA_MAGNET_MODE')"));
    if (!timedBranch.includes("action: 'OPEN_FOR_DURATION'") || timedBranch.includes("action: 'TIMED_ACTION'")) {
        throw new Error('"Route Command" must send a cloud SET_STREGA_TIMED_ACTION as OPEN_FOR_DURATION');
    }
    console.log('  ok Route Command handles duration-bound valve registry commands');
}

function assertWriteExpectation() {
    const node = assertFunctionNode('Write STREGA Expectation');
    assertNodeLib(node, 'osiDb', 'osi-db-helper');
    assertNodeLib(node, 'osiLib', 'osi-lib');
    const wrapper = node.func || '';
    if (!/osiLib\.require\('osi-valve-control'\)/.test(wrapper) ||
        !/live\.value\.liveWriteExpectation\(\{msg,node,env,flow,osiDb,crypto,osiLib\}\)/.test(wrapper)) {
        throw new Error('"Write STREGA Expectation" must delegate authorization to the shipped osi-valve-control liveWriteExpectation module');
    }

    // The Node-RED node is an adapter. Authorization and calibration live in
    // live-authorize.js, while the sole expectation owner and DB transaction
    // live in dispatch.js behind live-transport.js. Check each seam directly
    // so an old inline SQL assertion cannot pass after the owner moved.
    const authorize = fs.readFileSync(STREGA_AUTHORIZE_JS, 'utf8');
    const transport = fs.readFileSync(STREGA_TRANSPORT_JS, 'utf8');
    const dispatch = fs.readFileSync(STREGA_DISPATCH_JS, 'utf8');
    for (const required of [
        'new osiDb.Database', 'isTimedOpen', 'estimated_gross_liters', 'volume_source',
        'effect_key', 'measured_flow_meter', 'estimated_duration_flow_rate',
        'msg._stregaDispatchCommand',
    ]) {
        if (!authorize.includes(required)) throw new Error(`live-authorize.js missing STREGA authorization contract ${required}`);
    }
    for (const required of [
        "VC.executeValveAttempt({", "db: db", 'msg._stregaDispatchCommand',
        "new dbLoad.value.Database('/data/db/farming.db')",
    ]) {
        if (!transport.includes(required)) throw new Error(`live-transport.js missing downstream owner handoff ${required}`);
    }
    for (const required of [
        'function executeValveAttempt', 'withValveWriter', 'INSERT INTO valve_actuation_expectations',
        'commanded_duration_seconds', 'expected_close_at', 'estimated_gross_liters',
        'volume_source', 'effect_key', 'flow_rate_source', 'reconciliation_state',
    ]) {
        if (!dispatch.includes(required)) throw new Error(`dispatch.js missing expectation owner contract ${required}`);
    }
    console.log('  ok Write-expectation adapter delegates authorization to the live module and the actual DB/owner path persists the required fields');
}

function assertReconciliationMonitor() {
    const flows = readFlows();
    const inject = flows.find(n =>
        n.type === 'inject' && n.name === 'STREGA Reconciliation Tick'
    );
    if (!inject) throw new Error('Missing inject node "STREGA Reconciliation Tick"');
    if (String(inject.repeat) !== '60') {
        throw new Error(`STREGA Reconciliation Tick must repeat every 60 seconds (got: ${inject.repeat})`);
    }
    const monitor = flows.find(n =>
        n.type === 'function' && n.name === 'STREGA Reconciliation Monitor'
    );
    if (!monitor) throw new Error('Missing function node "STREGA Reconciliation Monitor"');
    assertAsyncOsiDb(monitor);
    if (!/runReconciliationTick/.test(monitor.func || '') || !/osiLib\.require\('osi-valve-control'\)/.test(monitor.func || '')) {
        throw new Error('Reconciliation monitor must delegate state transitions to osi-valve-control.runReconciliationTick');
    }
    const workerSource = fs.readFileSync(path.join(VALVE_CONTROL_ROOT, 'workers.js'), 'utf8');
    for (const state of ['OBSERVED_RUNNING', 'OBSERVED_COMPLETE', 'STALE_NO_OBSERVATION']) {
        if (!workerSource.includes(state)) {
            throw new Error(`osi-valve-control/workers.js missing state transition: ${state}`);
        }
    }
    if (monitor.func.match(/issue.*CLOSE/i) || monitor.func.match(/send.*close.*downlink/i)) {
        throw new Error('Reconciliation monitor must NOT issue a CLOSE downlink on timer elapse');
    }
    console.log('  ok STREGA reconciliation monitor present with required state transitions');
}

function assertCancelPath() {
    const flows = readFlows();
    const httpIn = flows.find(n =>
        n.type === 'http in' && n.url === '/api/valve/:deveui/cancel'
    );
    if (!httpIn) throw new Error('Missing HTTP IN node for /api/valve/:deveui/cancel');
    const fn = flows.find(n =>
        n.type === 'function' && n.name === 'Cancel STREGA Actuation'
    );
    if (!fn) throw new Error('Missing function node "Cancel STREGA Actuation"');
    const implementation = require('./lib/valve-ingress-x2-source').resolvedNode(fn);
    fn.func = implementation.func;
    assertAsyncOsiDb(fn);
    assertNodeLib(fn, 'crypto', 'crypto');
    assertNodeLib(fn, 'chirpstack', 'osi-chirpstack-helper');
    for (const required of ['verifyBearer', 'user_id', 'Valve is claimed by another user']) {
        if (!fn.func.includes(required)) {
            throw new Error(`Cancel function must perform authenticated ownership checks (${required})`);
        }
    }
    if (!fn.func.includes('flushDeviceQueue(deveui)')) {
        throw new Error('Cancel function must flush the ChirpStack device queue');
    }
    // cloud full-parity Task 1.4: the queue-flush + mark-CANCELLED transaction moved
    // out of this HTTP route and into cancel.js's cancelActuation(), shared with the new
    // CANCEL_VALVE_ACTUATION cloud command applier (one code path, two entry points). The
    // node now delegates instead of inlining the SQL, so verify the delegation call here
    // and check the actual safety invariants (CANCELLED state, cancel_reason, no bare
    // CLOSE) against cancel.js directly rather than against this node's source text.
    // #428: a cancel names its actuation and keeps every other queued downlink, so both
    // entry points hand cancel.js the queue reader and writer next to the flush.
    // Night run (W8 B-1): the reply mapping moved into cancel.js cancelHttpResponse(), which carries
    // dropped_opens and the flush collateral; the node pins the delegation, cancel.js pins the field.
    for (const required of ['expectationId: body.expectation_id', 'getDeviceQueue(deveui)', 'enqueueDownlink(item)', 'VC.cancelHttpResponse(result, deveui)']) {
        if (!fn.func.includes(required)) {
            throw new Error(`Cancel function must pass the named actuation and the queue reader/writer to cancel.js (${required})`);
        }
    }
    const bridge = assertFunctionNode('Valve Cloud Command Bridge');
    for (const required of [
        "osiLib.require('osi-valve-control')",
        'live.value.liveCloudCommand({msg,node,env,chirpstack,osiLib})',
    ]) {
        if (!bridge.func.includes(required)) {
            throw new Error(`Valve Cloud Command Bridge must delegate to the live valve module (${required})`);
        }
    }
    const wrappers = fs.readFileSync(STREGA_TRANSPORT_JS, 'utf8');
    for (const required of ['queueClient = client', 'queueClient: queueClient', "'REJECTED_PERMANENT'", 'out.detail', 'VC.applyCloudCommand']) {
        if (!wrappers.includes(required)) {
            throw new Error(`live-transport.js must pass the queue client and answer permanent refusals (${required})`);
        }
    }
    const cloudCommands = fs.readFileSync(STREGA_CLOUD_COMMANDS_JS, 'utf8');
    for (const required of [
        'readQueue: q &&',
        'enqueue: q &&',
        'permanent: !!result.permanent',
        'dropped_opens=',
    ]) {
        if (!cloudCommands.includes(required)) {
            throw new Error(`cloud-commands.js must preserve cancel queue ownership and permanent refusal details (${required})`);
        }
    }
    if (!fn.func.includes('VC.cancelActuation(')) {
        throw new Error('Cancel function must delegate to cancel.js cancelActuation() (shared with the CANCEL_VALVE_ACTUATION cloud command applier)');
    }
    const cancelJsSrc = fs.readFileSync(CANCEL_JS, 'utf8');
    if (!cancelJsSrc.includes("'CANCELLED'") && !cancelJsSrc.includes('"CANCELLED"')) {
        throw new Error('cancel.js must set reconciliation_state = CANCELLED');
    }
    // Fix rounds: another actuation's open is never queued again (it may already have been
    // sent), and the cancel reports it.
    for (const required of ["'ambiguous_actuation'", "'actuation_not_active'", 'targetQueueIndex', 'WHERE expectation_id = ? AND reconciliation_state IN', '!item.isPending && !isOpenItem(item) && !isUnboundedMoveItem(item)', 'droppedOpens: queue.dropped', 'dropped_opens: r.droppedOpens']) {
        if (!cancelJsSrc.includes(required)) {
            throw new Error(`cancel.js must cancel only the named (or the single active) actuation (${required})`);
        }
    }
    if (/ORDER BY commanded_at DESC LIMIT 1/.test(cancelJsSrc)) {
        throw new Error('cancel.js must not pick the newest active actuation');
    }
    if (!cancelJsSrc.includes('cancel_reason')) {
        throw new Error('cancel.js must record cancel_reason');
    }
    if (cancelJsSrc.includes("action: 'CLOSE'") || cancelJsSrc.includes('return [closeMsg, responseMsg]')) {
        throw new Error('cancel.js must not emit a CLOSE command');
    }
    if (!fn.func.includes('return msg')) {
        throw new Error('Cancel errors must route to the HTTP response output');
    }
    if (fn.func.includes("action: 'CLOSE'") || fn.func.includes('return [closeMsg, responseMsg]')) {
        throw new Error('Cancel success must not emit a CLOSE command');
    }
    console.log('  ok Explicit cancel path flushes queue without a CLOSE downlink');
}

function assertQueueFlushUsesGrpc() {
    const helper = fs.readFileSync(CHIRPSTACK_HELPER, 'utf8');
    for (const required of [
        'new devicePb.FlushDeviceQueueRequest()',
        "grpcInvoke(this.deviceClient, 'flushQueue'",
        "method: 'DeviceService.FlushQueue'",
    ]) {
        if (!helper.includes(required)) {
            throw new Error(`ChirpStack helper must flush the queue through DeviceService.FlushQueue (${required})`);
        }
    }
    for (const forbidden of [
        '`/api/devices/${encodeURIComponent(normalizedDevEui)}/queue`',
        "requestJson('DELETE'",
        'ChirpStack queue flush failed with HTTP',
    ]) {
        if (helper.includes(forbidden)) {
            throw new Error(`ChirpStack helper must not use REST for queue flush (${forbidden})`);
        }
    }
    for (const required of ['new devicePb.GetDeviceQueueItemsRequest()', "grpcInvoke(this.deviceClient, 'getQueue'"]) {
        if (!helper.includes(required)) {
            throw new Error(`ChirpStack helper must read the queue through DeviceService.GetQueue (${required})`);
        }
    }
    console.log('  ok ChirpStack queue flush uses DeviceService.FlushQueue gRPC; queue read uses GetQueue');
}

function assertFrontendValveControls() {
    const openDialog = fs.readFileSync(VALVE_OPEN_DIALOG, 'utf8');
    const controlPanel = fs.readFileSync(VALVE_CONTROL_PANEL, 'utf8');
    const valveTile = fs.readFileSync(VALVE_TILE, 'utf8');
    const settingsDialog = fs.readFileSync(VALVE_SETTINGS_DIALOG, 'utf8');
    const stregaCard = fs.readFileSync(STREGA_CARD, 'utf8');
    const cancelButton = fs.readFileSync(VALVE_CANCEL_BUTTON, 'utf8');
    const farmingTypes = fs.readFileSync(FARMING_TYPES, 'utf8');
    if (!farmingTypes.includes("'OPEN_FOR_DURATION'")) {
        throw new Error('ValveActionRequest must allow OPEN_FOR_DURATION');
    }

    // Duration bound: the shared Open dialog the top-level panel renders through --
    // ValveOpenDialog.tsx -- must reject an out-of-range/non-integer minute count before a
    // caller can ever dispatch OPEN_FOR_DURATION.
    for (const required of ['const MIN_MINUTES = 1', 'const MAX_MINUTES = 255', 'Number.isInteger(minutes)', 'minutes >= MIN_MINUTES', 'minutes <= MAX_MINUTES']) {
        if (!openDialog.includes(required)) {
            throw new Error(`ValveOpenDialog must validate the timed-open duration is bounded (${required})`);
        }
    }

    // The top-level panel must send OPEN_FOR_DURATION with an explicit duration, never a
    // bare/indefinite OPEN.
    for (const required of ["action: 'OPEN_FOR_DURATION'", 'duration_seconds']) {
        if (!controlPanel.includes(required)) {
            throw new Error(`ValveControlPanel must dispatch timed opens as OPEN_FOR_DURATION with a duration (${required})`);
        }
    }

    // The devices-tab card (operator ruling: zone card + unassigned grid, alongside the
    // tile) dispatches opens through its own duration input rather than ValveOpenDialog, so
    // it needs its own bound check.
    for (const required of ['Number.isInteger(durationMinutes)', 'durationMinutes < 1', 'durationMinutes > 255', "action: 'OPEN_FOR_DURATION'"]) {
        if (!stregaCard.includes(required)) {
            throw new Error(`StregaValveCard must validate and send timed open controls (${required})`);
        }
    }
    if (stregaCard.includes("action === 'OPEN' ? 'OPEN_FOR_DURATION' : 'CLOSE'")) {
        throw new Error('StregaValveCard must not send CLOSE from the main valve controls');
    }
    if (!stregaCard.includes('const canCancelOpen = hasQueuedOpen(device, irrigationActuations);') || !stregaCard.includes('{canCancelOpen && (')) {
        throw new Error('StregaValveCard must gate cancel rendering on an open that still waits for the valve');
    }

    // C-1 (final fix wave review): the devices-tab card's own farm-level device
    // removal must be gated on removeContext -- the zone-card placement (removeContext=
    // "zone") must only ever detach from the zone (its caller's onRemove does that), never
    // also unclaim the device from the whole farm.
    // R19 finding 1: the farm removal now keeps the DELETE answer (valve_cleanup), so the call
    // may be assigned; the gate on removeContext === 'farm' is what this pins.
    if (!/if\s*\(\s*removeContext\s*===\s*'farm'\s*\)\s*\{\s*\n\s*(?:const\s+\w+\s*=\s*)?await devicesAPI\.remove/.test(stregaCard)) {
        throw new Error("StregaValveCard must gate devicesAPI.remove on removeContext === 'farm' -- the zone-card placement must not unclaim the device from the farm");
    }

    // No bare CLOSE from any of the daily-use surfaces. The only sanctioned bare CLOSE is the
    // settings-dialog manual override (stuck-open recovery, two-step confirm) -- assert it
    // stays confined there, not merely that the daily surfaces lack it, so a future CLOSE added
    // to any of these files fails loudly instead of silently widening the safety surface.
    const mainControlSurfaces = [['ValveOpenDialog', openDialog], ['ValveControlPanel', controlPanel], ['ValveTile', valveTile], ['StregaValveCard', stregaCard]];
    for (const [name, src] of mainControlSurfaces) {
        if (src.includes("action: 'CLOSE'")) {
            throw new Error(`${name} must not send a bare CLOSE from the main valve controls`);
        }
    }
    if (!settingsDialog.includes("action: 'CLOSE'")) {
        throw new Error('ValveSettingsDialog must retain the manual-override CLOSE path (stuck-open recovery)');
    }

    // Cancel must be gated on an actual active/unconfirmed actuation, not offered unconditionally.
    // The tile's state comes from deriveValveGlyphState, which says 'pending' only for such a run.
    if (!valveTile.includes("const isPendingCommand = glyph.state === 'pending';") || !valveTile.includes('deriveValveGlyphState(valve, nowMs, runs)')) {
        throw new Error('ValveTile must gate the Cancel action on an open that still waits for the valve');
    }
    if (!valveTile.includes('isPendingCommand') || !/primaryAction\s*=\s*isPendingCommand/.test(valveTile)) {
        throw new Error('ValveTile must swap the primary action to Cancel only while a command is pending, never unconditionally');
    }
    if (!valveTile.includes('cancelQueuedOpen')) {
        throw new Error('ValveTile must label the pending-cancel action as cancelling a queued open, not the generic Cancel/dismiss label');
    }

    // Cancel result reporting: the top-level panel must surface both outcomes -- a
    // successful cancel updates the shared valve state, a failed one sets a visible error --
    // never a silent fire-and-forget.
    // W29: the catch may bind the error (a refused Resume gets its own message via actionErrorKey).
    if (!/catch\s*\{[^}]*setActionError/.test(controlPanel) && !/catch\s*\(\s*\w*\s*\)\s*\{[^}]*setActionError/.test(controlPanel)) {
        throw new Error('ValveControlPanel must set a visible error on a failed cancel/action (setActionError in its catch)');
    }
    if (!(controlPanel.includes('onUpdate()') || controlPanel.includes('refresh()'))) {
        throw new Error('ValveControlPanel must refresh valve state after a successful cancel/action');
    }

    // The devices-tab card's cancel button must report both outcomes too.
    for (const required of ['onUpdate?.()', 'onError?.(message)', 'catch (err: any)']) {
        if (!cancelButton.includes(required)) {
            throw new Error(`ValveCancelButton must report cancel success/failure (${required})`);
        }
    }
    if (!cancelButton.includes('cancelQueuedOpen')) {
        throw new Error('ValveCancelButton must label the action as cancelling a queued open');
    }

    console.log('  ok frontend valve controls are duration-bound and report cancel results');
}

// --- DD17 generic actuator duration-bound gate (3.0) ---

const DURATION_FREE_ACTUATOR_KEYS = ['CLOSE'];
const ACTUATOR_NAME_PATTERN = /OPEN|VALVE|CLOS|ACTUAT/i;
const ACTUATOR_PATTERN_FALSE_POSITIVES = [
    'SET_STREGA_PARTIAL_OPENING',
    // Valve *schedule* management (Valve control Phase B) - these mutate valve_schedules /
    // valve_settings rows and re-compile the on-valve plan; they never themselves open or
    // close a valve, so they are correctly actuator=false despite "VALVE" in the name.
    'UPSERT_VALVE_SCHEDULE',
    'DELETE_VALVE_SCHEDULE',
    'RESEND_VALVE_PLAN',
    'SET_VALVE_SCHEDULER_STATUS',
    // cloud full-parity Task 1.4: CANCEL_VALVE_ACTUATION matches on "VALVE"/"ACTUAT"
    // but never itself opens or closes a valve - it takes the named actuation's open out of
    // the ChirpStack downlink queue and marks that valve_actuation_expectations row CANCELLED
    // (cancel.js's cancelActuation, shared with the REST cancel route). Correctly actuator=false.
    'CANCEL_VALVE_ACTUATION',
    // cloud full-parity Task P2-E1: UPSERT_VALVE_SETTINGS matches on "VALVE" but only
    // ever writes valve_settings columns (strega_generation, flow_rate_lpm/source,
    // default_open_minutes) via store.upsertSettings() -- the same call the REST PUT
    // /settings route uses, which never sends a downlink. Correctly actuator=false.
    'UPSERT_VALVE_SETTINGS',
    // Conditional policy retry only clears and re-sends the current fixed schedule
    // revision after an incident. It does not create a timed OPEN_FOR_DURATION command;
    // assertConditionalRetryIsProtected below keeps this exemption tied to that seam.
    'RETRY_IRRIGATION_VALVE',
];

function extractRegistryObject(nodeFunc, constName) {
    const declaration = `const ${constName}`;
    const idx = nodeFunc.indexOf(declaration);
    if (idx === -1) throw new Error(`Missing ${declaration} in node`);
    const braceStart = nodeFunc.indexOf('{', idx);
    if (braceStart === -1) throw new Error(`Missing object literal for ${constName}`);
    let depth = 0;
    let end = -1;
    for (let i = braceStart; i < nodeFunc.length; i++) {
        if (nodeFunc[i] === '{') depth++;
        else if (nodeFunc[i] === '}') { depth--; if (depth === 0) { end = i; break; } }
    }
    if (end === -1) throw new Error(`Unmatched braces for ${constName}`);
    const literal = nodeFunc.slice(braceStart, end + 1);
    return vm.runInNewContext(`(${literal})`, Object.create(null));
}

function assertRegistryParity() {
    const flows = readFlows();
    const registryNode = findFunctionNode(flows, 'Command Type Registry');
    if (!registryNode) throw new Error('Missing function node "Command Type Registry"');

    const primary = extractRegistryObject(registryNode.func, 'COMMAND_TYPES');
    const primaryKeys = Object.keys(primary).sort();
    const primaryActuatorKeys = primaryKeys.filter(k => primary[k].actuator === true);

    const fallbackNodes = flows.filter(n =>
        n.type === 'function' && n.func && n.func.includes('COMMAND_TYPES_FALLBACK')
    );
    if (fallbackNodes.length === 0) {
        throw new Error('No function nodes contain COMMAND_TYPES_FALLBACK');
    }

    for (const node of fallbackNodes) {
        const fallback = extractRegistryObject(node.func, 'COMMAND_TYPES_FALLBACK');
        const fallbackKeys = Object.keys(fallback).sort();

        for (const key of primaryActuatorKeys) {
            if (!(key in fallback)) {
                throw new Error(`Fallback in "${node.name}" is missing actuator key "${key}" from primary registry`);
            }
        }

        for (const key of fallbackKeys) {
            if (key in primary) {
                const p = primary[key];
                const f = fallback[key];
                if (p.dispatch !== f.dispatch || p.actuator !== f.actuator || p.requires_duration !== f.requires_duration) {
                    throw new Error(`Registry entry "${key}" differs in "${node.name}" fallback vs primary: ` +
                        `primary=${JSON.stringify(p)} fallback=${JSON.stringify(f)}`);
                }
            }
        }
        console.log(`  ok "${node.name}" fallback consistent with primary (${fallbackKeys.length}/${primaryKeys.length} keys, all actuator keys present)`);
    }

    console.log(`  ok Command Type Registry checked against ${fallbackNodes.length} fallback(s) (${primaryKeys.length} primary entries)`);
    return primary;
}

function assertActuatorsDurationBound(registry) {
    for (const [key, entry] of Object.entries(registry)) {
        if (typeof entry.dispatch !== 'string' || !entry.dispatch.trim()) {
            throw new Error(`Registry entry "${key}" has invalid dispatch: ${JSON.stringify(entry.dispatch)}`);
        }
        if (typeof entry.actuator !== 'boolean') {
            throw new Error(`Registry entry "${key}" missing boolean actuator flag`);
        }
        if (typeof entry.requires_duration !== 'boolean') {
            throw new Error(`Registry entry "${key}" missing boolean requires_duration flag`);
        }

        if (entry.actuator && !entry.requires_duration) {
            if (!DURATION_FREE_ACTUATOR_KEYS.includes(key)) {
                throw new Error(
                    `Actuator command "${key}" (dispatch: ${entry.dispatch}) has requires_duration=false ` +
                    `but is not in the duration-free allowlist [${DURATION_FREE_ACTUATOR_KEYS}]. ` +
                    `Every actuator open path must be duration-bounded (DD17).`
                );
            }
        }

        if (!entry.actuator && !ACTUATOR_PATTERN_FALSE_POSITIVES.includes(key) &&
            (ACTUATOR_NAME_PATTERN.test(key) || ACTUATOR_NAME_PATTERN.test(entry.dispatch))) {
            throw new Error(
                `Registry entry "${key}" (dispatch: ${entry.dispatch}) matches actuator naming pattern ` +
                `but declares actuator=false. Mislabeling bypasses the duration-bound gate.`
            );
        }
    }
    console.log('  ok All actuator commands are duration-bounded or in the close allowlist');
}

function assertConditionalRetryIsProtected(registry) {
    const entry = registry.RETRY_IRRIGATION_VALVE;
    if (!entry || entry.dispatch !== 'conditional_policy_retry' || entry.actuator !== false || entry.requires_duration !== false) {
        throw new Error('RETRY_IRRIGATION_VALVE must remain a non-actuating conditional_policy_retry with no duration requirement');
    }
    const apiPath = path.join(REPO, 'conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-irrigation-policy/api.js');
    const source = fs.readFileSync(apiPath, 'utf8');
    const start = source.indexOf('async function retryValve');
    const end = source.indexOf('\nfunction encodeDecisionCursor', start);
    if (start === -1 || end === -1) throw new Error('retryValve API seam is missing');
    const retrySource = source.slice(start, end);
    for (const required of ['prepareClearRevisionTx', "reason: 'retry'", 'sendPreparedRevision']) {
        if (!retrySource.includes(required)) {
            throw new Error(`RETRY_IRRIGATION_VALVE must use the protected clear-retry seam (${required})`);
        }
    }
    if (retrySource.includes('OPEN_FOR_DURATION')) {
        throw new Error('RETRY_IRRIGATION_VALVE must not construct a timed OPEN_FOR_DURATION command');
    }
    console.log('  ok conditional policy retry is a protected schedule-clear retry, not a timed valve open');
}

function assertBareOpenNotInRegistry(registry) {
    if ('OPEN' in registry) {
        throw new Error('Bare "OPEN" must not appear in the command-type registry (use OPEN_FOR_DURATION)');
    }
    console.log('  ok Bare OPEN is not in the command-type registry');
}

function main() {
    checkSchema();
    assertIndefiniteOpenRejection();
    assertStregaBuilderHasNoBareOpen();
    assertValveRestRejectsIndefiniteOpen();
    assertRouteHandlesSafeValveCommands();
    assertWriteExpectation();
    assertReconciliationMonitor();
    assertCancelPath();
    assertQueueFlushUsesGrpc();
    assertFrontendValveControls();
    const registry = assertRegistryParity();
    assertConditionalRetryIsProtected(registry);
    assertActuatorsDurationBound(registry);
    assertBareOpenNotInRegistry(registry);
    console.log('verify-command-safety: OK');
}

try { main(); } catch (e) { console.error('FAIL:', e.message); process.exit(1); }
