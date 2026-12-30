'use strict';
const { adaptFlows } = require('./valve-ingress-x2-renderer');
function entryBridge(ingress, original) {
  // Only the independent ingress lookup is supplied here. Valve failures,
  // quarantine and scope resolution continue through the caller's loader.
  return { require(name) {
    if (name !== 'command-ingress') return original.require(name);
    return { ok:true, value:ingress };
  } };
}
const DIAGNOSTICS = /^X2 (?:fan (?:hwmon name|hwmon list|PWM detection|PWM period|PWM disable)|cancel close): /;
// SET_FAN deliberately stopped probing and writing sysfs inline: the fan work moved
// to osi-health-helper (0.9 fan fix). For the fan cases, and only for them, the
// comparison drops exactly the effects that move with it: sysfs access under
// /sys/class/{hwmon,thermal,pwm}, the health-helper module load, and the helper's
// own "X2 fan: " warnings. Everything else is still compared with the frozen
// baseline in order: ack payload, error text, status, env and secret reads, other
// module loads, DB calls, writes outside those sysfs trees, other warnings. The
// new sysfs sequences are pinned by scripts/test-fan-thermal-control.js.
const FAN_CASE = /\bfan-/;
const FAN_SYSFS = /^\/sys\/class\/(?:hwmon|thermal|pwm)(?:\/|$)/;
function fanEffectMoved(effect) {
  if (effect[0] === 'require') return effect[1] === 'health-helper';
  if (effect[0] === 'warn') return /^X2 fan: /.test(effect[1]);
  return ['readdir', 'read', 'access', 'write'].includes(effect[0]) && FAN_SYSFS.test(String(effect[1]));
}
function comparable(result, name) {
  const copy = JSON.parse(JSON.stringify(result));
  copy.effects = copy.effects.filter(effect => !(effect[0] === 'warn' && DIAGNOSTICS.test(effect[1])));
  if (name && FAN_CASE.test(name)) {
    copy.effects = copy.effects.filter(effect => !fanEffectMoved(effect));
    if (Array.isArray(copy.diagnostics)) copy.diagnostics = copy.diagnostics.filter(entry => !(entry.level === 30 && /^X2 fan: /.test(entry.msg)));
  }
  // The only approved response change is unavailable/quarantined valve control.
  function normalize(value) {
    if (!value || typeof value !== 'object') return;
    if (value.statusCode === 503 && /^valve control module unavailable: /.test(value.payload?.message || '')) value.statusCode = 500;
    for (const child of Object.values(value)) normalize(child);
  }
  normalize(copy);
  return copy;
}
// The builder behind the gateway's own valve buttons names its trigger; the
// frozen one left it out, and the farm page then showed the run as "Cloud".
const MANUAL_BUILDER = 'dde8e1ef265e96d7';
function namedTrigger(value) {
  if (!value || typeof value !== 'object') return value;
  if (Array.isArray(value)) return value.map(namedTrigger);
  const copy = Object.fromEntries(Object.entries(value).map(([key, child]) => [key, namedTrigger(child)]));
  if (copy._stregaExpectationCommand) copy._stregaExpectationCommand.trigger = 'manual';
  return copy;
}
// The same for tests that run the frozen builder itself.
function frozenFunc(node) {
  if (node.id !== MANUAL_BUILDER) return node.func;
  const func = node.func.replace(/duration_minutes: durationMinutes\n(\s+\}\n\};\nreturn \[ actuatorMsg)/, "duration_minutes: durationMinutes,\n    trigger: 'manual'\n$1");
  if (func === node.func) throw new Error('the frozen manual builder has another end');
  return func;
}
// Keep the frozen observations intact. Besides the trigger above, only a
// previously successful local timed close changes: it moves to the HTTP error
// wire. Compare every other effect.
function expectedIngress(before, tc) {
  if (tc.id === MANUAL_BUILDER) return namedTrigger(before);
  const original = before.events
    ? before.events.find(event => event[0] === 'output' && event[1] === 0)?.[3]
    : before.value?.[0];
  if (!original) return before;
  const manual = tc.id === '83bb4a452dd9ae37' && original.osi?.request?.action === 'CLOSE_FOR_DURATION';
  const timed = tc.id === 'put-strega-timed-auth-fn' && original._strega_timed_action === 'CLOSE';
  if (!manual && !timed) return before;
  function refused(original) {
    const msg = { ...original, statusCode: 400, payload: {
      code: 'timed_close_not_allowed', message: 'A timed close can reopen the valve. Use plain CLOSE instead.'
    } };
    if (manual) {
      delete msg.osi;
      delete msg.topic;
    }
    return msg;
  }
  if (before.events) {
    return { ...before, events: before.events.map(event =>
      event[0] === 'output' && event[1] === 0 ? ['output', 1, event[2], refused(event[3])] : event) };
  }
  return { ...before, msg: refused(before.msg), value: [null, refused(before.value[0])], clones: [null, refused(before.clones[0])] };
}
module.exports = { expectedIngress, frozenFunc, adaptFlows, entryBridge, comparable, DIAGNOSTICS };
