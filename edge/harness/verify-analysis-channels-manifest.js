'use strict';

const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');

const root = path.resolve(__dirname, '../..');
// The 1.0 bcm2712 overlay carries no Node payload; bcm2709 keeps the 0.9 helper.
const helper = path.join(root, 'conf/full_raspberrypi_bcm27xx_bcm2709/files/usr/share/node-red/osi-history-helper');
const manifestPath = process.argv[2] || path.join(root, 'edge/go/cmd/osi-edge/analysis_channels_data.json');

// Evaluate only the static declarations. The shipped modules and their
// runtime dependencies never load.
function extract(file, first, last, expression) {
  const source = fs.readFileSync(path.join(helper, file), 'utf8');
  const start = source.indexOf(first);
  const end = source.indexOf(last, start + first.length);
  assert.ok(start >= 0 && end > start, `${file}: static declarations moved`);
  const script = source.slice(start, end) + '\nJSON.stringify(' + expression + ')';
  return JSON.parse(vm.runInNewContext(script, {}, { filename: file, timeout: 1000 }));
}

const channels = extract('analysis.js', 'const CHANNELS =', 'const RAIN_AMOUNT_CHANNELS =',
  'Object.fromEntries([...CHANNELS, ...DEVICE_HEALTH_CHANNELS].map(({ key, label, unit, edgeField }) => [key, { label, unit, edgeField }]))');
const device = extract('device-sources.js', 'const DEVICE_TYPE_IDS =', 'function parseObject',
  `{
    policies: DEVICE_POLICIES,
    sdi12: SDI12_CHANNELS,
    strega: STREGA_CHANNELS,
    rain: WEATHER_CHANNELS.filter(key => key.startsWith('rain_')),
    flow: FLOW_CHANNELS,
    dendro: DENDRO_CHANNELS
  }`);
for (const policy of Object.values(device.policies)) {
  policy.families = policy.families.map(([card, keys]) => ({ card, keys }));
}
const weather = extract('analysis-sources.js', 'const SOURCE_KINDS =', 'const STATION_SOURCES_SQL =',
  'Object.fromEntries(Object.entries(SOURCE_KINDS).filter(([, kind]) => kind.channels).map(([name, kind]) => [name, Object.keys(kind.channels)]))');

const manifest = JSON.parse(fs.readFileSync(manifestPath, 'utf8'));
assert.deepEqual(manifest, { oracle: '7f6fd15b9257faf396e1a50ef006e90b20a284d3', channels, ...device, weather });

const families = Object.values(device.policies).flatMap(policy => policy.families.map(family => family.keys));
for (const key of [...families, device.sdi12, device.strega, device.rain, device.flow, device.dendro, ...Object.values(weather)].flat()) {
  assert.ok(Object.hasOwn(channels, key), `Missing analysis channel metadata for ${key}`);
}
console.log(`verify-analysis-channels-manifest: OK (${Object.keys(channels).length} channels)`);
