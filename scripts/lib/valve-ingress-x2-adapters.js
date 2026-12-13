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
module.exports = { adaptFlows, entryBridge, comparable, DIAGNOSTICS };
