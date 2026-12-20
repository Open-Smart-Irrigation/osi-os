'use strict';
// Probe-only preload for item8c-sensor-downlinks-nosensors (dispatch inventory,
// the six LSN50 and Kiwi routes): blanks CHIRPSTACK_APP_SENSORS after the
// release-smoke runtime assigns it, so the Node-RED oracle runs as a gateway
// without a sensors application does. Loaded through oracle-nosensors-node.sh
// as OSI_ORACLE_NODE; never shipped.
const assign = Object.assign;
Object.assign = function (target, ...sources) {
  if (target === process.env && sources.some((s) => s && s.OSI_LIB_BASE && 'CHIRPSTACK_APP_SENSORS' in s)) {
    sources = sources.map((s) => (s && s.OSI_LIB_BASE ? { ...s, CHIRPSTACK_APP_SENSORS: '' } : s));
  }
  return assign(target, ...sources);
};
