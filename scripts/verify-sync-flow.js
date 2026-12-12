#!/usr/bin/env node

const fs = require('fs');
const { functionSource } = require('./flow-function-source');
const vm = require('vm');
const path = require('path');
const { execFileSync } = require('child_process');
const { createRequire } = require('module');
const { implementationSource: x3Source } = require('./lib/x3-implementation-source');
const {
  TASK9_OSI_LIB_NODE_POLICIES,
  auditOsiLibBindings,
} = require('./osi-lib-binding-audit');

const flowPath = path.resolve(__dirname, '..', 'conf', 'full_raspberrypi_bcm27xx_bcm2712', 'files', 'usr', 'share', 'flows.json');
const nodeRedRoot = path.resolve(__dirname, '..', 'conf', 'full_raspberrypi_bcm27xx_bcm2712', 'files', 'usr', 'share', 'node-red');
const rainHelperPath = path.join(nodeRedRoot, 'osi-rain', 'index.js');
const rainHelperSource = fs.readFileSync(rainHelperPath, 'utf8');
const historySyncSource = fs.readFileSync(path.join(nodeRedRoot, 'osi-history-sync-helper', 'index.js'), 'utf8');
// Issue #356: the Chameleon insert and backfill bodies and the scheduler SWT query
// live in these modules; their function nodes only delegate.
const healthHelperSource = fs.readFileSync(path.join(nodeRedRoot, 'osi-health-helper', 'index.js'), 'utf8');
const chameleonHelperSource = fs.readFileSync(path.join(nodeRedRoot, 'osi-chameleon-helper', 'index.js'), 'utf8');
const schedulerMeanQuerySource = fs.readFileSync(path.join(nodeRedRoot, 'osi-scheduler-mean-query', 'index.js'), 'utf8');
const journalCommandsPath = path.join(nodeRedRoot, 'osi-journal', 'commands.js');
const journalCommandsSource = fs.readFileSync(journalCommandsPath, 'utf8');
const commandLedgerPath = path.join(nodeRedRoot, 'osi-command-ledger', 'index.js');
const commandLedgerSource = fs.readFileSync(commandLedgerPath, 'utf8');
const zoneCommandsPath = path.join(nodeRedRoot, 'osi-zone-commands', 'index.js');
const zoneCommandsSource = fs.readFileSync(zoneCommandsPath, 'utf8');
const deviceCommandsWeatherPath = path.join(nodeRedRoot, 'osi-device-commands', 'weather.js');
const deviceCommandsWeatherSource = fs.readFileSync(deviceCommandsWeatherPath, 'utf8');
const scopedAccessCommandsPath = path.join(nodeRedRoot, 'osi-scoped-access-commands', 'index.js');
const scopedAccessCommandsSource = fs.readFileSync(scopedAccessCommandsPath, 'utf8');
const deployScriptPath = path.resolve(__dirname, '..', 'deploy.sh');
const nodeRedInitPath = path.resolve(__dirname, '..', 'feeds', 'chirpstack-openwrt-feed', 'apps', 'node-red', 'files', 'node-red.init');
const chirpstackInitPath = path.resolve(__dirname, '..', 'feeds', 'chirpstack-openwrt-feed', 'chirpstack', 'chirpstack', 'files', 'chirpstack.init');
const osiServerDefaultsPath = path.resolve(__dirname, '..', 'conf', 'full_raspberrypi_bcm27xx_bcm2712', 'files', 'etc', 'uci-defaults', '96_osi_server_config');
const sx1301GatewayDefaultPath = path.resolve(__dirname, '..', 'conf', 'full_raspberrypi_bcm27xx_bcm2712', 'files', 'etc', 'uci-defaults', '99_set_sx1301_gateway_id');
const gatewayIdentityHelperPath = path.resolve(__dirname, '..', 'conf', 'full_raspberrypi_bcm27xx_bcm2712', 'files', 'usr', 'libexec', 'osi-gateway-identity.sh');
const chirpstackBootstrapPath = path.resolve(__dirname, 'chirpstack-bootstrap.js');
const chirpstackBootstrapOverlayPath = path.resolve(__dirname, '..', 'conf', 'full_raspberrypi_bcm27xx_bcm2712', 'files', 'usr', 'share', 'node-red', 'chirpstack-bootstrap.js');
const osiBootstrapInitPath = path.resolve(__dirname, '..', 'conf', 'full_raspberrypi_bcm27xx_bcm2712', 'files', 'etc', 'init.d', 'osi-bootstrap');
const osiBootstrapEnablePath = path.resolve(__dirname, '..', 'conf', 'full_raspberrypi_bcm27xx_bcm2712', 'files', 'etc', 'uci-defaults', '95_osi_bootstrap_enable');
const rootfsGrowDefault2712Path = path.resolve(__dirname, '..', 'conf', 'full_raspberrypi_bcm27xx_bcm2712', 'files', 'etc', 'uci-defaults', '90_osi_rootfs_grow');
const rootfsGrowDefault2709Path = path.resolve(__dirname, '..', 'conf', 'full_raspberrypi_bcm27xx_bcm2709', 'files', 'etc', 'uci-defaults', '90_osi_rootfs_grow');
const rootfsResizeInit2712Path = path.resolve(__dirname, '..', 'conf', 'full_raspberrypi_bcm27xx_bcm2712', 'files', 'etc', 'init.d', 'osi-rootfs-resize');
const rootfsResizeInit2709Path = path.resolve(__dirname, '..', 'conf', 'full_raspberrypi_bcm27xx_bcm2709', 'files', 'etc', 'init.d', 'osi-rootfs-resize');
const fullRpi2712ConfigPath = path.resolve(__dirname, '..', 'conf', 'full_raspberrypi_bcm27xx_bcm2712', '.config');
const bootConfigPatchPath = path.resolve(__dirname, '..', 'conf', 'full_raspberrypi_bcm27xx_bcm2712', 'patches', 'boot-config.patch');
const fullRpi2709ConfigPath = path.resolve(__dirname, '..', 'conf', 'full_raspberrypi_bcm27xx_bcm2709', '.config');
const sysupgradeConfPath = path.resolve(__dirname, '..', 'conf', 'full_raspberrypi_bcm27xx_bcm2712', 'files', 'etc', 'sysupgrade.conf');
const osiDbSeedPath = path.resolve(__dirname, '..', 'conf', 'full_raspberrypi_bcm27xx_bcm2712', 'files', 'etc', 'uci-defaults', '97_osi_db_seed');
const osiNodeRedSeedPath = path.resolve(__dirname, '..', 'conf', 'full_raspberrypi_bcm27xx_bcm2712', 'files', 'etc', 'uci-defaults', '98_osi_node_red_seed');
const installOsiOsPath = path.resolve(__dirname, '..', 'scripts', 'install-osi-os.sh');
const gatewayIdentityHelperTestPath = path.resolve(__dirname, 'test-gateway-identity-helper.sh');
const seedSqlPath = path.resolve(__dirname, '..', 'database', 'seed-blank.sql');
const seedSqlSource = fs.readFileSync(seedSqlPath, 'utf8');
const stregaCodecPath = path.resolve(__dirname, '..', 'conf', 'full_raspberrypi_bcm27xx_bcm2712', 'files', 'usr', 'share', 'node-red', 'codecs', 'strega_gen1_decoder.js');
const lsn50CodecPath = path.resolve(__dirname, '..', 'conf', 'full_raspberrypi_bcm27xx_bcm2712', 'files', 'usr', 'share', 'node-red', 'codecs', 'dragino_lsn50_decoder.js');
const lorainCodecPath = path.resolve(__dirname, '..', 'conf', 'full_raspberrypi_bcm27xx_bcm2712', 'files', 'usr', 'share', 'node-red', 'codecs', 'aquascope_lorain_decoder.js');
const seedDatabasePaths = [
  path.resolve(__dirname, '..', 'conf', 'base_raspberrypi_bcm27xx_bcm2712', 'files', 'usr', 'share', 'db', 'farming.db'),
  path.resolve(__dirname, '..', 'conf', 'full_raspberrypi_bcm27xx_bcm2708', 'files', 'usr', 'share', 'db', 'farming.db'),
  path.resolve(__dirname, '..', 'conf', 'full_raspberrypi_bcm27xx_bcm2709', 'files', 'usr', 'share', 'db', 'farming.db'),
  path.resolve(__dirname, '..', 'conf', 'full_raspberrypi_bcm27xx_bcm2712', 'files', 'usr', 'share', 'db', 'farming.db'),
  path.resolve(__dirname, '..', 'database', 'farming.db'),
  path.resolve(__dirname, '..', 'web', 'react-gui', 'farming.db')
];
const seedDendroHistoryDatabasePaths = [
  path.resolve(__dirname, '..', 'conf', 'full_raspberrypi_bcm27xx_bcm2712', 'files', 'usr', 'share', 'db', 'farming.db'),
  path.resolve(__dirname, '..', 'database', 'farming.db')
];
const batPctDatabasePaths = seedDatabasePaths;
const reactGuiApiPath = path.resolve(__dirname, '..', 'web', 'react-gui', 'src', 'services', 'api.ts');
const farmingTypesPath = path.resolve(__dirname, '..', 'web', 'react-gui', 'src', 'types', 'farming.ts');
const farmingDashboardPath = path.resolve(__dirname, '..', 'web', 'react-gui', 'src', 'pages', 'FarmingDashboard.tsx');
const dendroMonitorPath = path.resolve(__dirname, '..', 'web', 'react-gui', 'src', 'components', 'farming', 'DendrometerMonitor.tsx');
const dendroDrawerPath = path.resolve(__dirname, '..', 'web', 'react-gui', 'src', 'components', 'farming', 'dendrometer', 'DendrometerMonitor.tsx');
const draginoTempCardPath = path.resolve(__dirname, '..', 'web', 'react-gui', 'src', 'components', 'farming', 'DraginoTempCard.tsx');
const loRainGaugeCardPath = path.resolve(__dirname, '..', 'web', 'react-gui', 'src', 'components', 'farming', 'LoRainGaugeCard.tsx');
const useDeviceRemovalPath = path.resolve(__dirname, '..', 'web', 'react-gui', 'src', 'components', 'farming', 'useDeviceRemoval.ts');
const draginoSettingsModalPath = path.resolve(__dirname, '..', 'web', 'react-gui', 'src', 'components', 'farming', 'DraginoSettingsModal.tsx');
const draginoDendroCalibrationPath = path.resolve(__dirname, '..', 'web', 'react-gui', 'src', 'components', 'farming', 'DraginoDendroCalibrationSection.tsx');
const draginoChameleonSwtSectionPath = path.resolve(__dirname, '..', 'web', 'react-gui', 'src', 'components', 'farming', 'DraginoChameleonSwtSection.tsx');
const irrigationZoneCardPath = path.resolve(__dirname, '..', 'web', 'react-gui', 'src', 'components', 'farming', 'IrrigationZoneCard.tsx');
const kiwiSensorCardPath = path.resolve(__dirname, '..', 'web', 'react-gui', 'src', 'components', 'farming', 'KiwiSensorCard.tsx');
const scheduleSectionPath = path.resolve(__dirname, '..', 'web', 'react-gui', 'src', 'components', 'farming', 'ScheduleSection.tsx');
const senseCapWeatherCardPath = path.resolve(__dirname, '..', 'web', 'react-gui', 'src', 'components', 'farming', 'SenseCapWeatherCard.tsx');
const windMonitorPath = path.resolve(__dirname, '..', 'web', 'react-gui', 'src', 'components', 'farming', 'WindMonitor.tsx');
const swtUtilsPath = path.resolve(__dirname, '..', 'web', 'react-gui', 'src', 'utils', 'swt.ts');
const zoneSoilUtilsPath = path.resolve(__dirname, '..', 'web', 'react-gui', 'src', 'utils', 'zoneSoil.ts');
const windUtilsPath = path.resolve(__dirname, '..', 'web', 'react-gui', 'src', 'utils', 'wind.ts');
const onlineTabPath = path.resolve(__dirname, '..', 'web', 'react-gui', 'src', 'components', 'farming', 'environment', 'OnlineTab.tsx');
const soilTabPath = path.resolve(__dirname, '..', 'web', 'react-gui', 'src', 'components', 'farming', 'environment', 'SoilTab.tsx');
const weatherTabPath = path.resolve(__dirname, '..', 'web', 'react-gui', 'src', 'components', 'farming', 'environment', 'WeatherTab.tsx');
const localTabPath = path.resolve(__dirname, '..', 'web', 'react-gui', 'src', 'components', 'farming', 'environment', 'LocalTab.tsx');
const helperCandidates = [
  path.join(nodeRedRoot, 'node_modules', 'osi-chirpstack-helper'),
  path.join(nodeRedRoot, 'osi-chirpstack-helper')
];
const dbHelperCandidates = [
  path.join(nodeRedRoot, 'node_modules', 'osi-db-helper'),
  path.join(nodeRedRoot, 'osi-db-helper')
];
const dendroHelperCandidates = [
  path.join(nodeRedRoot, 'node_modules', 'osi-dendro-helper'),
  path.join(nodeRedRoot, 'osi-dendro-helper')
];
const historyHelperCandidates = [
  path.join(nodeRedRoot, 'node_modules', 'osi-history-helper'),
  path.join(nodeRedRoot, 'osi-history-helper')
];
const matricPotentialModulePath = path.join(nodeRedRoot, 'osi-matric-potential', 'index.js');
const matricPotentialPackagePath = path.join(nodeRedRoot, 'osi-matric-potential', 'package.json');
const cloudHttpHelperPath = path.join(nodeRedRoot, 'osi-cloud-http', 'index.js');
const cloudHttpPackagePath = path.join(nodeRedRoot, 'osi-cloud-http', 'package.json');
const claimModulePath = path.join(nodeRedRoot, 'osi-valve-control', 'claim.js');
const claimModuleSource = fs.readFileSync(claimModulePath, 'utf8');
const zoneEnvModulePath = path.join(nodeRedRoot, 'osi-zone-env', 'index.js');
const historyRouterModulePath = path.join(nodeRedRoot, 'osi-history-router', 'index.js');
const packageJsonPath = path.join(nodeRedRoot, 'package.json');
execFileSync(process.execPath, [path.resolve(__dirname, 'verify-communication-contract.js')], { stdio: 'inherit' });
execFileSync(process.execPath, [path.resolve(__dirname, 'verify-db-schema-consistency.js')], { stdio: 'inherit' });
execFileSync(process.execPath, [path.resolve(__dirname, 'test-sync-history-schema.js')], { stdio: 'inherit' });
execFileSync(process.execPath, [path.resolve(__dirname, 'test-sync-history-worker.js')], { stdio: 'inherit' });
execFileSync(process.execPath, [path.resolve(__dirname, 'verify-history-hash-fixtures.js')], { stdio: 'inherit' });
execFileSync(process.execPath, [path.resolve(__dirname, 'verify-history-api-contract.js'), '--allow-missing-history'], { stdio: 'inherit' });
execFileSync(process.execPath, [path.resolve(__dirname, 'test-terra-selection-edge-acceptance.js')], { stdio: 'inherit' });
execFileSync(process.execPath, ['--test', path.resolve(__dirname, 'verify-history-api-contract.test.js')], { stdio: 'inherit' });
execFileSync(process.execPath, [path.resolve(__dirname, 'verify-scoped-access.js')], { stdio: 'inherit' });
execFileSync(process.execPath, ['--test', path.resolve(__dirname, 'test-release-1.0-surfaces.js')], { stdio: 'inherit' });
execFileSync(process.execPath, ['--test', path.resolve(__dirname, 'installation-recovery-adapter.test.js')], { stdio: 'inherit' });
const deployScript = fs.readFileSync(deployScriptPath, 'utf8');
const nodeRedInitScript = fs.readFileSync(nodeRedInitPath, 'utf8');
const chirpstackInitScript = fs.readFileSync(chirpstackInitPath, 'utf8');
const osiServerDefaultsScript = fs.readFileSync(osiServerDefaultsPath, 'utf8');
const sx1301GatewayDefaultScript = fs.readFileSync(sx1301GatewayDefaultPath, 'utf8');
const gatewayIdentityHelperScript = fs.readFileSync(gatewayIdentityHelperPath, 'utf8');
const chirpstackBootstrapScript = fs.readFileSync(chirpstackBootstrapPath, 'utf8');
const stregaCodecSource = fs.existsSync(stregaCodecPath) ? fs.readFileSync(stregaCodecPath, 'utf8') : '';
const lsn50CodecSource = fs.existsSync(lsn50CodecPath) ? fs.readFileSync(lsn50CodecPath, 'utf8') : '';
const lorainCodecSource = fs.existsSync(lorainCodecPath) ? fs.readFileSync(lorainCodecPath, 'utf8') : '';
const cloudHttpHelperSource = fs.existsSync(cloudHttpHelperPath) ? fs.readFileSync(cloudHttpHelperPath, 'utf8') : '';
const cloudHttpPackageSource = fs.existsSync(cloudHttpPackagePath) ? fs.readFileSync(cloudHttpPackagePath, 'utf8') : '';
const zoneEnvModuleSource = fs.existsSync(zoneEnvModulePath) ? fs.readFileSync(zoneEnvModulePath, 'utf8') : '';
const historyRouterModuleSource = fs.existsSync(historyRouterModulePath) ? fs.readFileSync(historyRouterModulePath, 'utf8') : '';
const matricPotentialModuleSource = fs.existsSync(matricPotentialModulePath) ? fs.readFileSync(matricPotentialModulePath, 'utf8') : '';
const matricPotentialPackageSource = fs.existsSync(matricPotentialPackagePath) ? fs.readFileSync(matricPotentialPackagePath, 'utf8') : '';
const nodeRedPackageSource = fs.readFileSync(packageJsonPath, 'utf8');
const reactGuiApiSource = fs.readFileSync(reactGuiApiPath, 'utf8');
const farmingTypesSource = fs.readFileSync(farmingTypesPath, 'utf8');
const farmingDashboardSource = fs.readFileSync(farmingDashboardPath, 'utf8');
const dendroMonitorSource = fs.readFileSync(dendroMonitorPath, 'utf8');
const dendroDrawerSource = fs.readFileSync(dendroDrawerPath, 'utf8');
const draginoTempCardSource = fs.readFileSync(draginoTempCardPath, 'utf8');
const loRainGaugeCardSource = fs.existsSync(loRainGaugeCardPath) ? fs.readFileSync(loRainGaugeCardPath, 'utf8') : '';
const useDeviceRemovalSource = fs.existsSync(useDeviceRemovalPath) ? fs.readFileSync(useDeviceRemovalPath, 'utf8') : '';
const draginoSettingsModalSource = fs.readFileSync(draginoSettingsModalPath, 'utf8');
const draginoDendroCalibrationSource = fs.readFileSync(draginoDendroCalibrationPath, 'utf8');
const draginoChameleonSwtSectionSource = fs.existsSync(draginoChameleonSwtSectionPath)
  ? fs.readFileSync(draginoChameleonSwtSectionPath, 'utf8')
  : '';
const draginoSettingsSource = `${draginoSettingsModalSource}\n${draginoDendroCalibrationSource}\n${draginoChameleonSwtSectionSource}`;
const irrigationZoneCardSource = fs.readFileSync(irrigationZoneCardPath, 'utf8');
const kiwiSensorCardSource = fs.readFileSync(kiwiSensorCardPath, 'utf8');
const scheduleSectionSource = fs.readFileSync(scheduleSectionPath, 'utf8');
const senseCapWeatherCardSource = fs.readFileSync(senseCapWeatherCardPath, 'utf8');
const windMonitorSource = fs.readFileSync(windMonitorPath, 'utf8');
const swtUtilsSource = fs.readFileSync(swtUtilsPath, 'utf8');
const zoneSoilUtilsSource = fs.readFileSync(zoneSoilUtilsPath, 'utf8');
const windUtilsSource = fs.readFileSync(windUtilsPath, 'utf8');
const onlineTabSource = fs.readFileSync(onlineTabPath, 'utf8');
const soilTabSource = fs.readFileSync(soilTabPath, 'utf8');
const weatherTabSource = fs.readFileSync(weatherTabPath, 'utf8');
const localTabSource = fs.readFileSync(localTabPath, 'utf8');
const flows = JSON.parse(fs.readFileSync(flowPath, 'utf8'));
const pendingChecks = [];

assertCommandRegistry(flows);

const sharedStregaIngressNode = flows.find((node) => node.id === 'e73a11a2a36aab22');
if (!sharedStregaIngressNode) {
  fail('missing shared STREGA ingest node e73a11a2a36aab22');
} else {
  if (sharedStregaIngressNode.name !== 'Local Device Uplinks') {
    fail(`shared STREGA ingest node renamed unexpectedly: ${JSON.stringify(sharedStregaIngressNode.name)}`);
  } else {
    console.log('OK shared STREGA ingest node renamed to Local Device Uplinks');
  }

  if (sharedStregaIngressNode.topic !== 'application/+/device/+/event/up') {
    fail(`shared STREGA ingest node topic narrowed unexpectedly: ${JSON.stringify(sharedStregaIngressNode.topic)}`);
  } else {
    console.log('OK shared STREGA ingest topic remains application/+/device/+/event/up');
  }
}

if (
  chirpstackBootstrapScript.includes("node.id === 'e73a11a2a36aab22'") &&
  chirpstackBootstrapScript.includes("application/${sensorsAppId}/device/#")
) {
  fail('chirpstack-bootstrap.js still rewrites the shared STREGA ingest node to the sensors-only topic');
} else {
  console.log('OK chirpstack-bootstrap.js preserves the shared STREGA ingest topic');
}

const requiredHttpRoutes = [
  '/api/account-link',
  '/api/account-link/status',
  '/api/sync/state',
  '/api/sync/force',
  '/api/valve/:deveui/cancel',
  '/api/devices/:deveui/lsn50/mode',
  '/api/devices/:deveui/lsn50/interval',
  '/api/devices/:deveui/lsn50/interrupt-mode',
  '/api/devices/:deveui/lsn50/5v-warmup',
  '/api/devices/:deveui/kiwi/interval',
  '/api/devices/:deveui/kiwi/temperature-humidity/enable',
  '/api/devices/:deveui/soil-moisture-depths',
  '/api/devices/:deveui/strega/interval',
  '/api/devices/:deveui/strega/model',
  '/api/devices/:deveui/strega/timed-action',
  '/api/devices/:deveui/strega/magnet',
  '/api/devices/:deveui/strega/partial-opening',
  '/api/devices/:deveui/strega/flushing',
  '/api/devices/:deveui/chameleon',
  '/api/devices/:deveui/chameleon/refresh-calibration',
  '/api/devices/:deveui/chameleon/depth',
  '/api/devices/:deveui/watermark/calibration',
  '/api/devices/:deveui/dendro-config',
  '/api/devices/:deveui/dendro-baseline/reset',
  '/api/devices/:deveui/zone-assignments',
  '/api/devices/:deveui/name',
  '/api/gateway/location',
  '/api/gateways/:gatewayEui/location',
  '/api/irrigation-zones/:zone_id/environment-summary',
  '/api/irrigation-zones/:id/calibration',
  '/api/irrigation-zones/:id/name',
  '/api/irrigation/recent-actuations'
];

const requiredFunctionNodes = [
  'Validate & decode token',
  'Build server auth request',
  'Handle server auth response',
  'Finalize linked account state',
  'Persist MQTT Broker Config',
  'Rollback MQTT Broker Config',
  'Schedule Link Restart',
  'Clear link flow state',
  'Clear MQTT Broker Config',
  'Decode token & build UPDATE',
  'Clear linked account state',
  'Restore MQTT Broker Config',
  'Schedule Unlink Restart',
  'Set Download Headers',
  'Daily Dendrometer Analytics',
  'Sync Init Schema + Triggers',
  'Build Cloud Bootstrap',
  'Mark Bootstrap Synced',
  'Build Edge Event Batch',
  'Mark Synced Events Delivered',
  'Build Pending Command Pull',
  'Deduplicate Pending Command',
  'Queue REST Command ACK',
  'Build Command ACK Batch',
  'Mark Command ACKs Delivered',
  'Prune Sync Outbox',
  'Build Sync State',
  'Replay Pending Commands',
  'Apply Work Request Status',
  'Improvement Requests API Router',
  'support-delivery-worker',
  'Build Sync Token Refresh',
  'Store Refreshed Sync Token',
  'Run Force Sync',
  'Auth + Parse LSN50 Mode',
  'Auth + Parse LSN50 Interval',
  'Authorize + Fanout LSN50 Mode',
  'Authorize + Fanout LSN50 Interval',
  'Format LSN50 Mode Response',
  'Format LSN50 Interval Response',
  'Auth + Parse LSN50 Interrupt',
  'Auth + Parse LSN50 5V Warmup',
  'Authorize + Fanout LSN50 Advanced',
  'Format LSN50 Advanced Response',
  'Auth + Parse Kiwi Interval',
  'Authorize + Fanout Kiwi Interval',
  'Format Kiwi Interval Response',
  'Auth + Parse Kiwi Temp/Humidity',
  'Authorize + Fanout Kiwi Temp/Humidity',
  'Format Kiwi Temp/Humidity Response',
  'Auth + Save Soil Moisture Depths',
  'Auth + Parse STREGA Interval',
  'Authorize + Fanout STREGA Interval',
  'Format STREGA Interval Response',
  'Auth + Parse STREGA Model',
  'Auth + Parse STREGA Timed Action',
  'Auth + Parse STREGA Magnet',
  'Auth + Parse STREGA Partial Opening',
  'Auth + Parse STREGA Flushing',
  'Authorize + Fanout STREGA Advanced',
  'Format STREGA Advanced Response',
  'Cancel STREGA Actuation',
  'Auth + Set Chameleon Enabled',
  'Auth + Parse Dendro Config',
  'Format Dendro Config Response',
  'Return Device API HTTP 500',
  'CS Register (cloud cmd)',
  'Build Special Command ACK',
  'Build LSN50 mode downlink',
  'Process STREGA',
  'Persist STREGA Uplink',
  'Ingest S2120',
  'Ingest LoRain',
  'Insert Chameleon Reading',
  'Get Zone Assignments',
  'Auth + Set Zone Assignments',
  'Auth + Query Gateway Location',
  'Format Gateway Location Response',
  'Get Zone Environment Summary',
  'Save Zone Irrigation Calibration'
];

const directDbOpenCount = flows.filter((node) =>
  typeof node.func === 'string' && node.func.includes("new sqlite3.Database('/data/db/farming.db')")
).length;
if (directDbOpenCount > 0) {
  fail(`found ${directDbOpenCount} direct sqlite database opens in flows.json`);
} else {
  console.log('OK no direct sqlite database opens remain in flows.json');
}

const helperAliasIssues = flows.filter((node) => {
  const libs = Array.isArray(node.libs) ? node.libs : [];
  const helperVars = libs
    .filter((item) => item && item.module === 'osi-db-helper')
    .map((item) => item.var);
  if (!helperVars.length) return false;
  return !helperVars.includes('osiDb') || helperVars.includes('sqlite3');
});
if (helperAliasIssues.length > 0) {
  fail(`found ${helperAliasIssues.length} osi-db-helper nodes without the osiDb alias`);
} else {
  console.log('OK osi-db-helper nodes consistently use the osiDb alias');
}

function fail(message) {
  console.error(`FAIL: ${message}`);
  process.exitCode = 1;
}

function runQuietNodeScript(scriptName, description) {
  try {
    execFileSync(process.execPath, [path.resolve(__dirname, scriptName)], {
      encoding: 'utf8',
      stdio: ['ignore', 'pipe', 'pipe'],
    });
    console.log(`OK ${description}`);
  } catch (error) {
    if (error.stdout) process.stdout.write(error.stdout);
    if (error.stderr) process.stderr.write(error.stderr);
    fail(`${scriptName} failed`);
  }
}

runQuietNodeScript('test-sdi12-transmission-archive.js', 'SDI-12 transmission archive round trips pass');
runQuietNodeScript('osi-lib-binding-audit.test.js', 'osi-lib binding audit adversarial fixtures pass');
runQuietNodeScript('migrate-flows-journal-generators.test.js', 'journal replay generators reject shape drift');
runQuietNodeScript(
  'migrate-flows-journal-v2-replication.test.js',
  'journal v2 flow migration roundtrip and isolation guards pass'
);
runQuietNodeScript('test-journal-v2-config.js', 'journal v2 startup media configuration guards pass');
runQuietNodeScript('test-journal-v2-worker.js', 'journal v2 durable worker behavior passes');

function findNodeByName(name) {
  const node = flows.find((node) => node.name === name);
  return node && require('./lib/valve-ingress-x2-source').resolvedNode(node);
}

function findNodeById(id) {
  const node = flows.find((node) => node.id === id);
  return node && require('./lib/valve-ingress-x2-source').resolvedNode(node);
}

// EB2 keeps these handlers in the shipped installation module. Check both
// the exact delegation and that handler's body; unrelated module code cannot
// satisfy an account-link assertion.
const accountLinkSource = fs.readFileSync(path.join(nodeRedRoot, 'osi-installation-helper', 'index.js'), 'utf8');
const accountLinkStages = { 'al-link-build-req':'build', 'al-link-handle-auth':'handle',
  'sync-refresh-build':'refreshBuild', 'sync-refresh-mark':'refreshMark', 'al-link-finalize':'finalize', 'al-link-clear-state':'clear', 'al-unlink-db':'disconnect', 'al-link-success':'success' };
function accountLinkGuardSource(node) {
  const stage=accountLinkStages[node.id];
  if (!stage) return String(node.func || '');
  if (!node.func.includes("accountLinkStage('" + stage + "',")) {
    fail(node.id + ' must delegate to the reviewed account-link stage');
    return String(node.func || '');
  }
  const start=accountLinkSource.indexOf('async function accountLink_' + stage + '(');
  const next=accountLinkSource.indexOf('async function accountLink_',start+1);
  const marker=accountLinkSource.indexOf('const ACCOUNT_CONFIG_JOURNAL',start);
  const end=next>=0?next:marker>=0?marker:accountLinkSource.length;
  if(start<0 || end<start) { fail('missing account-link stage body: '+stage); return ''; }
  return node.func + '\n' + accountLinkSource.slice(start,end);
}

// Each guard reads the reviewed implementation: EB2's account-link stage,
// X1's daily-scheduler entry point, or X3's zone-env entry point.
function guardSource(node) {
  if (accountLinkStages[node.id]) return accountLinkGuardSource(node);
  const scheduler = functionSource(node, nodeRedRoot);
  return scheduler !== String(node.func || '') ? scheduler : x3Source(node, nodeRedRoot);
}

function expectIncludes(nodeName, needle, description) {
  const node = findNodeByName(nodeName);
  if (!node) {
    fail(`missing function node ${nodeName}`);
    return;
  }
  const func = guardSource(node);
  if (!func.includes(needle)) {
    fail(`${nodeName} missing ${description}`);
  } else {
    console.log(`OK ${nodeName} ${description}`);
  }
}

function expectExcludes(nodeName, needle, description) {
  const node = findNodeByName(nodeName);
  if (!node) {
    fail(`missing function node ${nodeName}`);
    return;
  }
  const func = guardSource(node);
  if (func.includes(needle)) {
    fail(`${nodeName} still contains ${description}`);
  } else {
    console.log(`OK ${nodeName} removed ${description}`);
  }
}

function expectSyncInitDevicesRebuildForeignKeyFence() {
  const nodeId = 'sync-init-fn';
  const node = findNodeById(nodeId);
  if (!node) {
    fail(`missing function node ${nodeId}`);
    return;
  }
  const func = String(node.func || '');
  const problems = [];
  if (/INSERT OR IGNORE INTO devices_new/.test(func)) {
    problems.push('devices copy still uses INSERT OR IGNORE (silent drop)');
  }
  if (!/_db\.transaction\s*\(/.test(func)) {
    problems.push('rebuild not inside _db.transaction()');
  }
  if (!/REQUIRED_TYPES[\s\S]*needsRebuild/.test(func)) {
    problems.push('rebuild not guarded by the live CHECK');
  }
  const off = func.indexOf('foreign_keys=OFF');
  const on = func.indexOf('foreign_keys=ON');
  const fin = func.indexOf('finally');
  if (off < 0 || on < 0 || !(fin >= 0 && fin < on)) {
    problems.push('FK fence must restore foreign_keys=ON in a finally');
  }
  if (problems.length) {
    fail(`${nodeId} devices rebuild fence broken: ${problems.join('; ')}`);
  } else {
    console.log(`OK ${nodeId} guards + fail-closes the devices rebuild (transaction, live-CHECK guard, FK fence in finally)`);
  }
}

function expectIncludesById(nodeId, needle, description) {
  const node = findNodeById(nodeId);
  if (!node) {
    fail(`missing node ${nodeId}`);
    return;
  }
  if (!guardSource(node).includes(needle)) {
    fail(`${nodeId} missing ${description}`);
  } else {
    console.log(`OK ${nodeId} ${description}`);
  }
}

function expectPatternById(nodeId, pattern, description) {
  const node = findNodeById(nodeId);
  if (!node) {
    fail(`missing node ${nodeId}`);
    return;
  }
  if (!pattern.test(functionSource(node, nodeRedRoot))) {
    fail(`${nodeId} missing ${description}`);
  } else {
    console.log(`OK ${nodeId} ${description}`);
  }
}

function expectExcludesById(nodeId, needle, description) {
  const node = findNodeById(nodeId);
  if (!node) {
    fail(`missing node ${nodeId}`);
    return;
  }
  if (functionSource(node, nodeRedRoot).includes(needle)) {
    fail(`${nodeId} still contains ${description}`);
  } else {
    console.log(`OK ${nodeId} removed ${description}`);
  }
}

function expectOrderedIncludesById(nodeId, needles, description) {
  const node = findNodeById(nodeId);
  if (!node) {
    fail(`missing node ${nodeId}`);
    return;
  }
  const source = String(node.func || '');
  let cursor = -1;
  for (const needle of needles) {
    const index = source.indexOf(needle, cursor + 1);
    if (index < 0) {
      fail(`${nodeId} does not ${description}: missing or out-of-order ${JSON.stringify(needle)}`);
      return;
    }
    cursor = index;
  }
  console.log(`OK ${nodeId} ${description}`);
}

function expectMissingNodeById(nodeId, description) {
  if (findNodeById(nodeId)) {
    fail(`${nodeId} still exists: ${description}`);
  } else {
    console.log(`OK ${nodeId} removed ${description}`);
  }
}

function expectLibById(nodeId, varName, moduleName, description) {
  const node = findNodeById(nodeId);
  if (!node) {
    fail(`missing node ${nodeId}`);
    return;
  }
  const libs = Array.isArray(node.libs) ? node.libs : [];
  const found = libs.some((item) => item && item.var === varName && item.module === moduleName);
  if (!found) {
    fail(`${nodeId} missing ${description}`);
  } else {
    console.log(`OK ${nodeId} ${description}`);
  }
}

function expectNodeTypeById(nodeId, expectedType, description) {
  const node = findNodeById(nodeId);
  if (!node) {
    fail(`missing node ${nodeId}`);
    return;
  }
  if (node.type !== expectedType) {
    fail(`${nodeId} expected type ${expectedType}, got ${node.type}: ${description}`);
  } else {
    console.log(`OK ${nodeId} ${description}`);
  }
}

function expectWireById(nodeId, targetId, description) {
  const node = findNodeById(nodeId);
  if (!node) {
    fail(`missing node ${nodeId}`);
    return;
  }
  const wires = Array.isArray(node.wires) ? node.wires.flat() : [];
  const guard = findNodeById('account-cloud-guard-' + targetId);
  const guarded = guard && guard.type === 'function' && guard.func.includes('load.value.accountCloudMessage(')
    && JSON.stringify(guard.wires) === JSON.stringify([[targetId]]) && wires.includes(guard.id);
  if (!wires.includes(targetId) && !guarded) {
    fail(`${nodeId} missing ${description}`);
  } else {
    console.log(`OK ${nodeId} ${description}`);
  }
}

function expectFileIncludes(fileLabel, content, needle, description) {
  if (!content.includes(needle)) {
    fail(`${fileLabel} missing ${description}`);
  } else {
    console.log(`OK ${fileLabel} ${description}`);
  }
}

function expectOrderedContent(fileLabel, content, needles, description) {
  let cursor = -1;
  for (const needle of needles) {
    const index = content.indexOf(needle, cursor + 1);
    if (index < 0) {
      fail(`${fileLabel} does not ${description}: missing or out-of-order ${JSON.stringify(needle)}`);
      return;
    }
    cursor = index;
  }
  console.log(`OK ${fileLabel} ${description}`);
}

function triggerSql(content, triggerName) {
  const pattern = new RegExp(`CREATE TRIGGER ${triggerName}[\\s\\S]*?END;`);
  const match = String(content || '').match(pattern);
  return match ? match[0] : '';
}

function normalizeSqlForSubstring(content) {
  return String(content || '')
    .replace(/\s*=\s*/g, '=')
    .replace(/\s+/g, ' ')
    .trim();
}

function expectTriggerIncludes(fileLabel, content, triggerName, needle, description) {
  const sql = triggerSql(content, triggerName);
  if (!sql) {
    fail(`${fileLabel} missing trigger ${triggerName}`);
    return;
  }
  if (!normalizeSqlForSubstring(sql).includes(normalizeSqlForSubstring(needle))) {
    fail(`${fileLabel} ${triggerName} missing ${description}`);
  } else {
    console.log(`OK ${fileLabel} ${triggerName} ${description}`);
  }
}

function expectFileExcludes(fileLabel, content, needle, description) {
  if (content.includes(needle)) {
    fail(`${fileLabel} still contains ${description}`);
  } else {
    console.log(`OK ${fileLabel} removed ${description}`);
  }
}

function expectFileExists(filePath, description) {
  if (!fs.existsSync(filePath)) {
    fail(`missing ${description} at ${filePath}`);
  } else {
    console.log(`OK ${description}`);
  }
}

function expectCondition(condition, successMessage, failureMessage) {
  if (!condition) {
    fail(failureMessage || successMessage);
  } else {
    console.log(`OK ${successMessage}`);
  }
}

function expectEqual(actual, expected, description) {
  if (actual !== expected) {
    fail(`${description}: expected ${JSON.stringify(expected)}, got ${JSON.stringify(actual)}`);
  } else {
    console.log(`OK ${description}`);
  }
}

function calibrationCreateTableBlockFrom(content) {
  const start = content.indexOf('CREATE TABLE IF NOT EXISTS zone_irrigation_calibration');
  if (start < 0) return '';
  const updatedAt = content.indexOf('updated_at', start);
  if (updatedAt < 0) return content.slice(start);
  const end = content.indexOf(')', updatedAt);
  return end >= 0 ? content.slice(start, end + 1) : content.slice(start);
}

function calibrationSchemaColumnsFrom(content) {
  const createTableBlock = calibrationCreateTableBlockFrom(content);
  const columns = [];
  const pattern = /(zone_id\s+INTEGER\s+PRIMARY\s+KEY|valve_device_eui\s+TEXT|measured_flow_rate_lpm\s+REAL|measurement_method\s+TEXT|measured_at\s+TEXT|created_at\s+TEXT|updated_at\s+TEXT)(?:\s+NOT\s+NULL)?/g;
  let match;
  while ((match = pattern.exec(createTableBlock)) !== null) {
    columns.push(match[1].replace(/\s+/g, ' ').trim());
  }
  return columns;
}

function expectCalibrationCreateTableParity() {
  const node = findNodeByName('Save Zone Irrigation Calibration');
  if (!node) {
    fail('missing function node Save Zone Irrigation Calibration');
    return;
  }
  const expectedColumns = [
    'zone_id INTEGER PRIMARY KEY',
    'valve_device_eui TEXT',
    'measured_flow_rate_lpm REAL',
    'measurement_method TEXT',
    'measured_at TEXT',
    'created_at TEXT',
    'updated_at TEXT',
  ];
  const runtimeColumns = calibrationSchemaColumnsFrom(String(node.func || '')).slice(0, expectedColumns.length);
  if (JSON.stringify(runtimeColumns) !== JSON.stringify(expectedColumns)) {
    fail(`runtime zone_irrigation_calibration DDL columns differ: ${runtimeColumns.join(', ')}`);
  } else {
    console.log('OK runtime zone_irrigation_calibration DDL columns match the nullable contract');
  }
}

function expectApprox(actual, expected, epsilon, description) {
  if (!Number.isFinite(actual) || Math.abs(actual - expected) > epsilon) {
    fail(`${description}: expected ${expected} +/- ${epsilon}, got ${actual}`);
  } else {
    console.log(`OK ${description}`);
  }
}

function expectIncludesForEach(nodeNames, needle, description) {
  for (const nodeName of nodeNames) {
    expectIncludes(nodeName, needle, description);
  }
}

function expectExcludesForEach(nodeNames, needle, description) {
  for (const nodeName of nodeNames) {
    expectExcludes(nodeName, needle, description);
  }
}

function readTableColumns(dbPath, tableName) {
  const output = execFileSync('sqlite3', [dbPath, `pragma table_info(${tableName});`], { encoding: 'utf8' });
  return output
    .trim()
    .split('\n')
    .filter(Boolean)
    .map((line) => {
      const parts = line.split('|');
      return parts[1];
    })
    .filter(Boolean);
}

function readTableIndexes(dbPath, tableName) {
  const output = execFileSync('sqlite3', [dbPath, `pragma index_list(${tableName});`], { encoding: 'utf8' });
  return output
    .trim()
    .split('\n')
    .filter(Boolean)
    .map((line) => {
      const parts = line.split('|');
      return parts[1];
    })
    .filter(Boolean);
}

function createMockOsiDb(queryHandler) {
  return {
    Database: class MockDatabase {
      all(sql, params, callback) {
        const cb = typeof params === 'function' ? params : callback;
        Promise.resolve()
          .then(() => queryHandler(String(sql), Array.isArray(params) ? params : undefined))
          .then((rows) => cb(null, rows || []))
          .catch((error) => cb(error));
      }

      run(sql, params, callback) {
        const cb = typeof params === 'function' ? params : callback;
        const runParams = typeof params === 'function' ? undefined : params;
        const promise = Promise.resolve()
          .then(() => {
            if (typeof queryHandler.run === 'function') {
              return queryHandler.run(String(sql), runParams);
            }
            return null;
          });
        if (!cb) return promise;
        return promise.then(
          () => {
            cb(null);
            return undefined;
          },
          (error) => {
            cb(error);
            return undefined;
          }
        );
      }

      close(callback) {
        if (callback) callback();
      }
    },
  };
}

pendingChecks.push((async () => {
  const seenSql = [];
  const queryHandler = () => [];
  queryHandler.run = (sql) => {
    seenSql.push(sql);
    return Promise.resolve();
  };
  const db = new (createMockOsiDb(queryHandler).Database)();

  const result = db.run('SELECT 1');
  expectCondition(
    result && typeof result.then === 'function',
    'mock osiDb run returns a thenable without a callback',
    'mock osiDb run did not return a thenable without a callback'
  );
  await result;
  expectEqual(seenSql[0], 'SELECT 1', 'mock osiDb run forwards SQL to queryHandler.run');
})().catch((error) => {
  fail(`failed to execute mock osiDb run promise fixture: ${error.message}`);
}));

pendingChecks.push((async () => {
  const queryHandler = () => [];
  queryHandler.run = () => Promise.reject(new Error('boom'));
  const db = new (createMockOsiDb(queryHandler).Database)();

  let rejectedError = null;
  try {
    await db.run('SELECT 1');
  } catch (error) {
    rejectedError = error;
  }
  expectCondition(
    rejectedError instanceof Error && rejectedError.message === 'boom',
    'mock osiDb run rejects promise-style callers when queryHandler.run fails',
    'mock osiDb run did not reject promise-style callers with boom'
  );
})().catch((error) => {
  fail(`failed to execute mock osiDb run rejection fixture: ${error.message}`);
}));

pendingChecks.push((async () => {
  const queryHandler = () => [];
  queryHandler.run = () => Promise.reject(new Error('boom'));
  const db = new (createMockOsiDb(queryHandler).Database)();

  let callbackError = null;
  const result = db.run('SELECT 1', (error) => {
    callbackError = error;
  });

  let rejectedError = null;
  try {
    await result;
  } catch (error) {
    rejectedError = error;
  }

  expectCondition(
    callbackError instanceof Error && callbackError.message === 'boom',
    'mock osiDb run reports errors to callback-style callers',
    'mock osiDb run did not report boom to the callback-style caller'
  );
  expectEqual(
    rejectedError,
    null,
    'mock osiDb run does not reject callback-style callers after invoking the callback'
  );
})().catch((error) => {
  fail(`failed to execute mock osiDb run callback-mode fixture: ${error.message}`);
}));

function loadCommonJsFromSource(source, filename, injectedModules = {}) {
  const moduleInstance = { exports: {} };
  const dirname = path.dirname(filename);
  const helperRequire = createRequire(filename);
  const localRequire = (request) => {
    if (Object.prototype.hasOwnProperty.call(injectedModules, request)) {
      return injectedModules[request];
    }
    return helperRequire(request);
  };
  const sandbox = vm.createContext({
    Buffer,
    console,
    Date,
    Promise,
    clearImmediate,
    clearTimeout,
    process,
    setImmediate,
    setTimeout,
  });
  const wrapped = `(function (exports, require, module, __filename, __dirname) {\n${source}\n})`;
  const script = new vm.Script(wrapped, { filename });
  const factory = script.runInContext(sandbox);
  factory(moduleInstance.exports, localRequire, moduleInstance, filename, dirname);
  return moduleInstance.exports;
}

function createFakeSqlite3ForTransactionVerification(failureLabel = '__fake-sqlite-run-failure__') {
  const stateByFilename = new Map();

  function getState(filename) {
    if (!stateByFilename.has(filename)) {
      stateByFilename.set(filename, {
        journalMode: 'wal',
        synchronous: 1,
        committedTxLog: [],
        pendingTransaction: null,
        history: [],
      });
    }
    return stateByFilename.get(filename);
  }

  function normalizeSql(sql) {
    return String(sql || '')
      .trim()
      .replace(/;+\s*$/, '')
      .replace(/\s+/g, ' ');
  }

  function normalizeArgs(sql, params, callback) {
    if (typeof params === 'function') {
      return { sql, params: undefined, callback: params };
    }
    return { sql, params, callback };
  }

  function respond(callback, context, error, rows, statement) {
    if (typeof callback !== 'function') return;
    process.nextTick(() => callback.call(context, error, rows, statement));
  }

  class FakeDatabase {
    constructor(filename, callback) {
      this.filename = filename;
      this.state = getState(filename);
      process.nextTick(() => {
        if (typeof callback === 'function') {
          callback.call(this, null);
        }
      });
    }

    execute(sql, params) {
      const normalized = normalizeSql(sql);
      const state = this.state;

      if (/^PRAGMA journal_mode\s*=\s*WAL$/i.test(normalized)) {
        state.journalMode = 'wal';
        return [];
      }
      if (/^PRAGMA synchronous\s*=\s*NORMAL$/i.test(normalized)) {
        state.synchronous = 1;
        return [];
      }
      if (/^PRAGMA foreign_keys\s*=\s*ON$/i.test(normalized)) {
        return [];
      }
      if (/^PRAGMA busy_timeout\s*=\s*5000$/i.test(normalized)) {
        return [];
      }
      if (/^PRAGMA wal_autocheckpoint\s*=\s*1000$/i.test(normalized)) {
        return [];
      }
      if (/^PRAGMA journal_mode$/i.test(normalized)) {
        return [{ journal_mode: state.journalMode }];
      }
      if (/^PRAGMA synchronous$/i.test(normalized)) {
        return [{ synchronous: state.synchronous }];
      }
      if (/^PRAGMA quick_check$/i.test(normalized)) {
        return [{ quick_check: 'ok' }];
      }
      if (/^BEGIN(?: IMMEDIATE)?$/i.test(normalized)) {
        if (state.pendingTransaction) {
          throw new Error('transaction already active');
        }
        state.pendingTransaction = [];
        state.history.push('BEGIN');
        return [];
      }
      if (/^COMMIT$/i.test(normalized)) {
        if (!state.pendingTransaction) {
          throw new Error('commit without active transaction');
        }
        state.committedTxLog.push(...state.pendingTransaction);
        state.pendingTransaction = null;
        state.history.push('COMMIT');
        return [];
      }
      if (/^ROLLBACK$/i.test(normalized)) {
        if (!state.pendingTransaction) {
          throw new Error('rollback without active transaction');
        }
        state.pendingTransaction = null;
        state.history.push('ROLLBACK');
        return [];
      }
      if (/^INSERT INTO tx_log\s*\(\s*label\s*\) VALUES \(\s*\?\s*\)$/i.test(normalized)) {
        const label = params && params.length ? String(params[0]) : '';
        if (label === failureLabel) {
          throw new Error('forced fake sqlite3 run failure');
        }
        const row = { label };
        if (state.pendingTransaction) {
          state.pendingTransaction.push(row);
        } else {
          state.committedTxLog.push(row);
        }
        state.history.push(`INSERT:${label}`);
        return [];
      }
      if (/^SELECT label FROM tx_log(?: ORDER BY rowid)?$/i.test(normalized)) {
        return state.committedTxLog
          .concat(state.pendingTransaction || [])
          .map((row) => ({ label: row.label }));
      }

      throw new Error(`unexpected SQL in fake sqlite3: ${sql}`);
    }

    all(...args) {
      const { sql, params, callback } = normalizeArgs(...args);
      try {
        const rows = this.execute(sql, params);
        respond(callback, this, null, rows, { sql, changes: 0, lastID: undefined });
      } catch (error) {
        respond(callback, this, error);
      }
    }

    run(...args) {
      const { sql, params, callback } = normalizeArgs(...args);
      try {
        this.execute(sql, params);
        respond(callback, this, null, undefined, { sql, changes: 1, lastID: undefined });
      } catch (error) {
        respond(callback, this, error);
      }
    }

    exec(sql, callback) {
      const statements = String(sql || '')
        .split(';')
        .map((statement) => statement.trim())
        .filter(Boolean);
      try {
        for (const statement of statements) {
          this.execute(statement, undefined);
        }
        respond(callback, this, null, undefined, { sql, changes: 0, lastID: undefined });
      } catch (error) {
        respond(callback, this, error);
      }
    }

    close(callback) {
      respond(callback, this, null);
    }
  }

  return {
    Database: FakeDatabase,
    OPEN_READONLY: 1,
    OPEN_READWRITE: 2,
    OPEN_CREATE: 4,
    verbose() {
      return this;
    },
  };
}

async function verifyDbHelperTransactionBehavior(dbHelperSource, dbHelperIndexPath) {
  const transactionFailureLabel = '__fake-sqlite-run-failure__';
  const fakeSqlite3 = createFakeSqlite3ForTransactionVerification(transactionFailureLabel);
  const helper = loadCommonJsFromSource(dbHelperSource, dbHelperIndexPath, { sqlite3: fakeSqlite3 });
  const database = new helper.Database('/tmp/osi-db-helper-transaction-test.sqlite');

  const readLabels = async () => {
    const result = await database.all('SELECT label FROM tx_log ORDER BY rowid');
    const rows = Array.isArray(result) ? result : Array.isArray(result && result.rows) ? result.rows : [];
    return rows.map((row) => row.label);
  };

  await database.transaction(async (tx) => {
    await tx.run('INSERT INTO tx_log (label) VALUES (?)', ['commit-inner-write']);
  });
  const afterCommit = await readLabels();
  expectCondition(
    afterCommit.includes('commit-inner-write'),
    'DB helper transaction commits inner queued writes',
    'DB helper transaction did not commit the inner queued write'
  );

  const failingTransaction = database.transaction(async (tx) => {
    await tx.run('INSERT INTO tx_log (label) VALUES (?)', ['rollback-inner-write']);
    await tx.run('INSERT INTO tx_log (label) VALUES (?)', [transactionFailureLabel]);
  });
  const queuedRecoveryWrite = database.run('INSERT INTO tx_log (label) VALUES (?)', ['post-rollback-queued-write']);
  const rollbackError = await failingTransaction.catch((error) => error);
  expectCondition(
    rollbackError instanceof Error && String(rollbackError.message || '').includes('forced fake sqlite3 run failure'),
    'DB helper transaction surfaces a real fake DB operation failure',
    'DB helper transaction did not surface the fake DB operation failure'
  );
  await queuedRecoveryWrite;
  const afterRollback = await readLabels();
  expectCondition(
    !afterRollback.includes('rollback-inner-write'),
    'DB helper transaction rolls back writes after a fake DB operation failure',
    'DB helper transaction left rolled-back writes visible'
  );
  expectCondition(
    afterRollback.includes('post-rollback-queued-write'),
    'DB helper queue accepts a write queued before the failed transaction settled',
    'DB helper queue did not accept the queued follow-up write after rollback'
  );
  expectCondition(
    afterRollback.includes('commit-inner-write') && !afterRollback.includes(transactionFailureLabel),
    'DB helper preserves committed rows and excludes the failed write after queue recovery',
    'DB helper transaction state leaked across the queue recovery check'
  );
}

// F83: several device_data-writing decode functions now call
// osiLib.require('uplink-dedup') before doing any device-specific work. These
// executeFunctionNodeById fixtures pin decode/mapping behavior, not dedup, so
// the stub always reports "never a duplicate" -- exactly what a real osi-lib
// would answer for the first delivery of every fixture payload here.
function makeUplinkDedupOsiLibStub() {
  return {
    require: (name) => {
      if (name === 'command-ingress') return { ok:true, value:require('./../conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-command-ingress') };
      if (name === 'uplink-dedup') return { ok: true, value: { isDuplicateUplink: () => false } };
      return { ok: false, error: 'unexpected osiLib.require in fixture: ' + name };
    },
  };
}

async function executeFunctionNodeById(nodeId, msg, options = {}) {
  const node = flows.find(node=>node.id===nodeId);
  if (!node) {
    throw new Error(`missing node ${nodeId}`);
  }
  const flowState = new Map(Object.entries(options.flowState || {}));
  const fn = new vm.Script(`(async function(msg,node,flow,env,context,global,get,set){${node.func}\n})`).runInNewContext(Object.assign({
    Buffer,
    console,
    require,
    process,
    setTimeout,
    clearTimeout,
    // F83: every device_data-writing decode function now calls
    // osiLib.require('uplink-dedup'). Default to a "never a duplicate" stub so
    // fixtures that predate F83 and never mention osiLib keep working
    // unchanged; a caller that needs to exercise dedup itself overrides this
    // via options.scope.osiLib (Object.assign below lets it win).
    osiLib: makeUplinkDedupOsiLibStub(),
  }, options.scope || {}));
  const flowApi = {
    get(key) {
      return flowState.get(key);
    },
    set(key, value) {
      if (value === undefined) flowState.delete(key);
      else flowState.set(key, value);
    },
  };
  const envValues = options.env || {};
  const envApi = {
    get(key) {
      return envValues[key];
    },
  };
  const noopStore = {
    get() {
      return undefined;
    },
    set() {},
  };
  const nodeApi = Object.assign(
    {
      error() {},
      warn() {},
      status() {},
    },
    options.node || {}
  );
  return fn(msg, nodeApi, flowApi, envApi, options.context || noopStore, options.global || noopStore, () => undefined, () => {});
}

pendingChecks.push((async () => {
  const sensorCsvMsg = await executeFunctionNodeById('fn_rows_to_csv_sensordata', {
    payload: [
      {
        ts: '2026-05-17T10:00:00.000Z',
        deveui: 'A8404101FD5ECF41',
        device_name: 'Sensor "Alpha", row one',
        device_type: '=SUM(1+1)',
        zone_id: 7,
        swt_wm1: 42,
        swt_wm2: 51,
        light_lux: 1200,
        ambient_temperature: 21.5,
        relative_humidity: 68.2,
      },
    ],
  });
  expectCondition(
    String(sensorCsvMsg.payload || '').includes('"Sensor ""Alpha"", row one"'),
    'sensor-data CSV export doubles raw quotes and quotes comma-containing fields',
    'sensor-data CSV export did not escape raw quotes correctly'
  );
  expectCondition(
    String(sensorCsvMsg.payload || '').includes(",'=SUM"),
    'sensor-data CSV export neutralizes spreadsheet formulas',
    'sensor-data CSV export did not neutralize spreadsheet formulas'
  );

  const fieldCsvMsg = await executeFunctionNodeById('fn_rows_to_csv', {
    payload: [
      {
        ts: '2026-05-17T10:00:00.000Z',
        dev_eui: 'A8404101FD5ECF41',
        f_cnt: 1,
        gateway_id: 'gateway "north", row one',
        crc_status: '@formula',
      },
    ],
  });
  expectCondition(
    String(fieldCsvMsg.payload || '').includes('"gateway ""north"", row one"'),
    'field-test CSV export doubles raw quotes and quotes comma-containing fields',
    'field-test CSV export did not escape raw quotes correctly'
  );
  expectCondition(
    String(fieldCsvMsg.payload || '').includes(",'@formula"),
    'field-test CSV export neutralizes spreadsheet formulas',
    'field-test CSV export did not neutralize spreadsheet formulas'
  );
})().catch((error) => {
  fail(`failed to execute CSV export fixtures: ${error.message}`);
}));

pendingChecks.push((async () => {
  const kiwiMsg = await executeFunctionNodeById('81c98fb07344a787', {
    payload: {
      deviceProfileName: 'Kiwi Simulator',
      devEui: 'a8404101fd5ecf41',
      deviceName: 'legacy simulator',
      time: '2026-05-17T10:00:00.000Z',
      object: {
        input5_frequency: 4330,
        input6_frequency: 2820,
      },
    },
  }, {
    env: { CHIRPSTACK_PROFILE_KIWI: 'profile-kiwi' },
  });
  expectCondition(
    kiwiMsg && kiwiMsg.formattedData && kiwiMsg.formattedData.devEui === 'A8404101FD5ECF41',
    'Kiwi legacy simulator payloads without deviceInfo are accepted',
    'Kiwi legacy simulator payload was rejected'
  );
  expectCondition(
    kiwiMsg.formattedData.readings.input5_frequency === 4330
      && kiwiMsg.formattedData.readings.input6_frequency === 2820,
    'Kiwi legacy simulator input frequencies are mapped to Watermark readings',
    'Kiwi legacy simulator input frequencies were not preserved'
  );
})().catch((error) => {
  fail(`failed to execute Kiwi simulator fixture: ${error.message}`);
}));

// F83-V1 (required): a call-site-level proof, through this file's own
// execution sandbox, that the write path still runs even when the
// uplink-dedup guard itself is broken. Two independent failure shapes:
// (a) osi-lib hands back a shape-drifted module (`{ value: {} }`, no
// isDuplicateUplink function at all -- the call site's typeof guard must
// skip calling it, never throw "not a function"); (b) isDuplicateUplink IS
// a function but throws when called (the call site's own try/catch must
// swallow it). Either way, kiwiMsg.formattedData must still be populated --
// proving the message was not silently dropped.
pendingChecks.push((async () => {
  const kiwiFixture = {
    payload: {
      deviceProfileName: 'Kiwi Simulator',
      devEui: 'a8404101fd5ecf43',
      deviceName: 'F83-V1 shape-drift fixture',
      time: '2026-05-17T10:00:00.000Z',
      deduplicationId: 'f83-v1-shape-drift',
      fCnt: 7,
      object: { input5_frequency: 4330, input6_frequency: 2820 },
    },
  };
  const shapeDriftedOsiLib = { require: (name) => (name === 'uplink-dedup' ? { ok: true, value: {} } : { ok: false, error: 'unexpected' }) };
  const kiwiMsgShapeDrift = await executeFunctionNodeById('81c98fb07344a787', kiwiFixture, {
    env: { CHIRPSTACK_PROFILE_KIWI: 'profile-kiwi' },
    scope: { osiLib: shapeDriftedOsiLib },
  });
  expectCondition(
    kiwiMsgShapeDrift && kiwiMsgShapeDrift.formattedData && kiwiMsgShapeDrift.formattedData.devEui === 'A8404101FD5ECF43',
    'F83-V1: a shape-drifted uplink-dedup module ({ value: {} }, no isDuplicateUplink function) never blocks the write',
    'F83-V1 REGRESSION: a shape-drifted uplink-dedup module dropped the uplink instead of writing it'
  );

  const throwingOsiLib = {
    require: (name) => (name === 'uplink-dedup'
      ? { ok: true, value: { isDuplicateUplink: () => { throw new Error('injected: uplink-dedup guard is broken'); } } }
      : { ok: false, error: 'unexpected' }),
  };
  const kiwiMsgThrows = await executeFunctionNodeById('81c98fb07344a787', kiwiFixture, {
    env: { CHIRPSTACK_PROFILE_KIWI: 'profile-kiwi' },
    scope: { osiLib: throwingOsiLib },
  });
  expectCondition(
    kiwiMsgThrows && kiwiMsgThrows.formattedData && kiwiMsgThrows.formattedData.devEui === 'A8404101FD5ECF43',
    'F83-V1: an uplink-dedup guard that throws when called never blocks the write (fails open, not closed)',
    'F83-V1 REGRESSION: a throwing uplink-dedup guard dropped the uplink instead of writing it'
  );
})().catch((error) => {
  fail(`failed to execute F83-V1 call-site fail-open fixtures: ${error.message}`);
}));

pendingChecks.push((async () => {
  const lsn50Msg = await executeFunctionNodeById('lsn50-decode-fn', {
    payload: {
      deviceInfo: {
        deviceProfileName: 'Dragino LSN50',
        deviceProfileId: 'profile-lsn50',
        devEui: 'a8404101fd5ecf42',
      },
      time: '2026-05-17T10:00:00.000Z',
      data: 'raw',
      object: {
        TempC1: 22.4,
        BatV: 3.55,
      },
    },
  }, {
    env: { CHIRPSTACK_PROFILE_LSN50: 'profile-lsn50' },
    scope: {
      dendro: {
        decodeRawAdcPayload: () => ({
          modeCode: 1,
          tempC1: null,
          batV: 3.5,
          adcCh0V: 1.1,
          adcCh1V: 1.2,
          adcCh4V: 1.3,
        }),
        lsn50ModeLabel: () => 'MOD1 ADC',
        toFiniteNumber: (value) => {
          const numeric = Number(value);
          return Number.isFinite(numeric) ? numeric : null;
        },
      },
    },
  });
  expectCondition(
    lsn50Msg && lsn50Msg.formattedData && lsn50Msg.formattedData.tempC1 === 22.4,
    'LSN50 object temperature is not overwritten by null raw decode temperature',
    'LSN50 object temperature was overwritten by null raw decode temperature'
  );
})().catch((error) => {
  fail(`failed to execute LSN50 temp merge fixture: ${error.message}`);
}));

for (const route of requiredHttpRoutes) {
  const node = flows.find((candidate) => candidate.type === 'http in' && candidate.url === route);
  if (!node) {
    fail(`missing HTTP route ${route}`);
  } else {
    console.log(`OK route ${route}`);
  }
}

for (const name of requiredFunctionNodes) {
  const node = findNodeByName(name);
  if (!node) {
    fail(`missing function node ${name}`);
    continue;
  }
  try {
    new vm.Script(`(async function(msg,node,flow,env,context,global,get,set){${node.func}\n})`);
    console.log(`OK compile ${name}`);
  } catch (error) {
    fail(`function node ${name} does not compile: ${error.message}`);
  }
}

for (const id of ['9b3afb405207302e', '5f0d2b7e9b9b1b3a']) {
  const n = flows.find((x) => x.id === id);
  if (!n) { fail(`time-integrity node ${id} missing`); continue; }
  try {
    new vm.Script(`(async function(msg,node,flow,env,context,global,get,set){${n.func}\n})`);
    console.log(`OK compile ${id} (${n.name})`);
  } catch (error) {
    fail(`function node ${id} (${n.name}) does not compile: ${error.message}`);
  }
}

// Global check: any function node that calls into a Node.js core module OR a
// project-registered Node-RED setting module must have the symbol available at
// runtime — either declared in the node's `libs` array, locally bound via
// `const X = global.get('X')`, locally bound via `const X = require('X')`, or
// bound from a checked osiLib loader result (`const X = xLoad.value`).
// Without one of those, the symbol is undefined and the function throws
// `ReferenceError: <module> is not defined`.
//
// History of why this guard exists:
// - `get-actuations-auth` (osi-os#7 follow-up) shipped with crypto.* calls but
//   an empty `libs` array. SPA's axios interceptor treats the resulting 401 as
//   auth expiry and silently logs the user out.
// - `get-actuations-query` (same slice) then shipped with osiDb.Database calls
//   but an empty `libs` array, surfacing as HTTP 500 "DB error: osiDb is not
//   defined" on the dashboard panel.
//
// The guard list below mirrors every distinct `libs` (var, module) declaration
// already in use across the deployed flows.json. If you add a new module to
// settings.js / functionGlobalContext, add it here too.
const GUARDED_MODULE_VARS = [
  // Node.js core
  'crypto', 'fs', 'path', 'os', 'net', 'http', 'https', 'url',
  // Project-registered helpers (settings.js functionGlobalContext)
  'osiDb', 'osiCloudHttp', 'chameleon', 'dendro', 'chirpstack', 'bcrypt', 'sqlite3', 'osiLib',
  'osiJournal', 'osiCommandLedger',
];
for (const node of flows) {
  if (node.type !== 'function') continue;
  const body = String(node.func || '');
  if (!body) continue;
  const osiLibPolicy = TASK9_OSI_LIB_NODE_POLICIES[node.id];
  if (osiLibPolicy) {
    const audit = auditOsiLibBindings(node, osiLibPolicy.bindings);
    if (!audit.ok) {
      fail(`function node ${node.name || node.id} failed its reviewed osiLib source policy: ${audit.errors.join('; ')}`);
    }
    continue;
  }
  const declaredLibs = new Set((node.libs || []).map((entry) => String(entry?.var || '').trim()).filter(Boolean));
  for (const mod of GUARDED_MODULE_VARS) {
    const usagePattern = new RegExp(`(?:^|[^A-Za-z0-9_$])${mod}\\.[A-Za-z_$][A-Za-z0-9_$]*\\s*\\(`);
    if (!usagePattern.test(body)) continue;
    if (declaredLibs.has(mod)) continue;
    // Accept locally-bound aliases: `const X = global.get('X')` or `require('X')`.
    const localBindPattern = new RegExp(
      `(?:const|let|var)\\s+${mod}\\s*=\\s*(?:global\\.get\\(['"]${mod}['"]\\)|require\\(['"]${mod}['"]\\))`,
    );
    if (localBindPattern.test(body)) continue;
    fail(`function node ${node.name || node.id} uses ${mod}.* but does not declare ${mod} in libs nor bind it locally (would throw ReferenceError at runtime)`);
  }
}
console.log('OK every function node that uses a guarded module has it bound');
// Bare-require ratchet (refactor-program 1.A1, spec §D): no function node may
// bare-require a non-builtin. Scan logic + test vectors live in
// scripts/flows-bare-require-scan.js; canonical flows only (profile parity
// guarantees the mirror is byte-identical).
const { scanFunctionNodes } = require('./flows-bare-require-scan');
for (const finding of scanFunctionNodes(flows)) {
  fail(`function node ${finding.node} bare-requires '${finding.spec}' — load via osiLib.require(...) declared in libs (see docs/superpowers/specs/2026-07-07-osi-lib-loader-design.md)`);
}
console.log('OK no function node bare-requires a non-builtin module');
expectIncludes('History Rollup Tick', 'osiHistory.runRollupJob', 'calls the helper rollup job');
expectIncludes('History API Router', 'osiHistory.buildZoneExportCsv', 'builds the zone CSV export via the helper');

const bootstrapInject = flows.find((node) => node.id === 'sync-bootstrap-inject');
if (!bootstrapInject) {
  fail('missing sync-bootstrap-inject node');
} else if (bootstrapInject.repeat !== '21600') {
  fail(`unexpected sync bootstrap repeat interval: ${bootstrapInject.repeat}`);
} else {
  console.log('OK bootstrap repeat 21600');
}

const refreshInject = flows.find((node) => node.id === 'sync-refresh-inject');
if (!refreshInject) {
  fail('missing sync-refresh-inject node');
} else if (refreshInject.repeat !== '3600') {
  fail(`unexpected sync refresh repeat interval: ${refreshInject.repeat}`);
} else {
  console.log('OK refresh repeat 3600');
}

const bootstrapNode = findNodeByName('Build Cloud Bootstrap');
if (bootstrapNode) {
  for (const key of ['sensorData', 'dendroReadings', 'chameleonReadings', 'dendroDaily', 'zoneRecommendations', 'zoneEnvironments', 'zoneAgronomy', 'gatewayLocations', 'irrigationEvents']) {
    if (!bootstrapNode.func.includes(`${key}:`) && !bootstrapNode.func.includes(`${key},`) && !bootstrapNode.func.includes(`const ${key} =`)) {
      fail(`bootstrap payload missing ${key}`);
    } else {
      console.log(`OK bootstrap includes ${key}`);
    }
  }
}
// Zone-day rain quality: the bootstrap and force-sync zoneEnvironments SELECTs name
// the five quality columns, and the reasons travel as a parsed JSON array.
for (const id of ['sync-bootstrap-build', 'sync-force-build']) {
  const node = flows.find((entry) => entry.id === id);
  const func = String(node?.func || '');
  const start = func.indexOf('const zoneEnvironments = await q([');
  const end = start >= 0 ? func.indexOf("].join('\\n'));", start) : -1;
  const query = start >= 0 && end > start ? func.slice(start, end) : '';
  if (!query) {
    fail(`${id} zoneEnvironments query not found`);
    continue;
  }
  for (const column of ['sync_version', 'rain_coverage', 'rain_selected_deveui', 'rain_policy_version', 'rain_quality_reasons', 'rain_received_mm']) {
    if (!query.includes(`'  ze.${column}`)) fail(`${id} zoneEnvironments SELECT missing ze.${column}`);
    else console.log(`OK ${id} zoneEnvironments SELECT names ze.${column}`);
  }
  if (!func.includes('JSON.parse(ze.rain_quality_reasons)') || !func.includes('ze.rain_quality_reasons = null;')) {
    fail(`${id} zoneEnvironments rain_quality_reasons is not parsed to an array (null on failure)`);
  } else {
    console.log(`OK ${id} zoneEnvironments rain_quality_reasons parsed to an array`);
  }
}

expectIncludes('Validate & decode token', 'const auth = verifyBearer', 'uses decoded local auth');
expectIncludes('Validate & decode token', 'function allowPrivateTargets()', 'supports a private-target maintenance override');
expectIncludes('Validate & decode token', 'ALLOW_PRIVATE_SERVER_URLS', 'accepts the runtime private-target override flag');
expectIncludes('Validate & decode token', 'ALLOW_INSECURE_SERVER_URL', 'accepts the legacy runtime private-target override flag');
expectIncludes('Validate & decode token', 'allow_private_target', 'accepts the persisted UCI private-target override flag');
expectIncludes('Validate & decode token', "normalizeGatewayDeviceEui(env.get('DEVICE_EUI'))", 'uses the canonical runtime gateway identity');
expectIncludes('Validate & decode token', "env.get('DEVICE_EUI_CONFIDENCE')", 'reads runtime gateway identity confidence');
expectIncludes('Validate & decode token', "state.set('al_gateway_device_eui_source'", 'stores resolved gateway identity metadata in link flow state');
expectIncludes('Validate & decode token', "state.set('al_gateway_device_eui_confidence'", 'stores resolved gateway identity confidence in link flow state');
expectIncludes('Validate & decode token', 'Gateway identity is not ready yet. Wait for ChirpStack gateway detection before linking.', 'blocks account linking while gateway identity remains provisional');
expectExcludes('Validate & decode token', "gateway/([0-9A-Fa-f]{16})/event/", 'ad hoc ChirpStack log gateway probing');
expectExcludes('Validate & decode token', "chirpstack-concentratord.@sx1302[0].gateway_id", 'ad hoc concentratord gateway probing');
expectExcludes('Validate & decode token', "uci -q get osi-server.cloud.device_eui 2>/dev/null || true", 'ad hoc UCI gateway probing');
expectExcludes('Validate & decode token', "/sys/class/net/eth0/address", 'ad hoc MAC-derived gateway probing');
expectIncludes('Handle server auth response', 'statusCode >= 400 && statusCode < 500', 'maps remote auth failures away from 401');
expectIncludes('Handle server auth response', "requiredFieldErrors.push('sync token')", 'requires sync token on successful link');
expectIncludes('Handle server auth response', "requiredFieldErrors.push('offline verifier')", 'requires offline verifier on successful link');
expectIncludes('Handle server auth response', "requiredFieldErrors.push('MQTT password')", 'requires MQTT password on successful link');
expectIncludes('Handle server auth response', "requiredFieldErrors.push('MQTT broker URL')", 'requires MQTT broker URL on successful link');
expectIncludes('Handle server auth response', 'const mqttPassword = String(data.mqttPassword || data.mqtt_password || \'\').trim();', 'accepts MQTT credentials from local-sync');
expectIncludes('Handle server auth response', "flow.set('al_mqtt_password', mqttPassword);", 'stores MQTT password from local-sync');
expectIncludes('Handle server auth response', "flow.set('al_mqtt_broker_url', mqttBrokerUrl);", 'stores MQTT broker URL from local-sync');
expectIncludes('Handle server auth response', 'function extractHostFromAbsoluteUrl(value)', 'uses a runtime-compatible MQTT URL parser');
expectIncludes('Handle server auth response', "const match = text.match(new RegExp('^[a-z][a-z0-9+.-]*://([^/?#]+)', 'i'));", 'falls back to regex host extraction when URL is unavailable');
expectExcludes('Handle server auth response', 'new URL(mqttBrokerUrl);', 'a direct MQTT broker URL constructor check that can fail on older runtimes');
expectExcludes('Handle server auth response', 'UPDATE users SET server_username', 'direct linked-account DB mutation');
expectIncludes('Build server auth request', 'deviceEuis,', 'sends local device claims in the authenticated local-sync request');
expectIncludes('Build server auth request', "new osiDb.Database('/data/db/farming.db')", 'loads local device claims before cloud linking');
expectIncludes('Build server auth request', 'Gateway identity is not configured yet', 'fails locally when no canonical gateway EUI is available');
expectIncludes('Build server auth request', 'Gateway identity is not ready yet. Wait for ChirpStack gateway detection before linking.', 'fails linking while gateway identity remains provisional');
expectIncludes('Build server auth request', 'localUserUuid', 'sends the local user UUID for linked-auth targeting');
expectIncludes('Build server auth request', 'localUsernameSnapshot', 'sends the local username snapshot for linked-auth targeting');
expectIncludes('Build server auth request', 'edgeBuildVersion', 'sends the edge build version during local-sync');
expectIncludes('Build server auth request', 'syncCapabilities', 'advertises linked-auth sync capabilities during local-sync');
expectIncludes('Build server auth request', "const syncCapabilities = reportedSyncCapabilities({ conditionalIrrigation: replicationLoad, zoneCommands: osiLib.require('zone-commands') });", 'builds the advertised list through the shared capability builder from literal module probes');
// The capability tokens live in the helper's SYNC_CAPABILITY_BASE (shared by
// the link request and, via their wiring, the bootstrap and force builders).
for (const capability of [
  'linked_auth_sync_v1', 'force_edge_sync_v1', 'entity_name_commands_v1', 'zone_config_weather_source_v1',
  'zone_config_stage_started_on_v1', 'watermark_v1', 'chameleon_config_commands_v1', 'device_soil_depth_commands_v1',
  'zone_apply_versioned_v1',
]) {
  if (!accountLinkSource.includes(`'${capability}'`)) fail(`Build server auth request must advertise ${capability} through the shared capability list`);
  else console.log(`OK Build server auth request advertises ${capability} through the shared capability list`);
}
expectIncludes('Handle server auth response', "const claimed = Array.isArray(data.claimed)", 'accepts claimed device results directly from local-sync');
expectIncludes('Handle server auth response', 'offlineVerifierVersion', 'requires and stores the offline verifier version from local-sync');
// #766: the status query (named columns, no secrets) and the formatter live in
// osi-installation-helper.
// scripts/test-unlink-stops-cloud-reporting.js drives both nodes end to end.
expectIncludes('Decode token & build query', 'statusLoad.value.ACCOUNT_LINK_STATUS_SQL', 'loads the account-link status row from osi-installation-helper');
expectFileIncludes('osi-installation-helper/index.js', accountLinkSource, "'COALESCE(server_offline_verifier_version, 0) AS server_offline_verifier_version, '", 'loads linked-auth verifier metadata for account-link status');
expectFileIncludes('osi-installation-helper/index.js', accountLinkSource, "CASE WHEN TRIM(COALESCE(server_offline_verifier, '')) <> '' THEN 1 ELSE 0 END AS has_offline_verifier", 'reports verifier presence, not the verifier, in account-link status');
expectIncludes('Format status response', 'load.value.accountLinkStatusResponse({ msg, env })', 'formats account-link status in osi-installation-helper');
expectFileIncludes('osi-installation-helper/index.js', accountLinkSource, 'const offlineVerifierVersion = Number(user.server_offline_verifier_version || 0) || 0;', 'reads linked-auth verifier metadata for account-link status');
expectFileIncludes('osi-installation-helper/index.js', accountLinkSource, 'linkedAuthPackageValid: linkedAuthPackageValid,', 'reports linked-auth package validity in account-link status');
expectFileIncludes('osi-installation-helper/index.js', accountLinkSource, 'linkedAuthRepairRequired: linkedAuthRepairRequired,', 'reports linked-auth repair requirements in account-link status');
expectFileIncludes('osi-installation-helper/index.js', accountLinkSource, "linkedAuthRepairRequired ? 'repair_required'", 'downgrades stale linked-auth state in account-link status');
expectIncludes('Build Sync State', 'lastMirroredEventAt', 'returns the last mirrored sync event timestamp');
expectIncludes('Build Sync State', 'dbHealth: {', 'returns a DB health block in sync state');
expectIncludes('Build Sync State', "journalMode: helperHealth.journalMode || null", 'returns SQLite journal mode in sync state');
expectIncludes('Build Sync State', "quickCheck: quickCheck.status", 'returns quick-check status in sync state');
expectIncludes('Build Sync State', "lastError: helperHealth.lastError || null", 'returns helper DB errors in sync state');
expectIncludes('Build Sync State', 'let _db;', 'keeps DB close handling safe when auth fails before DB open');
expectIncludes('Build Sync State', 'const statusCode = Number(e.statusCode || e.status || 500) || 500;', 'preserves auth error status codes in sync state responses');
expectIncludes('Build Sync State', "statusCode === 401\n    ? { message: 'Unauthorized' }", 'returns a bounded 401 response for unauthenticated sync state requests');
expectIncludes('Build Sync State', 'linkedAuthPackageValid', 'reports linked-auth package validity in sync state');
expectIncludes('Build Sync State', 'linkedAuthRepairRequired', 'reports linked-auth repair requirements in sync state');
expectIncludes('Build Sync State', 'delivered_at IS NULL AND rejected_at IS NULL', 'excludes terminal rejected outbox events from pending outbox count');
expectIncludes('Build Sync State', 'migrationCandidateSources', 'reports gateway migration candidate sources in sync state');
expectIncludes('Build Sync State', 'rejectedMigrationCandidates', 'reports rejected gateway migration candidates in sync state');
expectIncludes('Finalize linked account state', 'UPDATE users SET server_username = ?', 'commits linked-account DB state only after MQTT persistence');
expectIncludes('Finalize linked account state', "auth_mode = ?", 'finalizes linked auth mode explicitly');
expectIncludes('Finalize linked account state', 'server_offline_verifier_version = ?', 'persists the synced offline verifier version locally');
expectIncludes('Finalize linked account state', 'last_auth_sync_status = ?', 'marks linked auth as up to date after local-sync finalization');
expectIncludes('Finalize linked account state', 'return [null, msg];', 'can stop before reporting link success');
expectIncludes('Finalize linked account state', 'finalizePeerContextTx', 'persists sync_link_state through the shared transactional replication seam');
expectIncludes('Finalize linked account state', 'normalizeGatewayDeviceEui', 'linked account state normalizes gateway EUI');
expectIncludes('Finalize linked account state', "flow.set('account_linked', true)", 'sets account_linked flow flag on successful account link');
expectIncludes('Clear linked account state', 'UPDATE sync_link_state', 'marks sync_link_state unlinked during unlink');
expectIncludes('Clear linked account state', 'linked=0', 'clears sync_link_state linked flag during unlink');
expectIncludes('Clear linked account state', 'server_url=NULL', 'unlink clears sync_link_state server URL');
expectIncludes('Clear linked account state', 'gateway_device_eui=NULL', 'unlink clears sync_link_state gateway identity');
expectIncludes('Clear linked account state', "flow.set('account_linked', false)", 'clears account_linked flow flag during unlink');
expectIncludes('Set Download Headers', 'Database download is disabled', 'keeps database download disabled');
expectIncludes('Lookup Auth User', 'ORDER BY CASE WHEN username = ?', 'prefers local username matches');
expectIncludes('Process Result', 'Multiple accounts match this username', 'rejects ambiguous linked logins');
expectIncludes('Process Result', "osiLib.require('scope')", 'loads the shared authentication secret helper');
expectIncludes('Process Result', 'resolveAuthSecret', 'uses the shared persisted local auth secret implementation');
expectIncludes('Process Result', "env.get('LINK_GATEWAY_DEVICE_EUI')", 'uses the linked gateway identity captured at account-link time');
expectIncludes('Process Result', 'decodeGatewayDeviceEuiFromSyncToken', 'falls back to the gateway encoded into the sync token');
expectIncludes('Process Result', "env.get('DEVICE_EUI')", 'uses canonical runtime gateway identity only as a last resort');
expectExcludes('Process Result', "gateway/([0-9A-Fa-f]{16})/event/", 'ad hoc ChirpStack log gateway probing during linked login');
expectExcludes('Process Result', "chirpstack-concentratord.@sx1302[0].gateway_id", 'ad hoc concentratord gateway probing during linked login');
expectExcludes('Process Result', "uci -q get osi-server.cloud.device_eui 2>/dev/null || true", 'ad hoc UCI gateway probing during linked login');
expectExcludes('Process Result', "/sys/class/net/eth0/address", 'ad hoc MAC-derived gateway probing during linked login');
expectIncludes('Route Command', "var valveTargetEui = String(cmd.deviceEui || cmd.device_eui || cmd.devEui || '').trim().toUpperCase();", 'normalizes valve commands from deviceEui, device_eui or devEui');
expectIncludes('Route Command', 'device: { devEui: valveTargetEui }', 'routes normalized valve commands to the STREGA actuator path');
expectIncludes('Route Command', "commandType === 'SYNC_LINKED_AUTH'", 'routes linked-auth sync commands through the special command handler');
expectIncludes('Route Command', "commandType === 'FORCE_EDGE_SYNC'", 'routes force-edge-sync commands through the special command handler');
expectIncludes('CS Register Device', 'chirpstack.createProvisioningClientFromEnv(env)', 'uses shared ChirpStack provisioning helper');
expectIncludes('CS Register Device', 'ensureDeviceProvisioned', 'provisions devices through gRPC helper');
expectExcludes('CS Register Device', '/api/devices', 'legacy ChirpStack REST device endpoint');
expectIncludes('CS Register (cloud cmd)', 'chirpstack.createProvisioningClientFromEnv(env)', 'uses shared ChirpStack provisioning helper');
expectIncludes('CS Register (cloud cmd)', 'ensureDeviceProvisioned', 'provisions cloud-triggered devices through gRPC helper');
expectExcludes('CS Register (cloud cmd)', '/api/devices', 'legacy ChirpStack REST device endpoint');
expectIncludes('CS Register (cloud cmd)', "commandType === 'SYNC_LINKED_AUTH'", 'handles linked-auth sync commands');
expectIncludes('CS Register (cloud cmd)', "commandType === 'FORCE_EDGE_SYNC'", 'handles force-edge-sync commands');
expectIncludes('CS Register (cloud cmd)', 'localUserUuid', 'targets linked-auth sync by local user UUID first');
expectIncludes('CS Register (cloud cmd)', 'STALE_IGNORED', 'acknowledges stale linked-auth versions without downgrading local auth');
expectIncludes('CS Register (cloud cmd)', 'ALREADY_APPLIED', 'treats duplicate linked-auth commands as idempotent');
expectIncludes('CS Register (cloud cmd)', 'server_offline_verifier_version', 'stores the linked-auth verifier version locally');
expectIncludes('CS Register (cloud cmd)', 'last_auth_sync_status', 'tracks linked-auth apply status locally');
expectIncludes('CS Register (cloud cmd)', 'forceSyncQueued', 'reports queued force-sync requests in the special-command ACK state');
expectIncludes('CS Register (cloud cmd)', 'SENSECAP_S2120', 'preserves cloud SenseCAP registration mapping');
expectIncludes('CS Register (cloud cmd)', 'CHIRPSTACK_PROFILE_S2120', 'maps cloud SenseCAP registration to the SenseCAP ChirpStack profile');
expectIncludes('Build Special Command ACK', 'msg.specialAck', 'formats special command acknowledgments from structured state');
expectIncludes('Build Special Command ACK', 'authSyncOutcome', 'includes linked-auth apply outcomes in the ACK payload');
expectIncludes('Build Special Command ACK', 'forceSyncQueued', 'includes force-sync queue state in the ACK payload');
expectIncludes('Sync Init Schema + Triggers', 'AFTER INSERT ON dendrometer_daily', 'emits dendro daily outbox rows from dendrometer_daily');
expectIncludes('Sync Init Schema + Triggers', 'AFTER UPDATE ON dendrometer_daily', 'updates dendro daily outbox rows from dendrometer_daily');
expectSyncInitDevicesRebuildForeignKeyFence();
expectIncludes('Sync Init Schema + Triggers', 'COALESCE(server_username, username)', 'emits linked cloud usernames in device outbox events');
expectIncludes('Sync Init Schema + Triggers', 'ALTER TABLE devices ADD COLUMN strega_model TEXT', 'adds the STREGA model metadata column');
expectIncludes('Sync Init Schema + Triggers', "'current_state', NEW.current_state", 'mirrors STREGA current state changes into device outbox events');
expectIncludes('Sync Init Schema + Triggers', "'target_state', NEW.target_state", 'mirrors STREGA target state changes into device outbox events');
expectIncludes('Sync Init Schema + Triggers', "'strega_model', NEW.strega_model", 'mirrors STREGA model changes into device outbox events');
expectIncludes('Sync Init Schema + Triggers', 'CREATE TABLE IF NOT EXISTS gateway_locations', 'creates the gateway GPS mirror table');
expectIncludes('Sync Init Schema + Triggers', 'trg_gateway_locations_outbox_ai', 'creates the gateway GPS insert trigger');
expectIncludes('Sync Init Schema + Triggers', 'GATEWAY_LOCATION_UPSERTED', 'emits gateway GPS sync events');
expectIncludes('Sync Init Schema + Triggers', 'ALTER TABLE irrigation_zones ADD COLUMN area_m2 REAL', 'adds shared zone area config');
expectIncludes('Sync Init Schema + Triggers', 'ALTER TABLE irrigation_zones ADD COLUMN irrigation_efficiency_pct REAL', 'adds shared irrigation efficiency config');
expectIncludes('Sync Init Schema + Triggers', 'ALTER TABLE irrigation_zones ADD COLUMN prediction_card_enabled INTEGER DEFAULT 0', 'adds the synced prediction-card flag to zones');
expectIncludes('Sync Init Schema + Triggers', 'ALTER TABLE users ADD COLUMN server_offline_verifier_version INTEGER DEFAULT 0', 'adds the linked-auth verifier version column to users');
expectIncludes('Sync Init Schema + Triggers', 'ALTER TABLE users ADD COLUMN last_auth_sync_at TEXT', 'adds the linked-auth last-sync timestamp column to users');
expectIncludes('Sync Init Schema + Triggers', 'ALTER TABLE users ADD COLUMN last_auth_sync_status TEXT', 'adds the linked-auth status column to users');
expectIncludes('Sync Init Schema + Triggers', 'ALTER TABLE users ADD COLUMN last_auth_sync_error TEXT', 'adds the linked-auth error column to users');
expectIncludes('Sync Init Schema + Triggers', "UPDATE users SET last_auth_sync_status = 'up_to_date'", 'backfills linked server users with an up-to-date auth status');
expectIncludes('Sync Init Schema + Triggers', "UPDATE users SET last_auth_sync_status = 'repair_required'", 'marks invalid linked-auth packages for repair during sync init');
expectIncludes('Sync Init Schema + Triggers', "const gatewaySql = /^[0-9A-F]{16}$/.test(gateway)", 'uses a canonical gateway-or-NULL SQL fallback during sync init');
expectIncludes('Sync Init Schema + Triggers', 'ALTER TABLE device_data ADD COLUMN rain_mm_per_10min REAL', 'adds normalized rain telemetry storage');
expectIncludes('Sync Init Schema + Triggers', 'ALTER TABLE device_data ADD COLUMN flow_liters_per_10min REAL', 'adds normalized flow telemetry storage');
expectIncludes('Sync Init Schema + Triggers', 'ALTER TABLE device_data ADD COLUMN bat_pct REAL', 'adds STREGA battery percentage storage');
expectIncludes('Sync Init Schema + Triggers', "'area_m2', NEW.area_m2", 'mirrors zone area changes into zone sync events');
expectIncludes('Sync Init Schema + Triggers', "'irrigation_efficiency_pct', NEW.irrigation_efficiency_pct", 'mirrors irrigation efficiency changes into zone sync events');
expectIncludes('Sync Init Schema + Triggers', "'prediction_card_enabled', COALESCE(NEW.prediction_card_enabled, 0)", 'mirrors prediction-card changes into zone sync events');
expectIncludes('Sync Init Schema + Triggers', 'COALESCE(NEW.prediction_card_enabled,0) <> COALESCE(OLD.prediction_card_enabled,0)', 'queues outbox events when the prediction-card flag changes');
expectIncludes('Sync Init Schema + Triggers', "COALESCE(NEW.weather_source,'auto') <> COALESCE(OLD.weather_source,'auto')", 'queues a zone config event when only the weather provider changes (0065)');
expectIncludes('Sync Init Schema + Triggers', "CASE WHEN COALESCE(NEW.weather_source,'auto') <> 'auto' OR OLD.weather_source IS NOT NEW.weather_source THEN json_patch(", 'includes the zone weather provider in the payload only when it is not auto or changed in this update, never null otherwise (0065, review I1)');
expectIncludes('Sync Init Schema + Triggers', "json_object('weather_source', COALESCE(NEW.weather_source,'auto'))", 'carries the zone weather provider by patching it into the payload under that rule (0065, review I1)');
expectIncludes('Sync Init Schema + Triggers', "'stage_started_on', NEW.stage_started_on", 'carries the stage start date in every zone sync event (0066)');
expectIncludes('Sync Init Schema + Triggers', "COALESCE(NEW.stage_started_on,'') <> COALESCE(OLD.stage_started_on,'')", 'queues a zone config event when only the stage start date changes (0066)');
expectTriggerIncludes('seed-blank.sql', seedSqlSource, 'trg_sync_zones_outbox_au', "'stage_started_on', NEW.stage_started_on", 'stage start date in the zone payload (0066)');
expectTriggerIncludes('seed-blank.sql', seedSqlSource, 'trg_sync_zones_outbox_au', "COALESCE(NEW.stage_started_on,'') <> COALESCE(OLD.stage_started_on,'')", 'stage start date change detection (0066)');
expectIncludesById('get-zones-query', 'iz.stage_started_on', 'the zone list reads the stage start date');
expectIncludesById('get-zones-response', 'stage_started_on: r.stage_started_on || null', 'the zone list returns the stage start date');
expectIncludesById('zone-config-fn', 'stageStartedOn must be YYYY-MM-DD or null', 'refuses a start date that is not a calendar date');
expectIncludesById('zone-config-fn', 'SELECT id,name,timezone FROM irrigation_zones', 'reads the zone timezone for the zone-local today');
expectIncludesById('zone-config-fn', 'THEN stage_started_on ELSE', 'starts a changed stage on the zone-local today (plan review E2 I2)');
expectIncludesById('get-zones-query', 'iz.weather_source', 'the zone list reads the zone weather provider');
expectIncludesById('get-zones-response', "weather_source: r.weather_source || 'auto'", 'the zone list returns the zone weather provider');
expectIncludesById('get-zones-response', 'weather_source_default: weatherSourceDefault', 'the zone list returns the provider auto resolves to on this gateway');
expectIncludes('Sync Init Schema + Triggers', 'CREATE TABLE IF NOT EXISTS sync_link_state', 'creates sync link state table at runtime');
expectIncludes('Sync Init Schema + Triggers', 'UPDATE irrigation_events SET event_uuid =', 'backfills stable irrigation event UUIDs at runtime');
expectIncludes('Sync Init Schema + Triggers', 'CREATE TRIGGER trg_sync_irrigation_events_uuid_ai', 'creates stable irrigation event UUID trigger at runtime');
expectFileIncludes('seed-blank.sql', seedSqlSource, 'idx_irrigation_events_event_uuid', 'irrigation events have stable sync identity');
expectFileIncludes('seed-blank.sql', seedSqlSource, 'trg_sync_irrigation_events_uuid_ai', 'fresh DBs create stable irrigation event UUIDs');
const syncInitSource = String(findNodeByName('Sync Init Schema + Triggers')?.func || '');
for (const triggerName of [
  'trg_sync_zones_outbox_au',
  'trg_sync_devices_outbox_au',
  'trg_sync_schedules_outbox_au',
  'trg_gateway_locations_outbox_ai',
  'trg_gateway_locations_outbox_au',
]) {
  expectFileIncludes('seed-blank.sql', seedSqlSource, triggerName, `defines ${triggerName}`);
  expectTriggerIncludes('seed-blank.sql', seedSqlSource, triggerName, "WHERE peer_node = 'cloud' AND linked = 1", 'cloud link gate');
  expectTriggerIncludes('Sync Init Schema + Triggers', syncInitSource, triggerName, "WHERE peer_node = 'cloud' AND linked = 1", 'cloud link gate');
}
expectFileIncludes('seed-blank.sql', seedSqlSource, 'sync_link_state', 'link-gates sync triggers');
// 0067 (daily agronomy parity, plan E4): migration-owned, so the seed carries them and
// the boot node does not; they stay out of the runtime-trigger loop below.
for (const triggerName of ['trg_dp_zone_agronomy_outbox_ai', 'trg_dp_zone_agronomy_outbox_au']) {
  expectFileIncludes('seed-blank.sql', seedSqlSource, triggerName, `defines ${triggerName}`);
  expectTriggerIncludes('seed-blank.sql', seedSqlSource, triggerName, "WHERE peer_node = 'cloud' AND linked = 1", 'cloud link gate');
  expectTriggerIncludes('seed-blank.sql', seedSqlSource, triggerName, 'WHERE id = NEW.zone_id AND deleted_at IS NULL AND zone_uuid IS NOT NULL', 'zone UUID guard');
  expectTriggerIncludes('seed-blank.sql', seedSqlSource, triggerName, "'ZONE_AGRONOMY_UPSERTED'", 'emits ZONE_AGRONOMY_UPSERTED');
  expectExcludes('Sync Init Schema + Triggers', triggerName, `leaves the migration-owned ${triggerName} to 0067`);
}
// 0084 (E5, schedule insert outbox): migration-owned insert twin of the
// boot-managed trg_sync_schedules_outbox_au, so the seed carries it and the
// boot node does not.
for (const triggerName of ['trg_sync_schedules_outbox_ai']) {
  expectFileIncludes('seed-blank.sql', seedSqlSource, triggerName, `defines ${triggerName}`);
  expectTriggerIncludes('seed-blank.sql', seedSqlSource, triggerName, "WHERE peer_node = 'cloud' AND linked = 1", 'cloud link gate');
  expectTriggerIncludes('seed-blank.sql', seedSqlSource, triggerName, "COALESCE(NEW.sync_version, 0) > 0", 'defaults-trigger partition guard (version)');
  expectTriggerIncludes('seed-blank.sql', seedSqlSource, triggerName, 'NEW.response_mode IS NOT NULL', 'defaults-trigger partition guard (response_mode)');
  expectTriggerIncludes('seed-blank.sql', seedSqlSource, triggerName, "'SCHEDULE_UPSERTED'", 'emits SCHEDULE_UPSERTED');
  expectExcludes('Sync Init Schema + Triggers', triggerName, `leaves the migration-owned ${triggerName} to 0084`);
}
expectIncludes('Build Cloud Bootstrap', 'FROM zone_daily_agronomy za', 'includes the daily agronomy record in bootstrap snapshots');
expectIncludes('Build Cloud Bootstrap', "'LIMIT 1000'", 'bounds the daily agronomy snapshot at 1,000 rows');
for (const triggerName of [
  'trg_dp_device_data_outbox_ai',
  'trg_dp_chameleon_readings_outbox_ai',
  'trg_dp_dendro_readings_outbox_ai',
  'trg_dp_dendro_daily_outbox_ai',
  'trg_dp_dendro_daily_outbox_au',
  'trg_dp_irrigation_events_outbox_ai',
  'trg_dp_irrigation_events_outbox_au_event_uuid',
  'trg_dp_zone_env_outbox_ai',
  'trg_dp_zone_env_outbox_au',
  'trg_dp_zone_recs_outbox_ai',
  'trg_dp_zone_recs_outbox_au',
]) {
  expectIncludes('Sync Init Schema + Triggers', triggerName, `creates ${triggerName} at runtime`);
  expectFileIncludes('seed-blank.sql', seedSqlSource, triggerName, `defines ${triggerName}`);
  expectTriggerIncludes('seed-blank.sql', seedSqlSource, triggerName, "WHERE peer_node = 'cloud' AND linked = 1", 'cloud link gate');
  expectTriggerIncludes('Sync Init Schema + Triggers', syncInitSource, triggerName, "WHERE peer_node = 'cloud' AND linked = 1", 'cloud link gate');
}
// Zone-day rain quality (migration 0073, docs/contracts/rainfall/zone-day-projection.md):
// both zone-environment outbox triggers carry the five keys, null on a row
// without a rain policy version, the reasons as a JSON array.
for (const triggerName of ['trg_dp_zone_env_outbox_ai', 'trg_dp_zone_env_outbox_au']) {
  for (const [needle, description] of [
    ["'rain_coverage', CASE WHEN NEW.rain_policy_version IS NOT NULL THEN NEW.rain_coverage END", 'rain_coverage payload key'],
    ["'rain_selected_deveui', CASE WHEN NEW.rain_policy_version IS NOT NULL THEN NEW.rain_selected_deveui END", 'rain_selected_deveui payload key'],
    ["'rain_policy_version', NEW.rain_policy_version", 'rain_policy_version payload key'],
    ["'rain_quality_reasons', json(CASE WHEN NEW.rain_policy_version IS NOT NULL AND json_valid(NEW.rain_quality_reasons) AND json_type(NEW.rain_quality_reasons) = 'array' THEN NEW.rain_quality_reasons END)", 'rain_quality_reasons as a JSON array'],
    ["'rain_received_mm', CASE WHEN NEW.rain_policy_version IS NOT NULL THEN NEW.rain_received_mm END", 'rain_received_mm payload key'],
    ["'contract_version', 1", 'contract_version 1'],
  ]) {
    expectTriggerIncludes('seed-blank.sql', seedSqlSource, triggerName, needle, description);
    expectTriggerIncludes('Sync Init Schema + Triggers', syncInitSource, triggerName, needle, description);
  }
}
for (const triggerName of [
  'trg_sync_device_data_dirty_au',
  'trg_sync_chameleon_readings_dirty_au',
  'trg_sync_dendro_readings_dirty_au',
  'trg_sync_zone_env_dirty_ai',
  'trg_sync_zone_env_dirty_au',
  'trg_sync_zone_recs_dirty_ai',
  'trg_sync_zone_recs_dirty_au',
  'trg_sync_dendro_daily_dirty_ai',
  'trg_sync_dendro_daily_dirty_au',
]) {
  expectIncludes('Sync Init Schema + Triggers', triggerName, `creates ${triggerName} at runtime`);
  expectFileIncludes('seed-blank.sql', seedSqlSource, triggerName, `defines ${triggerName}`);
}
expectFileIncludes('seed-blank.sql', seedSqlSource, 'trg_sync_tensiomark_observations_dirty_au', 'defines the migration-owned Tensiomark observation correction trigger');
expectIncludes('Sync Init Schema + Triggers', 'sync_history_dirty_keys(peer_node, table_name, row_key', 'records history dirty keys at runtime');
expectIncludes('Sync Init Schema + Triggers', 'ALTER TABLE sync_history_cursors ADD COLUMN last_shadow_acked_id INTEGER', 'adds shadow cursor id progress at runtime');
expectIncludes('Sync Init Schema + Triggers', 'ALTER TABLE sync_history_cursors ADD COLUMN last_shadow_acked_key TEXT', 'adds shadow cursor key progress at runtime');
expectIncludes('Sync Init Schema + Triggers', 'ALTER TABLE sync_history_cursors ADD COLUMN last_shadow_error TEXT', 'adds shadow cursor error state at runtime');
expectIncludes('Sync Init Schema + Triggers', 'missing_gateway_device_eui', 'fails closed when irrigation UUID generation lacks a gateway identity');
expectExcludes('Sync Init Schema + Triggers', 'lower(hex(randomblob(8)))', 'random irrigation UUID fallback');
expectTriggerIncludes('Sync Init Schema + Triggers', syncInitSource, 'trg_dp_irrigation_events_outbox_ai', "'event_uuid', NEW.event_uuid", 'mirrors stable irrigation event UUIDs in outbox payloads');
expectIncludes('Sync Init Schema + Triggers', 'SELECT irrigation_zone_id FROM devices WHERE deveui = NEW.deveui AND deleted_at IS NULL', 'ignores deleted devices when mirroring device-data zone bindings into the outbox');
expectIncludes('Sync Init Schema + Triggers', 'SELECT gateway_device_eui FROM devices WHERE deveui = NEW.deveui AND deleted_at IS NULL', 'ignores deleted devices when mirroring device-data gateway bindings into the outbox');
expectIncludes('Sync Init Schema + Triggers', 'SELECT zone_uuid FROM irrigation_zones WHERE id = NEW.zone_id AND deleted_at IS NULL', 'ignores deleted zones when mirroring zone environment rows into the outbox');
expectIncludes('Sync Init Schema + Triggers', 'SELECT gateway_device_eui FROM irrigation_zones WHERE id = NEW.zone_id AND deleted_at IS NULL', 'ignores deleted zones when mirroring zone environment gateway bindings into the outbox');
expectIncludes('Sync Init Schema + Triggers', 'SELECT zone_uuid FROM irrigation_zones WHERE id = NEW.irrigation_zone_id AND deleted_at IS NULL', 'ignores deleted zones when mirroring irrigation events into the outbox');
expectIncludes('Sync Init Schema + Triggers', 'SELECT gateway_device_eui FROM irrigation_zones WHERE id = NEW.irrigation_zone_id AND deleted_at IS NULL', 'ignores deleted zones when mirroring irrigation event gateway bindings into the outbox');
expectIncludes('Build History Batch', "osiLib.require('history-sync')", 'loads history sync helper via osi-lib');
expectIncludes('Mark History Batch ACK', "osiLib.require('history-sync')", 'marks history batches via the osi-lib-loaded helper');
expectIncludes('Build History Batch', "source: 'history-build', message: 'helper unavailable: '", 'records helper-load failure into sync_state');
expectIncludes('Mark History Batch ACK', "source: 'history-mark', message: 'helper unavailable: '", 'records helper-load failure into sync_state');
expectIncludes('Build History Batch', "state === 'shadow'", 'runs each history table in shadow mode first');
expectIncludes('Build History Batch', 'helper.tableNames({includeRadio:', 'uses the durable history registry with opt-in radio capture');
expectIncludes('Build History Batch', 'helper.nextTable(', 'rotates history tables fairly');
expectIncludes('Build History Batch', 'hashVersion: 1', 'uses history hash v1');
expectIncludes('Build History Batch', '/api/v1/sync/edge/history/batches', 'posts history batches to the v1 history endpoint');
expectIncludes('Build History Batch', 'if (!target.syncToken)', 'history batch fails closed without sync token');
expectIncludes('Build History Batch', 'return null', 'history batch stops before unauthenticated post');
expectExcludes('Build History Batch', 'replace(//$/', 'malformed trailing slash normalizer in history sync builder');
expectIncludes('Build History Batch', 'helper.batchQuery(', 'uses registry-owned bounded history queries');
expectIncludes('Build History Batch', 'next_attempt_at', 'honors history cursor retry backoff before building a batch');
expectIncludes('Build History Batch', 'last_shadow_acked_id', 'uses shadow ACK progress while shadowing');
expectIncludes('Build History Batch', 'helper.prepareRow', 'hashes and validates rows through the shared helper');
expectIncludes('Build History Batch', 'snapshot_high_id', 'captures raw backfill high-water mark');
expectIncludes('Build History Batch', 'snapshot_high_key', 'captures natural-key backfill high-water marks');
expectIncludes('Build History Batch', 'helper.loadDirtyRows(', 'drains correction and repair dirty keys through the helper');
expectFileIncludes('osi-history-sync-helper/index.js', historySyncSource, 'sync_history_dirty_keys', 'selects dirty history keys');
expectIncludes('Build History Batch', "'tensiomark_observations'", 'classifies Tensiomark observation dirty keys as correction history');
expectIncludes('POST History Batch', 'osiCloudHttp.requestJsonIpv4', 'uses the shared IPv4 cloud HTTP helper for history batches');
expectIncludes('Mark History Batch ACK', "batch.phase === 'shadow'", 'keeps shadow cursor progress separate from durable progress');
expectIncludes('Mark History Batch ACK', 'helper.shouldApplyDurableAck', 'uses helper gate before applying durable history ACKs');
expectIncludes('Mark History Batch ACK', 'history_mirror_write_v1_confirmed', 'durable ACK requires confirmed server mirror writes');
expectIncludes('Mark History Batch ACK', 'ackedThroughId', 'history batch marker handles explicit ACK before raw trigger removal');
expectIncludes('Mark History Batch ACK', 'last_shadow_acked_id', 'stores shadow ACK id separately from durable ACKs');
expectIncludes('Mark History Batch ACK', 'last_shadow_acked_key', 'stores shadow ACK key separately from durable ACKs');
expectIncludes('Mark History Batch ACK', 'history-shadow-ack', 'reports shadow ACK errors without confirming durable mirror writes');
expectIncludes('Mark History Batch ACK', 'helper.buildSegment', 'recomputes bounded parity segments after durable ACKs');
expectIncludes('Mark History Batch ACK', 'tombstone_count', 'persists the zero-tombstone history contract');
expectIncludes('Build History Manifest', 'SELECT table_name, segment_key, hash_version, canonical_row_count,', 'builds history manifests from cached segments');
expectIncludes('Build History Manifest', "].join('\\n')", 'uses a real newline separator for history manifest SQL');
expectExcludes('Build History Manifest', "].join('\\\\n')", 'does not use a literal backslash-n separator for history manifest SQL');
expectIncludes('Build History Manifest', '/api/v1/sync/edge/history/manifests', 'posts history manifests to the v1 manifest endpoint');
expectIncludes('Build History Manifest', "SELECT value FROM app_settings WHERE key = 'history_manifest_cursor'", 'pages history manifests with a cursor that survives a restart');
expectIncludes('Build History Manifest', "WHERE peer_node = 'cloud' AND hash_version = 1", 'sends only hash v1 segments in a protocol-1 manifest');
expectExcludes('Build History Manifest', "'LIMIT 500'", 'does not cap history manifests at the first 500 segments');
expectIncludes('Build History Manifest', 'if (!syncToken)', 'history manifest fails closed without sync token');
expectIncludes('Build History Manifest', 'lastHistoryManifestIdleAt', 'history manifest builder skips empty manifest posts');
expectIncludes('Build History Manifest', 'return null', 'history manifest stops before unauthenticated post');
expectIncludes('Mark History Manifest ACK', 'helper.queueManifestRepairs(', 'turns manifest mismatches into repair work through the helper');
expectFileIncludes('osi-history-sync-helper/index.js', historySyncSource, 'repairRequested', 'queues requested manifest repairs');
expectFileIncludes('osi-history-sync-helper/index.js', historySyncSource, 'const REPAIR_CAP = 2000;', 'bounds the repair keys one manifest answer may queue');
expectIncludes('Build History Batch', "flow.get('history_repair_turns')", 'lets new tail rows go out between repair batches');
expectFileIncludes('osi-history-sync-helper/index.js', historySyncSource, "change_kind='repair'", 'persists requested history repairs');
expectExcludes('Mark History Manifest ACK', 'DELETE FROM', 'never treats manifests as deletion instructions');
expectFileIncludes('seed-blank.sql', seedSqlSource, 'trg_sync_device_data_dirty_au', 'raw correction dirty-key trigger exists before raw trigger removal');
expectExcludes('Sync Init Schema + Triggers', '" + gateway + "', 'malformed literal gateway fallback SQL in sync triggers');
expectExcludes('Sync Init Schema + Triggers', '\'" + gatewaySql + "\'', 'double-quoted gatewaySql fallback fragments in sync init SQL');
const migrationPreflightNodes = ['Build Cloud Bootstrap', 'Build Edge Event Batch', 'Build Pending Command Pull', 'Run Force Sync'];
expectIncludesForEach(migrationPreflightNodes, 'const structuralGatewayDeviceEuis = normalizeGatewayList(', 'derives gateway migration candidates only from structural lineage');
expectIncludesForEach(migrationPreflightNodes, 'gatewayMigrationCandidateSources', 'stores gateway migration candidate source diagnostics');
expectIncludesForEach(migrationPreflightNodes, 'gatewayMigrationRejectedCandidates', 'stores rejected gateway migration candidates');
expectExcludesForEach(migrationPreflightNodes, "\"SELECT gateway_device_eui FROM sync_outbox WHERE delivered_at IS NULL AND gateway_device_eui IS NOT NULL AND gateway_device_eui <> ''\"", 'pending outbox rows as gateway migration candidates');
expectIncludes('Build Cloud Bootstrap', 'COALESCE(u.server_username, u.username) AS claimed_by_username', 'uses linked cloud usernames in bootstrap device snapshots');
expectIncludes('Build Cloud Bootstrap', 'COALESCE(u.server_username, u.username) AS username', 'uses linked cloud usernames in bootstrap zone snapshots');
expectIncludes('Build Cloud Bootstrap', 'd.strega_model', 'includes STREGA model metadata in bootstrap device snapshots');
expectIncludes('Build Cloud Bootstrap', 'd.current_state', 'includes STREGA current state in bootstrap device snapshots');
expectIncludes('Build Cloud Bootstrap', 'd.target_state', 'includes STREGA target state in bootstrap device snapshots');
expectIncludes('Build Cloud Bootstrap', "'  dd.lsn50_mode_code,'", 'includes observed LSN50 mode in bootstrap sensor data');
expectIncludes('Build Cloud Bootstrap', "'  dd.adc_ch1v,'", 'includes dendrometer reference voltage in bootstrap sensor data');
expectIncludes('Build Cloud Bootstrap', "'  dd.dendro_ratio,'", 'includes dendrometer ratio in bootstrap sensor data');
expectIncludes('Build Cloud Bootstrap', "'  dd.dendro_mode_used,'", 'includes the selected dendrometer path in bootstrap sensor data');
expectIncludes('Build Cloud Bootstrap', "'  dd.dendro_stem_change_um,'", 'includes baseline-relative stem change in bootstrap sensor data');
expectIncludes('Build Cloud Bootstrap', 'iz.area_m2', 'includes zone area in bootstrap snapshots');
expectIncludes('Build Cloud Bootstrap', 'iz.irrigation_efficiency_pct', 'includes zone irrigation efficiency in bootstrap snapshots');
expectIncludes('Build Cloud Bootstrap', 'COALESCE(iz.prediction_card_enabled, 0) AS prediction_card_enabled', 'includes the prediction-card flag in bootstrap snapshots');
expectIncludes('Build Cloud Bootstrap', 'iz.weather_source', 'includes the zone weather provider in bootstrap snapshots');
expectIncludes('Build Cloud Bootstrap', "'  dd.rain_mm_per_10min,'", 'includes normalized rain telemetry in bootstrap sensor data');
expectIncludes('Build Cloud Bootstrap', "'  dd.flow_liters_per_10min,'", 'includes normalized flow telemetry in bootstrap sensor data');
expectIncludes('Build Cloud Bootstrap', 'AS event_uuid', 'synthesizes stable irrigation event UUIDs for bootstrap snapshots');
expectIncludes('Build Cloud Bootstrap', 'gatewayLocations,', 'includes gateway GPS state in bootstrap payloads');
// Wave 3 installation-identity port (AgroLink 77d3c52a, renumbered 0052-0053):
// this field now carries the installation_identity-merged superset (raw
// gateway-migration-preflight candidates unioned with the locally-remembered
// EUI history), not the bare migration-preflight list, so the cloud sees the
// same previousGatewayDeviceEuis set sync-state-build's local mirror does.
expectIncludes('Build Cloud Bootstrap', 'previousGatewayDeviceEuis: mergedInstallation.previousGatewayDeviceEuis', 'includes previous gateway identities during bootstrap migration');
expectIncludes('Build Cloud Bootstrap', 'edgeBuildVersion,', 'includes the edge build version in bootstrap gateway metadata');
expectIncludes('Build Cloud Bootstrap', 'syncCapabilities', 'includes sync capabilities in bootstrap gateway metadata');
expectIncludes('Build Cloud Bootstrap', 'runGatewayMigrationPreflight', 'runs local gateway migration preflight before bootstrap sync');
expectIncludes('Build Cloud Bootstrap', 'gatewayMigrationPaused: true', 'pauses normal sync while a gateway migration repair bootstrap is pending');
expectIncludes('Build Cloud Bootstrap', 'UPDATE irrigation_zones SET gateway_device_eui = ?', 'rewrites active zone gateway bindings during local migration');
expectIncludes('Build Cloud Bootstrap', 'UPDATE devices SET gateway_device_eui = ?', 'rewrites active device gateway bindings during local migration');
expectIncludes('Build Cloud Bootstrap', 'UPDATE sync_outbox SET gateway_device_eui = ?, aggregate_key = ?, payload_json = ?', 'rewrites undelivered sync outbox rows during local migration');
expectIncludes('Build Cloud Bootstrap', 'rejectedCandidates', 'surfaces rejected migration candidates in bootstrap migration state');
expectIncludes('Mark Bootstrap Synced', "gatewayMigration.migrated", 'recognizes successful cloud-side gateway migration responses');
expectIncludes('Mark Bootstrap Synced', 'gatewayMigrationPendingBootstrap = false', 'resumes normal sync after repair bootstrap succeeds');
// wave3-tail-fixes (adapted from AgroLink 62f8d2dce): fail-closed statusCode +
// success gating, so a 2xx with {success:false} (or a non-object payload) no
// longer advances sync_cursor/sync-token/gateway-migration state.
expectIncludes('Mark Bootstrap Synced', 'function isHttpSuccess(statusCode) {\n  return Number.isInteger(statusCode) && statusCode >= 200 && statusCode < 300;\n}', 'gates on an explicit integer 2xx predicate, never a truthy/0/string statusCode');
expectIncludes('Mark Bootstrap Synced', "!isHttpSuccess(msg.statusCode) || !payload || payload.success !== true", 'requires both an HTTP 2xx statusCode and an explicit payload.success === true before any durable bootstrap write');
expectExcludes('Mark Bootstrap Synced', 'if (msg.statusCode && (msg.statusCode < 200 || msg.statusCode >= 300))', 'the truthy statusCode check that let statusCode=0 fall through as "not a failure"');
expectIncludes('Build Edge Event Batch', 'gatewayMigrationPaused', 'suppresses event delivery while gateway migration is paused');
expectIncludes('Build Edge Event Batch', "'X-OSI-Sync-Protocol': '2'", 'opts edge event delivery into sync protocol v2');
expectIncludes('Build Edge Event Batch', 'delivered_at IS NULL AND rejected_at IS NULL', 'excludes terminal rejected outbox events from normal delivery batches');
expectIncludes('Mark Synced Events Delivered', 'terminalStatuses', 'marks delivered only for terminal protocol-v2 event results');
expectIncludes('Mark Synced Events Delivered', "result.status || '').trim().toUpperCase()", 'parses per-event protocol-v2 result statuses');
expectIncludes('Mark Synced Events Delivered', 'rejectedIds', 'tracks rejected protocol-v2 event results separately from delivered results');
expectIncludes('Mark Synced Events Delivered', 'rejection_reason', 'stores rejected protocol-v2 event reasons in sync_outbox');
expectIncludes('Mark Synced Events Delivered', 'UPDATE sync_outbox SET rejected_at', 'marks rejected protocol-v2 event results without setting delivered_at');
// wave3-tail-fixes (adapted from AgroLink 62f8d2dce): fail-closed statusCode
// gating and unique-result-per-eventUuid classification, so a non-2xx
// response or a missing/duplicate/malformed/unrequested result never marks
// an event delivered.
expectIncludes('Mark Synced Events Delivered', 'function isHttpSuccess(statusCode) {\n  return Number.isInteger(statusCode) && statusCode >= 200 && statusCode < 300;\n}', 'gates on an explicit integer 2xx predicate, never a truthy/0/string statusCode');
expectExcludes('Mark Synced Events Delivered', 'if (msg.statusCode && (msg.statusCode < 200 || msg.statusCode >= 300))', 'the truthy statusCode check that let statusCode=0 fall through as "not a failure"');
expectExcludes('Mark Synced Events Delivered', 'let deliveredIds = msg._syncEventIds;', 'the whole-batch deliveredIds=msg._syncEventIds fallback that marked an absent/empty results array delivered');
expectIncludes('Mark Synced Events Delivered', "issues.push('protocol_response_missing_results')", 'classifies every requested event retryable when the protocol response has no results array at all');
expectIncludes('Mark Synced Events Delivered', "issues.push('protocol_response_duplicate_result:' + id)", 'classifies a requested event retryable when the response carries more than one result for it');
expectIncludes('Mark Synced Events Delivered', "issues.push('protocol_response_unrequested_result:' + id)", 'reports a result identity the request never asked about without updating any row for it');
expectIncludes('Mark Synced Events Delivered', "classified into more than one disposition group", 'asserts each requested event lands in exactly one of delivered/rejected/retryable before writing SQL');
expectIncludes('Run Force Sync', 'classified.rejected', 'tracks rejected force-sync event results separately from delivered results');
expectIncludes('Run Force Sync', 'rejection_reason', 'stores rejected force-sync event reasons in sync_outbox');
expectIncludes('Run Force Sync', 'UPDATE sync_outbox SET rejected_at', 'marks rejected force-sync event results without setting delivered_at');
expectIncludes('Run Force Sync', 'delivered_at IS NULL AND rejected_at IS NULL', 'excludes terminal rejected outbox events from force-sync delivery batches');
expectIncludes('Build Pending Command Pull', 'gatewayMigrationPaused', 'suppresses pending-command polling while gateway migration is paused');
expectIncludes('Build Pending Command Pull', "'X-OSI-Sync-Protocol': '2'", 'opts pending-command polling into command lease protocol v2');
expectIncludes('Replay Pending Commands', 'msg.payload.commands', 'accepts protocol-v2 pending-command envelopes');
expectIncludes('Replay Pending Commands', 'leaseExpiresAt: cmd.leaseExpiresAt', 'preserves command lease expiry in queued command payloads');
expectIncludes('Sync Init Schema + Triggers', 'CREATE TABLE IF NOT EXISTS applied_commands', 'creates the edge command replay ledger during sync init');
expectIncludes('Sync Init Schema + Triggers', 'result_detail TEXT', 'creates the canonical applied_commands.result_detail column');
expectIncludes('Sync Init Schema + Triggers', 'attempt_count INTEGER NOT NULL DEFAULT 0', 'creates/applies applied_commands retry accounting columns');
expectIncludes('Sync Init Schema + Triggers', 'last_ack_attempt_at TEXT', 'creates/applies applied_commands ACK retry timestamp column');
expectIncludes('Sync Init Schema + Triggers', 'CREATE TABLE IF NOT EXISTS command_ack_outbox', 'creates the durable edge command ACK outbox during sync init');
expectIncludes('Deduplicate Pending Command', 'osiCommandLedger.deduplicatePendingCommand', 'delegates exact stored-result replay before dispatch via the shared command ledger');
expectIncludes('Deduplicate Pending Command', 'failed closed', 'fails closed when replay-ledger lookup is unavailable');
expectOrderedIncludesById('command-dedupe-dispatch', [
  'const envelope = cmd._pendingCommandEnvelope;',
  "const commandType = String(envelope.commandType || '').trim().toUpperCase();",
  'const journalType = /(?:^|_)JOURNAL(?:_|$)/.test(commandType);',
  "const dbLoad = osiLib.require('osi-db-helper');",
  "const commandLedgerLoad = osiLib.require('osi-command-ledger');",
  'if (journalType) {',
  "const journalLoad = osiLib.require('osi-journal');",
], 'classifies the protected command type before mandatory and optional helper loading');
expectIncludesById('command-dedupe-dispatch', 'Command helpers unavailable:', 'keeps DB and ledger mandatory for every protected command');
expectIncludesById('command-dedupe-dispatch', 'Journal dedupe hooks unavailable:', 'surfaces unavailable optional journal replay hooks');
expectOrderedIncludesById('journal-command-apply-fn', [
  'const envelope = cmd._pendingCommandEnvelope;',
  "const commandType = String(envelope.commandType || '').trim().toUpperCase();",
  'const journalType = /(?:^|_)JOURNAL(?:_|$)/.test(commandType);',
  'if (!journalType) return [msg, null];',
  "const dbLoad = osiLib.require('osi-db-helper');",
  "const journalLoad = osiLib.require('osi-journal');",
], 'passes non-journal commands toward legacy dispatch before loading journal helpers');
expectOrderedIncludesById('terra-zone-config-command-apply-fn', [
  'const envelope = cmd._pendingCommandEnvelope;',
  'rawPayload.terraConfigurationOperation === true;',
  'if (!isTerraPayload) return [msg, null];',
  "const dbLoad = osiLib.require('osi-db-helper');",
  "const zoneLoad = osiLib.require('zone-commands');",
  'applyZoneCommand(db, envelope, {',
], 'gates on Terra payload shape (not command type) before the transactional helper, so legacy UPSERT_ZONE_CONFIG payloads pass through untouched');
expectIncludesById(
  'terra-zone-config-command-apply-fn',
  'Terra zone-config command helpers unavailable:',
  'fails closed when Terra zone-config helpers are unavailable'
);
expectIncludesById(
  'terra-zone-config-command-apply-fn',
  '.close(',
  'closes the Terra zone-config command database handle'
);
expectOrderedIncludesById('zone-command-apply-fn', [
  'const envelope = cmd._pendingCommandEnvelope;',
  "const commandType = String(envelope.commandType || '').trim().toUpperCase();",
  "const dbLoad = osiLib.require('osi-db-helper');",
  "const zoneLoad = osiLib.require('zone-commands');",
  "const scopeLoad = osiLib.require('scope');",
  'applyZoneCommand(db, envelope, {',
], 'passes protected versioned zone commands through the transactional helper');
expectIncludesById('zone-command-apply-fn', 'Zone command helpers unavailable:', 'fails closed when zone helpers are unavailable');
expectIncludesById('zone-command-apply-fn', 'invalidateScope', 'invalidates cached scope after an applied zone mutation');
expectIncludesById('zone-command-apply-fn', '.close(', 'closes the zone command database handle');
expectOrderedIncludesById('weather-zones-command-apply-fn', [
  'const envelope = cmd._pendingCommandEnvelope;',
  "const commandType = String(envelope.commandType || '').trim().toUpperCase();",
  "const dbLoad = osiLib.require('osi-db-helper');",
  "const deviceLoad = osiLib.require('device-commands');",
  "const scopeLoad = osiLib.require('scope');",
  'applyWeatherStationZonesCommand(db, envelope, {',
], 'passes protected weather station zones commands through the transactional helper');
expectIncludesById('weather-zones-command-apply-fn', 'Weather station zones command helpers unavailable:', 'fails closed when weather station zones helpers are unavailable');
expectIncludesById('weather-zones-command-apply-fn', 'invalidateScope', 'invalidates cached scope after an applied weather station zones mutation');
expectIncludesById('weather-zones-command-apply-fn', '.close(', 'closes the weather station zones command database handle');
expectOrderedIncludesById('entity-name-command-apply-fn', [
  'const envelope = cmd._pendingCommandEnvelope;',
  "const commandType = String(envelope.commandType || '').trim().toUpperCase();",
  "const dbLoad = osiLib.require('osi-db-helper');",
  "const nameLoad = osiLib.require('entity-name');",
  'applyNameCommand(db, envelope, {',
  'node.send([null, {',
  "const csLoad = osiLib.require('chirpstack');",
  'updateDeviceName(client, devEui,',
], 'acknowledges a protected entity-name command before it attempts the ChirpStack rename');
expectIncludesById('entity-name-command-apply-fn', 'Entity name command helpers unavailable:', 'fails closed when entity-name helpers are unavailable');
expectIncludesById('entity-name-command-apply-fn', "'devices/' + gatewayEui + '/command_ack'", 'publishes the entity-name acknowledgement on the command_ack topic');
expectIncludesById('entity-name-command-apply-fn', 'Entity name command ChirpStack update failed for ', 'reports a ChirpStack failure as a warning, never as a rejected command');
expectIncludesById('entity-name-command-apply-fn', '.close(', 'closes the entity-name command database handle');
expectIncludesById('entity-name-command-apply-fn', 'Entity name command apply failed closed:', 'fails closed with no acknowledgement when applyNameCommand itself throws (Task 3: a bad commandId or an unset runtime gateway EUI, including on replay)');
expectFileIncludes('osi-device-commands/weather.js', deviceCommandsWeatherSource, 'db.transaction(async (tx) => {', 'applies weather station zone replacements and terminal ACK persistence in one transaction');
expectFileIncludes('osi-device-commands/weather.js', deviceCommandsWeatherSource, 'base_version_conflict', 'rejects a stale weather station zones command with a terminal conflict');
expectFileIncludes('osi-device-commands/weather.js', deviceCommandsWeatherSource, 'INSERT INTO weather_station_zone_state', 'versions the first-ever weather station zones assignment set');
// AgroLink fix-wave E2 (2026-08): a genuinely missing calibration row (NULL) must be told
// apart from an existing row already at version 0 -- the first-ever insert stores
// sync_version=0 and lets the AFTER INSERT defaults trigger's own UPDATE bump it to 1
// (which the UPDATE-only outbox trigger listens for), instead of inserting version 1
// directly and publishing no event at all.
expectIncludesById('zone-calibration-fn', 'zic.sync_version AS calibration_sync_version', 'loads the calibration aggregate version for local writes');
expectIncludesById('zone-calibration-fn', 'hasExistingCalibrationRow', 'distinguishes a missing calibration row from one already at version 0');
expectIncludesById('zone-calibration-fn', 'nextCalibrationSyncVersion', 'increments the independent calibration aggregate version');
expectIncludesById('zone-calibration-fn', 'sync_version=excluded.sync_version, deleted_at=NULL, last_applied_at=NULL', 'persists local calibration desired state without marking it cloud-applied');
expectIncludesById('zone-calibration-fn', '[zoneId, measuredFlowRateLpm, measurementMethod, now, now, now, nextCalibrationSyncVersion, null]', 'binds local calibration write parameters');
expectNodeTypeById('zone-rename-http', 'http in', 'exposes the zone rename route');
expectWireById('zone-rename-http', 'zone-rename-scope-guard', 'routes zone renames through the fresh scope guard');
expectWireById('zone-rename-scope-guard', 'zone-rename-fn', 'passes authorized zone renames to the writer');
expectWireById('zone-rename-scope-guard', 'zone-rename-resp', 'answers refused zone renames on the route response node');
expectWireById('zone-rename-fn', 'zone-rename-resp', 'answers every zone rename on the route response node');
expectLibById('zone-rename-scope-guard', 'osiLib', 'osi-lib', 'loads the scope helper through the osi-lib seam');
expectLibById('zone-rename-fn', 'osiLib', 'osi-lib', 'loads the entity-name helper through the osi-lib seam');
expectOrderedIncludesById('zone-rename-scope-guard', [
  "if (String(env.get('OSI_SCOPED_ACCESS') || '') !== '1') {",
  "const scopeLoad = osiLib.require('scope');",
  'scope.assertFreshRole(',
  'scope.canMutate(',
  'scope.assertFreshZoneAccess(',
], 'gates the scope helper behind the flag and asserts role before zone access');
expectOrderedIncludesById('zone-rename-fn', [
  'const auth = verifyBearer(',
  "const nameLoad = osiLib.require('entity-name');",
  'nameLoad.value.normalizeEntityName(body.name)',
  'AND user_id=? AND deleted_at IS NULL',
  'nameLoad.value.renameZone(db, { zoneId: zoneId, name: normalized })',
], 'authenticates, normalizes, scopes by owner, then delegates the zone write');
expectIncludesById('zone-rename-fn', 'reason: nameReasonCode', 'returns the name reason code on a 400');
expectIncludesById('zone-rename-fn', '.close(', 'closes the zone rename database handle');
// T6-I1b (Task 6 review, fix round 1): the handler never trusts it was
// reached through zone-rename-scope-guard -- it fails closed on its own when
// scoped access is on and the guard's own authorization marker is absent,
// and never falls back to the flag-off owner check in that case.
expectIncludesById('zone-rename-fn', "if (scopedOn && msg._scopedZoneWriteAuthorized !== true) {", 'fails closed in scoped mode without the guard\'s authorization marker');
expectIncludesById('zone-rename-fn', "return respond(403, { message: 'Forbidden' });", 'answers a missing scoped-mode marker with 403 Forbidden');
// T6-M3 (Task 6 review, fix round 1): only the four reviewed name reason
// codes reach the 400 path; any other normalizeEntityName failure (including
// no .code at all) is a 500 with no reason key, not a 400/name_empty fallback.
expectIncludesById('zone-rename-fn', "const NAME_REASON_CODES = new Set(['name_empty', 'name_too_long', 'name_control_characters', 'name_invalid_unicode']);", 'allowlists exactly the four reviewed name reason codes for the 400 path');
expectIncludesById('zone-rename-fn', "return respond(500, { message: 'Zone name could not be validated' });", 'answers an unrecognized name-validation failure with 500, not a 400 fallback');
// Final fix wave, Important 1 (GLOBAL.md amendment A5, the same pin shape the
// three create-path nodes carry below): node.error(text, msg) in a node that
// answers msg.res itself hands the tab-wide catch node (device-api-catch ->
// device-api-http500) the same msg.res, so two responses race for one request
// and the client can receive the catch node's body with internal error text in
// it. Both of this route's nodes take the one-argument form.
expectIncludesById('zone-rename-fn', "node.error('Zone rename name helper unavailable: ' + nameLoad.error);", 'logs the helper-unavailable fault without the msg argument');
expectExcludesById('zone-rename-fn', "node.error('Zone rename name helper unavailable: ' + nameLoad.error, msg);", 'the two-argument node.error form that races the tab-wide catch node for msg.res');
expectIncludesById('zone-rename-fn', "node.error('Zone rename name normalization failed: ' + String(nameError && nameError.message ? nameError.message : nameError));", 'logs an unrecognized normalization fault without the msg argument');
expectExcludesById('zone-rename-fn', "node.error('Zone rename name normalization failed: ' + String(nameError && nameError.message ? nameError.message : nameError), msg);", 'the two-argument node.error form that races the tab-wide catch node for msg.res');
expectIncludesById('zone-rename-scope-guard', "node.error('zone rename scope: module unavailable: ' + scopeLoad.error);", 'logs the scope-helper fault without the msg argument');
expectExcludesById('zone-rename-scope-guard', "node.error('zone rename scope: module unavailable: ' + scopeLoad.error, msg);", 'the two-argument node.error form that races the tab-wide catch node for msg.res');
expectNodeTypeById('device-rename-http', 'http in', 'exposes the device rename route');
expectWireById('device-rename-http', 'device-rename-scope-guard', 'routes device renames through the fresh scope guard');
expectWireById('device-rename-scope-guard', 'device-rename-fn', 'passes authorized device renames to the writer');
expectWireById('device-rename-scope-guard', 'device-rename-resp', 'answers refused device renames on the route response node');
expectWireById('device-rename-fn', 'device-rename-resp', 'answers every device rename on the route response node');
expectLibById('device-rename-scope-guard', 'osiLib', 'osi-lib', 'loads the scope helper through the osi-lib seam');
expectLibById('device-rename-fn', 'osiLib', 'osi-lib', 'loads the entity-name and chirpstack helpers through the osi-lib seam');
expectOrderedIncludesById('device-rename-scope-guard', [
  "if (String(env.get('OSI_SCOPED_ACCESS') || '') !== '1') {",
  "const scopeLoad = osiLib.require('scope');",
  'scope.assertFreshRole(',
  'scope.canMutate(',
  'scope.assertFreshDeviceAccess(',
], 'gates the scope helper behind the flag and asserts role before device access');
expectOrderedIncludesById('device-rename-fn', [
  'const auth = verifyBearer(',
  "const nameLoad = osiLib.require('entity-name');",
  'nameLoad.value.normalizeEntityName(body.name)',
  'AND user_id=? AND deleted_at IS NULL',
  'nameLoad.value.renameDevice(db, { deveui: deveui, name: normalized })',
  "const csLoad = osiLib.require('chirpstack');",
  'csLoad.value.createProvisioningClientFromEnv(env)',
  'csLoad.value.updateDeviceName(client, deveui,',
], 'writes the database first and only then updates the ChirpStack name');
expectIncludesById('device-rename-fn', 'reason: nameReasonCode', 'returns the name reason code on a 400');
expectIncludesById('device-rename-fn', "chirpstackOutcome = 'failed';", 'reports a ChirpStack failure without changing the 200');
expectIncludesById('device-rename-fn', 'Device rename ChirpStack provisioning not configured:', 'treats unconfigured provisioning as a skip, not a failure');
expectIncludesById('device-rename-fn', '.close(', 'closes the device rename database handle');
// Task 7 (GLOBAL.md amendments A4.2/A4.3, mirroring zone-rename-fn's
// T6-I1b/T6-M3 above): device-rename-fn never trusts it was reached through
// device-rename-scope-guard -- it fails closed on its own when scoped access
// is on and the guard's own authorization marker is absent, never falling
// back to the flag-off owner check in that case; and only the four reviewed
// name reason codes reach the 400 path, any other normalizeEntityName
// failure (including no .code at all) is a 500 with no reason key.
expectIncludesById('device-rename-fn', "if (scopedOn && msg._scopedDeviceWriteAuthorized !== true) {", 'fails closed in scoped mode without the guard\'s authorization marker');
expectIncludesById('device-rename-fn', "return respond(403, { message: 'Forbidden' });", 'answers a missing scoped-mode marker with 403 Forbidden');
expectIncludesById('device-rename-fn', "const NAME_REASON_CODES = new Set(['name_empty', 'name_too_long', 'name_control_characters', 'name_invalid_unicode']);", 'allowlists exactly the four reviewed name reason codes for the 400 path');
expectIncludesById('device-rename-fn', "return respond(500, { message: 'Device name could not be validated' });", 'answers an unrecognized name-validation failure with 500, not a 400 fallback');
// AgroLink fix-wave E1 (2026-08): a scoped GUI weather-zone edit must mirror
// weather_station_zone_state in the same transaction as weather_station_zones, or
// WEATHER_STATION_ZONES_REPLACED never publishes and a later cloud replace at the
// un-bumped base version silently discards the local edit.
expectIncludesById('scoped-weather-zone-assign-router', 'priorZoneState', 'reads the prior weather_station_zone_state row before mutating assignments');
expectIncludesById('scoped-weather-zone-assign-router', "INSERT INTO weather_station_zone_state(deveui, sync_version, last_applied_at, updated_at)", 'versions a first-ever scoped weather-zone assignment set');
expectIncludesById('scoped-weather-zone-assign-router', 'sync_version = sync_version + 1', 'increments an existing scoped weather-zone assignment-set version');
expectOrderedIncludesById('scoped-access-command-apply-fn', [
  'const envelope = cmd._pendingCommandEnvelope;',
  "const commandType = String(envelope.commandType || '').trim().toUpperCase();",
  "const dbLoad = osiLib.require('osi-db-helper');",
  "const accessLoad = osiLib.require('scoped-access-commands');",
  "const scopeLoad = osiLib.require('scope');",
  'applyScopedAccessCommand(db, envelope, {',
], 'passes protected scoped-access commands through the transactional helper');
expectIncludesById('scoped-access-command-apply-fn', 'Scoped access command helpers unavailable:', 'fails closed when scoped-access helpers are unavailable');
expectIncludesById('scoped-access-command-apply-fn', '.close(', 'closes the scoped-access command database handle');
expectFileIncludes('osi-command-ledger/index.js', commandLedgerSource, 'SELECT * FROM applied_commands WHERE command_id=? LIMIT 1', 'looks up exact command IDs before payload validation');
expectFileIncludes('osi-journal/commands.js', journalCommandsSource, 'result_detail', 'reconstructs ACK facts from canonical replay-ledger detail');
expectFileIncludes('osi-zone-commands/index.js', zoneCommandsSource, 'db.transaction(async function(tx) {', 'atomically applies Terra zone config and terminal command state');
expectFileIncludes('osi-zone-commands/index.js', zoneCommandsSource, 'target version must be greater than base', 'accepts monotonic skipped targets and rejects non-increasing targets');
expectFileIncludes('osi-zone-commands/index.js', zoneCommandsSource, 'outer and payload target versions differ', 'binds outer and payload target versions');
expectFileIncludes('osi-zone-commands/index.js', zoneCommandsSource, 'owner_user_uuid', 'binds protected config mutation to the existing zone owner');
expectFileIncludes('osi-zone-commands/index.js', zoneCommandsSource, 'UPDATE irrigation_zones SET ', 'writes canonical Terra selection state');
expectFileIncludes('osi-zone-commands/index.js', zoneCommandsSource, 'INSERT INTO applied_commands', 'persists the Terra terminal result');
expectFileIncludes('osi-zone-commands/index.js', zoneCommandsSource, 'INSERT INTO command_ack_outbox', 'persists the Terra ACK in the same transaction');
expectFileIncludes('osi-zone-commands/index.js', zoneCommandsSource, 'base_version_conflict', 'rejects stale versioned zone commands with a terminal conflict');
expectFileIncludes('osi-zone-commands/index.js', zoneCommandsSource, 'UPDATE devices SET irrigation_zone_id=NULL', 'detaches devices before tombstoning a zone');
expectFileIncludes('osi-zone-commands/index.js', zoneCommandsSource, 'target_sync_version must equal base_sync_version + 1', 'binds versioned zone command effect keys to the monotonic target version');
expectFileIncludes('osi-scoped-access-commands/index.js', scopedAccessCommandsSource, 'db.transaction(async function(tx) {', 'applies scoped-access mutations and terminal ACK persistence in one transaction');
expectFileIncludes('osi-scoped-access-commands/index.js', scopedAccessCommandsSource, 'base_version_conflict', 'rejects stale scoped-access commands with a terminal conflict');
expectFileIncludes('osi-scoped-access-commands/index.js', scopedAccessCommandsSource, 'Cannot disable or demote the last enabled admin', 'protects the final enabled gateway admin');
expectFileIncludes('osi-scoped-access-commands/index.js', scopedAccessCommandsSource, 'scope.invalidateScope()', 'invalidates cached scope after an applied mutation');
expectIncludes('Queue REST Command ACK', 'osiCommandLedger.queueCommandAck', 'delegates atomic terminal ledger and ACK queueing via the shared command ledger');
expectFileIncludes('osi-command-ledger/index.js', commandLedgerSource, 'ON CONFLICT(command_id) DO NOTHING', 'never rewrites an existing terminal command result');
expectFileIncludes('osi-command-ledger/index.js', commandLedgerSource, 'INSERT INTO command_ack_outbox', 'queues durable REST command ACKs in the shared transaction helper');
expectExcludes('Queue REST Command ACK', 'applied_at,detail', 'legacy applied_commands.detail insert column');
expectExcludes('Queue REST Command ACK', 'INSERT OR REPLACE INTO applied_commands', 'terminal ledger rewrite SQL');
expectIncludes('Build Command ACK Batch', '/command-acks', 'posts queued command ACKs to the sync REST endpoint');
expectIncludes('Build Command ACK Batch', "'X-OSI-Sync-Protocol': '2'", 'opts REST command ACKs into sync protocol v2');
expectIncludes('Mark Command ACKs Delivered', 'UPDATE command_ack_outbox SET delivered_at', 'marks REST command ACK rows delivered only after a successful response');
expectIncludesById('sync-pending-split', "commandType === 'WORK_REQUEST_STATUS'", 'routes WORK_REQUEST_STATUS before the actuator replay guard');
expectOrderedIncludesById('sync-pending-split', [
  'eventUuid: cmd.eventUuid,',
  'aggregateType: cmd.aggregateType,',
  'aggregateKey: cmd.aggregateKey,',
  'appliedSyncVersion: cmd.appliedSyncVersion,',
], 'retains trusted Terra ACK and target context in pending-command envelopes');
expectOrderedIncludesById('sync-force-build', [
  'eventUuid: cmd.eventUuid,',
  'aggregateType: cmd.aggregateType,',
  'aggregateKey: cmd.aggregateKey,',
  'appliedSyncVersion: cmd.appliedSyncVersion,',
], 'retains trusted Terra ACK and target context in force-sync envelopes');
expectCondition(
  findNodeById('sync-pending-split')?.outputs === 2,
  'sync-pending-split has separate normal/status outputs',
  'sync-pending-split must have two outputs for normal commands and WORK_REQUEST_STATUS'
);
expectCondition(
  JSON.stringify(findNodeById('sync-pending-split')?.wires || []) === JSON.stringify([['reject-indefinite-open'], ['work-request-status-apply']]),
  'sync-pending-split routes WORK_REQUEST_STATUS to status apply',
  'sync-pending-split must route normal commands to reject-indefinite-open and status commands to work-request-status-apply'
);
expectLibById('work-request-status-apply', 'osiDb', 'osi-db-helper', 'declares osiDb for local improvement_requests status updates');
expectIncludesById('work-request-status-apply', 'UPDATE improvement_requests SET cloud_status', 'updates improvement request cloud status fields');
expectIncludesById('work-request-status-apply', 'last_status_at', 'records the cloud status timestamp');
expectWireById('work-request-status-apply', 'command-ack-queue-rest', 'queues WORK_REQUEST_STATUS ACKs through the durable ACK queue');
// wave3-tail-fixes (adapted from AgroLink ccb39eb2b): idempotent replay guard,
// so a replayed WORK_REQUEST_STATUS command (same commandId delivered again
// after a terminal ACK) does not re-apply a stale/conflicting status.
expectIncludesById('work-request-status-apply', "SELECT * FROM applied_commands WHERE command_id = ?", 'guards a replay of the same commandId against the shipped applied_commands ledger before re-UPDATE-ing improvement_requests');
expectIncludesById('work-request-status-apply', "return ack('APPLIED', 'work_request_status_applied', existingRows[0].applied_at);", 'rebuilds and returns the original terminal ACK verbatim on replay, using the stored applied_at instead of call-time now, without mutating the request again');
expectIncludesById('work-request-status-apply', "'INSERT INTO applied_commands (command_id, device_eui, command_type, effect_key, applied_at, result, originator, result_detail) VALUES (?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT(command_id) DO NOTHING'", 'writes the applied_commands dedup marker in the same shape osi-command-ledger.queueCommandAck writes, so a replayed ack downstream is byte-for-byte unchanged');
for (const actuatorNodeId of ['reject-indefinite-open', 'command-dedupe-dispatch', '934bf2bc19a8ce22', 'cdbaa3891d40d7a1', 'write-strega-expectation']) {
  expectExcludesById(actuatorNodeId, 'WORK_REQUEST_STATUS', 'WORK_REQUEST_STATUS actuator/downlink handling');
}
for (const actuatorNodeId of ['cmd-type-registry', 'reject-indefinite-open', 'command-dedupe-dispatch', '934bf2bc19a8ce22', 'cdbaa3891d40d7a1', 'write-strega-expectation']) {
  expectExcludesById(actuatorNodeId, 'WORK_REQUEST_SUBMITTED', 'WORK_REQUEST_SUBMITTED actuator/downlink handling');
}
for (const node of flows.filter((entry) => entry.type === 'mqtt in')) {
  expectCondition(
    !String(node.topic || '').includes('WORK_REQUEST_SUBMITTED'),
    `${node.id} does not subscribe to WORK_REQUEST_SUBMITTED over MQTT`,
    `${node.id} must not subscribe to WORK_REQUEST_SUBMITTED over MQTT`
  );
}
expectLibById('improvement-requests-api-router', 'osiDb', 'osi-db-helper', 'declares osiDb for field request intake');
expectLibById('improvement-requests-api-router', 'crypto', 'crypto', 'declares crypto for verifyBearer');
expectIncludesById('improvement-requests-api-router', 'function verifyBearer', 'contains the local HMAC bearer verifier');
expectIncludesById('improvement-requests-api-router', 'consent_public !== true', 'requires explicit public consent');
expectIncludesById('improvement-requests-api-router', 'bodySize >= 65536', 'rejects request bodies at or above 65536 bytes');
expectIncludesById('improvement-requests-api-router', 'rawTitle.length < 3 || rawTitle.length > 80', 'validates title length 3-80');
expectIncludesById('improvement-requests-api-router', 'rawDescription.length < 10 || rawDescription.length > 4000', 'validates description length 10-4000');
expectIncludesById('improvement-requests-api-router', "crypto.randomBytes(32).toString('hex')", 'generates a 32-byte status secret');
expectIncludesById('improvement-requests-api-router', "crypto.createHash('sha256').update(statusSecret).digest('hex')", 'hashes the status secret before storage');
expectIncludesById('improvement-requests-api-router', 'status_secret_hash', 'stores the status secret hash');
expectIncludesById('improvement-requests-api-router', 'status_secret: statusSecret', 'returns the one-time status secret');
expectIncludesById('improvement-requests-api-router', 'contact_email', 'stores optional contact email');
expectIncludesById('improvement-requests-api-router', 'const MAX_DIAGNOSTICS_JSON_BYTES = 32768', 'defines the diagnostics JSON byte cap');
expectIncludesById('improvement-requests-api-router', 'cappedDiagnosticsJson(diagnostics)', 'stores capped diagnostics JSON');
expectIncludesById('improvement-requests-api-router', "flow.get('guiVersion')", 'includes GUI version in diagnostics');
expectIncludesById('improvement-requests-api-router', "flow.get('sync_state') || {}", 'summarizes sync_state diagnostics');
expectIncludesById('improvement-requests-api-router', "flow.get('gateway_health')", 'prefers flow gateway_health diagnostics');
expectIncludesById('improvement-requests-api-router', "global.get('edge_health')", 'falls back to global edge_health diagnostics');
expectIncludesById('improvement-requests-api-router', "/bearer\\s+[A-Za-z0-9._~+/=-]{8,}/gi", 'redacts bearer tokens from user text');
expectIncludesById('improvement-requests-api-router', "/(password|passwd|pwd|secret|token|key)\\s*[=:]\\s*\\S+/gi", 'redacts password/credential patterns from user text');
expectIncludesById('improvement-requests-api-router', "/eyJ[A-Za-z0-9_-]{10,}\\.[A-Za-z0-9_-]{10,}/g", 'redacts JWT-like strings from user text');
expectIncludesById('improvement-requests-api-router', "/\\b[0-9A-Fa-f]{32}\\b/g", 'redacts AppKey-like 32-hex strings from user text');
expectIncludesById('improvement-requests-api-router', "/[a-zA-Z0-9._%+-]+@[a-zA-Z0-9.-]+\\.[a-zA-Z]{2,}/g", 'redacts email patterns from user text');
expectIncludesById('improvement-requests-api-router', "/\\b[0-9A-Fa-f]{16}\\b/g", 'redacts 16-hex EUI patterns from user text');
expectIncludesById('improvement-requests-api-router', "replace(pattern, '[REDACTED]')", 'uses fixed [REDACTED] replacement for user text');
expectIncludesById('improvement-requests-api-router', 'const consentDiagnostics = boolValue(body.consent_diagnostics, true)', 'honors diagnostics consent before collecting private diagnostics');
expectIncludesById('improvement-requests-api-router', 'const diagnostics = consentDiagnostics ? await buildDiagnostics(q, body) : {}', 'builds private diagnostics only when diagnostics consent is granted');
expectIncludesById('improvement-requests-api-router', "consentDiagnostics ? cappedDiagnosticsJson(diagnostics) : '{}'", 'stores empty diagnostics when diagnostics consent is declined');
expectIncludesById('improvement-requests-api-router', 'function diagnosticsPreviewPayload', 'builds a display-redacted diagnostics preview');
expectIncludesById('improvement-requests-api-router', 'diagnostics: diagnosticsPreviewPayload(diagnostics)', 'returns the display-redacted diagnostics preview payload');
expectIncludesById('improvement-requests-api-router', "gateway_device_eui: preview.gateway_identity.gateway_device_eui ? '[REDACTED]' : null", 'redacts raw gateway EUI in diagnostics preview');
expectIncludesById('improvement-requests-api-router', 'INSERT INTO improvement_requests', 'inserts local field requests');
expectIncludesById('improvement-requests-api-router', 'contact_email', 'persists optional contact email separately from redacted request text');
expectIncludesById('improvement-requests-api-router', 'Invalid contact_email', 'rejects invalid contact_email before insert');
expectIncludesById('improvement-requests-api-router', 'WORK_REQUEST_SUBMITTED', 'documents trigger-emitted WORK_REQUEST_SUBMITTED intake contract');
expectNodeTypeById('support-delivery-tick', 'inject', 'support delivery has a scheduled inject node');
expectWireById('support-delivery-tick', 'support-delivery-worker', 'support delivery tick routes to worker');
expectCondition(
  String(findNodeById('support-delivery-tick')?.repeat || '') === '300',
  'support-delivery-tick runs every 300 seconds / 300000 ms',
  'support-delivery-tick must run every 300 seconds / 300000 ms'
);
expectNodeTypeById('support-delivery-worker', 'function', 'support delivery worker is a function node');
expectLibById('support-delivery-worker', 'osiDb', 'osi-db-helper', 'declares osiDb for queued improvement request reads');
expectLibById('support-delivery-worker', 'osiCloudHttp', 'osi-cloud-http', 'uses shared IPv4 HTTP client');
expectIncludesById('support-delivery-worker', "SELECT * FROM improvement_requests WHERE local_status = 'QUEUED' ORDER BY created_at ASC LIMIT 20", 'scans queued improvement requests past backed-off rows');
expectIncludesById('support-delivery-worker', "event_uuid = 'work-request-' || ?", 'loads the matching WORK_REQUEST_SUBMITTED outbox payload');
expectIncludesById('support-delivery-worker', '/api/v1/support/edge/work-requests', 'posts to the support edge work-request endpoint');
expectIncludesById('support-delivery-worker', 'osiCloudHttp.requestJsonIpv4', 'posts through shared IPv4 HTTP helper');
expectIncludesById('support-delivery-worker', "flow.get('sync_state') || {}", 'resolves support server URL from sync_state first');
expectIncludesById('support-delivery-worker', "env.get('OSI_CLOUD_SERVER_URL')", 'resolves support server URL from OSI_CLOUD_SERVER_URL second');
expectIncludesById('support-delivery-worker', 'https://server.opensmartirrigation.org', 'falls back to the default support server URL');
expectIncludesById('support-delivery-worker', "headers: { 'Content-Type': 'application/json' }", 'sends no Authorization header');
expectExcludesById('support-delivery-worker', 'Authorization', 'support delivery Authorization header transmission');
expectIncludesById('support-delivery-worker', 'body.result || body.status', 'accepts result or status as terminal support response state');
expectIncludesById('support-delivery-worker', "flow.get('support_delivery_retries') || {}", 'loads retry state from flow context');
expectIncludesById('support-delivery-worker', "flow.set('support_delivery_retries', retries)", 'persists retry state to flow context');
expectIncludesById('support-delivery-worker', 'Math.min(300000 * Math.pow(2, retry.count), 3600000)', 'implements bounded exponential backoff');
expectIncludesById('support-delivery-worker', 'MAX_MISSING_OUTBOX_RETRIES', 'caps missing outbox retry state');
expectIncludesById('support-delivery-worker', 'missing_outbox_payload', 'marks stale missing outbox payloads terminal');
expectIncludesById('support-delivery-worker', 'let attempted = 0', 'tracks attempted rows separately from skipped backoff rows');
expectIncludesById('support-delivery-worker', 'attempted >= MAX_DELIVERIES_PER_TICK', 'prevents backed-off rows from consuming the delivery tick');
expectIncludesById('support-delivery-worker', "local_status = 'SUBMITTED'", 'marks accepted or duplicate work requests submitted');
expectIncludesById('support-delivery-worker', "local_status = 'REJECTED'", 'marks terminally rejected work requests rejected');
expectIncludesById('support-delivery-worker', 'response.statusCode === 404', 'retries on 404 instead of permanently rejecting');
expectIncludesById('support-delivery-worker', "cloud_status IN ('SUBMITTED','DUPLICATE')", 'guards cloud_status update against clobbering fresher statuses');
expectIncludesById('support-delivery-worker', '.close(', 'closes the delivery worker database handle');
expectFileIncludes('seed-blank.sql', seedSqlSource, 'trg_improvement_requests_outbox_ai', 'improvement request trigger exists');
expectFileIncludes('seed-blank.sql', seedSqlSource, "'WORK_REQUEST_SUBMITTED'", 'improvement request trigger emits WORK_REQUEST_SUBMITTED');
expectFileIncludes('seed-blank.sql', seedSqlSource, "'WORK_REQUEST'", 'improvement request trigger emits WORK_REQUEST aggregate type');
expectIncludesById('cmd-type-registry', 'REMOVE_DEVICE_FROM_ZONE:', 'allows cloud zone-detach commands through the pending-command guard');
expectIncludesById('cmd-type-registry', 'UNCLAIM_DEVICE:', 'allows cloud device-unclaim commands through the pending-command guard');
expectIncludes('Reject Indefinite Open', 'REMOVE_DEVICE_FROM_ZONE:', 'fallback command registry allows zone-detach commands before startup registry loads');
expectIncludes('Reject Indefinite Open', 'UNCLAIM_DEVICE:', 'fallback command registry allows device-unclaim commands before startup registry loads');
expectIncludesById('cmd-type-registry', 'UPSERT_DEVICE_NAME:', 'allows cloud device rename commands through the pending-command guard');
expectIncludesById('cmd-type-registry', 'UPSERT_ZONE_NAME:', 'allows cloud zone rename commands through the pending-command guard');
expectIncludes('Reject Indefinite Open', 'UPSERT_DEVICE_NAME:', 'fallback command registry allows device rename commands before startup registry loads');
expectIncludes('Reject Indefinite Open', 'UPSERT_ZONE_NAME:', 'fallback command registry allows zone rename commands before startup registry loads');
// The flows builders delegate to the installation helper's shared
// reportedSyncCapabilities list (as does the link request's build stage); the
// tokens themselves are pinned in SYNC_CAPABILITY_BASE above.
expectIncludesForEach(
  ['Build Cloud Bootstrap', 'Run Force Sync'],
  "const syncCapabilities = installation.reportedSyncCapabilities({ conditionalIrrigation: osiLib.require('osi-irrigation-policy'), zoneCommands: osiLib.require('zone-commands') });",
  'builds the advertised list through the shared capability builder from literal module probes'
);
expectIncludesById('sync-bootstrap-build', 'watermark_calibrations', 'includes retained WATERMARK calibration rows in bootstrap');
expectIncludesById('sync-force-build', 'watermark_calibrations', 'includes retained WATERMARK calibration rows in force sync');
expectExcludesById('sync-bootstrap-build', 'watermark_readings', 'does not bootstrap raw WATERMARK readings');
expectExcludesById('sync-force-build', 'watermark_readings', 'does not force-sync raw WATERMARK readings');
expectIncludes('Build UPDATE SQL', 'cmd.device_eui', 'accepts schema-shaped device_eui payloads for device-scoped SQL commands');
expectLibById('4f4a765f36cee6f3', 'osiLib', 'osi-lib', 'loads the entity-name helper through the osi-lib seam');
expectOrderedIncludesById('4f4a765f36cee6f3', [
  "if (commandType === 'UPSERT_ZONE') {",
  "var nameLoad = osiLib.require('entity-name');",
  'nameLoad.value.normalizeEntityName(cmd.name)',
  "var insertName = zoneName === null ? \"'Zone'\" : s(zoneName);",
  "var conflictName = zoneName === null ? 'irrigation_zones.name' : 'excluded.name';",
  '"ON CONFLICT(zone_uuid) DO UPDATE SET name=" + conflictName + ",',
], 'runs a legacy UPSERT_ZONE name through the rule and keeps the stored name when it fails');
expectExcludesById('4f4a765f36cee6f3', "s(cmd.name || 'Zone')", 'the unguarded legacy zone-name fallback that renamed a zone to "Zone"');
expectIncludesById('4f4a765f36cee6f3', 'keeping the stored zone name', 'warns instead of silently discarding an invalid legacy zone name');
expectIncludesById('4f4a765f36cee6f3', "sets.push('weather_source = '", 'stores weather_source from a legacy UPSERT_ZONE_CONFIG');
expectIncludesById('4f4a765f36cee6f3', 'weather_source=excluded.weather_source', 'stores weather_source from a legacy UPSERT_ZONE and keeps the stored value when absent');
expectIncludesById('4f4a765f36cee6f3', "sets.push('stage_started_on = ' + configStageStartedOn.sql)", 'stores stage_started_on from a legacy UPSERT_ZONE_CONFIG');
expectIncludesById('4f4a765f36cee6f3', "stageStartedOnRuleSql('irrigation_zones.phenological_stage'", 'applies the stage-date rules to a legacy UPSERT_ZONE of a stored zone');
expectIncludesById('4f4a765f36cee6f3', 'function stageStartedOnRuleSql(', 'clears on unset and starts a changed stage on the zone-local today, inside the statement');
expectIncludesById('4f4a765f36cee6f3', 'carried an invalid stage_started_on for', 'warns once, naming the zone, instead of storing an invalid start date');
expectWireById('sync-pending-split', 'reject-indefinite-open', 'routes pending cloud commands through the indefinite-open guard before the replay ledger');
expectWireById('sync-force-build', 'reject-indefinite-open', 'routes force-sync replayed commands through the indefinite-open guard before the replay ledger');
expectWireById('reject-indefinite-open', 's2120-unclaim-gate', 'routes guarded cloud commands through the issue #233 S2120 unclaim gate');
expectWireById('s2120-unclaim-gate', 'command-dedupe-dispatch', 'routes guarded cloud commands through the replay ledger');
expectWireById('s2120-unclaim-gate', 'journal-command-apply-fn', 'sends an S2120 unclaim to the appliers, where its irrigation-policy owner keeps the bound replay decision');
expectWireById('command-dedupe-dispatch', 'journal-command-apply-fn', 'routes non-duplicates through the journal-aware command applier');
expectWireById('command-dedupe-dispatch', '9d5e3035c3d069c4', 'publishes already-persisted exact replay ACKs without reclassification');
expectWireById('journal-command-apply-fn', 'terra-zone-config-command-apply-fn', 'routes recognized non-journal commands through the protected Terra zone-config applier');
expectWireById('journal-command-apply-fn', 'scoped-access-command-apply-fn', 'publishes atomically persisted journal ACKs onward through scoped-access handling');
expectWireById('terra-zone-config-command-apply-fn', 'zone-command-apply-fn', 'routes recognized non-Terra commands through the versioned zone applier');
expectWireById('terra-zone-config-command-apply-fn', '9d5e3035c3d069c4', 'publishes atomically persisted Terra zone-config ACKs');
expectWireById('zone-command-apply-fn', 'weather-zones-command-apply-fn', 'routes recognized non-zone commands through the weather station zones applier');
expectWireById('zone-command-apply-fn', '9d5e3035c3d069c4', 'publishes atomically persisted versioned zone ACKs');
expectWireById('weather-zones-command-apply-fn', 'installation-revision-command-apply-fn', 'routes non-weather commands through installation revisions');
expectWireById('installation-revision-command-apply-fn', 'entity-name-command-apply-fn', 'routes non-revision commands through the entity-name applier');
expectWireById('entity-name-command-apply-fn', 'watermark-config-command-apply-fn', 'routes non-name commands through the protected configuration gate');
expectWireById('watermark-config-command-apply-fn', '934bf2bc19a8ce22', 'falls through other commands to the existing router');
expectWireById('watermark-config-command-apply-fn', '9d5e3035c3d069c4', 'publishes atomically persisted protected configuration ACKs');
expectWireById('entity-name-command-apply-fn', '9d5e3035c3d069c4', 'publishes atomically persisted entity-name ACKs');
expectWireById('weather-zones-command-apply-fn', '9d5e3035c3d069c4', 'publishes atomically persisted weather station zones ACKs');
expectWireById('scoped-access-command-apply-fn', '934bf2bc19a8ce22', 'falls through recognized non-access commands to the existing router');
expectWireById('scoped-access-command-apply-fn', '9d5e3035c3d069c4', 'publishes atomically persisted scoped-access ACKs');
expectWireById('c8628cffe45f64f7', 'command-ack-queue-rest', 'routes STREGA command ACKs through the durable ACK queue');
expectWireById('cs-reg-cloud-ack-fn', 'command-ack-queue-rest', 'routes special command ACKs through the durable ACK queue');
expectWireById('lsn50-mode-ack-link-in', 'command-ack-queue-rest', 'routes LSN50 command ACKs through the durable ACK queue');
expectWireById('command-ack-queue-rest', '9d5e3035c3d069c4', 'preserves MQTT command ACK telemetry after durable queueing');
const outboxRetentionTick = findNodeById('outbox-retention-tick');
expectCondition(
  !!outboxRetentionTick,
  'has a scheduled sync outbox retention tick',
  'missing outbox-retention-tick node'
);
if (outboxRetentionTick) {
  expectEqual(outboxRetentionTick.crontab, '0 2 * * *', 'sync outbox retention runs daily at 02:00');
}
expectIncludes('Prune Sync Outbox', 'OSI_OUTBOX_RETENTION_DAYS', 'uses a configurable sync outbox retention window');
expectIncludes('Prune Sync Outbox', 'DELETE FROM sync_outbox', 'prunes delivered sync outbox rows');
expectIncludes('Prune Sync Outbox', 'delivered_at IS NOT NULL', 'does not prune pending sync outbox rows');
expectIncludes('Prune Sync Outbox', 'PRAGMA wal_checkpoint(TRUNCATE)', 'attempts a WAL checkpoint after deleting old outbox rows');
expectWireById('outbox-retention-tick', 'prune-sync-outbox', 'runs the sync outbox retention function');
expectNodeTypeById('sync-outbox-recover-http', 'http in', 'exposes the exact-UUID outbox recovery route');
expectWireById('sync-outbox-recover-http', 'sync-outbox-recover-admin-guard', 'routes outbox recovery through the admin bearer guard');
expectWireById('sync-outbox-recover-admin-guard', 'sync-outbox-recover-fn', 'passes only authorized outbox recovery requests to the worker');
expectWireById('sync-outbox-recover-admin-guard', 'sync-outbox-recover-response', 'answers rejected outbox recovery authorization on the route response');
expectWireById('sync-outbox-recover-fn', 'sync-outbox-recover-response', 'answers outbox recovery validation and execution');
expectIncludes('Admin Guard: Outbox Recovery', "authorizeAdminRead", 'requires the existing HMAC bearer and scoped admin role');
expectIncludes('Recover Rejected Outbox', "osiLib.require('rejection-recovery')", 'loads the shared rejection recovery helper');
expectIncludes('Recover Rejected Outbox', 'execute === true', 'requires explicit execute opt-in');
expectIncludes('Recover Rejected Outbox', 'recoverOutbox', 'uses the shared atomic recovery implementation');
expectIncludes('Run Force Sync', "'X-OSI-Sync-Protocol': '2'", 'uses sync protocol v2 for manual force-sync outbox and command polling');
expectIncludes('Run Force Sync', 'classifySyncResults', 'manual force-sync classifies each protocol-v2 event result before applying it');
expectIncludes('Run Force Sync', 'pendingRes.payload.commands', 'manual force-sync accepts protocol-v2 pending-command envelopes');
expectIncludes('Build Sync State', 'gatewayIdentity = {', 'returns gateway identity diagnostics in sync state');
expectIncludes('Build Sync State', 'migrationPending', 'reports pending gateway migration state in sync state');
expectIncludes('Build Sync State', 'lastMigrationResult', 'reports last gateway migration result in sync state');
expectIncludes('Build Cloud Bootstrap', 'const sensorDataRows = await q([', 'loads bootstrap sensor history before reordering it');
expectIncludes('Build Cloud Bootstrap', 'const sensorData = sensorDataRows.slice().reverse();', 'replays bootstrap sensor history oldest-to-newest');
expectIncludes('Build Cloud Bootstrap', 'const dendroReadingsRows = await q([', 'loads bootstrap dendro history before reordering it');
expectIncludes('Build Cloud Bootstrap', 'const dendroReadings = dendroReadingsRows.slice().reverse();', 'replays bootstrap dendro history oldest-to-newest');
expectIncludes('Build Cloud Bootstrap', 'function normalizeIsoTimestamp(value)', 'normalizes malformed edge timestamps before bootstrap sync');
expectIncludes('Build Cloud Bootstrap', 'deleted_at: normalizeIsoTimestamp(z.deleted_at)', 'normalizes zone tombstone timestamps before bootstrap sync');
expectIncludes('Build Cloud Bootstrap', 'prediction_card_enabled: !!Number(z.prediction_card_enabled || 0)', 'exports the prediction-card flag in bootstrap payloads');
expectIncludes('Build Cloud Bootstrap', "...(z.weather_source && z.weather_source !== 'auto' ? { weather_source: z.weather_source } : {})", 'exports the zone weather provider in bootstrap payloads only when it is not auto, never as a default (review I1)');
expectIncludes('Build Cloud Bootstrap', 'iz.stage_started_on', 'includes the stage start date in bootstrap snapshots');
expectIncludes('Build Cloud Bootstrap', 'stage_started_on: z.stage_started_on || null', 'exports the stage start date in bootstrap payloads');
expectIncludes('Build Cloud Bootstrap', 'devices: devices.map(sanitizeSyncRow)', 'normalizes device tombstone timestamps before bootstrap sync');
expectIncludes('Build Cloud Bootstrap', 'schedules: schedules.map(sanitizeSyncRow)', 'normalizes schedule timestamps before bootstrap sync');
expectIncludes('Build Cloud Bootstrap', 'LEFT JOIN devices d ON d.deveui = dd.deveui AND d.deleted_at IS NULL', 'ignores deleted devices when exporting bootstrap sensor history');
expectIncludes('Build Cloud Bootstrap', 'LEFT JOIN devices d ON d.deveui = dr.deveui AND d.deleted_at IS NULL', 'ignores deleted devices when exporting bootstrap dendro history');
expectIncludes('Build Cloud Bootstrap', 'LEFT JOIN irrigation_zones iz ON iz.id = d.irrigation_zone_id AND iz.deleted_at IS NULL', 'ignores deleted zones when exporting bootstrap history');
expectIncludes('Mark Bootstrap Synced', "(payload || {}).detail || 'Bootstrap sync failed'", 'preserves server ProblemDetail details for bootstrap errors');
expectWireById('al-link-handle-auth', 'al-link-store-mqtt', 'persists MQTT credentials after successful account linking');
expectWireById('al-link-store-mqtt', 'al-link-finalize', 'finalizes linked-account state only after MQTT config persistence');
expectWireById('al-link-finalize', 'al-link-success', 'formats a success response only after linked-account finalization');
expectWireById('al-link-finalize', 'al-link-rollback-mqtt', 'rolls back MQTT credentials when linked-account finalization fails');
expectWireById('al-link-success', 'al-link-restart-node-red', 'schedules restart only after link success is fully prepared');
expectWireById('al-link-restart-node-red', 'al-link-bootstrap-link-out', 'triggers an immediate bootstrap only after scheduling the link restart');
expectWireById('al-link-restart-node-red', 'al-link-clear-state', 'clears transient link state only after successful link restart scheduling');
expectMissingNodeById('al-link-build-claim', 'the legacy claim-bulk account-link request path');
expectMissingNodeById('al-link-server-claim', 'the legacy claim-bulk account-link HTTP request path');
expectMissingNodeById('al-link-handle-claim', 'the legacy claim-bulk response handler');
expectMissingNodeById('al-link-db-update', 'the legacy pre-MQTT link finalization query');
expectWireById('sync-bootstrap-account-link-in', 'sync-bootstrap-build', 'routes post-link bootstrap triggers into the bootstrap builder');
expectWireById('al-unlink-func', 'al-unlink-clear-mqtt', 'clears MQTT credentials only after unlink auth succeeds');
expectWireById('al-unlink-clear-mqtt', 'al-unlink-db', 'clears linked account state only after MQTT credentials are removed');
expectWireById('al-unlink-db', 'al-unlink-restore-mqtt', 'restores MQTT credentials when unlink database cleanup fails');
expectWireById('al-unlink-format', 'al-unlink-restart-node-red', 'schedules restart only after unlink state is cleared successfully');
expectWireById('al-unlink-restart-node-red', 'al-link-clear-state', 'clears transient link state only after successful unlink restart scheduling');
for (const id of ['al-link-store-mqtt','al-unlink-clear-mqtt']) {
  expectIncludesById(id, 'return [msg, null];', 'defers configuration writes to the transactional finalizer');
}
for (const id of ['al-link-rollback-mqtt','al-unlink-restore-mqtt']) {
  expectIncludesById(id, 'return msg;', 'forwards errors after module-owned recovery');
}
expectIncludes('Finalize linked account state', 'await accountConfigTransaction(db,', 'coordinates link SQL and MQTT with durable recovery');
expectIncludes('Clear linked account state', 'await accountConfigTransaction(db,', 'coordinates disconnect SQL and MQTT with durable recovery');
expectWireById('al-link-handle-auth', 'al-link-clear-state', 'cleans up rejected remote responses');
expectWireById('al-link-store-mqtt', 'al-link-clear-state', 'cleans up wiring-stage failures');
for (const marker of ['writeAccountJournal(options.fs', 'await mutate(tx)', 'writeMqttConfig(options.cp, options.desired)',
  'configCommitMatches(tx, journal.marker)', 'fs.fsyncSync(fd)', 'link_recovery_required']) {
  if (!accountLinkSource.includes(marker)) fail('account-link coordinator missing '+marker);
}
expectExcludes('Finalize linked account state', '/etc/init.d/node-red restart', 'direct service restart during link persistence');
expectIncludes('Schedule Link Restart', "accountLinkStage('restartLink',", 'publishes the durable link restart obligation through the module');
expectWireById('al-link-build-req', 'al-link-success', 'returns a recovered committed link without cloud authentication');
expectExcludes('Schedule Link Restart', '/etc/init.d/node-red restart', 'does not restart Node-RED directly');
expectIncludes('Schedule Unlink Restart', "accountLinkStage('restartDisconnect',", 'publishes the durable disconnect restart obligation through the module');
if (!accountLinkSource.includes('journal.restart_pending = true')) fail('account finalization must retain a durable restart obligation');
expectExcludes('Schedule Unlink Restart', '/etc/init.d/node-red restart', 'does not restart Node-RED directly');
const cloudRestNodeIds = [
  'al-link-server-auth',
  'sync-bootstrap-http',
  'sync-outbox-http',
  'sync-pending-http',
  'sync-refresh-http'
];
for (const nodeId of cloudRestNodeIds) {
  expectNodeTypeById(nodeId, 'function', 'uses function node for IPv4 cloud REST');
  expectLibById(nodeId, 'osiCloudHttp', 'osi-cloud-http', 'imports the IPv4 cloud REST helper');
  expectIncludesById(nodeId, 'requestJsonIpv4', 'calls requestJsonIpv4');
  expectIncludesById(nodeId, 'Cloud REST IPv4 request failed', 'preserves IPv4 request failures as message payloads');
}
expectIncludes('Run Force Sync', 'osiCloudHttp.requestJsonIpv4', 'uses the shared IPv4 cloud REST helper');
expectLibById('sync-force-build', 'osiCloudHttp', 'osi-cloud-http', 'imports the IPv4 helper for manual force sync');
expectIncludes('Run Force Sync', 'COALESCE(u.server_username, u.username) AS claimed_by_username', 'uses linked cloud usernames in force-sync device snapshots');
expectIncludes('Run Force Sync', 'COALESCE(u.server_username, u.username) AS username', 'uses linked cloud usernames in force-sync zone snapshots');
expectIncludes('Run Force Sync', 'd.strega_model', 'includes STREGA model metadata in force-sync device snapshots');
expectIncludes('Run Force Sync', 'd.current_state', 'includes STREGA current state in force-sync device snapshots');
expectIncludes('Run Force Sync', 'd.target_state', 'includes STREGA target state in force-sync device snapshots');
expectIncludes('Run Force Sync', "'  dd.lsn50_mode_code,'", 'includes observed LSN50 mode in force-sync sensor data');
expectIncludes('Run Force Sync', "'  dd.adc_ch1v,'", 'includes dendrometer reference voltage in force-sync sensor data');
expectIncludes('Run Force Sync', "'  dd.dendro_ratio,'", 'includes dendrometer ratio in force-sync sensor data');
expectIncludes('Run Force Sync', "'  dd.dendro_mode_used,'", 'includes the selected dendrometer path in force-sync sensor data');
expectIncludes('Run Force Sync', "'  dd.dendro_stem_change_um,'", 'includes baseline-relative stem change in force-sync sensor data');
expectIncludes('Run Force Sync', 'iz.area_m2', 'includes zone area in force-sync snapshots');
expectIncludes('Run Force Sync', 'iz.irrigation_efficiency_pct', 'includes zone irrigation efficiency in force-sync snapshots');
expectIncludes('Run Force Sync', 'COALESCE(iz.prediction_card_enabled, 0) AS prediction_card_enabled', 'includes the prediction-card flag in force-sync snapshots');
expectIncludes('Run Force Sync', 'iz.weather_source', 'includes the zone weather provider in force-sync snapshots');
expectIncludes('Run Force Sync', "'  dd.rain_mm_per_10min,'", 'includes normalized rain telemetry in force-sync sensor data');
expectIncludes('Run Force Sync', "'  dd.flow_liters_per_10min,'", 'includes normalized flow telemetry in force-sync sensor data');
expectIncludes('Run Force Sync', 'AS event_uuid', 'synthesizes stable irrigation event UUIDs for forced bootstrap snapshots');
expectIncludes('Run Force Sync', 'gatewayLocations,', 'includes gateway GPS state in forced sync payloads');
expectIncludes('Run Force Sync', 'edgeBuildVersion,', 'includes the edge build version in forced bootstrap gateway metadata');
expectIncludes('Run Force Sync', 'syncCapabilities', 'includes sync capabilities in forced bootstrap gateway metadata');
expectIncludes('Run Force Sync', 'const sensorDataRows = await q([', 'loads force-sync sensor history before reordering it');
expectIncludes('Run Force Sync', 'const sensorData = sensorDataRows.slice().reverse();', 'replays force-sync sensor history oldest-to-newest');
expectIncludes('Run Force Sync', 'const dendroReadingsRows = await q([', 'loads force-sync dendro history before reordering it');
expectIncludes('Run Force Sync', 'const dendroReadings = dendroReadingsRows.slice().reverse();', 'replays force-sync dendro history oldest-to-newest');
expectIncludes('Run Force Sync', 'function normalizeIsoTimestamp(value)', 'normalizes malformed edge timestamps before forced bootstrap sync');
expectIncludes('Run Force Sync', 'deleted_at: normalizeIsoTimestamp(z.deleted_at)', 'normalizes zone tombstone timestamps before forced bootstrap sync');
expectIncludes('Run Force Sync', 'prediction_card_enabled: !!Number(z.prediction_card_enabled || 0)', 'exports the prediction-card flag in forced bootstrap payloads');
expectIncludes('Run Force Sync', "...(z.weather_source && z.weather_source !== 'auto' ? { weather_source: z.weather_source } : {})", 'exports the zone weather provider in forced bootstrap payloads only when it is not auto, never as a default (review I1)');
expectIncludes('Run Force Sync', 'iz.stage_started_on', 'includes the stage start date in force-sync snapshots');
expectIncludes('Run Force Sync', 'stage_started_on: z.stage_started_on || null', 'exports the stage start date in forced bootstrap payloads');
expectIncludes('Run Force Sync', 'devices: devices.map(sanitizeSyncRow)', 'normalizes device tombstone timestamps before forced bootstrap sync');
expectIncludes('Run Force Sync', 'schedules: schedules.map(sanitizeSyncRow)', 'normalizes schedule timestamps before forced bootstrap sync');
expectIncludes('Run Force Sync', 'LEFT JOIN devices d ON d.deveui = dd.deveui AND d.deleted_at IS NULL', 'ignores deleted devices when exporting force-sync sensor history');
expectIncludes('Run Force Sync', 'LEFT JOIN devices d ON d.deveui = dr.deveui AND d.deleted_at IS NULL', 'ignores deleted devices when exporting force-sync dendro history');
expectIncludes('Run Force Sync', 'LEFT JOIN irrigation_zones iz ON iz.id = d.irrigation_zone_id AND iz.deleted_at IS NULL', 'ignores deleted zones when exporting force-sync history');
expectIncludes('Run Force Sync', "(bootstrapRes.payload || {}).detail || 'Bootstrap sync failed'", 'preserves server ProblemDetail details in force-sync bootstrap errors');
expectIncludes('Run Force Sync', "pendingCommands: { attempted: false, succeeded: true, fetchedCount: 0, queuedCount: 0, appliesAfterResponse: false, applyPhase: 'NO_PENDING_COMMANDS'", 'initializes pending-command apply semantics in force-sync summary');
expectIncludes('Run Force Sync', 'summary.pendingCommands.appliesAfterResponse = queueablePendingCommands.length > 0;', 'marks force-sync pending commands as applying after the HTTP response');
expectIncludes('Run Force Sync', "summary.pendingCommands.applyPhase = queueablePendingCommands.length > 0 ? 'QUEUED_LOCAL_APPLY' : 'NO_PENDING_COMMANDS';", 'reports force-sync pending-command apply phase explicitly');
expectIncludes('Run Force Sync', 'msg._forceSyncInternal', 'supports internally queued force-sync sweeps from cloud commands');
expectIncludes('Run Force Sync', 'queueablePendingCommands', 'filters pending commands before queueing them locally');
expectIncludes('Run Force Sync', "commandType || '').trim().toUpperCase() !== 'FORCE_EDGE_SYNC'", 'prevents force-edge-sync commands from recursing through pending-command replay');
expectIncludes('Run Force Sync', 'rejectedCandidates', 'surfaces rejected migration candidates in force-sync migration state');
expectIncludes('Daily Dendrometer Analytics', 'const recoveryThreshold=(calibration.thresholds.mild||DA.CALIBRATIONS.default.thresholds.mild)*(phenoMod>0?phenoMod:1.0);', 'uses calibration-aware recovery threshold');
expectIncludes('Daily Dendrometer Analytics', 't.twd_night_um<recoveryThreshold', 'uses absolute night TWD in recovery verification');
expectIncludes('Daily Dendrometer Analytics', "date>=date('${ANALYTICS_DATE}','-3 days')", 'uses the exact previous-three-day recovery window');
expectIncludes('Daily Dendrometer Analytics', "stressAdjustment='vpd_downgrade';", 'downgrades stress on high-VPD good-recovery days');
expectIncludes('Daily Dendrometer Analytics', "stressAdjustment='vpd_upgrade';", 'upgrades stress on low-VPD poor-recovery days');
expectIncludes('Daily Dendrometer Analytics', 'sdVpdR2Current=DA.computeR2(', 'computes rolling SD-VPD correlation');
expectIncludes('Daily Dendrometer Analytics', 'sdVpdDecoupled=sdVpdR2Current!=null&&sdVpdR2Current<0.5*bl.sd_vpd_r2_baseline;', 'flags SD-VPD decoupling against the baseline');
expectIncludes('Daily Dendrometer Analytics', 't.baseline_complete===1', 'requires completed baselines for recovery verification pass checks');
expectIncludes('Daily Dendrometer Analytics', 't.mds_norm>0.7', 'requires strong MDS recovery before ending verification');
expectIncludes('Daily Dendrometer Analytics', 'vpd_override_summary:vpdOverrideSummary', 'stores VPD override diagnostics in recommendation_json');
expectIncludes('Daily Dendrometer Analytics', 'sd_vpd_summary:sdVpdSummary', 'stores SD-VPD diagnostics in recommendation_json');
expectIncludes('Get Zone Recommendations', 'zdr.recommendation_json', 'returns recommendation_json from the zone recommendation query');
expectIncludes('Get Zone Recommendations', 'recommendation_json:r.recommendation_json ?? null', 'exposes recommendation_json in the local recommendations API');
expectIncludes('Daily Dendrometer Analytics', 'DA.createWeatherInputs(', 'loads the module weather-input resolver');
expectIncludes('Daily Dendrometer Analytics', 'weatherInputs.forZone(', 'uses the module weather-input resolver for each zone');
const dendroWeatherRoot = path.join(path.dirname(flowPath), 'node-red/osi-dendro-analytics');
expectFileIncludes('osi-dendro-analytics/index.js', fs.readFileSync(path.join(dendroWeatherRoot, 'index.js'), 'utf8'), "require('./weather-inputs').createWeatherInputs", 'delegates weather inputs to the shipped implementation');
expectFileIncludes('osi-dendro-analytics/weather-inputs.js', fs.readFileSync(path.join(dendroWeatherRoot, 'weather-inputs.js'), 'utf8'), "env.get('OPENAGRI_WEATHER_RADIUS_KM')", 'supports configurable OpenAgri history search radius for edge analytics');
expectIncludes('Get Zone Environment Summary', 'CREATE TABLE IF NOT EXISTS zone_weather_cache', 'creates a local weather cache table for environment summaries');
expectIncludes('Get Zone Environment Summary', "env.get('OPENAGRI_WEATHER_CURRENT_CACHE_MINUTES')", 'supports configurable current-weather cache TTL');
expectIncludes('Get Zone Environment Summary', "env.get('OPENAGRI_WEATHER_FORECAST_CACHE_MINUTES')", 'supports configurable forecast cache TTL');
expectIncludes('Get Zone Environment Summary', "const lib = urlString.startsWith('https:') ? httpsLib : httpLib;", 'uses imported HTTP clients inside the Node-RED function runtime');
expectFileIncludes('osi-zone-env/index.js', zoneEnvModuleSource, "preferredSource: usingLocal ? 'local'", 'prioritizes local sensor climate over online weather for agronomic metrics');
expectIncludes('Get Zone Environment Summary', 'LEFT JOIN gateway_locations gl ON gl.gateway_device_eui = iz.gateway_device_eui', 'falls back to mirrored gateway coordinates when a zone has no explicit location');
expectIncludes('Get Zone Environment Summary', 'SELECT date,rainfall_mm,flow_liters,rain_source,computed_at FROM zone_daily_environment', 'uses daily zone environment totals for water summary');
expectIncludes('Get Zone Environment Summary', 'estimatedByDate[localDate] = ZE.round((estimatedByDate[localDate] || 0) + liters, 2);', 'sums STREGA expectation liters separately from measured flow meter totals');
expectIncludes('Get Zone Environment Summary', 'ZE.localDateIso(row.commanded_at, zone && zone.timezone, Date.now())', 'buckets STREGA estimated liters by zone-local date');
expectIncludes('Get Zone Environment Summary', "COALESCE(reconciliation_state,'') NOT IN ('CANCELLED','STALE_NO_OBSERVATION')", 'excludes cancelled and stale-unobserved STREGA expectations from estimated irrigation totals');
expectExcludes('Get Zone Environment Summary', 'substr(commanded_at,1,10)', 'UTC date slicing for STREGA estimated liters');
expectIncludes('Get Zone Environment Summary', 'irrigationTodayMeasuredLiters', 'returns measured flow-meter liters under an honest field name');
expectIncludes('Get Zone Environment Summary', 'irrigationTodayEstimatedLiters', 'returns estimated valve-time liters under an honest field name');
expectIncludes('Get Zone Environment Summary', 'measuredIrrigationNetMm', 'computes effective mm for measured irrigation separately');
expectIncludes('Get Zone Environment Summary', 'estimatedIrrigationNetMm', 'computes effective mm for estimated irrigation separately');
expectIncludes('Get Zone Environment Summary', 'ZE.overlayLocalWaterIrrigationSplit(sharedSummary.water, water, water.todayDate)', 'preserves local measured/estimated irrigation split when shared server water is displayed');
expectIncludes('Get Zone Environment Summary', 'water: displayWater,', 'returns the irrigation-split overlay instead of raw shared server water');
expectIncludes('Save Zone Irrigation Calibration', 'INSERT INTO zone_irrigation_calibration', 'upserts zone irrigation calibration through the local API');
expectIncludes('Save Zone Irrigation Calibration', 'measured_flow_rate_lpm', 'writes the measured flow rate to the calibration table');
expectIncludes('Save Zone Irrigation Calibration', 'measurement_method', 'writes the operator-entered measurement method to the calibration table');
expectExcludes('Save Zone Irrigation Calibration', 'measured_flow_rate_lpm REAL NOT NULL', 'NOT NULL measured flow rate in runtime calibration create table');
expectExcludes('Save Zone Irrigation Calibration', 'measurement_method TEXT NOT NULL', 'NOT NULL measurement method in runtime calibration create table');
expectExcludes('Save Zone Irrigation Calibration', 'measured_at TEXT NOT NULL', 'NOT NULL measured-at timestamp in runtime calibration create table');
expectExcludes('Save Zone Irrigation Calibration', 'created_at TEXT NOT NULL', 'NOT NULL created-at timestamp in runtime calibration create table');
expectExcludes('Save Zone Irrigation Calibration', 'updated_at TEXT NOT NULL', 'NOT NULL updated-at timestamp in runtime calibration create table');
expectFileIncludes('deploy.sh', deployScript, 'run_schema_migration || exit 1', 'runs the ordered migration runner during deploy');
expectFileIncludes('deploy.sh', deployScript, 'database/migrations/ordered/$migration', 'fetches ordered migration files from the manifest during deploy');
expectFileIncludes('deploy.sh', deployScript, 'scripts/migrate-cli.js', 'fetches the deploy-time migration CLI');
expectFileIncludes('deploy.sh', deployScript, 'scripts/baseline-existing-db.js', 'fetches the semantic baseline tool for first-run devices');
expectFileIncludes('deploy.sh', deployScript, 'scripts/repair-sync-outbox-v2.js', 'fetches the pre-baseline sync_outbox repair');
expectFileExcludes('deploy.sh', deployScript, 'CREATE TABLE IF NOT EXISTS zone_irrigation_calibration', 'inline zone irrigation calibration DDL in deploy.sh');
expectFileExcludes('deploy.sh', deployScript, 'measured_flow_rate_lpm REAL,', 'inline nullable measured flow rate deploy repair');
expectFileExcludes('deploy.sh', deployScript, 'measurement_method     TEXT,', 'inline nullable measurement method deploy repair');
expectFileExcludes('deploy.sh', deployScript, 'measured_at            TEXT,', 'inline nullable measured-at deploy repair');
expectFileExcludes('deploy.sh', deployScript, 'created_at             TEXT,', 'inline nullable created-at deploy repair');
expectFileExcludes('deploy.sh', deployScript, 'updated_at             TEXT', 'inline nullable updated-at deploy repair');
expectCalibrationCreateTableParity();
expectFileIncludes('api.ts', reactGuiApiSource, 'updateCalibration: async (zoneId: number', 'adds a shared client helper for zone irrigation calibration');
expectFileIncludes('api.ts', reactGuiApiSource, "await api.post(`/api/irrigation-zones/${zoneId}/calibration`, payload);", 'targets the local zone irrigation calibration endpoint');
expectFileIncludes('api.ts', reactGuiApiSource, 'rename: async (zoneId: number, name: string)', 'adds a shared client helper for zone rename');
expectFileIncludes('api.ts', reactGuiApiSource, "await api.put<ZoneRenameResult>(`/api/irrigation-zones/${zoneId}/name`, { name });", 'targets the local zone rename endpoint');
expectFileIncludes('api.ts', reactGuiApiSource, 'rename: async (deveui: string, name: string)', 'adds a shared client helper for device rename');
expectFileIncludes('api.ts', reactGuiApiSource, "await api.put<DeviceRenameResult>(`/api/devices/${deveui}/name`, { name });", 'targets the local device rename endpoint');
expectFileIncludes('IrrigationZoneCard.tsx', irrigationZoneCardSource, '<EditableName', 'renames the zone from its card heading');
expectFileIncludes('IrrigationZoneCard.tsx', irrigationZoneCardSource, 'irrigationZonesAPI.rename(zone.id,', 'sends the zone rename through the shared client helper');
expectFileIncludes('KiwiSensorCard.tsx', kiwiSensorCardSource, '<EditableName', 'renames the device from the Kiwi card heading');
expectFileIncludes('KiwiSensorCard.tsx', kiwiSensorCardSource, 'devicesAPI.rename(device.deveui,', 'sends the device rename through the shared client helper');
expectFileIncludes('farming.ts', farmingTypesSource, 'irrigationTodayMeasuredLiters', 'types measured irrigation separately from estimated irrigation');
expectFileIncludes('farming.ts', farmingTypesSource, 'irrigationTodayEstimatedLiters', 'types estimated irrigation separately from measured irrigation');
expectFileExcludes('WaterTab.tsx', fs.readFileSync(path.resolve(__dirname, '..', 'web', 'react-gui', 'src', 'components', 'farming', 'environment', 'WaterTab.tsx'), 'utf8'), 'irrigationTodayMeasuredLiters ?? water.irrigationTodayLiters', 'legacy mixed irrigation fallback under the measured label');
expectFileExcludes('WaterTab.tsx', fs.readFileSync(path.resolve(__dirname, '..', 'web', 'react-gui', 'src', 'components', 'farming', 'environment', 'WaterTab.tsx'), 'utf8'), 'day.measuredIrrigationLiters ?? day.irrigationLiters', 'legacy daily mixed irrigation fallback under the measured label');
expectFileExcludes('IrrigationZoneCard.tsx', irrigationZoneCardSource, 'irrigationTodayMeasuredLiters ?? environmentSummary.water.irrigationTodayLiters', 'legacy mixed irrigation fallback under the measured label');
expectIncludes('Get Zone Environment Summary', 'const water = await buildWaterEnvironment', 'builds a dedicated water summary block');
expectIncludes('Get Zone Environment Summary', 'weather_provider_unavailable', 'falls back instead of throwing when weather providers fail');
expectIncludes('Get Zone Environment Summary', 'safeResolveOnlineCurrent', 'wraps online weather section construction');
expectIncludes('Get Zone Environment Summary', 'safeResolveForecast', 'wraps forecast section construction');
expectFileIncludes('osi-zone-env/index.js', zoneEnvModuleSource, 'maxTempC: day.maxTempC ?? day.temperatureMaxC ?? null', 'returns the frontend daily forecast high-temperature field');
expectFileIncludes('osi-zone-env/index.js', zoneEnvModuleSource, 'minTempC: day.minTempC ?? day.temperatureMinC ?? null', 'returns the frontend daily forecast low-temperature field');
expectFileIncludes('osi-zone-env/index.js', zoneEnvModuleSource, 'rainProbabilityPct: day.rainProbabilityPct ?? day.precipitationProbabilityPct ?? null', 'returns the frontend daily forecast rain-probability field');
expectFileIncludes('osi-zone-env/index.js', zoneEnvModuleSource, 'tempC: hour.tempC ?? hour.airTemperatureC ?? null', 'returns the frontend hourly forecast temperature field');
expectIncludes('Get Zone Environment Summary', 'areaM2: ZE.toFiniteNumber(zone && zone.area_m2)', 'exposes zone area in water summary');
expectIncludes('Get Zone Environment Summary', 'const sensorHealth = ZE.buildSensorHealth(deviceRows, local);', 'reports water sensor health and warnings');
expectIncludes('Build Telemetry', 'lsn50_mode_code: observedModeCode', 'publishes observed LSN50 mode in edge telemetry');
expectIncludes('Build Telemetry', 'convertHzToKPa(numberOrNull(obj.watermark1_frequency))', 'converts Kiwi watermark frequency telemetry to kPa for cloud mirroring');
expectIncludes('Build Telemetry', "var isLsn50 = profileKind === 'DRAGINO_LSN50';", 'gates LSN50-only telemetry fields by profile');
expectIncludes('Build Telemetry', 'var observedModeCode = isLsn50 && rawLsn50 && rawLsn50.modeCode != null ? rawLsn50.modeCode : null;', 'avoids assigning LSN50 mode codes to Kiwi telemetry');
expectIncludes('Build Telemetry', "profileKind === 'STREGA_VALVE'", 'skips valve uplinks in sensor telemetry mirroring');
expectIncludes('Build Telemetry', 'normalizeStregaEnvironment', 'applies sentinel-aware STREGA environmental normalization in cloud telemetry');
expectIncludes('Build Telemetry', 'if (!profileKind && swtWm1 === null && swtWm2 === null', 'skips unknown no-data uplinks instead of defaulting them to Kiwi');
expectIncludes('Build Telemetry', 'loadLsn50Config', 'loads local dendrometer config before telemetry conversion');
expectIncludes('Build Telemetry', 'var rawLsn50 = isLsn50 && data.data ? dendro.decodeRawAdcPayload(data.data) : null;', 'reuses shared raw LSN50 ADC decoding in telemetry mirroring');
expectIncludes('Build Telemetry', 'var derived = dendro.buildDendroDerivedMetrics({', 'reuses shared dendrometer path selection in telemetry mirroring');
expectIncludes('Build Telemetry', 'dendro.computeDendroDeltaMm({', 'reuses shared dendrometer delta handling in telemetry mirroring');
expectIncludes('Build Telemetry', 'dendro_stem_change_um: stemChangeUm,', 'publishes baseline-relative stem change in live MQTT telemetry');
expectExcludes('Build Telemetry', "if (profileKind === 'STREGA_VALVE') return null;", 'dropping STREGA telemetry from cloud MQTT mirroring');
expectIncludes('Build Telemetry', 'gatewayDeviceEui: piEui', 'includes the gateway transport identity in cloud telemetry payloads');
expectIncludesById('81c98fb07344a787', "env.get('CHIRPSTACK_PROFILE_KIWI')", 'uses env-backed Kiwi profile routing');
expectIncludesById('81c98fb07344a787', "env.get('CHIRPSTACK_PROFILE_CLOVER')", 'uses env-backed Clover profile routing');
expectIncludesById('strega-process-fn', "getProfileKind(data.deviceInfo || {})", 'derives STREGA profile routing on the dedicated edge path');
expectIncludesById('strega-process-fn', 'decodeStregaFallback', 'falls back to the managed STREGA codec when ChirpStack has no decoded object');
expectIncludesById('strega-process-fn', 'normalizeBatteryPercent', 'normalizes Gen1 STREGA battery values for local storage');
expectIncludesById('strega-process-fn', 'normalizeStregaEnvironment', 'drops the FFFF/FFFF sentinel environmental pair in local storage');
expectIncludesById('strega-process-fn', 'normalizeStateFromValveBit', 'maps the Gen1 STREGA valve bit into local OPEN/CLOSED state');
expectIncludes('Decode LSN50', 'const rawDecoded = data.data ? dendro.decodeRawAdcPayload(data.data) : null;', 'uses the shared raw LSN50 ADC decoder');
expectIncludes('Decode LSN50', 'adcCh1V = dendro.toFiniteNumber(obj.ADC_CH1V);', 'reads ADC_CH1V from decoded MOD3 payloads');
expectIncludes('Decode LSN50', 'adcCh4V = dendro.toFiniteNumber(obj.ADC_CH4V);', 'reads ADC_CH4V when present without using it for dendrometer conversion');
expectIncludes('Decode LSN50', 'const observedModeCode = rawDecoded && rawDecoded.modeCode != null ? rawDecoded.modeCode : null;', 'decodes observed LSN50 mode from shared raw uplink parsing');
expectIncludes('Decode LSN50', "env.get('CHIRPSTACK_PROFILE_LSN50')", 'filters uplinks to the env-backed LSN50 profile');
expectIncludes('Decode LSN50', 'chameleonPayloadVersion', 'normalizes Chameleon payload version from decoder output');
expectIncludes('Decode LSN50', 'chameleonR1OhmComp', 'normalizes Chameleon compensated resistance fields');
expectIncludes('Decode LSN50', 'rawPayloadB64: msg._rawPayload', 'keeps the raw LoRaWAN payload base64 for Chameleon replay');
expectIncludes('Decode LSN50', 'dendro.isUnreadChameleonV3(data)', 'drops an IM6 V3 uplink its profile codec left undecoded before any fallback or write');
expectIncludes('Decode LSN50', "Number(data.fPort) === 2 && dendro.isUnreadChameleonV3(data)", 'pins the V3 drop to FPort 2');
expectIncludes('Build Telemetry', 'dendro.isUnreadChameleonV3(data)', 'drops an IM6 V3 uplink its profile codec left undecoded before publishing it to the cloud');
expectFileIncludes('dragino_lsn50_decoder.js', lsn50CodecSource, 'function isChameleonV2Frame(bytes)', 'ships Chameleon V2 frame detection');
expectFileIncludes('dragino_lsn50_decoder.js', lsn50CodecSource, 'decode.Chameleon_Data_Invalid', 'ships simplified Chameleon V2 status handling');
expectIncludes('Apply Config', 'd.modeCodeToStore = d.observedModeCode != null ? d.observedModeCode : effectiveMode;', 'stores observed or configured LSN50 mode on ingest');
expectIncludes('Apply Config', 'chameleon.buildChameleonSwtMetrics', 'derives Chameleon SWT metrics without bypassing dendrometer logic');
expectIncludes('Apply Config', 'd.swt1Kpa = swt.swt1Kpa;', 'stores derived SWT1 in formattedData');
expectIncludes('Apply Config', 'if (!dendroEnabled)', 'keeps dendrometer enablement as the persistence gate after Chameleon derivation');
expectExcludes('Apply Config', '} else if (d.isChameleon === true) {', 'the old dedicated Chameleon bypass branch');
expectIncludes('Apply Config', 'Chameleon flags 0x', 'surfaces Chameleon status in node status text');
// MOD9 counters (review finding 4): the previous-counter read and the delta derivation moved
// from Apply Config into LSN50 Normalize + Write, inside the transaction that inserts the row.
// Behaviour: scripts/test-lsn50-counter-concurrency.js.
expectIncludes('LSN50 Normalize + Write', 'loadPreviousMod9Sample', 'loads the last persisted MOD9 sample before computing deltas');
expectExcludes('Apply Config', 'loadPreviousMod9Sample', 'leaves no MOD9 counter read outside the write transaction');
expectIncludes('LSN50 Normalize + Write', 'await deriveMod9Counters(t, d)', 'derives MOD9 counters inside the write transaction');
expectIncludes('LSN50 Normalize + Write', 'var writeResult = await writerRes.value.writeDeviceData(t, edgeManifest, normalizeResult', 'writes the MOD9 row on the same transaction scope');
// Durable MOD9 receipt invariants: ignored inserts cannot lend a previous row id.
expectIncludes('LSN50 Normalize + Write', 'FROM device_data WHERE id = ?", [writeResult.deviceDataId])', 'reads the persisted/clamped row by the canonical writer returned id');
expectExcludes('LSN50 Normalize + Write', 'last_insert_rowid()', 'never uses a connection-wide prior insert id for an uplink');
{
  const source = String(findNodeByName('LSN50 Normalize + Write')?.func || '');
  const transaction = /db\.transaction\(async function \(t\) \{([\s\S]*?)\n    \}\);/.exec(source);
  const body = transaction ? transaction[1] : '';
  const writeAt = body.indexOf('var writeResult = await writerRes.value.writeDeviceData(t,');
  const duplicateAt = body.indexOf('if (writeResult.duplicate) return { writeResult: writeResult };');
  const readAt = body.indexOf('var savedRow = await t.get(');
  const captureAt = body.indexOf('await rainRes.value.captureLsn50Observation(t, savedRow)');
  const downstreamAt = source.indexOf('if (result.writeResult.duplicate) return null;', transaction ? transaction.index + transaction[0].length : 0);
  const attributionAt = source.indexOf('if (result.rainObservation) d.rainObservationId');
  if (!transaction || writeAt < 0 || duplicateAt <= writeAt || readAt <= duplicateAt || captureAt <= readAt
      || (source.match(/captureLsn50Observation\(/g) || []).length !== 1
      || downstreamAt < 0 || attributionAt <= downstreamAt) {
    fail('LSN50 Normalize + Write must skip duplicate effects and read its returned row id before rain capture in the same transaction');
  } else {
    console.log('OK LSN50 duplicate receipt skips rain capture and downstream effects; row readback shares its write transaction');
  }
}
// End durable MOD9 receipt invariants.
expectIncludes('LSN50 Normalize + Write', 'await rainRes.value.captureLsn50Observation(t, savedRow)', 'captures LSN50 rain provenance inside the raw transaction');
expectIncludes('LSN50 Normalize + Write', 'd.rainObservationId = result.rainObservation.id', 'passes the linked snapshot identifier to zone aggregation');
expectIncludes('LSN50 Normalize + Write', 'd.counterIntervalSeconds = Number.isFinite(intervalSeconds) && intervalSeconds > 0 ? intervalSeconds : null;', 'computes elapsed seconds between MOD9 uplinks');
expectIncludes('LSN50 Normalize + Write', "if (currentCount < previousCount) return { deltaCount: null, status: 'counter_reset' };", 'treats counter decreases as resets instead of inflating deltas');
expectIncludes('LSN50 Normalize + Write', "const duplicateState = futureRecordedAt === d.timestamp ? 'duplicate_timestamp' : 'out_of_order';", 'guards MOD9 deltas against duplicate and out-of-order uplinks');
expectIncludes('LSN50 Normalize + Write', 'd.rainMmPerHour = d.counterIntervalSeconds', 'derives a rain rate from the elapsed interval');
expectIncludes('LSN50 Normalize + Write', 'd.flowLitersPerMin = d.counterIntervalSeconds', 'derives a flow rate from the elapsed interval');
expectIncludes('LSN50 Normalize + Write', 'd.rainMmPer10Min = d.counterIntervalSeconds', 'derives normalized rain per 10 minutes');
expectIncludes('LSN50 Normalize + Write', 'd.flowLitersPer10Min = d.counterIntervalSeconds', 'derives normalized flow per 10 minutes');
expectIncludes('LSN50 Normalize + Write', 'loadTodayCounterTotals', 'derives running daily rain and flow totals from persisted counters');
expectIncludes('Apply Config', 'const derived = dendro.buildDendroDerivedMetrics({', 'uses the shared dual-path dendrometer conversion helper');
expectIncludes('Apply Config', 'd.dendroModeUsed = derived.dendroModeUsed;', 'stores which dendrometer conversion path was applied');
expectIncludes('Apply Config', 'd.dendroRatio = derived.dendroRatio;', 'stores the derived dendrometer ratio');
expectIncludes('Apply Config', 'd.dendroCalibrationMissing = derived.calibrationMissing;', 'tracks missing ratio calibration without emitting NaN values');
expectIncludes('Apply Config', 'const delta = dendro.computeDendroDeltaMm({', 'resets dendrometer deltas when path or calibration changes');
expectIncludes('Apply Config', 'const stemChange = dendro.computeDendroStemChangeUm({', 'derives a baseline-relative stem change signal for the basic card and monitor');
expectIncludes('Apply Config', 'd.dendroStemChangeUm = stemChange.stemChangeUm;', 'stores the baseline-relative stem change alongside mechanical position');
expectIncludes('Apply Config', 'dendro_baseline_pending = 0,', 'clears the pending-baseline flag when a new valid stem-change baseline is persisted');
expectIncludesById('lsn50-config-query-fn', 'dendro_baseline_calibration_signature,', 'keeps LSN50 config SELECT valid before the Chameleon calibration-status subquery');
expectFileIncludes('osi-chameleon-helper/index.js', chameleonHelperSource, 'INSERT INTO chameleon_readings', 'persists decoded Chameleon readings locally');
expectIncludes('Insert Chameleon Reading', 'await chameleon.insertReadingWithLink(db, row)', 'writes the Chameleon diagnostic through osi-chameleon-helper');
expectIncludes('Insert Chameleon Reading', 'if (!d || d.isChameleon !== true) return msg;', 'passes non-Chameleon LSN50 payloads downstream');
expectIncludes('Build Cloud Bootstrap', 'const chameleonReadingsRows = await q([', 'loads bootstrap Chameleon history before reordering it');
expectIncludes('Build Cloud Bootstrap', 'const chameleonReadings = chameleonReadingsRows.slice().reverse();', 'replays bootstrap Chameleon history oldest-to-newest');
expectIncludes('Build Cloud Bootstrap', "'  cr.data_invalid,'", 'includes Chameleon data_invalid in bootstrap readings');
expectIncludes('Build Cloud Bootstrap', 'FROM chameleon_readings cr', 'loads Chameleon readings from the diagnostic table during bootstrap');
expectIncludes('Run Force Sync', 'const chameleonReadingsRows = await q([', 'loads force-sync Chameleon history before reordering it');
expectIncludes('Run Force Sync', 'const chameleonReadings = chameleonReadingsRows.slice().reverse();', 'replays force-sync Chameleon history oldest-to-newest');
expectIncludes('Run Force Sync', "'  cr.data_invalid,'", 'includes Chameleon data_invalid in force-sync readings');
expectExcludes('Build Dendrometer Readings INSERT', 'd.isChameleon === true', 'the old Chameleon dendrometer insert skip');
expectLibById('lsn50-decode-fn', 'dendro', 'osi-dendro-helper', 'imports osi-dendro-helper in Decode LSN50');
expectLibById('lsn50-apply-config', 'dendro', 'osi-dendro-helper', 'imports osi-dendro-helper in Apply Config');
expectLibById('lsn50-apply-config', 'chameleon', 'osi-chameleon-helper', 'imports osi-chameleon-helper in Apply Config');
expectIncludesById('lsn50-apply-config', 'await loadChameleonCalibration(d.chameleonArrayId)', 'loads Chameleon calibration through the async SQLite helper in Apply Config');
expectExcludesById('lsn50-apply-config', 'chameleon.calibrationFromArrayId(cdb', 'does not call the synchronous Chameleon calibration helper with osi-db-helper');
expectLibById('chameleon-readings-insert-fn', 'osiDb', 'osi-db-helper', 'imports osi-db-helper in Insert Chameleon Reading');
expectLibById('chameleon-readings-insert-fn', 'chameleon', 'osi-chameleon-helper', 'imports osi-chameleon-helper in Insert Chameleon Reading');
expectFileIncludes('osi-chameleon-helper/index.js', chameleonHelperSource, 'calibration_status)', 'persists Chameleon calibration_status when inserting readings');
expectFileIncludes('osi-chameleon-helper/index.js', chameleonHelperSource, 'const inserted = await t.get(READING_INSERT_SQL, row.params);', 'inserts the Chameleon diagnostic inside the facade transaction');
expectFileIncludes('osi-chameleon-helper/index.js', chameleonHelperSource, 'await t.run(LINK_INSERT_SQL, [readingId, row.deviceDataId]);', 'links the diagnostic to its device_data row in the same transaction');
expectLibById('d20948dd9120a3d2', 'chameleon', 'osi-chameleon-helper', 'imports osi-chameleon-helper in calibration-local-backfill');
expectIncludesById('d20948dd9120a3d2', 'await chameleon.backfillLocalCalibration(db, msg.calibrated || []);', 'calibration-local-backfill delegates to osi-chameleon-helper');
expectFileIncludes('osi-chameleon-helper/index.js', chameleonHelperSource, 'JOIN chameleon_readings cr ON cr.id = l.chameleon_reading_id AND cr.deveui = dd.deveui ', 'backfills a linked row only from its own linked diagnostic');
expectFileIncludes('osi-chameleon-helper/index.js', chameleonHelperSource, 'UPDATE device_data SET swt_1 = ?, swt_2 = ?, swt_3 = ? WHERE id = ?', 'backfills device_data by row id');
expectWireById('lsn50-zone-agg-fn', 'chameleon-readings-insert-fn', 'routes LSN50 flow through Chameleon insert');
expectWireById('chameleon-readings-insert-fn', 'dendro-readings-insert-fn', 'passes Chameleon insert output to dendrometer insert');
expectLibById('8809bb5239dfb3d4', 'dendro', 'osi-dendro-helper', 'imports osi-dendro-helper in Build Telemetry');
expectIncludesById('strega-process-fn', 'function normalizeReportTimestamp(value)', 'keeps missing or malformed STREGA report times untrusted');
expectIncludesById('strega-process-fn', 'arrivalTimestamp', 'retains a separate local arrival anchor for raw telemetry audit');
expectIncludesById('strega-process-fn', 'rawTimestamp', 'retains the original STREGA report-time input for audit');
expectExcludesById('strega-process-fn', 'data.time ? new Date(data.time).toISOString() : new Date().toISOString()', 'does not manufacture observation time from the local clock');
expectIncludesById('strega-sql-fn', "osiLib.require('osi-valve-control')", 'loads the live STREGA persistence module');
expectIncludesById('strega-sql-fn', 'liveStregaSql({msg,node,osiDb,osiLib})', 'keeps the STREGA SQL flow node as a thin live wrapper');
expectIncludesById('strega-reconciliation-monitor', 'runReconciliationTick', 'delegates reconciliation to the durable observation worker');
expectIncludesById('strega-reconciliation-monitor', "new osiDb.Database('/data/db/farming.db')", 'opens the local database for module reconciliation');
expectExcludesById('strega-reconciliation-monitor', 'd.current_state', 'does not broadcast generic device state into every expectation');
expectExcludesById('strega-reconciliation-monitor', 'LEFT JOIN device_data dd ON dd.deveui = d.deveui', 'does not infer observations from raw device_data joins');
expectExcludesById('strega-reconciliation-monitor', "exp.trigger === 'on_valve_schedule' || exp.trigger === 'unexplained'", 'keeps event completion in the live observation module');
expectExcludesById('strega-sql-fn', 'BEGIN IMMEDIATE;', 'the old manual transaction opener inside the function node');
expectExcludesById('strega-sql-fn', 'COMMIT;', 'the old manual transaction committer inside the function node');
expectExcludesById('strega-sql-fn', 'ROLLBACK;', 'the old manual rollback branch inside the function node');
expectLibById('strega-sql-fn', 'osiDb', 'osi-db-helper', 'opens the local STREGA database directly');
expectExcludesById('strega-sql-fn', "await run('BEGIN IMMEDIATE')", 'the old multi-await transaction entrypoint');
expectExcludesById('strega-sql-fn', "await run('COMMIT')", 'the old multi-await commit call');
expectExcludesById('strega-sql-fn', "await run('ROLLBACK')", 'the old multi-await rollback call');
expectExcludesById('strega-sql-fn', "msg.topic = insertSql + '; ' + updateSql + ';'", 'the old multi-statement sqlite topic builder');
expectExcludesById('strega-sql-fn', 'target_state', 'passive STREGA uplinks from touching target_state');
expectIncludesById('get-actuations-query', "select + where + ' ORDER BY vae.commanded_at DESC'", 'filters recent STREGA candidates before applying the response limit');
expectIncludesById('get-actuations-query', '.slice(0, 50)', 'limits recent command outcomes after report-only filtering');
expectIncludesById('zone-env-fn', 'SELECT commanded_at,estimated_gross_liters,command_id,transport_json', 'loads report-only metadata for zone-volume projection');
expectIncludesById('zone-env-fn', 'valveLoad.value.isReportOnlyExpectation(row)', 'excludes report-only and malformed markers from zone-volume projection');
// DD8 cleanup: lsn50-sql-fn, lsn50-sqlite, and shadow compare (093d7832e89c4027) deleted;
// LSN50 ingest now flows through osi-lsn50-normalize + osi-device-writer via node 460e0bfd95f89e67.
// Column-level persistence is tested by verify-device-integration.js.
expectMissingNodeById('lsn50-sql-fn', 'old LSN50 Build SQL INSERT (replaced by osi-device-writer)');
expectMissingNodeById('lsn50-sqlite', 'old LSN50 Sensor DB Insert (replaced by osi-device-writer)');
expectMissingNodeById('093d7832e89c4027', 'old LSN50 Shadow Compare (DD8 cleanup)');
expectIncludesById('460e0bfd95f89e67', 'lsn50-normalize', 'loads normalizer via osi-lib');
expectIncludesById('460e0bfd95f89e67', 'device-writer', 'loads device-writer via osi-lib');
expectIncludesById('460e0bfd95f89e67', 'edge-channels.json', 'reads edge manifest for column mapping');
expectLibById('460e0bfd95f89e67', 'osiDb', 'osi-db-helper', 'opens the local database for LSN50 writes');
expectLibById('460e0bfd95f89e67', 'osiLib', 'osi-lib', 'loads normalizer and writer via quarantine-safe loader');
expectIncludesById('lsn50-zone-agg-fn', "osiLib.require('rain')", 'loads osi-rain through osi-lib for the zone-day projection');
expectIncludesById('lsn50-zone-agg-fn', 'await db.transaction(async (t) => rainLoad.value.aggregateLsn50ZoneDay(t, d))', 'delegates snapshot-based rain aggregation inside the helper transaction');
expectFileIncludes('osi-rain/index.js', rainHelperSource, 'async function captureLsn50Observation(t, row)', 'captures MOD9 zone provenance at raw-write time');
expectFileIncludes('osi-rain/index.js', rainHelperSource, 'async function aggregateLsn50ZoneDay(t, d)', 'keeps LSN50 rain and flow projection in the transaction helper');
expectFileIncludes('osi-rain/index.js', rainHelperSource, 'async function recomputeLsn50PreviousDay(t, deveui, currentObservationId)', 'closes prior days from captured zone snapshots');
expectFileIncludes('osi-rain/index.js', rainHelperSource, 'config.rain_gauge_enabled === true', 'does not retroactively enable captured non-gauge frames');
expectFileIncludes('osi-rain/index.js', rainHelperSource, "trigger: 'accepted', amountMm: Number(d.rainMmDelta)", 'writes captured rain through the zone-day projection');
expectFileIncludes('osi-rain/index.js', rainHelperSource, "trigger: 'flow', flowLitersDelta: flowDelta", 'keeps flow arithmetic on the current owner');
expectFileIncludes('osi-rain/index.js', rainHelperSource, "const rainOk = d.rainDeltaStatus === 'ok' && d.rainMmDelta != null && Number(d.rainMmDelta) >= 0", 'only aggregates valid rain deltas into zone totals');
expectFileIncludes('osi-rain/index.js', rainHelperSource, "const flowAvailable = d.flowDeltaStatus === 'ok' && d.flowLitersDelta != null", 'only aggregates valid flow deltas into zone totals');
expectFileIncludes('osi-rain/index.js', rainHelperSource, 'const acceptedRain = rainOk && observation && observation.status === \'accepted\' && config.rain_gauge_enabled === true', 'requires an accepted enabled rain observation before zone rain projection');
expectFileIncludes('osi-rain/index.js', rainHelperSource, 'if (zone && flowAvailable && !flowZones.has(Number(zone.zone_id)))', 'requires a valid flow delta before current-owner flow projection');
expectLibById('lsn50-zone-agg-fn', 'osiLib', 'osi-lib', 'imports osi-lib as osiLib');
expectIncludesById('format-devices', 'dd.lsn50_mode_code', 'returns observed LSN50 mode in GET /api/devices');
expectIncludesById('format-devices', 'dd.adc_ch1v', 'returns dendrometer CH1 voltage in GET /api/devices');
expectIncludesById('format-devices', 'dd.dendro_ratio', 'returns dendrometer ratio in GET /api/devices');
expectIncludesById('format-devices', 'dd.dendro_mode_used', 'returns the active dendrometer conversion path in GET /api/devices');
expectIncludesById('format-devices', 'dd.dendro_position_raw_mm', 'returns raw dendrometer position in GET /api/devices');
expectIncludesById('format-devices', 'dd.dendro_stem_change_um', 'returns baseline-relative stem change in GET /api/devices');
expectIncludesById('format-devices', 'dd.dendro_saturated', 'returns dendrometer saturation state in GET /api/devices');
expectIncludesById('format-devices', 'dd.dendro_saturation_side', 'returns dendrometer saturation side in GET /api/devices');
expectIncludesById('format-devices', 'COALESCE(dd.swt_1, dd.swt_wm1) AS swt_1', 'returns canonical SWT channel 1 with legacy Kiwi fallback in GET /api/devices');
expectIncludesById('format-devices', 'COALESCE(dd.swt_2, dd.swt_wm2) AS swt_2', 'returns canonical SWT channel 2 with legacy Kiwi fallback in GET /api/devices');
expectIncludesById('format-devices', 'dd.swt_3', 'returns Chameleon SWT channel 3 in GET /api/devices');
expectIncludesById('format-devices', 'ch.id AS chameleon_reading_id', 'returns latest Chameleon reading row id in GET /api/devices');
expectIncludesById('format-devices', 'ch.payload_b64 AS chameleon_payload_b64', 'returns latest Chameleon raw payload in GET /api/devices');
expectIncludesById('format-devices', 'ch.payload_version AS chameleon_payload_version', 'returns latest Chameleon payload version in GET /api/devices');
expectIncludesById('format-devices', 'ch.status_flags AS chameleon_status_flags', 'returns latest Chameleon status flags in GET /api/devices');
expectIncludesById('format-devices', 'ch.temp_c AS chameleon_temp_c', 'returns latest Chameleon board temperature in GET /api/devices');
expectIncludesById('format-devices', 'ch.i2c_missing AS chameleon_i2c_missing', 'returns latest Chameleon I2C-missing flag in GET /api/devices');
expectIncludesById('format-devices', 'ch.timeout AS chameleon_timeout', 'returns latest Chameleon timeout flag in GET /api/devices');
expectIncludesById('format-devices', 'ch.temp_fault AS chameleon_temp_fault', 'returns latest Chameleon temp-fault flag in GET /api/devices');
expectIncludesById('format-devices', 'ch.id_fault AS chameleon_id_fault', 'returns latest Chameleon ID-fault flag in GET /api/devices');
expectIncludesById('format-devices', 'ch.ch1_open AS chameleon_ch1_open', 'returns latest Chameleon channel-open flag in GET /api/devices');
expectIncludesById('format-devices', 'ch.ch2_open AS chameleon_ch2_open', 'returns latest Chameleon channel 2 open flag in GET /api/devices');
expectIncludesById('format-devices', 'ch.ch3_open AS chameleon_ch3_open', 'returns latest Chameleon channel 3 open flag in GET /api/devices');
expectIncludesById('format-devices', 'ch.r1_ohm_comp AS chameleon_r1_ohm_comp', 'returns latest Chameleon compensated resistance in GET /api/devices');
expectIncludesById('format-devices', 'ch.r2_ohm_comp AS chameleon_r2_ohm_comp', 'returns latest Chameleon channel 2 compensated resistance in GET /api/devices');
expectIncludesById('format-devices', 'ch.r3_ohm_comp AS chameleon_r3_ohm_comp', 'returns latest Chameleon channel 3 compensated resistance in GET /api/devices');
expectIncludesById('format-devices', 'ch.r1_ohm_raw AS chameleon_r1_ohm_raw', 'returns latest Chameleon raw resistance in GET /api/devices');
expectIncludesById('format-devices', 'ch.r2_ohm_raw AS chameleon_r2_ohm_raw', 'returns latest Chameleon channel 2 raw resistance in GET /api/devices');
expectIncludesById('format-devices', 'ch.r3_ohm_raw AS chameleon_r3_ohm_raw', 'returns latest Chameleon channel 3 raw resistance in GET /api/devices');
expectIncludesById('format-devices', 'ch.array_id AS chameleon_array_id', 'returns latest Chameleon array id in GET /api/devices');
expectIncludesById('format-devices', 'LEFT JOIN (', 'joins latest Chameleon readings in GET /api/devices');
expectIncludesById('format-devices', '/^[0-9A-F]{16}$/.test(deveui)', 'filters GET /api/devices latest-data lookup to canonical uppercase DevEUIs');
expectIncludesById('format-devices', 'if (!validDevEuis.length)', 'avoids invalid SQL when no canonical DevEUIs are available');
expectIncludesById('format-devices', "msg.topic = 'SELECT NULL AS deveui WHERE 0';", 'uses a no-row latest-data query for empty device lookups');
expectIncludesById('format-devices', "if (!msg.payload || msg.payload.length === 0) {\n  msg.statusCode = 200;\n  msg.payload = [];\n  msg.topic = 'SELECT NULL AS deveui WHERE 0';\n  return msg;\n}", 'sets a sqlite topic before returning an empty device list');
expectIncludesById('format-devices', "if (!validDevEuis.length) {\n  msg.statusCode = 200;\n  msg.payload = [];\n  msg.topic = 'SELECT NULL AS deveui WHERE 0';\n  return msg;\n}", 'sets a sqlite topic before returning an all-invalid DevEUI list');
expectIncludesById('format-devices', 'msg.devices_to_format = msg.payload || [];', 'keeps GET /api/devices device rows on the request message');
expectExcludesById('format-devices', "flow.set('devices_to_format'", 'request-scoped GET /api/devices rows in flow context');
expectIncludesById('format-devices', 'newer.recorded_at > cr.recorded_at', 'selects the latest Chameleon reading by timestamp');
expectIncludesById('format-devices', 'newer.recorded_at = cr.recorded_at AND newer.id > cr.id', 'breaks same-timestamp Chameleon ties by row id');
expectIncludesById('format-devices', 'dd.rain_mm_per_hour', 'returns interval-aware rain rate in GET /api/devices');
expectIncludesById('format-devices', 'dd.flow_liters_per_min', 'returns interval-aware flow rate in GET /api/devices');
expectIncludesById('format-devices', 'dd.rain_mm_per_10min', 'returns normalized rain telemetry in GET /api/devices');
expectIncludesById('format-devices', 'dd.flow_liters_per_10min', 'returns normalized flow telemetry in GET /api/devices');
expectIncludesById('format-devices', 'dd.counter_interval_seconds', 'returns elapsed counter interval in GET /api/devices');
expectIncludesById('format-devices', 'dd.barometric_pressure_hpa', 'returns S2120 pressure in GET /api/devices');
expectIncludesById('format-devices', 'dd.wind_speed_mps', 'returns S2120 wind speed in GET /api/devices');
expectIncludesById('format-devices', 'dd.wind_direction_deg', 'returns S2120 wind direction in GET /api/devices');
expectIncludesById('format-devices', 'dd.wind_gust_mps', 'returns S2120 wind gust in GET /api/devices');
expectIncludesById('format-devices', 'dd.uv_index', 'returns S2120 UV in GET /api/devices');
expectIncludesById('format-devices', 'dd.rain_gauge_cumulative_mm', 'returns S2120 cumulative rain in GET /api/devices');
expectIncludesById('format-devices', 'dd.bat_pct', 'returns S2120 battery in GET /api/devices');
expectIncludesById('merge-device-data', 'device_mode: d.device_mode ?? 1', 'returns configured LSN50 mode in GET /api/devices');
expectIncludesById('merge-device-data', 'const devices = msg.devices_to_format || [];', 'reads GET /api/devices device rows from the request message');
expectExcludesById('merge-device-data', "flow.get('devices_to_format'", 'request-scoped GET /api/devices rows from flow context');
expectIncludesById('merge-device-data', 'dendro_force_legacy: d.dendro_force_legacy ?? 0', 'returns the explicit legacy dendrometer override in GET /api/devices');
expectIncludesById('merge-device-data', 'dendro_stroke_mm: d.dendro_stroke_mm ?? null', 'returns dendrometer stroke calibration in GET /api/devices');
expectIncludesById('merge-device-data', 'dendro_ratio_at_retracted: d.dendro_ratio_at_retracted ?? null', 'returns dendrometer retracted-ratio calibration in GET /api/devices');
expectIncludesById('merge-device-data', 'dendro_ratio_at_extended: d.dendro_ratio_at_extended ?? null', 'returns dendrometer extended-ratio calibration in GET /api/devices');
expectIncludesById('merge-device-data', 'dendro_baseline_pending: d.dendro_baseline_pending ?? 0', 'returns the pending-baseline flag in GET /api/devices');
expectIncludesById('merge-device-data', 'chameleon_enabled: d.chameleon_enabled ?? 0', 'returns Chameleon enabled config in GET /api/devices');
expectIncludesById('merge-device-data', 'chameleon_swt1_depth_cm: d.chameleon_swt1_depth_cm ?? null', 'returns Chameleon SWT depth config in GET /api/devices');
// After chameleon V42: coefficient columns are dropped; merge-device-data must NOT reference them
expectExcludesById('merge-device-data', 'chameleon_swt1_a', 'merge-device-data no longer returns chameleon_swt1_a');
expectExcludesById('merge-device-data', 'chameleon_swt1_b', 'merge-device-data no longer returns chameleon_swt1_b');
expectExcludesById('merge-device-data', 'chameleon_swt1_c', 'merge-device-data no longer returns chameleon_swt1_c');
expectIncludesById('merge-device-data', 'swt_1: latest.swt_1', 'merges Chameleon SWT channel 1 into GET /api/devices');
expectIncludesById('merge-device-data', 'chameleon_reading_id: d.chameleon_reading_id', 'maps latest Chameleon reading row id from SQL results');
expectIncludesById('merge-device-data', 'chameleon_payload_b64: d.chameleon_payload_b64', 'maps latest Chameleon raw payload from SQL results');
expectIncludesById('merge-device-data', 'chameleon_reading_id: latest.chameleon_reading_id', 'merges latest Chameleon reading row id into GET /api/devices');
expectIncludesById('merge-device-data', 'chameleon_payload_b64: latest.chameleon_payload_b64', 'merges latest Chameleon raw payload into GET /api/devices');
expectIncludesById('merge-device-data', 'chameleon_payload_version: latest.chameleon_payload_version', 'merges latest Chameleon payload version into GET /api/devices');
expectIncludesById('merge-device-data', 'chameleon_status_flags: latest.chameleon_status_flags', 'merges latest Chameleon status flags into GET /api/devices');
expectIncludesById('merge-device-data', 'chameleon_temp_c: latest.chameleon_temp_c', 'merges latest Chameleon board temperature into GET /api/devices');
expectIncludesById('merge-device-data', 'chameleon_i2c_missing: latest.chameleon_i2c_missing', 'merges latest Chameleon I2C-missing flag into GET /api/devices');
expectIncludesById('merge-device-data', 'chameleon_timeout: latest.chameleon_timeout', 'merges latest Chameleon timeout flag into GET /api/devices');
expectIncludesById('merge-device-data', 'chameleon_temp_fault: latest.chameleon_temp_fault', 'merges latest Chameleon temp-fault flag into GET /api/devices');
expectIncludesById('merge-device-data', 'chameleon_id_fault: latest.chameleon_id_fault', 'merges latest Chameleon ID-fault flag into GET /api/devices');
expectIncludesById('merge-device-data', 'chameleon_ch1_open: latest.chameleon_ch1_open', 'merges latest Chameleon channel-open flag into GET /api/devices');
expectIncludesById('merge-device-data', 'chameleon_ch2_open: latest.chameleon_ch2_open', 'merges latest Chameleon channel 2 open flag into GET /api/devices');
expectIncludesById('merge-device-data', 'chameleon_ch3_open: latest.chameleon_ch3_open', 'merges latest Chameleon channel 3 open flag into GET /api/devices');
expectIncludesById('merge-device-data', 'chameleon_r1_ohm_comp: latest.chameleon_r1_ohm_comp', 'merges latest Chameleon channel 1 resistance into GET /api/devices');
expectIncludesById('merge-device-data', 'chameleon_r2_ohm_comp: latest.chameleon_r2_ohm_comp', 'merges latest Chameleon channel 2 resistance into GET /api/devices');
expectIncludesById('merge-device-data', 'chameleon_r1_ohm_raw: latest.chameleon_r1_ohm_raw', 'merges latest Chameleon raw resistance into GET /api/devices');
expectIncludesById('merge-device-data', 'chameleon_r2_ohm_raw: latest.chameleon_r2_ohm_raw', 'merges latest Chameleon channel 2 raw resistance into GET /api/devices');
expectIncludesById('merge-device-data', 'chameleon_r3_ohm_raw: latest.chameleon_r3_ohm_raw', 'merges latest Chameleon channel 3 raw resistance into GET /api/devices');
expectIncludesById('merge-device-data', 'chameleon_array_id: latest.chameleon_array_id', 'merges latest Chameleon array id into GET /api/devices');
expectIncludesById('merge-device-data', 'chameleon_r3_ohm_comp: latest.chameleon_r3_ohm_comp', 'merges latest Chameleon channel 3 resistance into GET /api/devices');
expectIncludesById('merge-device-data', 'dendro_ratio: latest.dendro_ratio', 'merges dendrometer ratio into GET /api/devices');
expectIncludesById('merge-device-data', 'dendro_mode_used: latest.dendro_mode_used', 'merges dendrometer path metadata into GET /api/devices');
expectIncludesById('merge-device-data', 'dendro_position_raw_mm: latest.dendro_position_raw_mm', 'merges raw dendrometer position into GET /api/devices');
expectIncludesById('merge-device-data', 'dendro_stem_change_um: latest.dendro_stem_change_um', 'merges baseline-relative stem change into GET /api/devices');
expectIncludesById('merge-device-data', 'dendro_saturated: latest.dendro_saturated', 'merges dendrometer saturation into GET /api/devices');
expectIncludesById('merge-device-data', 'dendro_saturation_side: latest.dendro_saturation_side', 'merges dendrometer saturation-side metadata into GET /api/devices');
expectIncludesById('merge-device-data', 'strega_model: d.strega_model || null', 'returns stored STREGA model metadata in GET /api/devices');
expectIncludesById('merge-device-data', 'rain_mm_per_hour: latest.rain_mm_per_hour', 'merges interval-aware rain rate into GET /api/devices');
expectIncludesById('merge-device-data', 'flow_liters_per_min: latest.flow_liters_per_min', 'merges interval-aware flow rate into GET /api/devices');
expectIncludesById('merge-device-data', 'rain_mm_per_10min: latest.rain_mm_per_10min', 'merges normalized rain telemetry into GET /api/devices');
expectIncludesById('merge-device-data', 'flow_liters_per_10min: latest.flow_liters_per_10min', 'merges normalized flow telemetry into GET /api/devices');
expectIncludesById('merge-device-data', 'counter_interval_seconds: latest.counter_interval_seconds', 'merges elapsed counter interval into GET /api/devices');
expectIncludesById('merge-device-data', 'barometric_pressure_hpa: latest.barometric_pressure_hpa', 'merges S2120 pressure into GET /api/devices');
expectIncludesById('merge-device-data', 'wind_speed_mps: latest.wind_speed_mps', 'merges S2120 wind speed into GET /api/devices');
expectIncludesById('merge-device-data', 'wind_direction_deg: latest.wind_direction_deg', 'merges S2120 wind direction into GET /api/devices');
expectIncludesById('merge-device-data', 'wind_gust_mps: latest.wind_gust_mps', 'merges S2120 wind gust into GET /api/devices');
expectIncludesById('merge-device-data', 'uv_index: latest.uv_index', 'merges S2120 UV into GET /api/devices');
expectIncludesById('merge-device-data', 'rain_gauge_cumulative_mm: latest.rain_gauge_cumulative_mm', 'merges S2120 cumulative rain into GET /api/devices');
expectIncludesById('merge-device-data', 'bat_pct: latest.bat_pct', 'merges S2120 battery into GET /api/devices');
// S2120 has one writer (rain correctness programme, review finding 4): s2120-ingest-fn hands
// the uplink to osi-rain, which reads the previous 4213 counter, derives the increment and
// writes rain_observations, device_data and the zone days inside one osiDb transaction.
// Behaviour: scripts/test-s2120-rain-ingest.js, scripts/test-s2120-ingest-concurrency.js.
for (const removedId of ['s2120-process-fn', 's2120-sql-fn', 's2120-sqlite', 's2120-rain-agg-fn']) {
  expectCondition(!findNodeById(removedId), `S2120 second writer path ${removedId} is gone`, `S2120 second writer path ${removedId} is still present`);
}
expectCondition(JSON.stringify((findNodeById('s2120-mqtt-in') || {}).wires) === JSON.stringify([['s2120-ingest-fn']]),
  'S2120 MQTT input feeds only s2120-ingest-fn', 'S2120 MQTT input must feed only s2120-ingest-fn');
expectIncludesById('s2120-ingest-fn', "device.type_id !== 'SENSECAP_S2120'", 'opens a write transaction only for S2120 devices');
expectIncludesById('s2120-ingest-fn', "osiLib.require('rain')", 'loads osi-rain through osi-lib');
expectIncludesById('s2120-ingest-fn', 'db.transaction((t) => R.ingestS2120Uplink(t, uplink,', 'ingests inside one osiDb transaction');
expectIncludesById('s2120-ingest-fn', 'eventId: data.deduplicationId || null', 'hands the ChirpStack deduplicationId to the durable identity claim');
expectIncludesById('s2120-ingest-fn', "const MARKER_KEY = 's2120CounterBaseline'", 'caches the counter-baseline marker per device in node context instead of scanning the history on every uplink');
expectIncludesById('s2120-ingest-fn', 'delete c[devEui]', 'forgets the cached counter-baseline marker when the transaction rolls back');
expectLibById('s2120-ingest-fn', 'osiDb', 'osi-db-helper', 'imports osi-db-helper as osiDb');
expectLibById('s2120-ingest-fn', 'osiLib', 'osi-lib', 'imports osi-lib as osiLib');
{
  const rainModuleSource = fs.readFileSync(path.join(path.dirname(flowPath), 'node-red/osi-rain/index.js'), 'utf8');
  // SenseCAP S2120 user guide 10.3.1 and 13.3: 4113 is rainfall INTENSITY (mm/h,
  // six times the rain of the past ten minutes); 4213 (frame 4C, firmware v2.0+)
  // is CUMULATIVE rainfall (mm). Only 4213 is a counter; 4113 is a rate.
  for (const [needle, description] of [
    ['object?.messages', 'accepts live decoded S2120 message shape'],
    ['object?.data?.messages', 'accepts nested decoded S2120 message shape'],
    ["normalizePressureHpa(measurements['4101'])", 'uses current S2120 pressure ID'],
    ["rainGaugeCumulativeMm: finiteOrNull(measurements['4213'])", 'differences only the Seeed cumulative-rainfall measurement 4213 as the rain counter'],
    ["rainMmPerHour: finiteOrNull(measurements['4113'])", 'stores the Seeed rain-intensity measurement 4113 as the rain rate, never as a counter'],
    ["const S2120_COUNTER_BASELINE = 'cumulative_baseline';", 'marks the first 4213 row so rows written under the old 4113 interpretation never become a counter baseline'],
    ['const S2120_LEGACY_WINDOW_S = 600;', 'integrates legacy intensity only over the vendor ten-minute window'],
    ["return { deltaMm: null, status: 'intensity_only' };", 'leaves the legacy rain amount unknown when the cadence does not match the ten-minute window'],
    ["windGustMps: measurements['4191'] ?? null", 'reads only measurement 4191 (Peak Wind Gust) for wind gust -- 4213 is Rain Accumulation and must never be read as gust (PR-I fix/s2120-gust-and-gen2-battery)'],
    ["measurements['4103'] ?? measurements.bat_pct", 'uses the decoded S2120 battery-percent field'],
    ["'duplicate_timestamp' : 'out_of_order'", 'skips duplicate and out-of-order S2120 rain-counter uplinks'],
    ["status: 'counter_reset'", 'detects S2120 rain-counter resets'],
    ["status: 'invalid_interval'", 'skips S2120 rain deltas when the interval is invalid'],
    ['out.per10Mm = roundTo((d.deltaMm / out.intervalSeconds) * 600, 3)', 'computes normalized S2120 rain telemetry per 10 minutes'],
    ['rain.intervalSeconds, rain.status', 'stores the elapsed S2120 counter interval in seconds'],
    ["reasons.push('late_counter_frame')", 'marks a late S2120 counter frame and never counts it'],
    ['FROM weather_station_zones wsz', 'prefers explicit S2120 weather station zone assignments'],
    ['if (!zones.length) zones = await t.all(S2120_DEVICE_ZONE_SQL', 'falls back when S2120 weather station zone assignments are absent'],
    ['SELECT d.irrigation_zone_id AS zone_id', 'uses legacy S2120 irrigation zone fallback'],
    ['zones: zoneIds,', 'records the zones an S2120 observation was received under'],
    ['zoneDays = await recomputeRainDays(t, id.deveui, items, { nowMs });', 'projects the S2120 zone days through the zone-day projection in the zone timezone'],
    ["const filter = instrument.typeId === S2120_TYPE_ID", 'assesses S2120 days from S2120 rain frames only, never with the LoRain chain'],
  ]) {
    expectCondition(rainModuleSource.includes(needle), `osi-rain S2120 ${description}`, `osi-rain S2120 missing: ${description}`);
  }
}
const lorainMqttNode = findNodeById('lorain-mqtt-in');
if (!lorainMqttNode) {
  fail('missing LoRain MQTT input node');
} else if (lorainMqttNode.topic !== 'application/+/device/+/event/up') {
  fail(`LoRain MQTT input must use wildcard ChirpStack topic, found ${lorainMqttNode.topic}`);
} else {
  console.log('OK LoRain MQTT input uses application/+/device/+/event/up');
}
expectIncludesById('catalog-response', 'AQUASCOPE_LORAIN', 'exposes LoRain in the device catalog');
expectIncludesById('post-devices-insert', 'CHIRPSTACK_PROFILE_LORAIN', 'maps local LoRain registration to the LoRain ChirpStack profile');
expectIncludesById('post-devices-insert', '4943485448592021', 'sets the Aqua-Scope LoRain JoinEUI for local registration');
expectIncludesById('cs-reg-cloud-fn', 'CHIRPSTACK_PROFILE_LORAIN', 'maps cloud LoRain registration to the LoRain ChirpStack profile');
expectIncludesById('cs-reg-cloud-fn', '4943485448592021', 'sets the Aqua-Scope LoRain JoinEUI for cloud registration');
expectIncludesById('cs-reg-cloud-fn', 'CHIRPSTACK_PROFILE_S2120', 'keeps cloud SenseCAP registration support while adding LoRain');
// LoRain has one writer (rain correctness programme, migration 0071): lorain-ingest-fn hands
// the uplink to osi-rain inside one osiDb transaction. Behaviour: scripts/test-lorain-ingest.js,
// scripts/test-lorain-ingest-concurrency.js, scripts/test-lorain-dry-zone-row.js.
for (const removedId of ['lorain-process-fn', 'lorain-sql-fn', 'lorain-sqlite', 'lorain-rain-agg-fn']) {
  expectCondition(!findNodeById(removedId), `LoRain second writer path ${removedId} is gone`, `LoRain second writer path ${removedId} is still present`);
}
expectCondition(JSON.stringify((findNodeById('lorain-mqtt-in') || {}).wires) === JSON.stringify([['lorain-ingest-fn']]),
  'LoRain MQTT input feeds only lorain-ingest-fn', 'LoRain MQTT input must feed only lorain-ingest-fn');
expectIncludesById('lorain-ingest-fn', 'CHIRPSTACK_PROFILE_LORAIN', 'filters LoRain uplinks by profile ID');
expectIncludesById('lorain-ingest-fn', "osiLib.require('rain')", 'loads osi-rain through osi-lib');
expectIncludesById('lorain-ingest-fn', 'db.transaction((t) => R.ingestLoRainUplink(t, uplink,', 'ingests inside one osiDb transaction');
expectIncludesById('lorain-ingest-fn', "String(env.get('OSI_LORAIN_CONFIG_QUERY') || '').trim() === '1'", 'keeps the unverified configuration query off unless explicitly enabled');
expectLibById('lorain-ingest-fn', 'osiDb', 'osi-db-helper', 'imports osi-db-helper as osiDb');
expectLibById('lorain-ingest-fn', 'osiLib', 'osi-lib', 'imports osi-lib as osiLib');
{
  const rainModuleSource = fs.readFileSync(path.join(path.dirname(flowPath), 'node-red/osi-rain/index.js'), 'utf8');
  for (const [needle, description] of [
    ["const LORAIN_TYPE_ID = 'AQUASCOPE_LORAIN';", 'guards LoRain uplinks by local device type'],
    ["const LORAIN_RAIN_SOURCE = 'aquascope_lorain';", 'labels LoRain zone rainfall source'],
    ["else if (trigger === 'accepted' && row.rain_source && row.rain_source !== 'none' && row.rain_source !== p.source", 'never lets a zero report take over a legacy zone day another source owns'],
    ["amountMm: coverage === 'complete' ? amountMm : null,", 'projects a zone rainfall amount only for a certified complete day'],
    ["zoneReasons.add(selection.state === 'ambiguous' ? 'gauge_ambiguous' : 'no_gauge');", 'never adds two gauges: an ambiguous zone has no amount'],
    ["'SELECT * FROM rain_observations WHERE deveui = ? AND instrument_type = ? AND received_at < ? ORDER BY received_at DESC, id DESC LIMIT 1'", 'runs the LoRain chain only on LoRain observations'],
    ['rain_tips_delta', 'persists LoRain tip deltas'],
    ['const PINNED_LORAIN_BUILDS = Object.freeze([]);', 'promotes no installed LoRain build until the owner confirms one'],
  ]) {
    expectCondition(rainModuleSource.includes(needle), `osi-rain ${description}`, `osi-rain missing: ${description}`);
  }
}

// F83-V5: static pins so a future flows.json edit cannot silently drop the
// uplink-dedup guard from any of the 7 device_data-writing decode functions
// it was wired into. These are deliberately plain substring checks (cheap,
// fast) alongside (not instead of) the execution-based F83-V1 proofs below.
for (const dedupNodeId of [
  '81c98fb07344a787', // KIWI/CLOVER "Process Data"
  'strega-process-fn', // "Process STREGA"
  // LoRain (migration 0071) and S2120 (one transactional writer) left this
  // list: rain_observations' unique (deveui, event_id) index makes their
  // identity durable across restarts.
  'lsn50-decode-fn', // "Decode LSN50"
  '6b28e0d879808dd9', // "UC512 Normalize + Write"
]) {
  expectIncludesById(dedupNodeId, "osiLib.require('uplink-dedup')", 'still calls the F83 uplink-dedup guard');
  expectIncludesById(dedupNodeId, "typeof _dedupRes.value.isDuplicateUplink === 'function'",
    'still typeof-guards the uplink-dedup call (F83-V1, export-shape drift)');
  expectLibById(dedupNodeId, 'osiLib', 'osi-lib', 'imports osi-lib as osiLib for the F83 uplink-dedup guard');
}
// SDI12 gate moved into its commissioned acquisition helper; pin both delegation
// and the implementation so extraction cannot silently remove deduplication.
expectIncludesById('sdi12-gate-fn', 'helper.value.handleGate(', 'delegates to the checked SDI12 gate');
expectLibById('sdi12-gate-fn', 'osiLib', 'osi-lib', 'imports the SDI12 gate helper loader');
const sdi12GateSource = fs.readFileSync(path.join(nodeRedRoot, 'osi-sdi12-commissioning/gate-handler.js'), 'utf8');
expectFileIncludes('SDI12 gate helper', sdi12GateSource, "osiLib.require('uplink-dedup')", 'calls the F83 uplink-dedup guard');
expectFileIncludes('SDI12 gate helper', sdi12GateSource, "typeof _dedupRes.value.isDuplicateUplink === 'function'", 'guards export-shape drift');
expectLibById('merge-device-data', 'osiDb', 'osi-db-helper', 'imports osi-db-helper as osiDb for S2120 enrichment');
expectLibById('s2120-zones-get-fn', 'crypto', 'crypto', 'imports crypto for auth verification');
expectLibById('s2120-zones-get-fn', 'osiDb', 'osi-db-helper', 'imports osi-db-helper as osiDb');
expectLibById('s2120-zones-put-auth-fn', 'crypto', 'crypto', 'imports crypto for auth verification');
expectLibById('s2120-zones-put-auth-fn', 'osiDb', 'osi-db-helper', 'imports osi-db-helper as osiDb');
expectIncludesById('s2120-zones-put-auth-fn', "osiLib.require('device-commands')", 'loads the device-commands helper for weather station zone replacement');
expectIncludesById('s2120-zones-put-auth-fn', 'replaceLocalWeatherStationZones', 'mirrors weather_station_zone_state instead of writing weather_station_zones directly');
expectLibById('put-soil-depth-fn', 'crypto', 'crypto', 'imports crypto for soil-depth auth verification');
expectLibById('put-soil-depth-fn', 'osiDb', 'osi-db-helper', 'imports osi-db-helper for soil-depth persistence');
expectIncludesById('sensor-history-fn', 'osiHistory.legacySensorHistory', 'routes legacy sensor history through the history helper rollup path');
expectIncludesById('sensor-history-fn', 'field: field', 'passes the requested legacy field to the helper');
expectIncludesById('sensor-history-fn', 'userId: historyUserId', 'preserves owner scoping for legacy sensor history and delegates scoped access separately');
expectLibById('sensor-history-fn', 'osiDb', 'osi-db-helper', 'uses osi-db-helper for legacy sensor history');
expectLibById('sensor-history-fn', 'osiHistory', 'osi-history-helper', 'uses osi-history-helper for legacy sensor history');
expectLibById('sensor-history-fn', 'crypto', 'crypto', 'imports crypto for legacy sensor history auth verification');
expectIncludesById('fn_build_sensor_sql_params', 'COALESCE(dd.swt_1, dd.swt_wm1) AS swt_1', 'exports canonical SWT1 with legacy Kiwi fallback');
expectIncludesById('fn_build_sensor_sql_params', 'COALESCE(dd.swt_2, dd.swt_wm2) AS swt_2', 'exports canonical SWT2 with legacy Kiwi fallback');
expectLibById('put-chameleon-enabled-auth-fn', 'crypto', 'crypto', 'imports crypto for Chameleon enabled auth verification');
expectLibById('put-chameleon-enabled-auth-fn', 'osiDb', 'osi-db-helper', 'uses osi-db-helper for Chameleon enabled persistence');
expectIncludesById('put-chameleon-enabled-auth-fn', 'function parseChameleonEnabled(value)', 'validates Chameleon enabled payload without broad coercion');
expectIncludesById('put-chameleon-enabled-auth-fn', "const enabled = parseChameleonEnabled(body.enabled);", 'rejects missing or invalid Chameleon enabled values');
expectIncludesById('put-chameleon-enabled-auth-fn', "enabled must be a boolean, 1, 0, 'true', 'false', '1', or '0'", 'returns a 400 for invalid Chameleon enabled values');
expectIncludesById('put-chameleon-enabled-auth-fn', "type_id = 'DRAGINO_LSN50'", 'limits Chameleon enabled updates to LSN50 devices');
expectIncludesById('put-chameleon-enabled-auth-fn', 'sync_version = COALESCE(sync_version, 0) + 1', 'bumps devices.sync_version on Chameleon enable toggle so trg_sync_devices_outbox_au emits an increasing-version DEVICE event (issue #5; matches dendro_enabled/temp_enabled/rain_gauge_enabled/flow_meter_enabled precedent, avoids the equal-version-payload-conflict class fixed for issue #10)');
expectIncludesById('dendro-ref-tree-fn', 'sync_version = COALESCE(sync_version, 0) + 1', 'bumps devices.sync_version on reference-tree toggle so trg_sync_devices_outbox_au emits an increasing-version DEVICE event (issue #15; matches dendro_enabled/temp_enabled/rain_gauge_enabled/flow_meter_enabled/chameleon_enabled precedent, avoids the equal-version-payload-conflict class fixed for issue #10)');
expectIncludesById('8b93fa005d78e25f', 'verifyBearer', 'chameleon-depth-auth uses HMAC verifyBearer — not global.get(authCheck)');
expectExcludesById('8b93fa005d78e25f', "global.get('authCheck')", 'chameleon-depth-auth does not call the dead authCheck global');
expectLibById('8b93fa005d78e25f', 'crypto', 'crypto', 'imports crypto for Chameleon depth auth verification');
expectIncludesById('8b93fa005d78e25f', 'msg._authUser', 'chameleon-depth-auth carries authenticated user context forward');
expectIncludesById('44e7d74ff3668e01', 'verifyBearer', 'chameleon-refresh-auth uses HMAC verifyBearer — not global.get(authCheck)');
expectExcludesById('44e7d74ff3668e01', "global.get('authCheck')", 'chameleon-refresh-auth does not call the dead authCheck global');
expectLibById('44e7d74ff3668e01', 'crypto', 'crypto', 'imports crypto for Chameleon refresh auth verification');
expectIncludesById('44e7d74ff3668e01', 'msg._authUser', 'chameleon-refresh-auth carries authenticated user context forward');
expectIncludesById('cc34104ef33b76fd', 'd.user_id = ?', 'chameleon-refresh-query limits array lookup to the authenticated user');
expectIncludesById('cc34104ef33b76fd', 'd.deleted_at IS NULL', 'chameleon-refresh-query ignores deleted devices');
expectIncludesById('bf93cd55db0eb57f', 'COALESCE(sync_version, 0) + 1', 'chameleon-depth-save bumps sync_version to trigger the outbox on depth changes');
expectIncludesById('bf93cd55db0eb57f', 'function parseDepthCm', 'chameleon-depth-save validates direct API depth values');
expectIncludesById('bf93cd55db0eb57f', "typeof value === 'number'", 'chameleon-depth-save accepts numeric JSON depth values explicitly');
expectIncludesById('bf93cd55db0eb57f', "typeof value === 'string' && value.trim() !== ''", 'chameleon-depth-save only coerces non-empty numeric strings');
expectIncludesById('bf93cd55db0eb57f', 'Number.isFinite(parsed)', 'chameleon-depth-save rejects non-finite direct API depth values');
expectIncludesById('bf93cd55db0eb57f', '.trim().toUpperCase()', 'chameleon-depth-save normalizes route DevEUI before persistence');
expectIncludesById('bf93cd55db0eb57f', 'deleted_at IS NULL', 'chameleon-depth-save ignores deleted devices');
expectIncludesById('bf93cd55db0eb57f', 'user_id = ?', 'chameleon-depth-save limits depth updates to the authenticated user');
expectIncludesById('bf93cd55db0eb57f', 'if (changes === 0)', 'chameleon-depth-save returns 404 when no device row was updated');
expectIncludesById('bf93cd55db0eb57f', "Device not found", 'chameleon-depth-save reports missing devices honestly');
// Issue #356: the legacy threshold scheduler query reads each channel raw, keeps it
// only for an eligible row and channel inside its source's domain, and associates a
// Chameleon diagnostic only through chameleon_reading_links. The node builds the
// DENDRO query and the cutoff and delegates the SWT query to osi-scheduler-mean-query;
// these pin that split and the query shape. scripts/test-unified-soil-tension-scheduler.js
// carries the behaviour.
expectLibById('d0b2b1c1a937e16d', 'osiLib', 'osi-lib', 'scheduler query node loads its SWT query builder via osi-lib');
expectIncludesById('d0b2b1c1a937e16d', 'const meanQuery = osiLib.require("scheduler-mean-query");', 'scheduler query node loads osi-scheduler-mean-query');
expectIncludesById('d0b2b1c1a937e16d', 'if (!meanQuery.ok) { node.error(', 'scheduler query node sends no query when the builder cannot load');
expectIncludesById('d0b2b1c1a937e16d', 'msg.topic = meanQuery.value.buildSwtMeanQuery(metric, zoneId, cutoffIso);', 'scheduler query node delegates the SWT query');
expectExcludesById('d0b2b1c1a937e16d', 'FROM devices ds', 'an inline SWT query in the scheduler query node');
expectFileIncludes('osi-scheduler-mean-query/index.js', schedulerMeanQuerySource, 'if (metric === "SWT_WM3" || metric === "SWT_3") rowValue = "v3";', 'scheduler can evaluate Chameleon SWT channel 3');
expectFileIncludes('osi-scheduler-mean-query/index.js', schedulerMeanQuerySource, 'dd.swt_3 AS raw3', 'scheduler reads canonical SWT channel 3, which has no legacy alias');
expectFileIncludes('osi-scheduler-mean-query/index.js', schedulerMeanQuerySource, "CASE WHEN row_ok = 1 AND ch3_ok = 1 AND typeof(raw3) IN ('integer','real') AND raw3 BETWEEN 0 AND max_kpa THEN raw3 END AS v3", 'scheduler keeps SWT channel 3 only for an eligible row and channel, as a number inside its source domain');
expectFileIncludes('osi-scheduler-mean-query/index.js', schedulerMeanQuerySource, "ds.type_id = 'DRAGINO_LSN50' AND COALESCE(ds.chameleon_enabled,0) = 1", 'scheduler includes Chameleon-enabled LSN50 devices');
expectFileIncludes('osi-scheduler-mean-query/index.js', schedulerMeanQuerySource, '* 1.0 / ((v1 IS NOT NULL) + (v2 IS NOT NULL) + (v3 IS NOT NULL))', 'scheduler SWT average counts Chameleon channel 3 only when eligible');
expectFileIncludes('osi-scheduler-mean-query/index.js', schedulerMeanQuerySource, "CASE WHEN ds.type_id = 'DRAGINO_LSN50' THEN 300 ELSE 1000000 END AS max_kpa", 'scheduler bounds Chameleon at 300 kPa and KIWI, CLOVER and SDI-12 at 1,000,000 kPa');
expectFileIncludes('osi-scheduler-mean-query/index.js', schedulerMeanQuerySource, 'LEFT JOIN chameleon_reading_links crl', 'scheduler joins the durable Chameleon diagnostic link');
expectFileIncludes('osi-scheduler-mean-query/index.js', schedulerMeanQuerySource, 'ON crl.device_data_id = dd.id', 'scheduler links a diagnostic by device_data row id');
expectFileIncludes('osi-scheduler-mean-query/index.js', schedulerMeanQuerySource, 'ON cr.id = crl.chameleon_reading_id AND cr.deveui = dd.deveui', 'scheduler reads only the linked diagnostic of the same device');
expectFileIncludes('osi-scheduler-mean-query/index.js', schedulerMeanQuerySource, 'WHEN cr.id IS NOT NULL AND cr.i2c_missing IS NOT 1 AND cr.timeout IS NOT 1 AND cr.data_invalid IS NOT 1 AND (cr.payload_version IS NULL OR cr.payload_version IN (1, 2)) THEN 1', 'scheduler counts a Chameleon row only with a clean linked diagnostic and an unqualified-version Chameleon V3 row stays out');
expectFileIncludes('osi-scheduler-mean-query/index.js', schedulerMeanQuerySource, 'AND NOT EXISTS (SELECT 1 FROM watermark_readings wr WHERE wr.device_data_id = dd.id)', 'scheduler keeps the WATERMARK interlock');
expectFileExcludes('osi-scheduler-mean-query/index.js', schedulerMeanQuerySource, 'cr.recorded_at = dd.recorded_at', 'timestamp association of a Chameleon diagnostic');
expectIncludesById('dendro-history-fn', 'osiHistory.legacySensorHistory', 'routes legacy dendro history through the history helper rollup path');
expectIncludesById('dendro-history-fn', "mode: 'dendro'", 'preserves dendrometer history response shape through helper dendro mode');
expectIncludesById('dendro-history-fn', 'userId: historyUserId', 'preserves owner scoping for legacy dendro history and delegates scoped access separately');
expectLibById('dendro-history-fn', 'osiDb', 'osi-db-helper', 'uses osi-db-helper for legacy dendro history');
expectLibById('dendro-history-fn', 'osiHistory', 'osi-history-helper', 'uses osi-history-helper for legacy dendro history');
expectLibById('dendro-history-fn', 'crypto', 'crypto', 'imports crypto for legacy dendro history auth verification');
expectIncludesById('dendro-history-format', 'adc_ch1v: r.adc_ch1v', 'formats dendrometer CH1 history for the GUI');
expectIncludesById('dendro-history-format', 'dendro_ratio: r.dendro_ratio', 'formats dendrometer ratio history for the GUI');
expectIncludesById('dendro-history-format', 'dendro_mode_used: r.dendro_mode_used', 'formats dendrometer path history for the GUI');
expectIncludesById('dendro-history-format', 'stem_change_um: r.dendro_stem_change_um', 'formats baseline-relative stem change history for the GUI');
expectIncludesById('dendro-raw-fn', 'COALESCE(dr.adc_ch0v, dr.adc_v) AS adc_ch0v', 'keeps raw dendrometer CH0 history backward compatible');
expectIncludesById('dendro-raw-fn', 'dr.adc_ch1v', 'returns raw dendrometer CH1 readings');
expectIncludesById('dendro-raw-fn', 'dr.dendro_ratio', 'returns raw dendrometer ratios');
expectIncludesById('dendro-raw-fn', 'dr.dendro_mode_used', 'returns raw dendrometer path metadata');
expectIncludesById('dendro-raw-fn', 'UNION ALL', 'merges calibrated and raw-only dendrometer readings');
expectIncludesById('dendro-raw-fn', 'FROM device_data dd', 'reads raw-only dendrometer history from device_data');
expectIncludesById('dendro-raw-fn', 'NULL AS position_um', 'keeps raw-only dendrometer readings uncalibrated');
expectIncludesById('dendro-raw-fn', 'COALESCE(dd.dendro_valid, 1) AS is_valid', 'defaults raw-only dendrometer validity when device_data omits it');
expectIncludesById('dendro-raw-fn', 'dd.dendro_position_mm IS NULL', 'limits synthetic raw dendrometer rows to uncalibrated samples');
expectIncludesById('dendro-readings-insert-fn', 'adc_v,adc_ch0v,adc_ch1v,dendro_ratio,dendro_mode_used', 'stores raw dendrometer debug fields in dendrometer_readings');
expectLibById('put-dendro-config-auth-fn', 'osiDb', 'osi-db-helper', 'imports osi-db-helper for dendrometer config persistence');
expectIncludesById('put-dendro-config-auth-fn', 'deleted_at IS NULL', 'ignores deleted devices when saving dendrometer config');
expectIncludesById('put-dendro-config-auth-fn', "return respond(404, { message: 'Device not found' });", 'returns 404 for missing dendrometer-config devices');
expectIncludesById('put-dendro-config-auth-fn', 'dendro_baseline_pending = 1', 'marks the dendrometer baseline as pending when calibration changes');
const deviceApiCatch = findNodeById('device-api-catch');
expectCondition(
  Boolean(deviceApiCatch),
  'device-api catch node exists',
  'missing device-api catch node to avoid hanging HTTP responses'
);
if (deviceApiCatch) {
  expectEqual(deviceApiCatch.type, 'catch', 'device-api catch node type');
  expectEqual(deviceApiCatch.z, 'device-api-tab', 'device-api catch node tab');
  expectEqual(deviceApiCatch.scope, null, 'device-api catch node catches the whole tab');
}
expectWireById('device-api-catch', 'device-api-http500', 'routes uncaught device-api errors into the HTTP 500 formatter');
// Wave 3 scoped-access port (AgroLink c034b2893): device-api-http500 gained an
// _osiAuthFailure exact-shape-tag + closed-allowlist classifier so a genuine 401
// from an allowlisted auth node reports its real Unauthorized/Invalid
// token/Token expired message, while an unclassified or spoofed tag still falls
// through to the original issue #9 contract below -- adopt the thrown error's own
// statusCode (400/403/404/etc, or an unclassified 401), defaulting to 500. The
// literal assignment is split across two statements now (const statusCode = ...
// ; msg.statusCode = statusCode;) rather than one, so the pin is updated to match.
expectIncludesById('device-api-http500', 'const statusCode = authMessage ? 401 : (msg.error && msg.error.statusCode) || 500;', 'adopts a thrown error statusCode (e.g. verifyBearer 401) for device-api failures, defaulting to 500 (issue #9), unless overridden by a classified 401');
expectIncludesById('device-api-http500', "error: authMessage ? 'Unauthorized' : 'device-api failed'", 'formats uncaught device-api failures with the generic error code, or Unauthorized for a classified 401');
expectWireById('device-api-http500', 'device-response', 'returns uncaught device-api failures through the shared response node');
expectIncludes('Format Dendro Config Response', 'dendro_force_legacy: row.dendro_force_legacy ?? null', 'returns canonical dendrometer config fields');
expectIncludes('Format Dendro Config Response', 'dendro_invert_direction: row.dendro_invert_direction ?? null', 'keeps legacy dendrometer inversion config for compatibility');
expectIncludesById('post-dendro-baseline-reset-auth-fn', 'dendro_baseline_position_mm = NULL', 'clears the stored dendrometer baseline position');
expectIncludesById('post-dendro-baseline-reset-auth-fn', 'dendro_baseline_mode_used = NULL', 'clears the stored dendrometer baseline mode');
expectIncludesById('post-dendro-baseline-reset-auth-fn', 'dendro_baseline_calibration_signature = NULL', 'clears the stored dendrometer baseline calibration signature');
expectIncludesById('post-dendro-baseline-reset-auth-fn', 'dendro_baseline_pending = 1', 'marks the dendrometer baseline as pending after a manual reset');
expectFileIncludes('api.ts', reactGuiApiSource, 'resetDendroBaseline: async (deveui: string): Promise<void> => {', 'adds a shared client helper for dendrometer baseline resets');
expectFileIncludes('api.ts', reactGuiApiSource, "await api.post(`/api/devices/${deveui}/dendro-baseline/reset`);", 'targets the local dendrometer baseline reset endpoint from the shared client helper');
expectFileIncludes('api.ts', reactGuiApiSource, 'setChameleonEnabled: async (deveui: string, enabled: boolean): Promise<void> => {', 'adds a shared client helper for Chameleon enablement');
expectFileIncludes('api.ts', reactGuiApiSource, "await api.put(`/api/devices/${deveui}/chameleon`, { enabled });", 'targets the local Chameleon enablement endpoint from the shared client helper');
expectFileExcludes('api.ts', reactGuiApiSource, 'setChameleonConfig', 'retired the per-device Chameleon coefficient client helper');
expectFileIncludes('api.ts', reactGuiApiSource, 'position_mm: number | null;', 'types dendrometer history position as nullable');
expectFileIncludes('api.ts', reactGuiApiSource, 'stem_change_um: toNullableNumber(row?.stem_change_um ?? row?.dendro_stem_change_um)', 'normalizes baseline-relative stem change for dendrometer history');
expectFileExcludes('api.ts', reactGuiApiSource, 'Number(row?.position_mm ?? row?.dendro_position_mm ?? 0)', 'coercing missing dendrometer history position to zero');
expectFileExcludes('api.ts', reactGuiApiSource, 'Number(row?.position_um ?? 0)', 'coercing missing raw dendrometer position to zero');
expectFileIncludes('farming.ts', farmingTypesSource, 'id: number | null;', 'allows synthetic raw dendrometer rows without numeric ids');
expectFileIncludes('farming.ts', farmingTypesSource, 'position_um: number | null;', 'allows raw-only dendrometer rows to omit calibrated position');
expectFileIncludes('farming.ts', farmingTypesSource, 'dendro_stem_change_um?: number | null;', 'types the latest stem-change signal on device payloads');
expectFileIncludes('farming.ts', farmingTypesSource, 'dendro_baseline_pending?: number | null;', 'types the device-level baseline-pending flag');
expectFileIncludes('farming.ts', farmingTypesSource, 'swt_3?: number | null;', 'types Chameleon SWT channel 3 on latest device payloads');
expectFileIncludes('farming.ts', farmingTypesSource, 'chameleon_payload_b64?: string | null;', 'types Chameleon raw payload on latest device payloads');
expectFileIncludes('farming.ts', farmingTypesSource, 'chameleon_enabled?: number;', 'types device-level Chameleon enablement flag');
expectFileIncludes('api.ts', reactGuiApiSource, 'stem_change_um: number | null;', 'types the dendrometer history stem-change signal');

for (const field of [
  'swt_1',
  'swt_2',
  'swt_3',
  'chameleon_reading_id',
  'chameleon_payload_b64',
  'chameleon_payload_version',
  'chameleon_status_flags',
  'chameleon_i2c_missing',
  'chameleon_timeout',
  'chameleon_temp_fault',
  'chameleon_id_fault',
  'chameleon_ch1_open',
  'chameleon_ch2_open',
  'chameleon_ch3_open',
  'chameleon_temp_c',
  'chameleon_r1_ohm_comp',
  'chameleon_r2_ohm_comp',
  'chameleon_r3_ohm_comp',
  'chameleon_r1_ohm_raw',
  'chameleon_r2_ohm_raw',
  'chameleon_r3_ohm_raw',
  'chameleon_array_id',
]) {
  expectFileIncludes('farming.ts', farmingTypesSource, `${field}?:`, `types latest_data.${field}`);
}

for (const field of [
  'chameleon_enabled',
  'chameleon_swt1_depth_cm',
  'chameleon_swt2_depth_cm',
  'chameleon_swt3_depth_cm',
]) {
  expectFileIncludes('farming.ts', farmingTypesSource, `${field}?:`, `types top-level Device.${field}`);
}

// Depth fields are typed inline in setChameleonDepth's payload signature.
// Per-device coefficient fields (chameleonSwt[1-3][A-C]) were retired when
// calibration moved into the global chameleon_calibrations table.
for (const field of ['chameleonSwt1DepthCm', 'chameleonSwt2DepthCm', 'chameleonSwt3DepthCm']) {
  expectFileIncludes('api.ts', reactGuiApiSource, `${field}?:`, `types setChameleonDepth payload.${field}`);
}
const dendroMonitorEnglish = JSON.parse(fs.readFileSync(
  path.resolve(__dirname, '..', 'web', 'react-gui', 'public', 'locales', 'en', 'devices.json'),
  'utf8',
)).dendrometerMonitor;
expectOrderedContent('DendrometerMonitor.tsx', dendroMonitorSource, [
  'export const DendrometerMonitor:',
  "const { t } = useTranslation('devices');",
  'const format = useDateFormat();',
], 'resolves basic-monitor labels from the devices namespace');
expectOrderedContent('DendrometerMonitor.tsx', dendroMonitorSource, [
  'plottedData.length > 0 && (',
  "{t('dendrometerMonitor.stemTitle')}",
  '<AreaChart data={plottedData}',
  'dataKey="stem_change_um"',
], 'labels the basic monitor around the comparable stem-change signal');
expectEqual(dendroMonitorEnglish.stemTitle, 'Stem change over time', 'devices.json English basic-monitor stem-change heading');
expectOrderedContent('DendrometerMonitor.tsx', dendroMonitorSource, [
  'dataKey="stem_change_um"',
  '</AreaChart>',
  'mechanicalData.length > 0 && (',
  "{t('dendrometerMonitor.mechanicalTitle')}",
], 'renders mechanical engineering values beneath the stem-change graph');
expectEqual(dendroMonitorEnglish.mechanicalTitle, 'Mechanical layer', 'devices.json English basic-monitor mechanical heading');
expectOrderedContent('DendrometerMonitor.tsx', dendroMonitorSource, [
  'dataKey="stem_change_um"',
  '</AreaChart>',
  "{t('dendrometerMonitor.mechanicalTitle')}",
  "label={t('dendrometerMonitor.currentPosition')}",
  'value={latestMechanicalPoint ? `${latestMechanicalPoint.mechanical_position_mm.toFixed(2)} mm`',
], 'shows absolute mechanical position below the graph instead of as the headline graph metric');
expectEqual(dendroMonitorEnglish.currentPosition, 'Current position', 'devices.json English basic-monitor absolute-position label');
expectOrderedContent('DendrometerMonitor.tsx', dendroMonitorSource, [
  'data.length > 0 && plottedData.length === 0 && (',
  '{hasRawOnlySamples',
  "? t('dendrometerMonitor.rawOnly')",
  ': hasMechanicalOnlySamples',
  "? t('dendrometerMonitor.awaitingBaseline')",
  ": t('dendrometerMonitor.noCalibratedData', { hours })",
], 'keeps the basic monitor informative when comparable stem change is not ready yet');
expectEqual(dendroMonitorEnglish.awaitingBaseline, 'Awaiting baseline. Mechanical position is available in this window, and the next valid calibrated uplink will establish the new stem-change zero point.', 'devices.json English basic-monitor awaiting-baseline explanation');
expectFileIncludes('farming/dendrometer/DendrometerMonitor.tsx', dendroDrawerSource, 'Raw samples are available', 'explains raw-only dendrometer rows in the 24h drawer');
expectFileIncludes('farming/dendrometer/DendrometerMonitor.tsx', dendroDrawerSource, 'const showRatioDebug = isRatioDendroMode(point.dendro_mode_used_raw);', 'shows CH1 and ratio debug values only for ratio-mode 24h readings');
expectFileIncludes('DraginoTempCard.tsx', draginoTempCardSource, 'Stem change', 'shows stem change as the only primary dendrometer signal on the device card');
expectFileExcludes('DraginoTempCard.tsx', draginoTempCardSource, 'DENDROMETER POSITION', 'removes the old absolute-position headline from the device card');
expectFileIncludes('DraginoTempCard.tsx', draginoTempCardSource, 'dendro_stem_change_um', 'renders the baseline-relative stem change signal on the device card');
expectFileIncludes('DraginoTempCard.tsx', draginoTempCardSource, 'dendro_baseline_pending === 1', 'suppresses stale stem-change values when the device is awaiting a new baseline');
expectFileIncludes('DraginoTempCard.tsx', draginoTempCardSource, 'Awaiting baseline', 'keeps the dendrometer card visible while the next valid uplink establishes a new baseline');
expectFileIncludes('DraginoTempCard.tsx', draginoTempCardSource, 'Chameleon SWT', 'renders Chameleon SWT on the LSN50 card');
expectFileIncludes('DraginoTempCard.tsx', draginoTempCardSource, "field: 'swt_3'", 'opens history for Chameleon SWT3');
expectFileExcludes('DraginoTempCard.tsx', draginoTempCardSource, 'ADC INPUT', 'removes generic ADC card when dendrometer is disabled');
expectFileIncludes('DraginoTempCard.tsx', draginoTempCardSource, "formatSwtCardValue(channel.value, swtUnit) ?? '—'", 'keeps Chameleon SWT formatting null-safe through the shared card formatter');
expectFileIncludes('DraginoTempCard.tsx', draginoTempCardSource, 'No valid Chameleon sample', 'surfaces invalid Chameleon sample state on the LSN50 card');
expectFileIncludes('DraginoTempCard.tsx', draginoTempCardSource, 'data?.chameleon_i2c_missing === 1 || data?.chameleon_timeout === 1', 'treats Chameleon missing and timeout flags as invalid samples');
expectFileIncludes('DraginoDendroCalibrationSection.tsx', draginoDendroCalibrationSource, 'Current ratio', 'shows ratio in the dendrometer calibration section instead of on the device card');
expectFileIncludes('DraginoSettingsModal.tsx', draginoSettingsModalSource, 'Dendrometer calibration', 'adds dendrometer calibration controls to the LSN50 advanced settings');
expectFileIncludes('DraginoSettingsModal.tsx', draginoSettingsModalSource, "import { DraginoChameleonSwtSection } from './DraginoChameleonSwtSection';", 'imports the Chameleon SWT calibration section');
expectFileIncludes('DraginoSettingsModal.tsx', draginoSettingsModalSource, "key: 'chameleon_enabled'", 'adds Chameleon SWT to the LSN50 sensor toggle list');
expectFileIncludes('DraginoSettingsModal.tsx', draginoSettingsModalSource, "label: 'Chameleon SWT'", 'labels the Chameleon SWT sensor toggle');
expectFileIncludes('DraginoSettingsModal.tsx', draginoSettingsModalSource, 'lsn50API.setChameleonEnabled', 'wires the Chameleon SWT toggle to the local API');
expectFileIncludes('DraginoSettingsModal.tsx', draginoSettingsModalSource, 'function requiredModeForSensor', 'uses a per-sensor LSN50 mode gate');
expectFileIncludes('DraginoSettingsModal.tsx', draginoSettingsModalSource, "return 'MOD3';", 'requires MOD3 for Chameleon SWT enablement');
expectFileIncludes('DraginoSettingsModal.tsx', draginoSettingsModalSource, "return 'MOD9';", 'requires MOD9 for rain and flow counters');
expectFileIncludes('DraginoSettingsModal.tsx', draginoSettingsModalSource, 'Chameleon SWT requires MOD3', 'surfaces a clear MOD3 guard message for Chameleon enablement');
expectFileIncludes('DraginoSettingsModal.tsx', draginoSettingsModalSource, 'enabledSensorsIncompatibleWithMode', 'warns before switching away from modes required by enabled sensors');
expectFileIncludes('DraginoSettingsModal.tsx', draginoSettingsModalSource, 'allows dendrometer in MOD1 or MOD3', 'documents the non-exclusive dendrometer and Chameleon MOD3 mode path');
expectFileIncludes('DraginoSettingsModal.tsx', draginoSettingsModalSource, "option.key === 'temp_enabled'", 'keeps the MOD1 temperature warning path separate from strict mode gates');
expectFileIncludes('DraginoSettingsModal.tsx', draginoSettingsModalSource, "return mode !== 'MOD1';", 'warns before switching temperature-enabled LSN50 devices away from MOD1');
expectFileIncludes('DraginoSettingsModal.tsx', draginoSettingsModalSource, 'title="Chameleon SWT"', 'renders a dedicated Chameleon SWT settings section');
expectFileIncludes('DraginoSettingsModal.tsx', draginoSettingsModalSource, '<DraginoChameleonSwtSection', 'renders the Chameleon SWT calibration component in the settings modal');
expectFileIncludes('DraginoDendroCalibrationSection.tsx', draginoDendroCalibrationSource, 'Retracted ratio (0 mm)', 'uses canonical retracted-ratio calibration wording in the advanced settings');
expectFileIncludes('DraginoDendroCalibrationSection.tsx', draginoDendroCalibrationSource, 'Extended ratio (full stroke)', 'uses canonical extended-ratio calibration wording in the advanced settings');
expectFileIncludes('DraginoDendroCalibrationSection.tsx', draginoDendroCalibrationSource, 'Capture current ratio', 'allows capturing the live ratio into calibration endpoints');
expectFileIncludes('DraginoDendroCalibrationSection.tsx', draginoDendroCalibrationSource, "await lsn50API.setDendroConfig(device.deveui", 'saves dendrometer calibration through the dedicated local API');
expectFileIncludes('DraginoDendroCalibrationSection.tsx', draginoDendroCalibrationSource, 'Reset stem baseline', 'adds a manual baseline reset action for legacy dendrometers');
expectFileIncludes('DraginoDendroCalibrationSection.tsx', draginoDendroCalibrationSource, "await lsn50API.resetDendroBaseline(device.deveui)", 'wires the manual baseline reset action to the local API');
expectFileIncludes('DraginoDendroCalibrationSection.tsx', draginoDendroCalibrationSource, 'Force legacy mode', 'exposes the legacy dendrometer override in the advanced settings');
// DraginoChameleonSwtSection.tsx: read-only block after the V42 chameleon refactor.
// Coefficients are intrinsic to the hardware (sourced from via.farm via osi-server),
// so the section only renders identity + status + a refresh button. Depth is the
// only writeable field (install context, not calibration).
expectFileIncludes('DraginoChameleonSwtSection.tsx', draginoChameleonSwtSectionSource, 'refreshChameleonCalibration', 'wires the manual refresh button to the edge endpoint');
expectFileIncludes('DraginoChameleonSwtSection.tsx', draginoChameleonSwtSectionSource, 'setChameleonDepth', 'persists install depth via the depth-only save endpoint');
expectFileExcludes('DraginoChameleonSwtSection.tsx', draginoChameleonSwtSectionSource, 'setChameleonConfig', 'retired the per-device coefficient save flow');
expectFileExcludes('DraginoChameleonSwtSection.tsx', draginoChameleonSwtSectionSource, 'Restore workbook defaults', 'retired the workbook-default restore UI');
expectFileIncludes('swt.ts', swtUtilsSource, 'toFiniteSwtValue(data?.swt_1) ?? toFiniteSwtValue(data?.swt_wm1)', 'uses canonical SWT1 with legacy Kiwi fallback in shared GUI SWT utilities');
expectFileIncludes('swt.ts', swtUtilsSource, 'toFiniteSwtValue(data?.swt_2) ?? toFiniteSwtValue(data?.swt_wm2)', 'uses canonical SWT2 with legacy Kiwi fallback in shared GUI SWT utilities');
// The helper takes the clock and the zone's trigger channel as well, so the
// pin is on the call, not on its exact arity.
expectFileIncludes('IrrigationZoneCard.tsx', irrigationZoneCardSource, 'summarizeZoneSoil(devices,', 'computes Soil now from canonical SWT values across sensor families');
expectFileExcludes('IrrigationZoneCard.tsx', irrigationZoneCardSource, '[data?.swt_wm1, data?.swt_wm2]', 'prevents Soil now from reading only legacy Kiwi SWT values');
// Soil now renders only for a zone that actually carries a soil sensor, and a
// configured-but-silent sensor keeps the tile with a status line: hiding a
// failure and showing no sensor must stay distinguishable.
expectFileIncludes('IrrigationZoneCard.tsx', irrigationZoneCardSource, '{soilNow.hasSensor && (', 'gates the Soil now tile on a configured soil sensor');
expectFileIncludes('IrrigationZoneCard.tsx', irrigationZoneCardSource, '{hasFlowMeter && (', 'gates the measured-irrigation tile on a flow meter existing in the zone');
// The summariser reads one channel at a time (a cross-depth mean names no
// depth), so the canonical-then-legacy coalescing is a declared alias map plus
// the read that applies it. Both are pinned: the map alone could go
// decorative, and the read alone would not say which aliases exist.
expectFileIncludes('zoneSoil.ts', zoneSoilUtilsSource, "swt_1: 'swt_wm1'", 'declares the legacy Kiwi alias for canonical SWT1 when summarizing zone soil');
expectFileIncludes('zoneSoil.ts', zoneSoilUtilsSource, "swt_2: 'swt_wm2'", 'declares the legacy Kiwi alias for canonical SWT2 when summarizing zone soil');
expectFileIncludes('zoneSoil.ts', zoneSoilUtilsSource, 'row?.[channel] ?? (legacy ? row?.[legacy] : undefined)', 'reads canonical SWT with the legacy Kiwi fallback when summarizing zone soil');
expectFileIncludes('zoneSoil.ts', zoneSoilUtilsSource, 'SENSOR_FRESHNESS_WINDOW_MS = 3 * 60 * 60 * 1000', 'keeps the GUI soil freshness window aligned with osi-zone-env buildLocalEnvironment');
expectFileIncludes('SoilTab.tsx', soilTabSource, 'const swtReadings = collectDeviceSwtValues(devices);', 'computes soil environment SWT from canonical sensor-family-neutral values');
expectFileIncludes('KiwiSensorCard.tsx', kiwiSensorCardSource, "field: 'swt_1'", 'uses canonical SWT1 for Kiwi live display and history');
expectFileIncludes('KiwiSensorCard.tsx', kiwiSensorCardSource, "field: 'swt_2'", 'uses canonical SWT2 for Kiwi live display and history');
expectFileIncludes('KiwiSensorCard.tsx', kiwiSensorCardSource, "soilMoistureProbeDepths.swt_1", 'stores Kiwi SWT1 depth metadata under the canonical key');
// The sensor options are rendered from the label map so they can be
// translated; the canonical metric name is the option's value either way.
expectFileIncludes('ScheduleSection.tsx', scheduleSectionSource, "SWT_1: 'Sensor 1'", 'saves new SWT schedules with canonical metric names');
expectFileIncludes('ScheduleSection.tsx', scheduleSectionSource, '<option key={key} value={key}>', 'keeps the canonical metric name as the saved option value');
expectFileExcludes('Dragino settings components', draginoSettingsSource, 'Invert direction', 'removes the ratio inversion toggle from the advanced settings');
expectFileIncludes('SenseCapWeatherCard.tsx', senseCapWeatherCardSource, 'WindMonitor', 'opens a dedicated wind monitor from the S2120 card');
expectFileIncludes('SenseCapWeatherCard.tsx', senseCapWeatherCardSource, 'rain_mm_per_10min', 'shows normalized rain history options on the S2120 card');
expectFileIncludes('SenseCapWeatherCard.tsx', senseCapWeatherCardSource, 'formatCounterStatus', 'renders human-readable rain-counter state on the S2120 card');
expectFileIncludes('SenseCapWeatherCard.tsx', senseCapWeatherCardSource, 'formatWindDirection', 'uses shared wind-direction formatting on the S2120 card');
expectFileIncludes('farming.ts', farmingTypesSource, 'AQUASCOPE_LORAIN', 'types Aqua-Scope LoRain as a supported device');
expectFileIncludes('LoRainGaugeCard.tsx', loRainGaugeCardSource, 'rain_mm_delta', 'renders LoRain interval rainfall');
// Owner decision D4 (rain presentation): the LoRain card shows amounts only. Its
// elapsed-time rate and 10-minute value stay in Data view (legacy) and the export.
expectFileIncludes('LoRainGaugeCard.tsx', loRainGaugeCardSource, 'rain_mm_today', 'offers the LoRain farm-day total in the rain history');
expectFileExcludes('LoRainGaugeCard.tsx', loRainGaugeCardSource, 'rain_mm_per_10min', 'never offers the legacy LoRain 10-minute value on the card');
expectFileExcludes('LoRainGaugeCard.tsx', loRainGaugeCardSource, 'rain_mm_per_hour', 'never offers the legacy LoRain elapsed-time rate on the card');
// Every device card now removes through the shared hook, which is the only place allowed
// to call devicesAPI.remove (the account unlink) and does so only in 'farm' context. A
// card that calls it directly again is the zone-detach-deletes-the-device bug returning.
expectFileIncludes('LoRainGaugeCard.tsx', loRainGaugeCardSource, 'useDeviceRemoval', 'removes LoRain devices through the shared context-gated removal hook');
expectFileExcludes('LoRainGaugeCard.tsx', loRainGaugeCardSource, 'devicesAPI.remove', 'never unlinks the device from the account straight out of the LoRain card');
expectFileIncludes('useDeviceRemoval.ts', useDeviceRemovalSource, 'devicesAPI.remove', 'removes devices from the account through the existing device API');
expectFileIncludes('useDeviceRemoval.ts', useDeviceRemovalSource, "if (removeContext === 'farm') {", 'gates the account unlink on farm context so a zone detach only detaches');
expectFileIncludes('FarmingDashboard.tsx', farmingDashboardSource, "d.type_id === 'AQUASCOPE_LORAIN'", 'groups unassigned LoRain gauges');
expectFileIncludes('FarmingDashboard.tsx', farmingDashboardSource, '<LoRainGaugeCard', 'renders unassigned LoRain gauges');
expectFileIncludes('IrrigationZoneCard.tsx', irrigationZoneCardSource, "d.type_id === 'AQUASCOPE_LORAIN'", 'groups assigned LoRain gauges');
expectFileIncludes('IrrigationZoneCard.tsx', irrigationZoneCardSource, '<LoRainGaugeCard', 'renders assigned LoRain gauges');
expectFileIncludes('LocalTab.tsx', localTabSource, 'AQUASCOPE_LORAIN', 'styles LoRain devices in local environment breakdowns');
expectFileIncludes('WindMonitor.tsx', windMonitorSource, "sensorAPI.getHistory(deveui, 'wind_speed_mps', hours)", 'loads wind-speed history in the dedicated S2120 wind monitor');
expectFileIncludes('WindMonitor.tsx', windMonitorSource, "sensorAPI.getHistory(deveui, 'wind_gust_mps', hours)", 'loads wind-gust history in the dedicated S2120 wind monitor');
expectFileIncludes('WindMonitor.tsx', windMonitorSource, "sensorAPI.getHistory(deveui, 'wind_direction_deg', hours)", 'loads wind-direction history in the dedicated S2120 wind monitor');
expectFileIncludes('wind.ts', windUtilsSource, 'export function formatWindDirection', 'ships shared wind-direction formatting helpers');
expectFileIncludes('OnlineTab.tsx', onlineTabSource, 'toCompassDirection', 'reuses shared wind-direction helpers in the online environment tab');
expectFileIncludes('WeatherTab.tsx', weatherTabSource, 'toCompassDirection', 'reuses shared wind-direction helpers in the weather forecast tab');
expectIncludesById('merge-device-data', 'updated_at: d.updated_at ?? null', 'returns device updated_at in GET /api/devices');
expectIncludes('Auth + Query Gateway Location', 'gateway_locations', 'queries gateway GPS state from the local mirror table');
expectIncludes('Format Gateway Location Response', "status: row.status || 'no_fix'", 'returns a no-fix fallback for linked gateways');
expectIncludes('Route Command', "commandType === 'SET_LSN50_MODE'", 'routes SET_LSN50_MODE gateway commands');
expectIncludes('Route Command', "commandType === 'SET_LSN50_INTERVAL'", 'routes SET_LSN50_INTERVAL gateway commands');
expectIncludes('Route Command', "commandType === 'SET_LSN50_INTERRUPT_MODE'", 'routes SET_LSN50_INTERRUPT_MODE gateway commands');
expectIncludes('Route Command', "commandType === 'SET_LSN50_5V_WARMUP'", 'routes SET_LSN50_5V_WARMUP gateway commands');
expectIncludes('Route Command', "commandType === 'SET_KIWI_INTERVAL'", 'routes SET_KIWI_INTERVAL gateway commands');
expectIncludes('Route Command', "commandType === 'ENABLE_KIWI_TEMP_HUMIDITY'", 'routes ENABLE_KIWI_TEMP_HUMIDITY gateway commands');
expectIncludes('Route Command', "commandType === 'SET_STREGA_INTERVAL'", 'routes SET_STREGA_INTERVAL gateway commands');
expectIncludes('Route Command', "commandType === 'SET_STREGA_MODEL'", 'routes SET_STREGA_MODEL gateway commands');
expectIncludes('Route Command', "commandType === 'SET_STREGA_TIMED_ACTION'", 'routes SET_STREGA_TIMED_ACTION gateway commands');
expectIncludes('Route Command', "commandType === 'SET_STREGA_MAGNET_MODE'", 'routes SET_STREGA_MAGNET_MODE gateway commands');
expectIncludes('Route Command', "commandType === 'SET_STREGA_PARTIAL_OPENING'", 'routes SET_STREGA_PARTIAL_OPENING gateway commands');
expectIncludes('Route Command', "commandType === 'SET_STREGA_FLUSHING'", 'routes SET_STREGA_FLUSHING gateway commands');
expectIncludes('Build UPDATE SQL', "if (commandType === 'SET_LSN50_MODE') {", 'updates the local configured LSN50 mode for synced commands');
expectIncludes('Build UPDATE SQL', 'area_m2=excluded.area_m2', 'upserts shared zone area from sync commands');
expectIncludes('Build UPDATE SQL', 'prediction_card_enabled=excluded.prediction_card_enabled', 'upserts the prediction-card flag from sync commands');
expectIncludes('Build UPDATE SQL', "sets.push('area_m2 = '", 'applies zone area updates from control-plane sync');
expectIncludes('Build UPDATE SQL', "sets.push('irrigation_efficiency_pct = '", 'applies irrigation efficiency updates from control-plane sync');
expectIncludes('Build UPDATE SQL', "sets.push('prediction_card_enabled = ' + b(predictionCardEnabled, false));", 'applies prediction-card updates from control-plane sync');
expectIncludes('Build UPDATE SQL', "if (commandType === 'SET_LSN50_INTERVAL') {", 'accepts synced LSN50 interval commands on the gateway');
expectIncludes('Build UPDATE SQL', "if (commandType === 'SET_LSN50_INTERRUPT_MODE') {", 'accepts synced LSN50 interrupt mode commands on the gateway');
expectIncludes('Build UPDATE SQL', "if (commandType === 'SET_LSN50_5V_WARMUP') {", 'accepts synced LSN50 5V warm-up commands on the gateway');
expectIncludes('Build UPDATE SQL', "if (commandType === 'SET_KIWI_INTERVAL') {", 'accepts synced Kiwi interval commands on the gateway');
expectIncludes('Build UPDATE SQL', "if (commandType === 'ENABLE_KIWI_TEMP_HUMIDITY') {", 'accepts synced Kiwi temperature and humidity enable commands on the gateway');
expectExcludes('Build UPDATE SQL', "if (commandType === 'UPSERT_DEVICE_SOIL_DEPTHS') {", 'does not apply protected soil depth commands through raw SQL');
expectIncludes('Sync Init Schema + Triggers', 'trg_sync_devices_outbox_au', 'creates the device outbox trigger for mirrored device changes');
expectIncludes('Sync Init Schema + Triggers', "COALESCE(NEW.soil_moisture_probe_depths_json,'') <> COALESCE(OLD.soil_moisture_probe_depths_json,'')", 'queues device outbox events when Kiwi soil depth JSON changes locally');
expectIncludes('Sync Init Schema + Triggers', "COALESCE(NEW.soil_moisture_probe_depths_configured,0) <> COALESCE(OLD.soil_moisture_probe_depths_configured,0)", 'queues device outbox events when Kiwi soil depth readiness changes locally');
expectIncludes('Sync Init Schema + Triggers', "'soil_moisture_probe_depths_json', json(COALESCE(NEW.soil_moisture_probe_depths_json, '{}'))", 'mirrors Kiwi soil depth JSON in device outbox payloads');
expectIncludes('Sync Init Schema + Triggers', "'soil_moisture_probe_depths_configured', COALESCE(NEW.soil_moisture_probe_depths_configured, 0)", 'mirrors Kiwi soil depth readiness in device outbox payloads');
expectIncludes('Sync Init Schema + Triggers', "COALESCE(NEW.chameleon_swt1_depth_cm,-1) <> COALESCE(OLD.chameleon_swt1_depth_cm,-1)", 'queues device outbox events when Chameleon SWT1 depth changes locally');
expectIncludes('Sync Init Schema + Triggers', "COALESCE(NEW.chameleon_swt2_depth_cm,-1) <> COALESCE(OLD.chameleon_swt2_depth_cm,-1)", 'queues device outbox events when Chameleon SWT2 depth changes locally');
expectIncludes('Sync Init Schema + Triggers', "COALESCE(NEW.chameleon_swt3_depth_cm,-1) <> COALESCE(OLD.chameleon_swt3_depth_cm,-1)", 'queues device outbox events when Chameleon SWT3 depth changes locally');
expectIncludes('Sync Init Schema + Triggers', "'chameleon_swt1_depth_cm', NEW.chameleon_swt1_depth_cm", 'mirrors Chameleon SWT1 depth in device outbox payloads');
expectIncludes('Sync Init Schema + Triggers', "'chameleon_swt2_depth_cm', NEW.chameleon_swt2_depth_cm", 'mirrors Chameleon SWT2 depth in device outbox payloads');
expectIncludes('Sync Init Schema + Triggers', "'chameleon_swt3_depth_cm', NEW.chameleon_swt3_depth_cm", 'mirrors Chameleon SWT3 depth in device outbox payloads');
expectIncludes('Auth + Save Soil Moisture Depths', 'soil_moisture_probe_depths_json = ', 'stores Kiwi soil depth JSON through the local edge endpoint');
expectIncludes('Auth + Save Soil Moisture Depths', 'soil_moisture_probe_depths_configured = 1', 'marks Kiwi soil depths as configured through the local edge endpoint');
expectExcludes('Auth + Save Soil Moisture Depths', "node.error('Failed to save soil moisture depths: ' + e.message, msg);", 'soil-depth error forwarding into the tab-wide HTTP catch path');
expectIncludes('Build UPDATE SQL', "if (commandType === 'SET_STREGA_INTERVAL') {", 'accepts synced STREGA interval commands on the gateway');
expectIncludes('Build UPDATE SQL', "if (commandType === 'SET_STREGA_MODEL') {", 'accepts synced STREGA model updates on the gateway');
expectIncludes('Build UPDATE SQL', "if (commandType === 'SET_STREGA_TIMED_ACTION') {", 'accepts synced STREGA timed actions on the gateway');
expectIncludes('Build UPDATE SQL', "if (commandType === 'SET_STREGA_MAGNET_MODE') {", 'accepts synced STREGA magnet mode commands on the gateway');
expectIncludes('Build UPDATE SQL', "if (commandType === 'SET_STREGA_PARTIAL_OPENING') {", 'accepts synced STREGA partial opening commands on the gateway');
expectIncludes('Build UPDATE SQL', "if (commandType === 'SET_STREGA_FLUSHING') {", 'accepts synced STREGA flushing commands on the gateway');
expectIncludes('Build Schedule ACK', "commandType === 'SET_LSN50_INTERRUPT_MODE'", 'skips duplicate generic ACKs for direct LSN50 interrupt-mode downlinks');
expectIncludes('Build Schedule ACK', "commandType === 'SET_LSN50_5V_WARMUP'", 'skips duplicate generic ACKs for direct LSN50 5V warm-up downlinks');
expectIncludes('Build Schedule ACK', "commandType === 'SET_STREGA_TIMED_ACTION'", 'skips duplicate generic ACKs for direct STREGA timed downlinks');
expectIncludes('Build Schedule ACK', "commandType === 'SET_STREGA_MAGNET_MODE'", 'skips duplicate generic ACKs for direct STREGA magnet downlinks');
expectIncludes('Build Schedule ACK', "commandType === 'SET_STREGA_PARTIAL_OPENING'", 'skips duplicate generic ACKs for direct STREGA partial-opening downlinks');
expectIncludes('Build Schedule ACK', "commandType === 'SET_STREGA_FLUSHING'", 'skips duplicate generic ACKs for direct STREGA flushing downlinks');
expectIncludes('Sync Init Schema + Triggers', 'ALTER TABLE device_data ADD COLUMN lsn50_mode_code INTEGER', 'adds LSN50 mode columns to device_data');
expectIncludes('Sync Init Schema + Triggers', 'ALTER TABLE devices ADD COLUMN dendro_force_legacy INTEGER DEFAULT 0', 'adds the device-level legacy dendrometer override');
expectIncludes('Sync Init Schema + Triggers', 'ALTER TABLE devices ADD COLUMN dendro_stroke_mm REAL', 'adds the device-level dendrometer stroke calibration');
expectIncludes('Sync Init Schema + Triggers', 'ALTER TABLE devices ADD COLUMN dendro_ratio_zero REAL', 'adds the device-level dendrometer ratio zero calibration');
expectIncludes('Sync Init Schema + Triggers', 'ALTER TABLE devices ADD COLUMN dendro_ratio_span REAL', 'adds the device-level dendrometer ratio span calibration');
expectIncludes('Sync Init Schema + Triggers', 'ALTER TABLE devices ADD COLUMN dendro_ratio_at_retracted REAL', 'adds the canonical retracted-ratio dendrometer calibration column');
expectIncludes('Sync Init Schema + Triggers', 'ALTER TABLE devices ADD COLUMN dendro_ratio_at_extended REAL', 'adds the canonical extended-ratio dendrometer calibration column');
// The rebuild DDL and copy are no longer two hand-written literals: both are built from the
// DEVICES_COLUMNS table, generated from database/seed-blank.sql in seed order (osi-os#173/
// #219/#220). The declarations are asserted per entry, and the legacy dendrometer fallbacks
// that the positional COALESCE(...) used to carry now live in each entry's `from` list.
expectIncludes('Sync Init Schema + Triggers', '{ name: "dendro_stroke_mm", ddl: "dendro_stroke_mm REAL"', 'preserves the dendrometer stroke column when rebuilding the devices table');
expectIncludes('Sync Init Schema + Triggers', '{ name: "dendro_ratio_at_retracted", ddl: "dendro_ratio_at_retracted REAL"', 'preserves the canonical retracted-ratio column when rebuilding the devices table');
expectIncludes('Sync Init Schema + Triggers', '{ name: "dendro_ratio_at_extended", ddl: "dendro_ratio_at_extended REAL"', 'preserves canonical dendrometer ratio columns when rebuilding the devices table');
expectIncludes('Sync Init Schema + Triggers', 'from: ["dendro_ratio_at_retracted", "dendro_ratio_zero"]', 'copies canonical dendrometer ratios through the devices table rebuild');
expectIncludes('Sync Init Schema + Triggers', 'from: ["dendro_ratio_at_extended", "dendro_ratio_span"]', 'falls back to the legacy span field for the extended ratio through the rebuild');
expectIncludes('Sync Init Schema + Triggers', 'ALTER TABLE devices ADD COLUMN dendro_baseline_position_mm REAL', 'adds a persisted edge baseline for comparable stem-change signals');
expectIncludes('Sync Init Schema + Triggers', 'ALTER TABLE devices ADD COLUMN dendro_baseline_mode_used TEXT', 'tracks which conversion path the stem-change baseline was captured with');
expectIncludes('Sync Init Schema + Triggers', 'ALTER TABLE devices ADD COLUMN dendro_baseline_calibration_signature TEXT', 'tracks calibration changes that should reset the stem-change baseline');
expectIncludes('Sync Init Schema + Triggers', 'ALTER TABLE devices ADD COLUMN dendro_baseline_pending INTEGER DEFAULT 0', 'adds a persisted pending-baseline flag on devices');
expectIncludes('Sync Init Schema + Triggers', '{ name: "dendro_baseline_pending", ddl: "dendro_baseline_pending INTEGER DEFAULT 0", from: ["dendro_baseline_pending"], dflt: "0" }', 'preserves the pending-baseline flag when rebuilding the devices table');
expectIncludes('Sync Init Schema + Triggers', 'ALTER TABLE devices ADD COLUMN dendro_invert_direction INTEGER DEFAULT 0', 'adds the device-level dendrometer inversion flag');
expectIncludes('Sync Init Schema + Triggers', 'UPDATE devices SET dendro_ratio_at_retracted = CASE', 'backfills canonical retracted-ratio calibration from legacy dendrometer fields');
expectIncludes('Sync Init Schema + Triggers', 'UPDATE devices SET dendro_ratio_at_extended = CASE', 'backfills canonical extended-ratio calibration from legacy dendrometer fields');
expectIncludes('Sync Init Schema + Triggers', 'ALTER TABLE device_data ADD COLUMN adc_ch1v REAL', 'adds CH1 dendrometer telemetry storage');
expectIncludes('Sync Init Schema + Triggers', 'ALTER TABLE device_data ADD COLUMN dendro_ratio REAL', 'adds ratio dendrometer telemetry storage');
expectIncludes('Sync Init Schema + Triggers', 'ALTER TABLE device_data ADD COLUMN dendro_mode_used TEXT', 'adds dendrometer path storage');
expectIncludes('Sync Init Schema + Triggers', 'ALTER TABLE device_data ADD COLUMN dendro_stem_change_um REAL', 'adds baseline-relative stem-change storage to device_data');
expectIncludes('Sync Init Schema + Triggers', 'ALTER TABLE device_data ADD COLUMN bat_pct REAL', 'adds STREGA battery percentage storage');
expectIncludes('Sync Init Schema + Triggers', 'ALTER TABLE dendrometer_readings ADD COLUMN adc_ch0v REAL', 'adds backward-compatible CH0 storage to dendrometer_readings');
expectIncludes('Sync Init Schema + Triggers', 'ALTER TABLE dendrometer_readings ADD COLUMN adc_ch1v REAL', 'adds CH1 storage to dendrometer_readings');
expectIncludes('Sync Init Schema + Triggers', 'ALTER TABLE dendrometer_readings ADD COLUMN dendro_ratio REAL', 'adds ratio storage to dendrometer_readings');
expectIncludes('Sync Init Schema + Triggers', 'ALTER TABLE dendrometer_readings ADD COLUMN dendro_mode_used TEXT', 'adds path metadata storage to dendrometer_readings');
expectIncludes('Auth + Parse LSN50 Mode', "Mode must be one of MOD1..MOD9", 'validates supported LSN50 modes on the local API');
expectIncludes('Auth + Parse LSN50 Interval', "Minutes must be a whole number between 1 and ", 'validates LSN50 uplink interval minutes on the local API');
expectIncludes('Auth + Parse LSN50 Interrupt', "Interrupt mode must be between 0 and 3", 'validates LSN50 interrupt-mode values on the local API');
expectIncludes('Auth + Parse LSN50 5V Warmup', "Warm-up milliseconds must be between 0 and 65535", 'validates LSN50 5V warm-up values on the local API');
expectIncludes('Auth + Parse Kiwi Interval', "Minutes must be a whole number between 1 and 1440", 'validates Kiwi uplink interval minutes on the local API');
expectIncludes('Auth + Parse Kiwi Temp/Humidity', "A20001A30001", 'builds the Kiwi ambient temperature and humidity enable payload');
expectExcludes('Auth + Parse Kiwi Temp/Humidity', 'const intervalSeconds = 15 * 60;', 'default Kiwi temp/humidity 15-minute fallback');
expectExcludes('Auth + Parse Kiwi Temp/Humidity', 'minutes: 15,', 'implicit Kiwi temp/humidity interval default');
expectIncludes('Auth + Parse STREGA Interval', "Minutes must be a whole number between 1 and 255", 'validates STREGA uplink interval minutes on the local API');
expectIncludes('Auth + Parse STREGA Interval', "Opened minutes must be a whole number between 1 and 255", 'validates opened-box STREGA interval minutes on the local API');
expectIncludes('Auth + Parse STREGA Model', "Model must be STANDARD or MOTORIZED", 'validates STREGA model selection on the local API');
expectIncludes('Auth + Parse STREGA Timed Action', 'Timed action requires OPEN or CLOSE, seconds/minutes/hours, and an amount between 1 and 255', 'validates STREGA timed actions on the local API');
expectIncludes('Auth + Parse STREGA Magnet', 'enabled is required', 'validates STREGA magnet mode changes on the local API');
expectIncludes('Auth + Parse STREGA Partial Opening', 'Partial opening requires OPEN or CLOSE and a percentage between 1 and 100', 'validates STREGA partial opening on the local API');
expectIncludes('Auth + Parse STREGA Flushing', 'Flushing requires OPEN or CLOSE and a percentage between 1 and 100', 'validates STREGA flushing on the local API');
expectIncludes('Auth + Parse Dendro Config', 'const forceLegacy = parseNullableFlag', 'parses the explicit legacy dendrometer override');
expectIncludes('Auth + Parse Dendro Config', 'const strokeMm = parseNullableNumber', 'parses dendrometer stroke calibration');
expectIncludes('Auth + Parse Dendro Config', 'const ratioAtRetracted = parseNullableNumber', 'parses dendrometer retracted-ratio calibration');
expectIncludes('Auth + Parse Dendro Config', 'const ratioAtExtended = parseNullableNumber', 'parses dendrometer extended-ratio calibration');
expectIncludes('Auth + Parse Dendro Config', "readBody(body, 'dendro_ratio_at_retracted', 'dendroRatioAtRetracted')", 'accepts canonical retracted-ratio config fields');
expectIncludes('Auth + Parse Dendro Config', "readBody(body, 'dendro_ratio_at_extended', 'dendroRatioAtExtended')", 'accepts canonical extended-ratio config fields');
expectIncludes('Auth + Parse Dendro Config', "readBody(body, 'dendro_ratio_zero', 'dendroRatioZero')", 'keeps compatibility with legacy ratio-zero config fields');
expectIncludes('Auth + Parse Dendro Config', "readBody(body, 'dendro_ratio_span', 'dendroRatioSpan')", 'keeps compatibility with legacy ratio-span config fields');
expectIncludes('Auth + Parse Dendro Config', 'No dendrometer config fields supplied', 'rejects empty dendrometer config updates');
expectIncludes('Authorize + Fanout LSN50 Mode', "commandType: 'SET_LSN50_MODE'", 'fans out validated local LSN50 mode changes into the shared command path');
expectIncludes('Authorize + Fanout LSN50 Interval', "commandType: 'SET_LSN50_INTERVAL'", 'fans out validated local LSN50 interval changes into the shared command path');
expectIncludes('Authorize + Fanout LSN50 Advanced', "commandType: 'SET_LSN50_INTERRUPT_MODE'", 'fans out validated local LSN50 interrupt-mode changes into the shared command path');
expectIncludes('Authorize + Fanout LSN50 Advanced', "commandType: 'SET_LSN50_5V_WARMUP'", 'fans out validated local LSN50 5V warm-up changes into the shared command path');
expectIncludes('Authorize + Fanout Kiwi Interval', "commandType: 'SET_KIWI_INTERVAL'", 'fans out validated local Kiwi interval changes into the shared command path');
expectIncludes('Authorize + Fanout Kiwi Temp/Humidity', "commandType: 'ENABLE_KIWI_TEMP_HUMIDITY'", 'fans out validated local Kiwi ambient sensor enable changes into the shared command path');
expectIncludes('Authorize + Fanout STREGA Interval', "action: 'SET_INTERVAL'", 'fans out validated local STREGA interval changes into the shared actuator path');
expectIncludes('Authorize + Fanout STREGA Interval', 'tamper_disabled:', 'fans out validated STREGA tamper flags into the shared actuator path');
expectIncludes('Authorize + Fanout STREGA Advanced', "commandType: 'SET_STREGA_TIMED_ACTION'", 'fans out validated local STREGA timed actions into the shared actuator path');
expectIncludes('Authorize + Fanout STREGA Advanced', "commandType: 'SET_STREGA_MAGNET_MODE'", 'fans out validated local STREGA magnet commands into the shared actuator path');
expectIncludes('Authorize + Fanout STREGA Advanced', "commandType: 'SET_STREGA_PARTIAL_OPENING'", 'fans out validated local STREGA partial opening into the shared actuator path');
expectIncludes('Authorize + Fanout STREGA Advanced', "commandType: 'SET_STREGA_FLUSHING'", 'fans out validated local STREGA flushing into the shared actuator path');
expectIncludes('Authorize + Fanout STREGA Advanced', 'Partial opening is only supported for motorized Strega valves', 'gates motorized-only STREGA partial opening locally');
expectIncludes('Authorize + Fanout STREGA Advanced', 'Flushing is only supported for motorized Strega valves', 'gates motorized-only STREGA flushing locally');
expectExcludes('Authorize + Fanout LSN50 Mode', 'updated_at =', 'local LSN50 mode last-seen mutation');
expectExcludes('Authorize + Fanout LSN50 Interval', 'updated_at =', 'local LSN50 interval last-seen mutation');
expectExcludes('Authorize + Fanout Kiwi Interval', 'updated_at =', 'local Kiwi interval last-seen mutation');
expectExcludes('Authorize + Fanout Kiwi Temp/Humidity', 'updated_at =', 'local Kiwi temp/humidity last-seen mutation');
expectExcludes('Authorize + Fanout STREGA Interval', 'updated_at =', 'local STREGA interval last-seen mutation');
expectIncludes('Format LSN50 Mode Response', "confirmation: 'waiting_for_next_uplink'", 'returns explicit confirmation-waiting state from the local API');
expectIncludes('Format LSN50 Interval Response', "confirmation: 'downlink_queued'", 'returns queued state from the local LSN50 interval API');
expectIncludes('Format LSN50 Advanced Response', "confirmation: 'downlink_queued'", 'returns queued state from the local LSN50 advanced APIs');
expectIncludes('Format Kiwi Interval Response', "confirmation: 'downlink_queued'", 'returns queued state from the local Kiwi interval API');
expectIncludes('Format Kiwi Temp/Humidity Response', "confirmation: 'downlink_queued'", 'returns queued state from the local Kiwi ambient enable API');
expectIncludes('Format STREGA Interval Response', "confirmation: 'downlink_queued'", 'returns queued state from the local STREGA interval API');
expectIncludes('Format STREGA Interval Response', 'tamper_disabled:', 'returns tamper status from the local STREGA interval API');
expectIncludes('Format STREGA Advanced Response', "confirmation: 'stored_locally'", 'returns immediate confirmation from the local STREGA model API');
expectIncludes('Format STREGA Advanced Response', "confirmation: 'downlink_queued'", 'returns queued state from the local STREGA downlink APIs');
expectIncludes('Build LSN50 mode downlink', "commandType === 'SET_LSN50_INTERVAL'", 'builds Dragino interval downlinks');
expectIncludes('Build LSN50 mode downlink', "commandType === 'SET_LSN50_INTERRUPT_MODE'", 'builds Dragino interrupt-mode downlinks');
expectIncludes('Build LSN50 mode downlink', "commandType === 'SET_LSN50_5V_WARMUP'", 'builds Dragino 5V warm-up downlinks');
expectIncludes('Build LSN50 mode downlink', "commandType === 'SET_KIWI_INTERVAL'", 'builds Kiwi interval downlinks');
expectIncludes('Build LSN50 mode downlink', "commandType === 'ENABLE_KIWI_TEMP_HUMIDITY'", 'builds Kiwi ambient temperature and humidity enable downlinks');
expectIncludes('Build LSN50 mode downlink', 'rawBytes = [0x01, (intervalSeconds >> 16) & 0xFF, (intervalSeconds >> 8) & 0xFF, intervalSeconds & 0xFF];', 'encodes Dragino TDC interval bytes');
expectIncludes('Build LSN50 mode downlink', 'rawBytes = [0x06, 0x00, 0x00, interruptMode & 0xFF];', 'encodes Dragino interrupt-mode bytes');
expectIncludes('Build LSN50 mode downlink', 'rawBytes = [0x07, (milliseconds >> 8) & 0xFF, milliseconds & 0xFF];', 'encodes Dragino 5V warm-up bytes');
expectIncludes('Build LSN50 mode downlink', "rawBytes = [0xA0, (intervalSeconds >> 24) & 0xFF, (intervalSeconds >> 16) & 0xFF, (intervalSeconds >> 8) & 0xFF, intervalSeconds & 0xFF];", 'encodes Kiwi interval register writes');
expectIncludes('Build LSN50 mode downlink', "0xA2, 0x00, 0x01, 0xA3, 0x00, 0x01", 'encodes Kiwi ambient temperature and humidity enable bytes');
expectIncludes('Build STREGA downlink + emit log ctx', "case 'SET_INTERVAL': {", 'supports STREGA interval downlinks');
expectIncludes('Build STREGA downlink + emit log ctx', 'rawBytes = [tamperDisabled ? 0x01 : 0x00, closedIntervalMinutes & 0xFF, 0x00, openIntervalMinutes & 0xFF];', 'encodes STREGA interval bytes with tamper control on FPort 11');
expectIncludes('Build STREGA downlink + emit log ctx', "case 'TIMED_ACTION': {", 'supports STREGA timed-action downlinks');
expectIncludes('Build STREGA downlink + emit log ctx', "case 'SET_MAGNET_MODE': {", 'supports STREGA magnet-mode downlinks');
expectIncludes('Build STREGA downlink + emit log ctx', "case 'SET_PARTIAL_OPENING': {", 'supports STREGA partial-opening downlinks');
expectIncludes('Build STREGA downlink + emit log ctx', "case 'SET_FLUSHING': {", 'supports STREGA flushing downlinks');
expectIncludes('Build STREGA downlink + emit log ctx', 'deviceEui: devEui', 'includes the actual STREGA valve DevEUI in direct command ACK payloads');
expectIncludes('Build STREGA downlink + emit log ctx', 'gatewayDeviceEui: gatewayDeviceEui', 'includes the gateway transport identity in direct STREGA command ACK payloads');
expectIncludes('Build Status + ACK', 'deviceEui: deviceEui', 'includes the actual STREGA valve DevEUI in cloud status payloads');
expectIncludes('Build Status + ACK', 'gatewayDeviceEui: gatewayDeviceEui', 'includes the gateway transport identity in cloud status payloads');
expectIncludes('Build Status + ACK', "ctx.commandType || 'VALVE_COMMAND'", 'defaults manual STREGA valve ACK payloads to the cloud command type');
expectIncludes('Cancel STREGA Actuation', 'chirpstack.createProvisioningClientFromEnv(env)', 'uses shared ChirpStack helper configuration');
expectIncludes('Cancel STREGA Actuation', 'flushDeviceQueue(deveui)', 'flushes the ChirpStack device queue');
// cloud full-parity Task 1.4: the queue-flush + mark-CANCELLED transaction moved out
// of this HTTP route and into cancel.js's cancelActuation(), shared with the new
// CANCEL_VALVE_ACTUATION cloud command applier (one code path, two entry points - see
// cloud-commands.js's header comment). This node now delegates instead of inlining the
// SQL, so the pin checks the delegation call; cancel.js's own cancel.test.js pins the
// CANCELLED-marking and the named-actuation targeting (#428) directly.
expectIncludes('Cancel STREGA Actuation', 'VC.cancelActuation(', 'delegates actuation cancellation (mark the named actuation CANCELLED, keep other queue items) to cancel.js');
expectIncludes('Cancel STREGA Actuation', 'expectationId: body.expectation_id', 'passes the actuation the caller names to cancel.js');
expectIncludes('Valve Cloud Command Bridge', 'queueClient: queueClient', 'lets a cloud cancel keep the queue items of other commands');
expectExcludes('Cancel STREGA Actuation', "action: 'CLOSE'", 'bare CLOSE downlink emission from cancel path');
expectExcludes('Cancel STREGA Actuation', 'return [closeMsg, responseMsg]', 'actuator fanout from cancel path');
// --- System Stats fan state: shared osi-health-helper (hwmon preferred, raw PWM fallback) ---
expectIncludes('System Stats', "osiLib.require('health-helper')", 'loads the shared fan helper through osiLib');
expectIncludes('System Stats', 'readFanState', 'reads the fan through the shared fan helper');
expectIncludes('System Stats', 'fan_control_mode', 'reports whether the kernel or a manual speed controls the fan');
expectIncludes('System Stats', 'fanAvailable = false', 'fan defaults to unavailable when neither path found');
expectFileIncludes('osi-health-helper', healthHelperSource, "=== 'pwmfan'", 'identifies pwmfan hwmon device by name');
expectFileIncludes('osi-health-helper', healthHelperSource, "'/sys/class/hwmon'", 'tries hwmon path first');
expectFileIncludes('osi-health-helper', healthHelperSource, "'/sys/class/pwm/pwmchip2'", 'falls back to raw PWM sysfs when hwmon absent');
pendingChecks.push((async () => {
  // Fixed fixture values mirror the live command-193 failure; the test has no hardware dependency.
  // #427: a VALVE_COMMAND is dispatched only as a timed open, so the fixture carries
  // OPEN_FOR_DURATION with the duration Reject Indefinite Open normalises into duration_seconds.
  const gatewayEui = '0016C001F151B1D6';
  const valveEui = '70B3D57708000334';
  const fixture = {
    commandId: 193,
    commandType: 'VALVE_COMMAND',
    action: 'OPEN_FOR_DURATION',
    duration_seconds: 600,
    deviceEui: valveEui,
    devEui: valveEui,
    gatewayDeviceEui: gatewayEui,
    eventUuid: '2a90ee59-6473-4b84-a74e-4d79bcfb7a27',
    aggregateType: 'DEVICE',
    aggregateKey: valveEui,
    appliedSyncVersion: 44,
  };
  const expectedContext = {
    commandId: fixture.commandId,
    eventUuid: fixture.eventUuid,
    aggregateType: fixture.aggregateType,
    aggregateKey: fixture.aggregateKey,
    appliedSyncVersion: fixture.appliedSyncVersion,
    commandType: fixture.commandType,
  };

  const closeResult = await executeFunctionNodeById(findNodeByName('Route Command').id, { payload: Object.assign({}, fixture, { action: 'CLOSE' }) });
  const closeAck = Array.isArray(closeResult) && closeResult[2] && typeof closeResult[2].payload === 'string'
    ? JSON.parse(closeResult[2].payload) : null;
  if (!Array.isArray(closeResult) || closeResult[0] || !closeAck || closeAck.result !== 'REJECTED_PERMANENT') {
    fail('VALVE_COMMAND with action CLOSE must produce no actuator payload and a REJECTED_PERMANENT ACK');
  }

  const routeResult = await executeFunctionNodeById('934bf2bc19a8ce22', { payload: fixture });
  const valveMsg = Array.isArray(routeResult) ? routeResult[0] : null;
  const routeData = valveMsg && valveMsg.payload && valveMsg.payload.data;
  if (!routeData) {
    fail('VALVE_COMMAND route did not produce an actuator_command payload');
    return;
  }
  if (routeData.action !== 'OPEN_FOR_DURATION' || routeData.duration_minutes !== 10) {
    fail('VALVE_COMMAND route must send OPEN_FOR_DURATION for the normalised duration');
  }
  for (const [key, value] of Object.entries(expectedContext)) {
    if (routeData[key] !== value) {
      fail(`VALVE_COMMAND route dropped ACK context field ${key}`);
    }
  }

  const stregaResult = await executeFunctionNodeById('cdbaa3891d40d7a1', valveMsg, {
    env: {
      CHIRPSTACK_APP_ACTUATORS: 'actuators-app',
      DEVICE_EUI: gatewayEui,
    },
  });
  const logMsg = Array.isArray(stregaResult) ? stregaResult[1] : null;
  const logCtx = logMsg && logMsg._log_ctx;
  if (!logCtx) {
    // This fixture has no DB/RPC adapter. The encoder now fails closed and suppresses
    // actuator logs when transport is UNKNOWN; accepted logging is covered by the
    // actual writer-wrapper test.
    return;
  }
  for (const [key, value] of Object.entries(expectedContext)) {
    if (logCtx[key] !== value) {
      fail(`STREGA log context dropped ACK context field ${key}`);
    }
  }

  const statusResult = await executeFunctionNodeById('c8628cffe45f64f7', logMsg, {
    env: {
      DEVICE_EUI: gatewayEui,
    },
  });
  const ackMsg = Array.isArray(statusResult) ? statusResult[1] : null;
  const ackPayload = ackMsg && typeof ackMsg.payload === 'string' ? JSON.parse(ackMsg.payload) : null;
  if (!ackPayload) {
    fail('Build Status + ACK did not emit a command_ack payload for VALVE_COMMAND');
    return;
  }
  for (const [key, value] of Object.entries(expectedContext)) {
    if (ackPayload[key] !== value) {
      fail(`VALVE_COMMAND command_ack dropped ACK context field ${key}`);
    }
  }
  if (ackPayload.deviceEui !== valveEui) {
    fail('VALVE_COMMAND command_ack did not preserve the valve deviceEui');
  }
  if (ackPayload.gatewayDeviceEui !== gatewayEui) {
    fail('VALVE_COMMAND command_ack did not preserve the gatewayDeviceEui');
  }
})().catch((error) => {
  fail(`failed to execute VALVE_COMMAND ACK context fixture: ${error.message}`);
}));

// Task 4 (2026-08-24 valve-advanced-controls-consolidation, E2): the STREGA
// downlink builder already computes a percentage for SET_PARTIAL_OPENING /
// SET_FLUSHING but was dropping it before it reached actuator_log. Assert on
// the emitted _log_ctx fields, NOT on any display label text (the label may be
// reworded/translated and is not the contract here).
pendingChecks.push((async () => {
  const gatewayEui = '0016C001F11715E2';
  const partialResult = await executeFunctionNodeById('cdbaa3891d40d7a1', {
    payload: {
      type: 'actuator_command',
      device: { devEui: '70B3D57708000335' },
      data: {
        action: 'SET_PARTIAL_OPENING',
        valve_action: 'OPEN',
        percentage: 40,
        commandType: 'SET_STREGA_PARTIAL_OPENING',
      },
    },
  }, {
    env: { CHIRPSTACK_APP_ACTUATORS: 'actuators-app', DEVICE_EUI: gatewayEui },
  });
  const partialLogMsg = Array.isArray(partialResult) ? partialResult[1] : null;
  const partialCtx = partialLogMsg && partialLogMsg._log_ctx;
  if (partialCtx && partialCtx.percentage !== 40) {
    fail(`SET_PARTIAL_OPENING log context dropped the percentage (got ${JSON.stringify(partialCtx.percentage)})`);
  }

  const flushResult = await executeFunctionNodeById('cdbaa3891d40d7a1', {
    payload: {
      type: 'actuator_command',
      device: { devEui: '70B3D57708000335' },
      data: {
        action: 'SET_FLUSHING',
        return_position: 'OPEN',
        percentage: 40,
        commandType: 'SET_STREGA_FLUSHING',
      },
    },
  }, {
    env: { CHIRPSTACK_APP_ACTUATORS: 'actuators-app', DEVICE_EUI: gatewayEui },
  });
  const flushLogMsg = Array.isArray(flushResult) ? flushResult[1] : null;
  const flushCtx = flushLogMsg && flushLogMsg._log_ctx;
  if (flushCtx) {
    if (flushCtx.percentage !== 40) {
      fail(`SET_FLUSHING log context dropped the percentage (got ${JSON.stringify(flushCtx.percentage)})`);
    }
    if (flushCtx.returnPosition !== 'OPEN') {
      fail(`SET_FLUSHING log context dropped returnPosition (got ${JSON.stringify(flushCtx.returnPosition)})`);
    }
  }

  // A command type that carries no percentage (e.g. a plain timed OPEN) must not
  // have percentage/returnPosition invented for it.
  const openResult = await executeFunctionNodeById('cdbaa3891d40d7a1', {
    payload: {
      type: 'actuator_command',
      device: { devEui: '70B3D57708000335' },
      data: { action: 'OPEN', commandType: 'OPEN' },
    },
  }, {
    env: { CHIRPSTACK_APP_ACTUATORS: 'actuators-app', DEVICE_EUI: gatewayEui },
  });
  const openLogMsg = Array.isArray(openResult) ? openResult[1] : null;
  const openCtx = openLogMsg && openLogMsg._log_ctx;
  if (openCtx && (openCtx.percentage !== null || openCtx.returnPosition !== null)) {
    fail('OPEN log context should not carry a percentage/returnPosition');
  }

  // The INSERT node must actually persist the percentage into the one free-text
  // column actuator_log has (action) — no schema change. Prefix-matchable so any
  // consumer keying off action LIKE 'SET_PARTIAL_OPENING%' still works.
  if (partialCtx) {
    const partialInsertMsg = await executeFunctionNodeById('5c45136f382d501c', { _log_ctx: partialCtx });
    const partialSql = partialInsertMsg && partialInsertMsg.topic;
    if (!partialSql || !/SET_PARTIAL_OPENING 40%/.test(partialSql)) {
      fail(`actuator_log INSERT did not carry the partial-opening percentage into action (got ${JSON.stringify(partialSql)})`);
    }
  }
  if (flushCtx) {
    const flushInsertMsg = await executeFunctionNodeById('5c45136f382d501c', { _log_ctx: flushCtx });
    const flushSql = flushInsertMsg && flushInsertMsg.topic;
    if (!flushSql || !/SET_FLUSHING 40% -> OPEN/.test(flushSql)) {
      fail(`actuator_log INSERT did not carry the flushing percentage\\/return position into action (got ${JSON.stringify(flushSql)})`);
    }
  }
})().catch((error) => {
  fail(`failed to execute STREGA percentage log-context fixture: ${error.message}`);
}));

expectFileIncludes('node-red.init', nodeRedInitScript, '. /usr/libexec/osi-gateway-identity.sh', 'uses the shared gateway identity helper');
expectFileIncludes('node-red.init', nodeRedInitScript, 'gateway_identity_heal', 'heals and persists canonical gateway identity through the shared helper');
expectFileIncludes('node-red.init', nodeRedInitScript, 'gateway identity heal failed; resolving best available identity', 'logs the exact gateway identity heal failure');
expectFileIncludes('node-red.init', nodeRedInitScript, 'gateway_identity_resolve || true', 'resolves the best available identity after a heal failure');
expectFileExcludes('node-red.init', nodeRedInitScript, 'gateway_identity_repair_concentratord_config || true', 'direct best-effort concentratord repair during startup');
expectFileExcludes('node-red.init', nodeRedInitScript, 'gateway_identity_persist || true', 'direct best-effort identity persistence during startup');
expectFileIncludes('node-red.init', nodeRedInitScript, 'normalize_runtime_eui()', 'defines a startup helper to canonicalize gateway identities before exporting them');
expectFileIncludes('node-red.init', nodeRedInitScript, 'device_eui="$(normalize_runtime_eui "$device_eui")"', 'normalizes the runtime gateway identity to uppercase before using it for MQTT credentials');
expectFileIncludes('node-red.init', nodeRedInitScript, 'link_gateway_device_eui="$(normalize_runtime_eui "$link_gateway_device_eui")"', 'normalizes the linked gateway identity to uppercase before exporting it');
expectFileIncludes('node-red.init', nodeRedInitScript, 'DEVICE_EUI="$device_eui"', 'exports the derived gateway EUI into the Node-RED runtime environment');
expectFileIncludes('node-red.init', nodeRedInitScript, 'DEVICE_EUI_CONFIDENCE="$device_eui_confidence"', 'exports gateway identity confidence into the Node-RED runtime environment');
expectFileIncludes('node-red.init', nodeRedInitScript, 'LINK_GATEWAY_DEVICE_EUI="$link_gateway_device_eui"', 'exports the linked gateway identity into the Node-RED runtime environment');
expectFileIncludes('node-red.init', nodeRedInitScript, 'ALLOW_PRIVATE_SERVER_URLS="$allow_private_server_urls"', 'exports the private-target override into the Node-RED runtime environment');
expectFileIncludes('96_osi_server_config', osiServerDefaultsScript, '. /usr/libexec/osi-gateway-identity.sh', 'uses the shared gateway identity helper for first-boot seeding');
expectFileIncludes('96_osi_server_config', osiServerDefaultsScript, 'gateway_identity_resolve', 'resolves the canonical gateway identity during UCI seeding');
expectFileIncludes('96_osi_server_config', osiServerDefaultsScript, 'gateway_identity_persist', 'persists canonical gateway identity during UCI seeding');
expectFileIncludes('96_osi_server_config', osiServerDefaultsScript, 'set osi-server.cloud.device_eui_source=$DEVICE_EUI_SOURCE', 'stores the identity source in UCI');
expectFileIncludes('96_osi_server_config', osiServerDefaultsScript, 'set osi-server.cloud.device_eui_confidence=$DEVICE_EUI_CONFIDENCE', 'stores the identity confidence in UCI');
expectFileIncludes('96_osi_server_config', osiServerDefaultsScript, 'set osi-server.cloud.link_gateway_device_eui=', 'initializes linked gateway identity metadata in UCI');
expectFileIncludes('96_osi_server_config', osiServerDefaultsScript, 'set osi-server.cloud.allow_private_target=0', 'defaults the private-target override to disabled');
expectFileIncludes('chirpstack-bootstrap.js', chirpstackBootstrapScript, '/usr/libexec/osi-gateway-identity.sh', 'uses the shared gateway identity helper during one-shot bootstrap detection');
expectFileIncludes('chirpstack-bootstrap.js', chirpstackBootstrapScript, "readGatewayIdentityViaHelper", 'reads gateway identity via the shared helper during one-shot bootstrap detection');
expectFileExcludes('chirpstack-bootstrap.js', chirpstackBootstrapScript, 'envVars.DEVICE_EUI = gatewayEui', 'persisting a stale gateway identity into .chirpstack.env when Node-RED already injects the canonical runtime value');
expectFileIncludes('chirpstack-bootstrap.js', chirpstackBootstrapScript, 'const protectedKeys = new Set([', 'protects runtime gateway identity keys from env-file overrides');
expectFileIncludes('chirpstack-bootstrap.js', chirpstackBootstrapScript, "'DEVICE_EUI'", 'protects DEVICE_EUI from env-file overrides');
expectFileIncludes('chirpstack-bootstrap.js', chirpstackBootstrapScript, "'DEVICE_EUI_SOURCE'", 'protects DEVICE_EUI_SOURCE from env-file overrides');
expectFileIncludes('chirpstack-bootstrap.js', chirpstackBootstrapScript, "'DEVICE_EUI_CONFIDENCE'", 'protects DEVICE_EUI_CONFIDENCE from env-file overrides');
expectFileIncludes('chirpstack-bootstrap.js', chirpstackBootstrapScript, "'DEVICE_EUI_LAST_VERIFIED_AT'", 'protects DEVICE_EUI_LAST_VERIFIED_AT from env-file overrides');
expectFileIncludes('chirpstack-bootstrap.js', chirpstackBootstrapScript, "'LINK_GATEWAY_DEVICE_EUI'", 'protects LINK_GATEWAY_DEVICE_EUI from env-file overrides');
expectFileIncludes('chirpstack-bootstrap.js', chirpstackBootstrapScript, "if (protectedKeys.has(key) && String(process.env[key] || '').trim()) return;", 'keeps init-provided identity env values when the env file is stale');
expectFileIncludes('chirpstack-bootstrap.js', chirpstackBootstrapScript, 'LSN50_CODEC_PATH', 'allows overriding the LSN50 decoder path during bootstrap');
expectFileIncludes('chirpstack-bootstrap.js', chirpstackBootstrapScript, 'STREGA_CODEC_PATH', 'allows overriding the STREGA decoder path during bootstrap');
expectFileIncludes('chirpstack-bootstrap.js', chirpstackBootstrapScript, 'CFG.stregaCodecPath', 'tracks the shipped STREGA decoder path in bootstrap config');
expectFileIncludes('chirpstack-bootstrap.js', chirpstackBootstrapScript, "readCodecScript(CFG.stregaCodecPath, 'STREGA')", 'loads the shipped STREGA decoder during bootstrap');
expectFileIncludes('chirpstack-bootstrap.js', chirpstackBootstrapScript, "getOrCreateProfileWithCodec(client, tenantId, CFG.profileStregaName", 'creates or repairs the OSI STREGA profile with a payload codec');
expectFileIncludes('chirpstack-bootstrap.js', chirpstackBootstrapScript, "CFG.lsn50CodecPath", 'tracks the shipped LSN50 decoder path in bootstrap config');
expectFileIncludes('chirpstack-bootstrap.js', chirpstackBootstrapScript, "readCodecScript(CFG.lsn50CodecPath, 'LSN50')", 'loads the shipped LSN50 decoder during bootstrap');
expectFileIncludes('chirpstack-bootstrap.js', chirpstackBootstrapScript, "getOrCreateProfileWithCodec(client, tenantId, CFG.profileLsn50Name", 'creates or repairs the OSI LSN50 profile with a payload codec');
expectFileIncludes('chirpstack-bootstrap.js', chirpstackBootstrapScript, 'STREGA_GEN2_CODEC_PATH', 'allows overriding the STREGA Gen2 decoder path during bootstrap');
expectFileIncludes('chirpstack-bootstrap.js', chirpstackBootstrapScript, 'CFG.stregaGen2CodecPath', 'tracks the shipped STREGA Gen2 decoder path in bootstrap config');
expectFileIncludes('chirpstack-bootstrap.js', chirpstackBootstrapScript, "readCodecScript(CFG.stregaGen2CodecPath, 'STREGA Gen2')", 'loads the shipped STREGA Gen2 decoder during bootstrap');
expectFileIncludes('chirpstack-bootstrap.js', chirpstackBootstrapScript, "getOrCreateProfileWithCodec(client, tenantId, CFG.profileStregaGen2Name", 'creates or repairs the OSI STREGA Gen2 profile with a payload codec');
expectFileIncludes('chirpstack-bootstrap.js', chirpstackBootstrapScript, 'CHIRPSTACK_PROFILE_STREGA_GEN2', 'writes the STREGA Gen2 ChirpStack profile ID for Node-RED');
expectFileIncludes('deploy.sh', deployScript, 'strega_gen2_decoder.js', 'ships the STREGA Gen2 decoder to the gateway');
expectFileIncludes('deploy.sh', deployScript, 'CHIRPSTACK_PROFILE_STREGA_GEN2=', 'guards the one-shot Gen2 provisioning step on the profile key being absent');
expectFileIncludes('deploy.sh', deployScript, 'CHIRPSTACK_API_KEY="$cs_api_key"', 'reuses the existing ChirpStack API key when provisioning the Gen2 profile');
expectFileIncludes('chirpstack-bootstrap.js', chirpstackBootstrapScript, 'CS_PROFILE_LORAIN_NAME', 'allows overriding the LoRain profile name during bootstrap');
expectFileIncludes('chirpstack-bootstrap.js', chirpstackBootstrapScript, 'LORAIN_CODEC_PATH', 'allows overriding the LoRain decoder path during bootstrap');
expectFileIncludes('chirpstack-bootstrap.js', chirpstackBootstrapScript, 'CFG.lorainCodecPath', 'tracks the shipped LoRain decoder path in bootstrap config');
expectFileIncludes('chirpstack-bootstrap.js', chirpstackBootstrapScript, "readCodecScript(CFG.lorainCodecPath, 'LoRain')", 'loads the shipped LoRain decoder during bootstrap');
expectFileIncludes('chirpstack-bootstrap.js', chirpstackBootstrapScript, "getOrCreateProfileWithCodec(client, tenantId, CFG.profileLorainName", 'creates or repairs the OSI LoRain profile with a payload codec');
expectFileIncludes('chirpstack-bootstrap.js', chirpstackBootstrapScript, 'CHIRPSTACK_PROFILE_LORAIN', 'writes the LoRain ChirpStack profile ID for Node-RED');
expectFileIncludes('chirpstack-bootstrap.js', chirpstackBootstrapScript, 'chirpstack_profile_lorain', 'persists the LoRain profile ID to UCI');
expectFileIncludes('deploy.sh', deployScript, 'run_communication_preflight()', 'runs communication validation before deploy artifacts are copied');
expectFileIncludes('deploy.sh', deployScript, 'scripts/verify-communication-contract.js', 'uses the focused communication contract verifier during deploy preflight');
expectFileIncludes('deploy.sh', deployScript, 'scripts/diagnose-pi-communication.sh', 'fetches the required communication diagnostic during deploy preflight');
expectFileIncludes('deploy.sh', deployScript, 'Communication preflight', 'prints a clear deploy preflight section');
expectFileIncludes('deploy.sh', deployScript, '"feeds/chirpstack-openwrt-feed/apps/node-red/files/node-red.init"', 'deploys the Node-RED init script to live devices');
expectFileIncludes('deploy.sh', deployScript, '"conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/libexec/osi-gateway-identity.sh"', 'deploys the shared gateway identity helper to live devices');
expectFileIncludes('deploy.sh', deployScript, '"conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-dendro-helper/package.json"', 'deploys the osi-dendro-helper package manifest to live devices');
expectFileIncludes('deploy.sh', deployScript, '"conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-dendro-helper/index.js"', 'deploys the osi-dendro-helper runtime helper to live devices');
expectFileIncludes('deploy.sh', deployScript, '"conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-history-helper/package.json"', 'deploys the osi-history-helper package manifest to live devices');
expectFileIncludes('deploy.sh', deployScript, '"conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-history-helper/index.js"', 'deploys the osi-history-helper runtime helper to live devices');
expectFileIncludes('deploy.sh', deployScript, '"conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-matric-potential/package.json"', 'deploys the osi-matric-potential package manifest to live devices');
expectFileIncludes('deploy.sh', deployScript, '"conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-matric-potential/index.js"', 'deploys the osi-matric-potential runtime helper to live devices');
expectFileIncludes('deploy.sh', deployScript, '"conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/codecs/strega_gen1_decoder.js"', 'deploys the shipped STREGA ChirpStack decoder to live devices');
expectFileIncludes('deploy.sh', deployScript, '"conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/codecs/dragino_lsn50_decoder.js"', 'deploys the shipped LSN50 ChirpStack decoder to live devices');
expectFileIncludes('deploy.sh', deployScript, '"conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/codecs/aquascope_lorain_decoder.js"', 'deploys the shipped LoRain ChirpStack decoder to live devices');
expectFileIncludes('deploy.sh', deployScript, '"conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/codecs/tektelic_agriculture_decoder.js"', 'deploys the shipped Tektelic KIWI/CLOVER decoder to live devices');
expectFileIncludes('deploy.sh', deployScript, 'node /srv/node-red/chirpstack-bootstrap.js --repair-soil-profiles', 'repairs the Kiwi and Clover profiles on provisioned gateways');
expectFileIncludes('chirpstack-bootstrap.js', chirpstackBootstrapScript, 'TEKTELIC_CODEC_PATH', 'allows overriding the Tektelic decoder path during bootstrap');
expectFileIncludes('chirpstack-bootstrap.js', chirpstackBootstrapScript, 'getOrCreateKiwiProfile(client, tenantId, tektelicCodecScript)', 'creates the Kiwi profile with the Tektelic codec');
expectFileIncludes('chirpstack-bootstrap.js', chirpstackBootstrapScript, 'CHIRPSTACK_PROFILE_CLOVER: cloverProfileId', 'writes the Clover profile id, not the field-tester alias');
expectFileIncludes('deploy.sh', deployScript, 'STAGED_GUI="$TMP_DIR/gui"', 'extracts the React bundle into a staged GUI payload before activation');
expectFileIncludes('deploy.sh', deployScript, 'swap_call stagePayload "$DEPLOY_STAMP" "$STAGED_FLOWS" "$STAGED_GUI"', 'stages flows and GUI as one payload pair');
expectFileIncludes('deploy.sh', deployScript, 'swap_call captureExisting "$PREV_STAMP" "/srv/node-red/flows.json" "$GUI_ROOT"', 'captures an existing flows and GUI pair before first activation');
expectFileIncludes('deploy.sh', deployScript, '"/etc/init.d/node-red" 755 || exit 1', 'keeps the deployed Node-RED init script executable');
expectFileIncludes('deploy.sh', deployScript, 'run_schema_migration()', 'defines the deploy-time schema migration runner');
expectFileIncludes('deploy.sh', deployScript, 'opkg install sqlite3-cli', 'provisions sqlite3-cli before running migrations');
expectFileIncludes('deploy.sh', deployScript, 'wait_for_node_red_stop "$NODE_RED_STOP_TIMEOUT"', 'verifies the named Node-RED service has stopped before migrating');
expectFileExcludes('deploy.sh', deployScript, 'ALTER TABLE devices ADD COLUMN dendro_ratio_at_retracted REAL', 'inline dendrometer retracted-ratio deploy repair');
expectFileExcludes('deploy.sh', deployScript, 'ALTER TABLE devices ADD COLUMN dendro_ratio_at_extended REAL', 'inline dendrometer extended-ratio deploy repair');
expectFileExcludes('deploy.sh', deployScript, 'UPDATE devices SET dendro_ratio_at_retracted = CASE', 'inline dendrometer retracted-ratio deploy backfill');
expectFileExcludes('deploy.sh', deployScript, 'UPDATE devices SET dendro_ratio_at_extended = CASE', 'inline dendrometer extended-ratio deploy backfill');
expectFileIncludes('deploy.sh', deployScript, '/etc/init.d/osi-gateway-gps stop || true', 'stops the retired gateway GPS sidecar during deploy');
expectFileIncludes('deploy.sh', deployScript, '/etc/init.d/osi-gateway-gps disable || true', 'disables the retired gateway GPS sidecar during deploy');
expectFileIncludes('deploy.sh', deployScript, 'rm -f /etc/init.d/osi-gateway-gps /usr/bin/osi-gateway-gps.js', 'removes the retired gateway GPS sidecar files during deploy');
for (const seedDatabasePath of seedDatabasePaths) {
  const relativeSeedPath = path.relative(path.resolve(__dirname, '..'), seedDatabasePath);
  const columns = new Set(readTableColumns(seedDatabasePath, 'devices'));
  expectCondition(
    columns.has('dendro_ratio_at_retracted'),
    `${relativeSeedPath} includes dendro_ratio_at_retracted in the bundled devices schema`,
    `${relativeSeedPath} is missing dendro_ratio_at_retracted in the bundled devices schema`
  );
  expectCondition(
    columns.has('dendro_ratio_at_extended'),
    `${relativeSeedPath} includes dendro_ratio_at_extended in the bundled devices schema`,
    `${relativeSeedPath} is missing dendro_ratio_at_extended in the bundled devices schema`
  );
  expectCondition(
    columns.has('dendro_force_legacy'),
    `${relativeSeedPath} includes dendro_force_legacy in the bundled devices schema`,
    `${relativeSeedPath} is missing dendro_force_legacy in the bundled devices schema`
  );
  expectCondition(
    columns.has('dendro_baseline_pending'),
    `${relativeSeedPath} includes dendro_baseline_pending in the bundled devices schema`,
    `${relativeSeedPath} is missing dendro_baseline_pending in the bundled devices schema`
  );
  expectCondition(
    columns.has('device_mode'),
    `${relativeSeedPath} includes device_mode in the bundled devices schema`,
    `${relativeSeedPath} is missing device_mode in the bundled devices schema`
  );
  const deviceDataColumns = new Set(readTableColumns(seedDatabasePath, 'device_data'));
  expectCondition(
    deviceDataColumns.has('adc_ch1v'),
    `${relativeSeedPath} includes adc_ch1v in the bundled device_data schema`,
    `${relativeSeedPath} is missing adc_ch1v in the bundled device_data schema`
  );
  expectCondition(
    deviceDataColumns.has('dendro_ratio'),
    `${relativeSeedPath} includes dendro_ratio in the bundled device_data schema`,
    `${relativeSeedPath} is missing dendro_ratio in the bundled device_data schema`
  );
  expectCondition(
    deviceDataColumns.has('dendro_mode_used'),
    `${relativeSeedPath} includes dendro_mode_used in the bundled device_data schema`,
    `${relativeSeedPath} is missing dendro_mode_used in the bundled device_data schema`
  );
  expectCondition(
    deviceDataColumns.has('dendro_stem_change_um'),
    `${relativeSeedPath} includes dendro_stem_change_um in the bundled device_data schema`,
    `${relativeSeedPath} is missing dendro_stem_change_um in the bundled device_data schema`
  );
  expectCondition(
    deviceDataColumns.has('dendro_position_raw_mm'),
    `${relativeSeedPath} includes dendro_position_raw_mm in the bundled device_data schema`,
    `${relativeSeedPath} is missing dendro_position_raw_mm in the bundled device_data schema`
  );
  expectCondition(
    deviceDataColumns.has('dendro_saturated'),
    `${relativeSeedPath} includes dendro_saturated in the bundled device_data schema`,
    `${relativeSeedPath} is missing dendro_saturated in the bundled device_data schema`
  );
  expectCondition(
    deviceDataColumns.has('dendro_saturation_side'),
    `${relativeSeedPath} includes dendro_saturation_side in the bundled device_data schema`,
    `${relativeSeedPath} is missing dendro_saturation_side in the bundled device_data schema`
  );
  const appliedCommandColumns = new Set(readTableColumns(seedDatabasePath, 'applied_commands'));
  expectCondition(
    appliedCommandColumns.has('command_id') && appliedCommandColumns.has('effect_key') && appliedCommandColumns.has('result'),
    `${relativeSeedPath} includes the bundled applied_commands replay ledger schema`,
    `${relativeSeedPath} is missing the bundled applied_commands replay ledger schema`
  );
  const commandAckColumns = new Set(readTableColumns(seedDatabasePath, 'command_ack_outbox'));
  expectCondition(
    commandAckColumns.has('command_id') && commandAckColumns.has('payload_json') && commandAckColumns.has('delivered_at'),
    `${relativeSeedPath} includes the bundled command_ack_outbox schema`,
    `${relativeSeedPath} is missing the bundled command_ack_outbox schema`
  );
}
for (const seedDatabasePath of batPctDatabasePaths) {
  const relativeSeedPath = path.relative(path.resolve(__dirname, '..'), seedDatabasePath);
  const deviceDataColumns = new Set(readTableColumns(seedDatabasePath, 'device_data'));
  expectCondition(
    deviceDataColumns.has('bat_pct'),
    `${relativeSeedPath} includes bat_pct in the bundled device_data schema`,
    `${relativeSeedPath} is missing bat_pct in the bundled device_data schema`
  );
}
for (const seedDatabasePath of seedDendroHistoryDatabasePaths) {
  const relativeSeedPath = path.relative(path.resolve(__dirname, '..'), seedDatabasePath);
  const dendroReadingColumns = new Set(readTableColumns(seedDatabasePath, 'dendrometer_readings'));
  expectCondition(
    dendroReadingColumns.has('adc_ch0v'),
    `${relativeSeedPath} includes adc_ch0v in the bundled dendrometer_readings schema`,
    `${relativeSeedPath} is missing adc_ch0v in the bundled dendrometer_readings schema`
  );
  expectCondition(
    dendroReadingColumns.has('adc_ch1v'),
    `${relativeSeedPath} includes adc_ch1v in the bundled dendrometer_readings schema`,
    `${relativeSeedPath} is missing adc_ch1v in the bundled dendrometer_readings schema`
  );
  expectCondition(
    dendroReadingColumns.has('dendro_ratio'),
    `${relativeSeedPath} includes dendro_ratio in the bundled dendrometer_readings schema`,
    `${relativeSeedPath} is missing dendro_ratio in the bundled dendrometer_readings schema`
  );
  expectCondition(
    dendroReadingColumns.has('dendro_mode_used'),
    `${relativeSeedPath} includes dendro_mode_used in the bundled dendrometer_readings schema`,
    `${relativeSeedPath} is missing dendro_mode_used in the bundled dendrometer_readings schema`
  );
}
for (const seedDatabasePath of seedDatabasePaths) {
  const relativeSeedPath = path.relative(path.resolve(__dirname, '..'), seedDatabasePath);
  const chameleonColumns = new Set(readTableColumns(seedDatabasePath, 'chameleon_readings'));
  const deviceColumns = new Set(readTableColumns(seedDatabasePath, 'devices'));
  const deviceDataColumns = new Set(readTableColumns(seedDatabasePath, 'device_data'));
  const chameleonIndexes = new Set(readTableIndexes(seedDatabasePath, 'chameleon_readings'));
  expectCondition(
    deviceColumns.has('chameleon_enabled'),
    `${relativeSeedPath} includes chameleon_enabled in the bundled devices schema`,
    `${relativeSeedPath} is missing chameleon_enabled in the bundled devices schema`
  );
  expectCondition(
    deviceColumns.has('chameleon_swt1_depth_cm'),
    `${relativeSeedPath} includes chameleon_swt1_depth_cm in the bundled devices schema`,
    `${relativeSeedPath} is missing chameleon_swt1_depth_cm in the bundled devices schema`
  );
  expectCondition(
    deviceDataColumns.has('swt_1'),
    `${relativeSeedPath} includes swt_1 in the bundled device_data schema`,
    `${relativeSeedPath} is missing swt_1 in the bundled device_data schema`
  );
  expectCondition(
    chameleonColumns.has('data_invalid'),
    `${relativeSeedPath} includes data_invalid in the bundled chameleon_readings schema`,
    `${relativeSeedPath} is missing data_invalid in the bundled chameleon_readings schema`
  );
  expectCondition(
    chameleonColumns.has('payload_b64'),
    `${relativeSeedPath} includes payload_b64 in the bundled chameleon_readings schema`,
    `${relativeSeedPath} is missing payload_b64 in the bundled chameleon_readings schema`
  );
  expectCondition(
    chameleonColumns.has('r1_ohm_comp'),
    `${relativeSeedPath} includes r1_ohm_comp in the bundled chameleon_readings schema`,
    `${relativeSeedPath} is missing r1_ohm_comp in the bundled chameleon_readings schema`
  );
  expectCondition(
    chameleonColumns.has('f_cnt'),
    `${relativeSeedPath} includes f_cnt in the bundled chameleon_readings schema`,
    `${relativeSeedPath} is missing f_cnt in the bundled chameleon_readings schema`
  );
  expectCondition(
    chameleonIndexes.has('idx_chameleon_readings_deveui_time'),
    `${relativeSeedPath} includes idx_chameleon_readings_deveui_time`,
    `${relativeSeedPath} is missing idx_chameleon_readings_deveui_time`
  );
  expectCondition(
    chameleonIndexes.has('idx_chameleon_readings_array_id'),
    `${relativeSeedPath} includes idx_chameleon_readings_array_id`,
    `${relativeSeedPath} is missing idx_chameleon_readings_array_id`
  );
}
// WS2/WS3 v2 protocol: verify applied_commands (retry columns) and command_ack_outbox schema in full seed DBs.
// sync_outbox is created at runtime by flows.json init SQL; its columns are verified via the init-SQL text checks above.
const v2SeedDatabasePaths = [
  path.resolve(__dirname, '..', 'conf', 'full_raspberrypi_bcm27xx_bcm2712', 'files', 'usr', 'share', 'db', 'farming.db'),
  path.resolve(__dirname, '..', 'database', 'farming.db'),
];
for (const seedDatabasePath of v2SeedDatabasePaths) {
  const relativeSeedPath = path.relative(path.resolve(__dirname, '..'), seedDatabasePath);
  const appliedCommandsColumns = new Set(readTableColumns(seedDatabasePath, 'applied_commands'));
  expectCondition(
    appliedCommandsColumns.has('attempt_count'),
    `${relativeSeedPath} includes applied_commands.attempt_count for WS3 retry`,
    `${relativeSeedPath} is missing applied_commands.attempt_count`
  );
  expectCondition(
    appliedCommandsColumns.has('last_error'),
    `${relativeSeedPath} includes applied_commands.last_error for WS3 retry`,
    `${relativeSeedPath} is missing applied_commands.last_error`
  );
  expectCondition(
    appliedCommandsColumns.has('last_ack_attempt_at'),
    `${relativeSeedPath} includes applied_commands.last_ack_attempt_at for WS3 ACK outbox`,
    `${relativeSeedPath} is missing applied_commands.last_ack_attempt_at`
  );
  expectCondition(
    appliedCommandsColumns.has('expires_at'),
    `${relativeSeedPath} includes applied_commands.expires_at for WS3 expiry`,
    `${relativeSeedPath} is missing applied_commands.expires_at`
  );
  for (const column of ['binding_hash', 'intent_hash', 'resource_type', 'resource_id',
    'gateway_device_eui', 'actor_user_uuid', 'base_sync_version', 'operation']) {
    expectCondition(
      appliedCommandsColumns.has(column),
      `${relativeSeedPath} includes applied_commands.${column} for trusted configuration binding`,
      `${relativeSeedPath} is missing applied_commands.${column} for trusted configuration binding`
    );
  }
  const ackOutboxColumns = new Set(readTableColumns(seedDatabasePath, 'command_ack_outbox'));
  expectCondition(
    ackOutboxColumns.has('command_id'),
    `${relativeSeedPath} includes command_ack_outbox table for WS3 ACK flush`,
    `${relativeSeedPath} is missing command_ack_outbox table`
  );
  expectCondition(
    ackOutboxColumns.has('delivered_at'),
    `${relativeSeedPath} includes command_ack_outbox.delivered_at for selective delivery tracking`,
    `${relativeSeedPath} is missing command_ack_outbox.delivered_at`
  );
}

// --- seed DB: irrigation_schedules + sync_outbox WS2 columns ---
for (const seedDatabasePath of v2SeedDatabasePaths) {
  const relativeSeedPath = path.relative(path.resolve(__dirname, '..'), seedDatabasePath);
  const scheduleCols = new Set(readTableColumns(seedDatabasePath, 'irrigation_schedules'));
  expectCondition(
    scheduleCols.has('irrigation_zone_id') && scheduleCols.has('threshold_kpa'),
    `${relativeSeedPath} includes irrigation_schedules table`,
    `${relativeSeedPath} is missing irrigation_schedules table`
  );
  const syncOutboxCols = new Set(readTableColumns(seedDatabasePath, 'sync_outbox'));
  for (const col of ['rejected_at', 'rejection_reason', 'last_retryable_failure_at']) {
    expectCondition(
      syncOutboxCols.has(col),
      `${relativeSeedPath} includes sync_outbox.${col} (WS2)`,
      `${relativeSeedPath} is missing sync_outbox.${col}`
    );
  }
}

// --- firmware version 0.9.0 ---
const EXPECTED_VERSION = '0.9.0';
// The Build Heartbeat fallback in flows.json is bumped by the serialized
// pre-tag flows edit after the open flows PRs land (docs/versioning-workflow.md,
// Step 1); that edit sets this to EXPECTED_VERSION and removes this constant.
const EXPECTED_FLOWS_FALLBACK_VERSION = '0.8.3';
const osiServerDefaultsContent = fs.existsSync(osiServerDefaultsPath) ? fs.readFileSync(osiServerDefaultsPath, 'utf8') : '';
expectFileIncludes('96_osi_server_config', osiServerDefaultsContent, `firmware_version=${EXPECTED_VERSION}`, `96_osi_server_config seeds firmware_version ${EXPECTED_VERSION}`);
expectFileIncludes('node-red.init', nodeRedInitScript, `echo "${EXPECTED_VERSION}"`, `node-red.init fallback version is ${EXPECTED_VERSION}`);
const flowsRaw = fs.readFileSync(flowPath, 'utf8');
expectCondition(
  flowsRaw.includes(`|| '${EXPECTED_FLOWS_FALLBACK_VERSION}'`),
  `flows.json heartbeat fallback version is ${EXPECTED_FLOWS_FALLBACK_VERSION}`,
  `flows.json heartbeat fallback version is not ${EXPECTED_FLOWS_FALLBACK_VERSION}`
);

// --- 97_osi_db_seed ---
let osiDbSeedScript = '';
if (fs.existsSync(osiDbSeedPath)) {
  osiDbSeedScript = fs.readFileSync(osiDbSeedPath, 'utf8');
  console.log('OK 97_osi_db_seed uci-defaults script present');
} else {
  fail(`missing 97_osi_db_seed at ${osiDbSeedPath}`);
}
expectFileIncludes('97_osi_db_seed', osiDbSeedScript, '/usr/share/db/farming.db', '97_osi_db_seed seeds from /usr/share/db/farming.db');
expectFileIncludes('97_osi_db_seed', osiDbSeedScript, '/data/db/farming.db', '97_osi_db_seed seeds to /data/db/farming.db');
expectFileIncludes('97_osi_db_seed', osiDbSeedScript, '[ -f "$DATA_DB" ]', '97_osi_db_seed skips seed when target DB exists');
expectFileExcludes('97_osi_db_seed', osiDbSeedScript, 'cp --force', '97_osi_db_seed must not force-overwrite existing DB');

// --- 98_osi_node_red_seed ---
let osiNodeRedSeedScript = '';
if (fs.existsSync(osiNodeRedSeedPath)) {
  osiNodeRedSeedScript = fs.readFileSync(osiNodeRedSeedPath, 'utf8');
  console.log('OK 98_osi_node_red_seed uci-defaults script present');
} else {
  fail(`missing 98_osi_node_red_seed at ${osiNodeRedSeedPath}`);
}
expectFileIncludes('98_osi_node_red_seed', osiNodeRedSeedScript, "'package.json', 'package-lock.json'", 'seeds both Node-RED package manifests before runtime startup');
expectFileIncludes('98_osi_node_red_seed', osiNodeRedSeedScript, 'fs.linkSync(temporary, target)', 'publishes complete Node-RED files only when the destination is absent');
expectFileIncludes('98_osi_node_red_seed', osiNodeRedSeedScript, 'cp -a "$SRC/$module" "$DST/$module"', 'seeds local helper package directories for file dependencies');
expectFileIncludes('98_osi_node_red_seed', osiNodeRedSeedScript, 'cp -a "$SRC/$module" "$DST/node_modules/$module"', 'seeds local helper packages into runtime node_modules');
expectFileIncludes('98_osi_node_red_seed', osiNodeRedSeedScript, 'rm -rf "$DST/$module" "$DST/node_modules/$module"', 'replaces stale helper copies in both package locations');
expectFileIncludes('98_osi_node_red_seed', osiNodeRedSeedScript, 'osi-history-helper', 'seeds the history helper package directory');
expectFileIncludes('98_osi_node_red_seed', osiNodeRedSeedScript, 'osi-matric-potential', 'seeds the matric-potential helper package directory');

// --- install-osi-os.sh ---
if (fs.existsSync(installOsiOsPath)) {
  console.log('OK install-osi-os.sh present');
} else {
  fail(`missing install-osi-os.sh at ${installOsiOsPath}`);
}

// --- database/seed-blank.sql ---
if (fs.existsSync(seedSqlPath)) {
  console.log('OK database/seed-blank.sql present');
  const seedSql = fs.readFileSync(seedSqlPath, 'utf8');
  expectFileIncludes('seed-blank.sql', seedSql, 'irrigation_schedules', 'seed-blank.sql defines irrigation_schedules table');
  expectFileIncludes('seed-blank.sql', seedSql, 'rejected_at', 'seed-blank.sql includes sync_outbox.rejected_at (WS2)');
  expectFileIncludes('seed-blank.sql', seedSql, 'applied_commands', 'seed-blank.sql includes applied_commands table (WS3)');
  expectFileIncludes('seed-blank.sql', seedSql, 'chameleon_readings', 'seed-blank.sql includes chameleon_readings table');
  expectFileIncludes('seed-blank.sql', seedSql, 'valve_actuation_expectations', 'seed-blank.sql includes valve_actuation_expectations table (WS1)');
} else {
  fail(`missing database/seed-blank.sql at ${seedSqlPath}`);
}

expectFileIncludes('osi-gateway-identity.sh', gatewayIdentityHelperScript, 'gateway_identity_resolve()', 'defines the shared canonical gateway resolver');
expectFileIncludes('osi-gateway-identity.sh', gatewayIdentityHelperScript, 'gateway_identity_active_chipset()', 'derives the active concentratord chipset before probing static gateway identifiers');
expectFileIncludes('osi-gateway-identity.sh', gatewayIdentityHelperScript, 'uci -q get chirpstack-concentratord.@global[0].chipset', 'reads the active concentratord chipset from UCI');
expectFileIncludes('osi-gateway-identity.sh', gatewayIdentityHelperScript, 'gateway_identity_try_active_concentratord_uci', 'limits static UCI gateway-id probing to the active chipset');
expectFileIncludes('osi-gateway-identity.sh', gatewayIdentityHelperScript, 'gateway_identity_try_active_concentratord_toml', 'limits TOML gateway-id probing to the active chipset');
expectFileIncludes('osi-gateway-identity.sh', gatewayIdentityHelperScript, 'gateway_identity_repair_concentratord_config()', 'defines startup self-healing for active concentratord gateway-id state');
expectFileIncludes(
  'osi-gateway-identity.sh',
  gatewayIdentityHelperScript,
  'gateway_identity_heal() {\n    gateway_identity_resolve || return 1\n    gateway_identity_repair_concentratord_config || return 1\n    gateway_identity_resolve || return 1\n    gateway_identity_persist || return 1\n}',
  'defines the exact resolve-repair-resolve-persist heal order'
);
expectFileIncludes(
  'osi-gateway-identity.sh',
  gatewayIdentityHelperScript,
  '        heal)\n            gateway_identity_heal || exit 1\n            gateway_identity_emit_shell\n            ;;',
  'dispatches the heal command and emits the resolved shell fields'
);
expectFileExists(gatewayIdentityHelperTestPath, 'gateway identity helper focused test');
expectFileIncludes('osi-gateway-identity.sh', gatewayIdentityHelperScript, 'GATEWAY_IDENTITY_DEVICE_EUI_CONFIDENCE="authoritative"', 'marks live ChirpStack-derived gateway identities as authoritative');
expectFileIncludes('osi-gateway-identity.sh', gatewayIdentityHelperScript, 'GATEWAY_IDENTITY_DEVICE_EUI_CONFIDENCE="persisted"', 'marks previously verified gateway identities as persisted');
expectFileIncludes('osi-gateway-identity.sh', gatewayIdentityHelperScript, 'GATEWAY_IDENTITY_DEVICE_EUI_CONFIDENCE="provisional"', 'marks MAC-derived gateway identities as provisional');
expectFileIncludes('osi-gateway-identity.sh', gatewayIdentityHelperScript, "tr 'abcdef' 'ABCDEF'", 'uses an explicit hex-only uppercase conversion that works on BusyBox');
expectFileIncludes('osi-gateway-identity.sh', gatewayIdentityHelperScript, '/bin/sh -c', 'runs gateway detection in a non-login shell so banner output cannot poison detection');
expectFileIncludes('osi-gateway-identity.sh', gatewayIdentityHelperScript, 'sh /usr/bin/gateway-id.sh', 'prefers runtime concentratord gateway identity when available');
expectFileIncludes('osi-gateway-identity.sh', gatewayIdentityHelperScript, 'gateway_identity_matches_local_mac_fallback', 'downgrades MAC-derived concentratord IDs away from authoritative confidence');
expectFileIncludes('osi-gateway-identity.sh', gatewayIdentityHelperScript, 'for iface in eth0 br-lan wlan0; do', 'falls back across known interfaces for provisional MAC-derived identity');
expectFileExcludes('osi-gateway-identity.sh', gatewayIdentityHelperScript, 'gateway_identity_try_command "concentratord-uci-sx1302"', 'hard-coded sx1302 fallback outside active-chipset-aware resolution');
expectFileExcludes('osi-gateway-identity.sh', gatewayIdentityHelperScript, 'gateway_identity_try_command "concentratord-uci-sx1301"', 'hard-coded sx1301 fallback outside active-chipset-aware resolution');
expectFileExcludes('osi-gateway-identity.sh', gatewayIdentityHelperScript, 'gateway_identity_try_command "concentratord-toml"', 'blank-chipset TOML fallback outside active-chipset-aware resolution');
expectFileIncludes('99_set_sx1301_gateway_id', sx1301GatewayDefaultScript, '/usr/libexec/osi-gateway-identity.sh', 'uses the shared gateway identity helper for first-boot concentratord seeding');
expectFileIncludes('99_set_sx1301_gateway_id', sx1301GatewayDefaultScript, 'gateway_identity_active_lora_section', 'seeds only the active LoRa concentratord section');
expectFileIncludes('99_set_sx1301_gateway_id', sx1301GatewayDefaultScript, 'resolve_fallback_gateway_id()', 'keeps a single MAC-derived fallback path for first-boot concentratord seeding');
expectFileExcludes('99_set_sx1301_gateway_id', sx1301GatewayDefaultScript, "SECTION='chirpstack-concentratord.@sx1302[0]'", 'hard-coded sx1302 seeding outside active-chipset-aware logic');
expectFileExcludes('99_set_sx1301_gateway_id', sx1301GatewayDefaultScript, "SECTION='chirpstack-concentratord.@sx1301[0]'", 'hard-coded sx1301 seeding outside active-chipset-aware logic');

// --- rootfs grow helper ---
expectFileExists(rootfsGrowDefault2712Path, 'bcm2712 ships rootfs grow uci-default');
expectFileExists(rootfsGrowDefault2709Path, 'bcm2709 ships rootfs grow uci-default');
expectFileExists(rootfsResizeInit2712Path, 'bcm2712 ships rootfs resize init');
expectFileExists(rootfsResizeInit2709Path, 'bcm2709 ships rootfs resize init');
if (fs.existsSync(rootfsGrowDefault2712Path) && fs.existsSync(rootfsResizeInit2712Path)) {
  const rootfsGrowDefault = fs.readFileSync(rootfsGrowDefault2712Path, 'utf8');
  const rootfsResizeInit = fs.readFileSync(rootfsResizeInit2712Path, 'utf8');
  expectFileIncludes('90_osi_rootfs_grow', rootfsGrowDefault, 'LC_ALL=C parted "$DISK"', 'uses parted with an explicit mounted-partition confirmation for in-place growth');
  expectFileIncludes('90_osi_rootfs_grow', rootfsGrowDefault, '[ -f "$NEEDS_RESIZE" ] && exit 0', 'does not re-partition while filesystem resize is pending');
  expectFileIncludes('90_osi_rootfs_grow', rootfsGrowDefault, 'resizepart "$PART" 100%', 'grows the root partition to the end of the disk');
  expectFileIncludes('osi-rootfs-resize', rootfsResizeInit, 'START=08', 'runs filesystem resize before Node-RED startup');
  expectFileIncludes('osi-rootfs-resize', rootfsResizeInit, 'resize2fs "$ROOT_SRC"', 'grows the mounted filesystem after reboot');
}
for (const [label, configPath] of [
  ['full_raspberrypi_bcm27xx_bcm2712', fullRpi2712ConfigPath],
  ['full_raspberrypi_bcm27xx_bcm2709', fullRpi2709ConfigPath],
]) {
  const config = fs.existsSync(configPath) ? fs.readFileSync(configPath, 'utf8') : '';
  expectFileIncludes(label, config, 'CONFIG_PACKAGE_parted=y', `${label} includes parted for rootfs grow`);
  expectFileIncludes(label, config, 'CONFIG_PACKAGE_resize2fs=y', `${label} includes resize2fs for rootfs grow`);
  if (label === 'full_raspberrypi_bcm27xx_bcm2712') {
    expectFileIncludes(label, config, 'CONFIG_PACKAGE_kmod-hwmon-pwmfan=y', `${label} includes kmod-hwmon-pwmfan for fan thermal control`);
  }
}

// --- Pi 5 boot config fan enablement ---
{
  const bootPatch = fs.existsSync(bootConfigPatchPath) ? fs.readFileSync(bootConfigPatchPath, 'utf8') : '';
  expectFileIncludes('boot-config.patch', bootPatch, 'dtparam=cooling_fan=okay', 'boot config enables Pi 5 cooling fan hardware (rp1_pwm1 + cooling_fan DT nodes)');
}

// --- osi-bootstrap init script verification ---

function extractOpenWrtStart(fileLabel, content) {
  const match = String(content || '').match(/^START=(\d+)\s*$/m);
  if (!match) {
    fail(`${fileLabel} missing START priority`);
    return null;
  }
  return Number(match[1]);
}

function rcStartName(start, serviceName) {
  return `S${String(start).padStart(2, '0')}${serviceName}`;
}

let osiBootstrapInitScript = '';
if (fs.existsSync(osiBootstrapInitPath)) {
  osiBootstrapInitScript = fs.readFileSync(osiBootstrapInitPath, 'utf8');
  console.log('OK osi-bootstrap init script present');
} else {
  fail(`missing osi-bootstrap init script at ${osiBootstrapInitPath}`);
}

const chirpstackStart = extractOpenWrtStart('chirpstack.init', chirpstackInitScript);
const nodeRedStart = extractOpenWrtStart('node-red.init', nodeRedInitScript);
const osiBootstrapStart = extractOpenWrtStart('osi-bootstrap', osiBootstrapInitScript);
expectEqual(chirpstackStart, 99, 'chirpstack init START priority');
expectEqual(nodeRedStart, 99, 'node-red init START priority');
expectEqual(osiBootstrapStart, 99, 'osi-bootstrap init START priority');
const startupOrder = [
  { serviceName: 'chirpstack', start: chirpstackStart },
  { serviceName: 'node-red', start: nodeRedStart },
  { serviceName: 'osi-bootstrap', start: osiBootstrapStart }
]
  .filter((entry) => Number.isFinite(entry.start))
  .map((entry) => rcStartName(entry.start, entry.serviceName))
  .sort();
expectEqual(startupOrder.join(' < '), 'S99chirpstack < S99node-red < S99osi-bootstrap', 'OpenWrt START/name startup order for first-boot provisioning');

let chirpstackBootstrapOverlayScript = '';
if (fs.existsSync(chirpstackBootstrapOverlayPath)) {
  chirpstackBootstrapOverlayScript = fs.readFileSync(chirpstackBootstrapOverlayPath, 'utf8');
  console.log('OK overlay chirpstack-bootstrap.js present');
  expectEqual(chirpstackBootstrapOverlayScript, chirpstackBootstrapScript, 'overlay chirpstack-bootstrap.js matches scripts/chirpstack-bootstrap.js byte-for-byte');
} else {
  fail(`missing overlay chirpstack-bootstrap.js at ${chirpstackBootstrapOverlayPath}`);
}

expectFileIncludes('osi-bootstrap', osiBootstrapInitScript, 'stamp_valid()', 'init script defines stamp validity check');
expectFileIncludes('osi-bootstrap', osiBootstrapInitScript, '/etc/osi-bootstrap.done', 'init script uses the canonical stamp file path');
expectFileIncludes('osi-bootstrap', osiBootstrapInitScript, '/srv/node-red/.chirpstack.env', 'init script checks env file existence');
expectFileIncludes('osi-bootstrap', osiBootstrapInitScript, "grep -q 'CHIRPSTACK_APP_SENSORS=[0-9a-f]\\{8\\}-'", 'init script validates env file contains valid app UUIDs');
expectFileIncludes('osi-bootstrap', osiBootstrapInitScript, '/usr/share/node-red/chirpstack-bootstrap.js', 'init script prefers the ROM bootstrap script');
expectFileIncludes('osi-bootstrap', osiBootstrapInitScript, '/srv/node-red/chirpstack-bootstrap.js', 'init script keeps the live-deploy bootstrap fallback');
expectFileIncludes('osi-bootstrap', osiBootstrapInitScript, 'bootstrap script not found, will retry next boot', 'init script retries instead of marking done when bootstrap script is missing');
expectFileExcludes('osi-bootstrap', osiBootstrapInitScript, 'bootstrap script not found, marking done', 'missing-script success path');
expectFileIncludes('osi-bootstrap', osiBootstrapInitScript, 'curl -sf --max-time 3 http://localhost:8080', 'init script waits for ChirpStack gRPC via curl');
expectFileIncludes('osi-bootstrap', osiBootstrapInitScript, 'seq 1 24', 'init script retries gRPC health check up to 24 times');
expectFileIncludes('osi-bootstrap', osiBootstrapInitScript, 'if touch /etc/osi-bootstrap.done && sync; then', 'init script syncs the stamp before reporting successful provisioning');
expectFileIncludes('osi-bootstrap', osiBootstrapInitScript, 'provisioned_this_boot=1', 'init script tracks successful first-boot provisioning');
expectFileIncludes('osi-bootstrap', osiBootstrapInitScript, 'if [ "$provisioned_this_boot" = 1 ]; then', 'init script gates the restart request on successful provisioning');
expectFileIncludes('osi-bootstrap', osiBootstrapInitScript, '/usr/libexec/osi-identityd.sh request-restart chirpstack_bootstrap 60', 'init script requests a coordinated restart after successful provisioning');
expectFileExcludes('osi-bootstrap', osiBootstrapInitScript, '/etc/init.d/node-red restart', 'direct Node-RED restart after provisioning');
expectFileIncludes('osi-bootstrap', osiBootstrapInitScript, 'logger -t osi-bootstrap', 'init script logs all events with the correct tag');
expectCondition(!osiBootstrapInitScript.includes('STOP='), 'osi-bootstrap does not set a shutdown priority (one-shot)', 'osi-bootstrap must not set STOP for this one-shot init script');

// uci-defaults activation script
let osiBootstrapEnableScript = '';
if (fs.existsSync(osiBootstrapEnablePath)) {
  osiBootstrapEnableScript = fs.readFileSync(osiBootstrapEnablePath, 'utf8');
  console.log('OK osi-bootstrap uci-defaults activation script present');
} else {
  fail(`missing osi-bootstrap uci-defaults activation script at ${osiBootstrapEnablePath}`);
}

expectFileIncludes('95_osi_bootstrap_enable', osiBootstrapEnableScript, '/etc/init.d/osi-bootstrap enable', 'activation script enables the osi-bootstrap init on first boot');

// sysupgrade.conf preservation
let sysupgradeConf = '';
if (fs.existsSync(sysupgradeConfPath)) {
  sysupgradeConf = fs.readFileSync(sysupgradeConfPath, 'utf8');
  console.log('OK sysupgrade.conf present');
} else {
  fail(`missing sysupgrade.conf at ${sysupgradeConfPath}`);
}

expectFileIncludes('sysupgrade.conf', sysupgradeConf, '/etc/osi-bootstrap.done', 'sysupgrade.conf preserves the osi-bootstrap stamp file');

// Keep the auth-secret guard on the called implementations after X3 moves them.
const authNodes = flows.map(node => ({ ...node, func: x3Source(node, nodeRedRoot) }))
  .filter(node => node.func.includes('function getAuthSecret()'));
for (const insecureNeedle of ['osi-os-default-auth-secret', "env.get('CHIRPSTACK_API_KEY')"]) {
  const offendingNode = authNodes.find((node) => node.func.includes(insecureNeedle));
  if (offendingNode) {
    fail(`${offendingNode.name || offendingNode.id} still contains insecure auth secret fallback: ${insecureNeedle}`);
  } else {
    console.log(`OK removed insecure auth fallback ${insecureNeedle}`);
  }
}

if (!fs.existsSync(packageJsonPath)) {
  fail(`missing Node-RED package manifest at ${packageJsonPath}`);
} else {
  const packageJson = JSON.parse(fs.readFileSync(packageJsonPath, 'utf8'));
  for (const dependency of ['@chirpstack/chirpstack-api', '@grpc/grpc-js', '@rakwireless/field-tester-server', 'bcryptjs', 'node-red-node-sqlite', 'osi-chirpstack-helper', 'osi-db-helper', 'osi-dendro-helper', 'osi-history-helper', 'osi-matric-potential', 'sqlite3']) {
    if (!packageJson.dependencies || !packageJson.dependencies[dependency]) {
      fail(`package.json missing dependency ${dependency}`);
    } else {
      console.log(`OK package.json includes ${dependency}`);
    }
  }
}

expectCondition(!!cloudHttpHelperSource, 'osi-cloud-http helper exists', 'missing osi-cloud-http helper');
expectFileIncludes('osi-cloud-http/index.js', cloudHttpHelperSource, 'family: 4', 'forces IPv4 DNS/address selection');
expectFileIncludes('osi-cloud-http/index.js', cloudHttpHelperSource, 'requestJsonIpv4', 'exports requestJsonIpv4');
expectFileIncludes('osi-cloud-http/index.js', cloudHttpHelperSource, 'setTimeout', 'sets a bounded cloud REST timeout');
expectFileIncludes('osi-cloud-http/index.js', cloudHttpHelperSource, 'JSON.parse', 'parses JSON responses');
expectFileIncludes('osi-cloud-http/index.js', cloudHttpHelperSource, "res.on('aborted'", 'rejects aborted response streams');
expectFileIncludes('osi-cloud-http/index.js', cloudHttpHelperSource, "res.on('error'", 'rejects response stream errors');
expectFileIncludes('osi-cloud-http/index.js', cloudHttpHelperSource, 'res.complete', 'rejects incomplete response stream closes');
expectFileIncludes('osi-cloud-http/index.js', cloudHttpHelperSource, 'settled', 'guards cloud REST requests against double settlement');
expectFileIncludes('osi-cloud-http/package.json', cloudHttpPackageSource, '"name": "osi-cloud-http"', 'declares the helper package name');
expectFileIncludes('node-red/package.json', nodeRedPackageSource, '"osi-cloud-http": "file:osi-cloud-http"', 'installs the helper package as a local dependency');
expectFileIncludes('node-red/package.json', nodeRedPackageSource, '"osi-history-helper": "file:osi-history-helper"', 'installs the history helper package as a local dependency');
expectFileIncludes('node-red/package.json', nodeRedPackageSource, '"osi-matric-potential": "file:osi-matric-potential"', 'installs the matric-potential helper package as a local dependency');

for (const helperPackage of [
  'osi-chameleon-helper',
  'osi-chirpstack-helper',
  'osi-cloud-http',
  'osi-db-helper',
  'osi-dendro-helper',
  'osi-history-helper',
  'osi-matric-potential'
]) {
  const helperNodeModulePath = path.join(nodeRedRoot, 'node_modules', helperPackage);
  const stat = fs.existsSync(helperNodeModulePath) ? fs.lstatSync(helperNodeModulePath) : null;
  expectCondition(
    !!stat && stat.isSymbolicLink(),
    `node-red/node_modules/${helperPackage} is a tracked local-helper symlink`,
    `missing tracked node-red/node_modules/${helperPackage} local-helper symlink`
  );
}

const rawDbNodes = flows.filter(
  (node) => typeof node.func === 'string' && node.func.includes("new sqlite3.Database('/data/db/farming.db')")
);
for (const node of rawDbNodes) {
  const sqliteLib = (node.libs || []).find((entry) => entry && entry.var === 'sqlite3');
  if (!sqliteLib) {
    fail(`${node.name || node.id} missing sqlite3 helper import`);
  } else if (sqliteLib.module !== 'osi-db-helper') {
    fail(`${node.name || node.id} should import osi-db-helper instead of ${sqliteLib.module}`);
  } else {
    console.log(`OK ${node.name || node.id} uses osi-db-helper`);
  }
}

const helperPath = helperCandidates.find((candidate) => fs.existsSync(candidate));
if (!helperPath) {
  fail(`missing ChirpStack helper module at one of: ${helperCandidates.join(', ')}`);
} else {
  const helperIndexPath = path.join(helperPath, 'index.js');
  const helperSource = fs.existsSync(helperIndexPath) ? fs.readFileSync(helperIndexPath, 'utf8') : '';
  expectFileIncludes('osi-chirpstack-helper/index.js', helperSource, 'async getDeviceProfile(', 'adds profile reads so bootstrap can inspect existing ChirpStack codecs');
  expectFileIncludes('osi-chirpstack-helper/index.js', helperSource, 'async updateDeviceProfile(', 'adds profile updates so bootstrap can repair codec-less ChirpStack profiles');
  expectFileIncludes('osi-chirpstack-helper/index.js', helperSource, 'async setDeviceProfile(', 'lets ensureDeviceProvisioned re-point an existing device to a different device profile (Gen2 seam)');
  expectFileIncludes('osi-chirpstack-helper/index.js', helperSource, 'new devicePb.FlushDeviceQueueRequest()', 'flushes device queues with the ChirpStack gRPC request type');
  expectFileIncludes('osi-chirpstack-helper/index.js', helperSource, "grpcInvoke(this.deviceClient, 'flushQueue'", 'flushes device queues through DeviceService.FlushQueue');
  expectFileExcludes('osi-chirpstack-helper/index.js', helperSource, '`/api/devices/${encodeURIComponent(normalizedDevEui)}/queue`', 'REST device queue path');
  expectFileExcludes('osi-chirpstack-helper/index.js', helperSource, "requestJson('DELETE'", 'REST device queue DELETE');
  expectFileExcludes('osi-chirpstack-helper/index.js', helperSource, 'ChirpStack queue flush failed with HTTP', 'REST queue-flush error handling');
  try {
    const helper = require(helperPath);
    for (const exportName of ['createClient', 'createProvisioningClientFromEnv', 'normalizeApiUrl']) {
      if (typeof helper[exportName] !== 'function') {
        fail(`helper missing export ${exportName}`);
      } else {
        console.log(`OK helper exports ${exportName}`);
      }
    }
  } catch (error) {
    if (error.code === 'MODULE_NOT_FOUND' && helperSource) {
      console.log(`OK helper source present despite missing local runtime deps: ${error.message}`);
      for (const exportName of ['createClient', 'createProvisioningClientFromEnv', 'normalizeApiUrl']) {
        if (!helperSource.includes(`${exportName}`)) {
          fail(`helper source missing export ${exportName}`);
        } else {
          console.log(`OK helper source includes ${exportName}`);
        }
      }
    } else {
      fail(`failed to load ChirpStack helper: ${error.message}`);
    }
  }
}

// cs-reg-cloud-fn (cloud-command registration) — W5/P9: resolves the
// cloud-sent zoneUuid to an edge-local zone id and assigns it through a
// row-wise precondition-guarded UPDATE so trg_sync_devices_outbox_au fires
// and a replayed command can never pull a device out of a zone someone has
// already assigned it to (P11/W4).
expectIncludesById('cs-reg-cloud-fn', "SELECT id FROM irrigation_zones WHERE zone_uuid = ? AND deleted_at IS NULL LIMIT 1", 'resolves the cloud-sent zoneUuid to an edge-local zone id (W5/P9)');
expectIncludesById('cs-reg-cloud-fn', "AND irrigation_zone_id IS NULL", 'assigns through the row-wise precondition-guarded UPDATE (P11/W4)');
// Spec section 10: the whole P9 zone seam is scoped-mode only, so a flag-off
// gateway ignores a cloud-supplied zoneUuid and emits the pre-seam ACK shape.
expectIncludesById('cs-reg-cloud-fn', "var scopedOn = String(env.get('OSI_SCOPED_ACCESS') || '') === '1';", 'gates the P9 zone seam on scoped mode so flag-off gateways are unchanged');
expectPatternById('cs-reg-cloud-fn', /SELECT\s+id,\s*user_id,\s*type_id,\s*irrigation_zone_id,\s*deleted_at,\s*gateway_device_eui,\s*sync_version,\s*name\s+FROM devices WHERE deveui = \? LIMIT 1/, 'loads deleted, unclaimed, assigned, and owned device state (plus row identity and stored name, T4-W1) before the scoped claim fence');
expectIncludesById('cs-reg-cloud-fn', "code: 'ALREADY_CLAIMED'", 'refuses an EUI another account already claimed before touching ChirpStack');
expectIncludesById('cs-reg-cloud-fn', "var successState = scopedOn && existing && existingOwnerId !== null ? 'ALREADY_REGISTERED' : 'APPLIED';", 'scopes the already-registered ACK state while retaining the legacy APPLIED state when the flag is off');
expectIncludesById('cs-reg-cloud-fn', ', deleted_at = NULL', 'revives a deleted existing device during an allowed scoped claim');
expectIncludesById('cs-reg-cloud-fn', 'if (scopedOn && error.verificationRequired === true)', 'gates verification-required failure detail on scoped mode');
expectIncludesById('cs-reg-cloud-fn', 'successExtras.zoneAssignedId = zoneId;', 'reports the P9 zone-resolution outcome only in scoped mode');
expectIncludesById('cs-reg-cloud-fn', "return [buildAck('SUCCESS', successExtras), null];", 'preserves the success ACK shape and reports the P9 zone-resolution outcome');

// Task 9 (zone/device rename stage 1): the name rule on the four create
// paths. cs-reg-cloud-fn falls back to the DevEUI label instead of failing a
// registration on a bad name (spec 5.3). T4-W1 (controller ruling, corrected
// after an initial version of this task reordered ChirpStack behind the
// device-row write, which let a device row exist -- and sync to the cloud --
// for hardware ChirpStack had refused to provision): the ORIGINAL order
// (ChirpStack provisioning before the device-row write) is preserved: a
// rejected ensureDeviceProvisioned call must leave no row behind. The name
// handed to ChirpStack is decided BEFORE provisioning, from the SAME
// existing-row lookup already used for the claim fence (extended with
// `name`, never queried twice) and from which write (INSERT OR IGNORE vs.
// UPDATE) is about to run, so it always equals what devices.name will hold
// after the write completes (spec 5.5: ChirpStack must not run ahead of the
// database).
expectLibById('cs-reg-cloud-fn', 'osiLib', 'osi-lib', 'loads the entity-name helper through the osi-lib seam');
expectIncludesById('post-zone-auth', "osiLib.require('entity-name')", 'applies the shared name rule to zone creation');
expectExcludesById('post-zone-auth', "if (!name || name.trim() === '') {", 'the ad hoc zone-name check');
expectIncludesById('scoped-zone-create-router', "osiLib.require('entity-name')", 'applies the shared name rule to scoped zone creation');
expectIncludesById('scoped-zone-create-router', 'if (error && error.reason) msg.payload.reason = String(error.reason);', 'surfaces the name reason code on a scoped 400');
expectIncludesById('post-devices-auth', "osiLib.require('entity-name')", 'applies the shared name rule to device creation');
expectIncludesById('post-devices-auth', "flow.set('new_device_name', normalizedDeviceName);", 'hands post-devices-insert the normalized device name');

// Fix round 1 (reviewer findings I1/I2 on the three HTTP create-path nodes;
// controller ruling T9-M4). I1: only the four reviewed normalizeEntityName
// reason codes reach a 400 (matching zone-rename-fn/device-rename-fn's own
// NAME_REASON_CODES shape) -- any other or missing .code is a server fault,
// answered 500 with no `reason` key. I2: every node.error call these three
// nodes make for the name rule takes ONE argument -- with `msg`, Node-RED
// would hand the tab-wide catch node (device-api-catch -> device-api-http500)
// the same msg.res this node is about to answer itself, and that catch
// node's body includes the raw internal error text. T9-M4: only the
// name_empty case on the two zone-create nodes uses 'Zone name is required'
// (all three other reason codes, and every case on post-devices-auth, keep
// 'Zone name is not valid' / 'Device name is not valid').
expectIncludesById('post-zone-auth', "const NAME_REASON_CODES = new Set(['name_empty', 'name_too_long', 'name_control_characters', 'name_invalid_unicode']);", 'allowlists exactly the four reviewed name reason codes for the 400 path');
expectIncludesById('post-zone-auth', "message: nameReasonCode === 'name_empty' ? 'Zone name is required' : 'Zone name is not valid',", "T9-M4: only name_empty keeps the 'Zone name is required' message");
expectIncludesById('post-zone-auth', "msg.payload = { message: 'Zone name could not be validated' };", 'answers an unrecognized name-validation failure with 500, not a 400 fallback');
expectIncludesById('post-zone-auth', "node.error('Zone create name helper unavailable: ' + nameLoad.error);", 'logs the helper-unavailable fault without the msg argument');
expectExcludesById('post-zone-auth', "node.error('Zone create name helper unavailable: ' + nameLoad.error, msg);", "the two-argument node.error form that races the tab-wide catch node for msg.res");
expectIncludesById('post-zone-auth', "node.error('Zone create name normalization failed: ' + String(nameError && nameError.message ? nameError.message : nameError));", 'logs an unrecognized normalization fault without the msg argument');
expectExcludesById('post-zone-auth', "node.error('Zone create name normalization failed: ' + String(nameError && nameError.message ? nameError.message : nameError), msg);", "the two-argument node.error form that races the tab-wide catch node for msg.res");

expectIncludesById('post-devices-auth', "const NAME_REASON_CODES = new Set(['name_empty', 'name_too_long', 'name_control_characters', 'name_invalid_unicode']);", 'allowlists exactly the four reviewed name reason codes for the 400 path');
expectIncludesById('post-devices-auth', "msg.payload = { message: 'Device name is not valid', reason: nameReasonCode };", 'keeps one message for every reason code (T9-M4 does not apply to device creation)');
expectIncludesById('post-devices-auth', "msg.payload = { message: 'Device name could not be validated' };", 'answers an unrecognized name-validation failure with 500, not a 400 fallback');
expectIncludesById('post-devices-auth', "node.error('Device create name helper unavailable: ' + nameLoad.error);", 'logs the helper-unavailable fault without the msg argument');
expectExcludesById('post-devices-auth', "node.error('Device create name helper unavailable: ' + nameLoad.error, msg);", "the two-argument node.error form that races the tab-wide catch node for msg.res");
expectIncludesById('post-devices-auth', "node.error('Device create name normalization failed: ' + String(nameError && nameError.message ? nameError.message : nameError));", 'logs an unrecognized normalization fault without the msg argument');
expectExcludesById('post-devices-auth', "node.error('Device create name normalization failed: ' + String(nameError && nameError.message ? nameError.message : nameError), msg);", "the two-argument node.error form that races the tab-wide catch node for msg.res");

expectIncludesById('scoped-zone-create-router', "const NAME_REASON_CODES = new Set(['name_empty', 'name_too_long', 'name_control_characters', 'name_invalid_unicode']);", 'allowlists exactly the four reviewed name reason codes for the 400 path');
expectIncludesById('scoped-zone-create-router', "const error = new Error(nameReasonCode === 'name_empty' ? 'Zone name is required' : 'Zone name is not valid');", "T9-M4: only name_empty keeps the 'Zone name is required' message");
expectIncludesById('scoped-zone-create-router', "const error = new Error('Zone name could not be validated');", 'answers an unrecognized name-validation failure with 500, not a 400 fallback');
expectIncludesById('scoped-zone-create-router', "node.error('Scoped zone create name helper unavailable: ' + nameLoad.error);", 'logs the helper-unavailable fault without the msg argument');
expectExcludesById('scoped-zone-create-router', "node.error('Scoped zone create name helper unavailable: ' + nameLoad.error, msg);", "the two-argument node.error form that races the tab-wide catch node for msg.res");
expectIncludesById('scoped-zone-create-router', "node.error('Scoped zone create name normalization failed: ' + String(nameError && nameError.message ? nameError.message : nameError));", 'logs an unrecognized normalization fault without the msg argument');
expectExcludesById('scoped-zone-create-router', "node.error('Scoped zone create name normalization failed: ' + String(nameError && nameError.message ? nameError.message : nameError), msg);", "the two-argument node.error form that races the tab-wide catch node for msg.res");
expectOrderedIncludesById('cs-reg-cloud-fn', [
  "var name = String(devEui || 'Device');",
  "if (commandType !== 'REGISTER_DEVICE') {",
  "var nameLoad = osiLib.require('entity-name');",
  'nameLoad.value.normalizeEntityName(params.name)',
  'using the DevEUI as the label',
], 'falls back to the DevEUI label instead of failing a registration on a bad name');
// Final fix wave / M3: a REGISTER_DEVICE that carries no name at all is the
// legacy norm, and its DevEUI fallback is the intended outcome, so it must not
// log a warning. Only a name the command actually supplied reaches the rule.
expectIncludesById('cs-reg-cloud-fn', '} else if (params.name !== null && params.name !== undefined) {', 'runs the name rule only for a name the command actually carries');
// The existing-row lookup pinned above ("loads deleted, unclaimed, assigned,
// and owned device state ... T4-W1", now selecting `name` too) is the SAME
// lookup T4-W1 reuses for its name decision below -- no second query.
expectOrderedIncludesById('cs-reg-cloud-fn', [
  'var registrationName = (existing && !scopedOn && existing.name !== undefined && existing.name !== null)',
  'const client = chirpstack.createProvisioningClientFromEnv(env);',
  'const result = await client.ensureDeviceProvisioned(registration);',
  'claim.applyStregaClaim({',
], 'T4-W1: decides the ChirpStack name from the row the pending write will produce, then delegates the short transaction after provisioning (a rejection leaves no row behind)');
expectFileExists(claimModulePath, 'ships the shared STREGA claim transaction seam');
expectOrderedContent('osi-valve-control/claim.js', claimModuleSource, [
  'const { before, beforeSettings } = await readClaimStateTx(tx, eui, true);',
  'await assertAuthorizationTx(tx, authorization || { userId: expectedUserId });',
  'assertClaimFence(claimFence, before, beforeSettings);',
  'await run(sql);',
  'const after = await tx.get(',
  'await push.invalidateLifecycleClearTx(tx, eui, { reason: invalidateReason, now });',
], 'revalidates authorization and the claim fence before the transaction SQL, then invalidates only after the committed-state read');

// cs-reg-cloud-ack-fn (Build Special Command ACK) — forwards the P9 zone
// resolution outcome on every REGISTER_DEVICE ack, scoped mode only: the
// applier omits both keys on a flag-off gateway, and this ACK payload omits
// them in turn so a cloud that predates the seam sees the shape it expects.
expectIncludesById('cs-reg-cloud-ack-fn', "Object.prototype.hasOwnProperty.call(ack, 'zoneAssignedId')", 'forwards the P9 zone assignment outcome only when the applier set it');
expectIncludesById('cs-reg-cloud-ack-fn', "Object.prototype.hasOwnProperty.call(ack, 'zoneWarning')", 'forwards the P9 zone resolution warning only when the applier set it');
expectIncludesById('cs-reg-cloud-ack-fn', "var scopedOn = String(env.get('OSI_SCOPED_ACCESS') || '') === '1';", 'resolves scoped mode before forwarding scoped-only ACK detail');
expectIncludesById('cs-reg-cloud-ack-fn', 'if (scopedOn && ack.verificationRequired === true) payload.verificationRequired = true;', 'omits verification-required detail from flag-off ACK bytes');

expectFileIncludes('strega_gen1_decoder.js', stregaCodecSource, 'function decodeUplink(input)', 'ships the STREGA ChirpStack decoder entry point');
expectFileIncludes('strega_gen1_decoder.js', stregaCodecSource, 'function Decode(fPort, bytes)', 'ships the vendor Gen1 STREGA decoder implementation');
expectFileIncludes('dragino_lsn50_decoder.js', lsn50CodecSource, 'function decodeUplink(input)', 'ships the LSN50 ChirpStack decoder entry point');
expectFileIncludes('dragino_lsn50_decoder.js', lsn50CodecSource, 'decode.Work_mode="3ADC+IIC";', 'ships the working MOD3 decoder path from the live LSN50 profile');
expectFileIncludes('dragino_lsn50_decoder.js', lsn50CodecSource, 'decode.ADC_CH1V= (bytes[2]<<8 | bytes[3])/1000;', 'ships the working LSN50 CH1 decoder logic');
expectFileIncludes('aquascope_lorain_decoder.js', lorainCodecSource, 'function decodeUplink(input)', 'ships the LoRain ChirpStack decoder entry point');
expectFileIncludes('aquascope_lorain_decoder.js', lorainCodecSource, 'data.rain_mm_delta = round(sensorValue * 0.5, 1);', 'normalizes LoRain tips to millimeters');
expectFileIncludes('aquascope_lorain_decoder.js', lorainCodecSource, 'fPort !== 10 && fPort !== 2', 'accepts current LoRain FPort 10 and legacy FPort 2 only');

const dbHelperPath = dbHelperCandidates.find((candidate) => fs.existsSync(candidate));
if (!dbHelperPath) {
  fail(`missing DB helper module at one of: ${dbHelperCandidates.join(', ')}`);
} else {
  const dbHelperIndexPath = path.join(dbHelperPath, 'index.js');
  const dbHelperSource = fs.existsSync(dbHelperIndexPath) ? fs.readFileSync(dbHelperIndexPath, 'utf8') : '';
  expectFileIncludes('osi-db-helper/index.js', dbHelperSource, 'transaction(executor)', 'exposes the helper-scoped transaction primitive');
  pendingChecks.push(
    verifyDbHelperTransactionBehavior(dbHelperSource, dbHelperIndexPath).catch((error) => {
      fail(`failed to verify DB helper transaction behavior: ${error.message}`);
    })
  );
  try {
    const helper = require(dbHelperPath);
    for (const exportName of ['Database', 'getHealth', 'quickCheck']) {
      if (typeof helper[exportName] !== 'function') {
        fail(`DB helper missing export ${exportName}`);
      } else {
        console.log(`OK DB helper exports ${exportName}`);
      }
    }
  } catch (error) {
    if (error.code === 'MODULE_NOT_FOUND' && dbHelperSource) {
      console.log(`OK DB helper source present despite missing local runtime deps: ${error.message}`);
      for (const exportName of ['Database', 'getHealth', 'quickCheck']) {
        if (!dbHelperSource.includes(exportName)) {
          fail(`DB helper source missing export ${exportName}`);
        } else {
          console.log(`OK DB helper source includes ${exportName}`);
        }
      }
    } else {
      fail(`failed to load DB helper: ${error.message}`);
    }
  }
}

const dbHelperIndexPath = dbHelperPath ? path.join(dbHelperPath, 'index.js') : null;
if (dbHelperIndexPath && fs.existsSync(dbHelperIndexPath)) {
  const dbHelperSource = fs.readFileSync(dbHelperIndexPath, 'utf8');
  expectFileIncludes('osi-db-helper/index.js', dbHelperSource, 'transaction(', 'exposes the queued helper transaction primitive');
}

expectCondition(!!matricPotentialModuleSource, 'osi-matric-potential helper exists', 'missing osi-matric-potential helper');
expectFileIncludes('osi-matric-potential/index.js', matricPotentialModuleSource, 'function kpaToPf', 'exports kPa-to-pF conversion');
expectFileIncludes('osi-matric-potential/index.js', matricPotentialModuleSource, 'function pfToKpa', 'exports pF-to-kPa conversion');
expectFileIncludes('osi-matric-potential/package.json', matricPotentialPackageSource, '"name": "osi-matric-potential"', 'declares the matric-potential helper package');

const historyHelperPath = historyHelperCandidates.find((candidate) => fs.existsSync(candidate));
if (!historyHelperPath) {
  fail(`missing history helper module at one of: ${historyHelperCandidates.join(', ')}`);
} else {
  const historyHelper = require(historyHelperPath);
  for (const exportName of ['normalizeDeveui', 'analysisSeriesId', 'buildAnalysisCatalog', 'resolveAnalysisSeries', 'listAnalysisViews', 'saveAnalysisView', 'deriveCardId', 'deriveCardsForZone', 'deriveGatewayCard', 'resolveAggregation', 'classifySoilStatus', 'classifyEnvironmentStatus', 'classifyDendroStatus', 'classifyIrrigationStatus', 'classifyGatewayStatus', 'deriveExpectedCadenceSeconds', 'startOfLocalDayMs', 'computeRollupBuckets', 'upsertRollups', 'runRollupJob', 'resolveDeviceFieldRollupKey', 'legacySensorHistory', 'buildZoneExportCsv', 'toCsv', 'writeZoneCsv', 'rotateZoneCsv', 'aggregateRows', 'aggregateDeviceData', 'buildAdvancedMetadataPlaceholder', 'buildCalendar', 'buildLocalInterpretations']) {
    if (typeof historyHelper[exportName] !== 'function') {
      fail(`history helper missing export ${exportName}`);
    } else {
      console.log(`OK history helper exports ${exportName}`);
    }
  }
  runQuietNodeScript('test-history-helper.js', 'SQL-backed history helper tests pass');
  runQuietNodeScript('verify-channel-manifest-parity.js', 'edge channel ids match canonical manifest');
}

expectIncludesById('history-api-router-fn', 'phaseMs=', 'logs per-phase timing for history endpoint performance triage');
expectIncludesById('history-api-router-fn', 'function markPhase(', 'defines a phase timing helper for single execution phases');
expectIncludesById('history-api-router-fn', 'function addPhase(', 'defines a phase timing helper for repeated helper calls');
expectIncludesById('history-api-router-fn', 'HR.phaseSummary(historyPhases)', 'formats phase timing in history API logs');
expectIncludesById('history-api-router-fn', "addPhase('latestDeviceRows'", 'tracks latest device row lookup timing');
expectIncludesById('history-api-router-fn', "addPhase('latestChameleonRows'", 'tracks latest Chameleon row lookup timing');
expectIncludesById('history-api-router-fn', "markPhase('aggregate'", 'tracks aggregation helper timing');
expectIncludesById('history-api-router-fn', 'const HISTORY_SCHEMA_GUARD_VERSION =', 'defines a version marker for the history schema guard');
expectIncludesById('history-api-router-fn', "global.get('historySchemaGuardVersion')", 'caches the history schema guard version in Node-RED global context');
expectIncludesById('history-api-router-fn', "global.set('historySchemaGuardVersion', HISTORY_SCHEMA_GUARD_VERSION)", 'stores the applied history schema guard version');
expectIncludesById('history-api-router-fn', 'ORDER BY dd.recorded_at DESC, dd.id DESC LIMIT 1', 'uses deterministic time-first latest device row lookup');
expectIncludesById('history-api-router-fn', 'ORDER BY cr.recorded_at DESC, cr.id DESC LIMIT 1', 'uses deterministic time-first latest Chameleon row lookup');
expectExcludesById('history-api-router-fn', 'MAX(id) AS max_id FROM device_data', 'latest device row MAX(id) lookup');
expectExcludesById('history-api-router-fn', 'MAX(id) AS max_id FROM chameleon_readings', 'latest Chameleon row MAX(id) lookup');
expectFileIncludes('osi-history-router/index.js', historyRouterModuleSource, "title: 'Soil Moisture'", 'uses the farmer-facing Soil Moisture card title');
expectFileExcludes('osi-history-router/index.js', historyRouterModuleSource, "title: 'Soil - Root Zone'", 'old Soil - Root Zone card title');
expectFileIncludes('osi-history-router/index.js', historyRouterModuleSource, 'function soilChannelDepths(', 'centralizes soil channel depth lookup for history views');
expectFileIncludes('osi-history-router/index.js', historyRouterModuleSource, 'seriesWithDepth({ id: channel.id', 'adds depth metadata to soil line series');

const dendroHelperPath = dendroHelperCandidates.find((candidate) => fs.existsSync(candidate));
if (!dendroHelperPath) {
  fail(`missing dendro helper module at one of: ${dendroHelperCandidates.join(', ')}`);
} else {
  let dendroHelper = null;
  try {
    dendroHelper = require(dendroHelperPath);
    for (const exportName of ['decodeRawAdcPayload', 'detectDendroModeUsed', 'calculateDendroRatio', 'calculateRatioDendroPositionMm', 'calculateRatioDendroPositionRawMm', 'buildDendroDerivedMetrics', 'computeDendroDeltaMm', 'computeDendroStemChangeUm', 'isChameleonV3Frame', 'isUnreadChameleonV3']) {
      if (typeof dendroHelper[exportName] !== 'function') {
        fail(`dendro helper missing export ${exportName}`);
      } else {
        console.log(`OK dendro helper exports ${exportName}`);
      }
    }
  } catch (error) {
    const helperIndexPath = path.join(dendroHelperPath, 'index.js');
    const helperSource = fs.existsSync(helperIndexPath) ? fs.readFileSync(helperIndexPath, 'utf8') : '';
    if (error.code === 'MODULE_NOT_FOUND' && helperSource) {
      console.log(`OK dendro helper source present despite missing local runtime deps: ${error.message}`);
      for (const exportName of ['decodeRawAdcPayload', 'detectDendroModeUsed', 'calculateDendroRatio', 'calculateRatioDendroPositionMm', 'calculateRatioDendroPositionRawMm', 'buildDendroDerivedMetrics', 'computeDendroDeltaMm', 'computeDendroStemChangeUm', 'isChameleonV3Frame', 'isUnreadChameleonV3']) {
        if (!helperSource.includes(exportName)) {
          fail(`dendro helper source missing export ${exportName}`);
        } else {
          console.log(`OK dendro helper source includes ${exportName}`);
        }
      }
    } else {
      fail(`failed to load dendro helper: ${error.message}`);
    }
  }

  if (dendroHelper) {
    const mod3Fixture = Buffer.from([0x0B, 0xB8, 0x00, 0xFA, 0x04, 0xB0, 0x08, 0x09, 0xC4, 0x03, 0x84]).toString('base64');
    const decoded = dendroHelper.decodeRawAdcPayload(mod3Fixture);
    expectApprox(decoded && decoded.adcCh0V, 1.2, 0.001, 'dendro helper decodes ADC_CH0V from raw MOD3 payloads');
    expectApprox(decoded && decoded.adcCh1V, 2.5, 0.001, 'dendro helper decodes ADC_CH1V from raw MOD3 payloads');
    expectApprox(decoded && decoded.adcCh4V, 0.9, 0.001, 'dendro helper decodes ADC_CH4V from raw MOD3 payloads');
    expectEqual(decoded && decoded.modeCode, 3, 'dendro helper decodes MOD3 mode from raw payloads');

    const legacyFixture = Buffer.from([0x0B, 0xB8, 0x00, 0xFA, 0x08, 0x77, 0x00, 0xFF, 0xFF, 0x03, 0x84]).toString('base64');
    const legacyDecoded = dendroHelper.decodeRawAdcPayload(legacyFixture);
    expectApprox(legacyDecoded && legacyDecoded.adcCh0V, 2.167, 0.001, 'dendro helper still decodes ADC_CH0V from legacy raw payloads');
    expectEqual(legacyDecoded && legacyDecoded.adcCh1V, null, 'dendro helper ignores raw CH1 fallback data outside MOD3');
    expectEqual(legacyDecoded && legacyDecoded.adcCh4V, null, 'dendro helper ignores raw CH4 fallback data outside MOD3');
    expectEqual(legacyDecoded && legacyDecoded.modeCode, 1, 'dendro helper preserves the observed legacy mode from raw payloads');

    const legacyMetrics = dendroHelper.buildDendroDerivedMetrics({
      effectiveMode: 2,
      adcCh0V: 1.2,
      adcCh1V: null,
    });
    expectEqual(legacyMetrics.dendroModeUsed, 'legacy_single_adc', 'legacy dendrometer path remains active outside MOD3');
    expectEqual(legacyMetrics.dendroRatio, null, 'legacy dendrometer path does not expose a ratio');
    expectApprox(legacyMetrics.positionRawMm, 12, 0.001, 'legacy dendrometer path preserves raw single-ADC conversion');
    expectApprox(legacyMetrics.positionMm, 12, 0.001, 'legacy dendrometer path preserves single-ADC conversion');
    expectEqual(legacyMetrics.dendroSaturated, 0, 'legacy dendrometer path is not flagged as saturated');
    expectEqual(legacyMetrics.dendroSaturationSide, null, 'legacy dendrometer path has no saturation side');

    const ratioMetrics = dendroHelper.buildDendroDerivedMetrics({
      effectiveMode: 3,
      adcCh0V: 1.2,
      adcCh1V: 2.4,
      strokeMm: 40,
      ratioAtRetracted: 0.2,
      ratioAtExtended: 0.8,
    });
    expectEqual(ratioMetrics.dendroModeUsed, 'ratio_mod3', 'MOD3 dendrometer path switches to ratio mode when CH0 and CH1 are valid');
    expectApprox(ratioMetrics.dendroRatio, 0.5, 0.000001, 'ratio dendrometer path exposes the raw ratio');
    expectApprox(ratioMetrics.positionRawMm, 20, 0.001, 'ratio dendrometer path converts raw calibrated displacement');
    expectApprox(ratioMetrics.positionMm, 20, 0.001, 'ratio dendrometer path converts calibrated displacement');
    expectEqual(ratioMetrics.dendroSaturated, 0, 'in-range ratio dendrometer samples are not flagged as saturated');
    expectEqual(ratioMetrics.dendroSaturationSide, null, 'in-range ratio dendrometer samples have no saturation side');

    const invalidReferenceMetrics = dendroHelper.buildDendroDerivedMetrics({
      effectiveMode: 3,
      adcCh0V: 1.2,
      adcCh1V: 0.01,
      strokeMm: 40,
      ratioAtRetracted: 0.2,
      ratioAtExtended: 0.8,
    });
    expectEqual(invalidReferenceMetrics.dendroModeUsed, 'legacy_single_adc', 'near-zero CH1 falls back to the legacy dendrometer path');
    expectEqual(invalidReferenceMetrics.dendroRatio, null, 'near-zero CH1 does not leak a ratio through the legacy fallback');
    expectApprox(invalidReferenceMetrics.positionMm, 12, 0.001, 'near-zero CH1 preserves legacy dendrometer comparability');

    const belowRangeMetrics = dendroHelper.buildDendroDerivedMetrics({
      effectiveMode: 3,
      adcCh0V: 0.19,
      adcCh1V: 1,
      strokeMm: 40,
      ratioAtRetracted: 0.2,
      ratioAtExtended: 0.8,
    });
    expectApprox(belowRangeMetrics.positionRawMm, -0.667, 0.001, 'below-range ratio samples preserve negative raw displacement');
    expectApprox(belowRangeMetrics.positionMm, 0, 0.001, 'below-range ratio samples keep a clamped compatibility position');
    expectEqual(belowRangeMetrics.dendroSaturated, 1, 'below-range ratio samples are flagged as saturated');
    expectEqual(belowRangeMetrics.dendroSaturationSide, 'low', 'below-range ratio samples report low-side saturation');

    const aboveRangeMetrics = dendroHelper.buildDendroDerivedMetrics({
      effectiveMode: 3,
      adcCh0V: 0.85,
      adcCh1V: 1,
      strokeMm: 40,
      ratioAtRetracted: 0.2,
      ratioAtExtended: 0.8,
    });
    expectApprox(aboveRangeMetrics.positionRawMm, 43.333, 0.001, 'above-range ratio samples preserve over-stroke raw displacement');
    expectApprox(aboveRangeMetrics.positionMm, 40, 0.001, 'above-range ratio samples keep a clamped compatibility position');
    expectEqual(aboveRangeMetrics.dendroSaturated, 1, 'above-range ratio samples are flagged as saturated');
    expectEqual(aboveRangeMetrics.dendroSaturationSide, 'high', 'above-range ratio samples report high-side saturation');

    const missingCalibrationMetrics = dendroHelper.buildDendroDerivedMetrics({
      effectiveMode: 3,
      adcCh0V: 1.2,
      adcCh1V: 2.4,
    });
    expectEqual(missingCalibrationMetrics.dendroModeUsed, 'ratio_mod3', 'ratio mode still activates without calibration values');
    expectApprox(missingCalibrationMetrics.dendroRatio, 0.5, 0.000001, 'ratio mode still exposes raw ratios when calibration is missing');
    expectEqual(missingCalibrationMetrics.positionRawMm, null, 'ratio mode does not synthesize raw displacement when calibration is missing');
    expectEqual(missingCalibrationMetrics.positionMm, null, 'ratio mode does not synthesize calibrated displacement when calibration is missing');
    expectEqual(missingCalibrationMetrics.calibrationMissing, true, 'ratio mode flags missing calibration cleanly');

    const pathResetDelta = dendroHelper.computeDendroDeltaMm({
      positionMm: 20,
      modeUsed: 'ratio_mod3',
      calibrationSignature: '40|0.2|0.8',
      previousState: {
        positionMm: 19,
        modeUsed: 'legacy_single_adc',
        calibrationSignature: 'null|null|null',
      },
    });
    expectEqual(pathResetDelta.deltaMm, null, 'dendrometer delta resets when the conversion path changes');

    const calibrationResetDelta = dendroHelper.computeDendroDeltaMm({
      positionMm: 20,
      modeUsed: 'ratio_mod3',
      calibrationSignature: '50|0.2|0.8',
      previousState: {
        positionMm: 19,
        modeUsed: 'ratio_mod3',
        calibrationSignature: '40|0.2|0.8',
      },
    });
    expectEqual(calibrationResetDelta.deltaMm, null, 'dendrometer delta resets when calibration changes');

    const initialStemChange = dendroHelper.computeDendroStemChangeUm({
      positionMm: 20,
      modeUsed: 'ratio_mod3',
      calibrationSignature: '40|0.2|0.8',
      baselineState: null,
    });
    expectEqual(initialStemChange.stemChangeUm, 0, 'the first valid calibrated dendrometer reading establishes a zero stem-change baseline');
    expectApprox(initialStemChange.nextBaseline.positionMm, 20, 0.001, 'the first valid calibrated dendrometer reading becomes the persisted baseline position');

    const laterStemChange = dendroHelper.computeDendroStemChangeUm({
      positionMm: 20.125,
      modeUsed: 'ratio_mod3',
      calibrationSignature: '40|0.2|0.8',
      baselineState: initialStemChange.nextBaseline,
    });
    expectEqual(laterStemChange.stemChangeUm, 125, 'stem change is reported in micrometers relative to the device baseline');

    const resetStemChange = dendroHelper.computeDendroStemChangeUm({
      positionMm: 19.5,
      modeUsed: 'legacy_single_adc',
      calibrationSignature: 'null|null|null',
      baselineState: initialStemChange.nextBaseline,
    });
    expectEqual(resetStemChange.stemChangeUm, 0, 'stem change resets to zero when the conversion path changes');

    pendingChecks.push(executeFunctionNodeById('dendro-readings-insert-fn', {
      formattedData: {
        devEui: 'ABC123',
        detectedMode: 2,
        dendroValid: 1,
        positionMm: 1.234,
        deltaMm: null,
        adcV: 1.111,
        adcCh1V: null,
        dendroRatio: null,
        dendroModeUsed: 'legacy_single_adc',
        batV: 3.65,
        timestamp: '2026-04-17T12:00:00.000Z',
      },
    }).then((sqlMsg) => {
      const sql = String((sqlMsg && (sqlMsg.topic || sqlMsg.payload)) || '');
      expectCondition(
        sql.includes('adc_v,adc_ch0v,adc_ch1v,dendro_ratio,dendro_mode_used'),
        'legacy dendrometer SQL keeps adc_v while adding CH0/CH1/ratio debug columns',
        'legacy dendrometer SQL is missing backward-compatible raw debug columns'
      );
      expectCondition(
        sql.includes("1.111,1.111,NULL,NULL,'legacy_single_adc'"),
        'legacy dendrometer SQL preserves adc_v and adc_ch0v semantics for historical rows',
        'legacy dendrometer SQL no longer preserves adc_v and adc_ch0v semantics'
      );
    }).catch((error) => {
      fail(`failed to execute dendro-readings-insert-fn fixture: ${error.message}`);
    }));

    pendingChecks.push(executeFunctionNodeById('dendro-readings-insert-fn', {
      formattedData: {
        devEui: 'ABC123',
        detectedMode: 3,
        dendroValid: 1,
        positionMm: 12.5,
        deltaMm: 0.125,
        adcV: 1.2,
        adcCh1V: 2.4,
        dendroRatio: 0.5,
        dendroModeUsed: 'ratio_mod3',
        batV: 3.7,
        timestamp: '2026-04-17T12:05:00.000Z',
      },
    }).then((sqlMsg) => {
      const sql = String((sqlMsg && (sqlMsg.topic || sqlMsg.payload)) || '');
      expectCondition(
        sql.includes("1.2,1.2,2.4,0.5,'ratio_mod3'"),
        'MOD3 dendrometer SQL persists CH1, ratio, and ratio-mode metadata',
        'MOD3 dendrometer SQL is missing the ratio-mode persistence columns or values'
      );
    }).catch((error) => {
      fail(`failed to execute MOD3 dendro-readings-insert-fn fixture: ${error.message}`);
    }));

    function buildS2120Fixture(options = {}) {
      const timestamp = options.timestamp || '2026-04-21T10:00:00.000Z';
      return {
        payload: {
          deviceInfo: { devEui: 'ABC123' },
          time: timestamp,
          object: {
            messages: [[
              { measurementId: 4097, measurementValue: 18.2 },
              { measurementId: 4098, measurementValue: 66.1 },
              { measurementId: 4099, measurementValue: 1234 },
              { measurementId: 4101, measurementValue: 100870 },
              { measurementId: 4103, measurementValue: options.batteryPct ?? 84 },
              { measurementId: 4104, measurementValue: 182.4 },
              { measurementId: 4105, measurementValue: 3.2 },
              // 4113 = rain intensity (mm/h); 4213 = cumulative rainfall (mm).
              { measurementId: 4113, measurementValue: options.rainIntensityMmH ?? 8.4 },
              { measurementId: 4190, measurementValue: 2.7 },
              // 4191 is the real Peak Wind Gust id; 4213 (Rain Accumulation) carries a
              // deliberately different value so this fixture also proves windGustMps never
              // reads it (PR-I regression: s2120-process-fn used to prefer 4213 over 4191
              // for windGustMps).
              { measurementId: 4191, measurementValue: options.windGustMps ?? 7.6 },
              { measurementId: 4213, measurementValue: options.rainCumulativeMm ?? 12.4 },
            ]],
          },
        },
      };
    }

    function buildLorainFixture(options = {}) {
      const rainMmDelta = options.rainMmDelta ?? 1.5;
      const object = {
        rainlevel: options.rainLevel ?? 3,
        ambient_temperature: options.ambientTemperature ?? 20.5,
        bat_v: options.batV ?? 3.3,
      };
      if (options.includeRainMmDelta !== false) {
        object.rain_mm_delta = rainMmDelta;
      }
      if (options.includeRainTipsDelta !== false) {
        object.rain_tips_delta = options.rainTipsDelta ?? 3;
      }
      return {
        payload: {
          deviceInfo: {
            devEui: 'ABC123',
            deviceProfileId: options.profileId ?? 'profile-lorain',
            deviceProfileName: options.profileName ?? 'OSI Aqua-Scope LoRain',
          },
          time: options.timestamp || '2026-04-21T10:00:00.000Z',
          object,
        },
      };
    }

    // lorain-ingest-fn's contract with osi-rain: profile filter, the uplink it
    // hands over, one transaction, nothing emitted before the commit, and the
    // configuration query only when explicitly enabled. Behaviour on a real
    // database: scripts/test-lorain-ingest*.js.
    function lorainRainLib(result, calls) {
      return {
        require(name) {
          if (name !== 'rain') return { ok: false, error: 'unexpected module ' + name };
          return { ok: true, value: { async ingestLoRainUplink(t, uplink, opts) {
            calls.push({ t, uplink, opts });
            if (result instanceof Error) throw result;
            return result;
          } } };
        },
      };
    }
    function lorainTxDb(log) {
      return { Database: class LorainTxDatabase {
        transaction(fn) {
          log.push('BEGIN');
          return Promise.resolve().then(() => fn({ scope: 'tx' })).then(
            (value) => { log.push('COMMIT'); return value; },
            (error) => { log.push('ROLLBACK'); throw error; });
        }
        close(callback) { log.push('CLOSE'); if (callback) callback(); }
      } };
    }
    const lorainUplink = (profileName) => {
      const msg = buildLorainFixture(profileName ? { profileId: 'profile-other', profileName } : {});
      Object.assign(msg.payload, { deduplicationId: 'ev-1', devAddr: '01000001', fCnt: 7, fPort: 2, data: 'BgOBAAM=' });
      msg.payload.deviceInfo.applicationId = 'app-1';
      return msg;
    };
    const accepted = { outcome: 'accepted', status: 'accepted', observationId: 1, deviceDataId: 1, zoneDays: [], configQuery: null };

    pendingChecks.push((async () => {
      const calls = [];
      const log = [];
      const result = await executeFunctionNodeById('lorain-ingest-fn', lorainUplink('SenseCAP S2120'), {
        env: { CHIRPSTACK_PROFILE_LORAIN: 'profile-lorain' },
        scope: { osiLib: lorainRainLib(accepted, calls), osiDb: lorainTxDb(log) },
      });
      expectCondition(result === null && calls.length === 0 && log.length === 0,
        'LoRain ingest rejects non-LoRain profiles', 'LoRain ingest accepted a non-LoRain profile');
    })().catch((error) => fail(`failed to execute non-LoRain rejection fixture: ${error.message}`)));

    pendingChecks.push((async () => {
      const calls = [];
      const log = [];
      const result = await executeFunctionNodeById('lorain-ingest-fn', lorainUplink(), {
        env: { CHIRPSTACK_PROFILE_LORAIN: 'profile-lorain' },
        scope: { osiLib: lorainRainLib(accepted, calls), osiDb: lorainTxDb(log) },
      });
      const call = calls[0] || { uplink: {}, opts: {} };
      expectCondition(result === null && calls.length === 1 && call.t && call.t.scope === 'tx',
        'LoRain ingest runs osi-rain once inside the transaction and emits nothing', 'LoRain ingest did not run osi-rain once inside the transaction');
      expectCondition(JSON.stringify(log) === JSON.stringify(['BEGIN', 'COMMIT', 'CLOSE']),
        'LoRain ingest commits then closes its handle', `LoRain ingest transaction log ${JSON.stringify(log)}`);
      expectCondition(call.uplink.deveui === 'ABC123' && call.uplink.eventId === 'ev-1' && call.uplink.devAddr === '01000001'
        && call.uplink.fCnt === 7 && call.uplink.fPort === 2 && call.uplink.data === 'BgOBAAM=' && call.uplink.object.rain_tips_delta === 3
        && call.uplink.time === '2026-04-21T10:00:00.000Z' && call.uplink.applicationId === 'app-1',
        'LoRain ingest hands osi-rain the identity, session, payload and decoded object', `LoRain ingest uplink ${JSON.stringify(call.uplink)}`);
      expectCondition(call.opts.configQueryEnabled === false,
        'LoRain configuration query stays off by default', 'LoRain configuration query is on without OSI_LORAIN_CONFIG_QUERY=1');
    })().catch((error) => fail(`failed to execute LoRain ingest fixture: ${error.message}`)));

    pendingChecks.push((async () => {
      const errors = [];
      const log = [];
      const result = await executeFunctionNodeById('lorain-ingest-fn', lorainUplink(), {
        env: { CHIRPSTACK_PROFILE_LORAIN: 'profile-lorain' },
        scope: { osiLib: lorainRainLib(new Error('disk I/O error'), []), osiDb: lorainTxDb(log) },
        node: { error: (message) => errors.push(String(message)) },
      });
      expectCondition(result === null && JSON.stringify(log) === JSON.stringify(['BEGIN', 'ROLLBACK', 'CLOSE'])
        && errors.some((m) => m.includes('rolled back') && m.includes('disk I/O error')),
        'LoRain ingest failure rolls back, reports, and emits nothing', `LoRain ingest failure handling: ${JSON.stringify({ log, errors })}`);
    })().catch((error) => fail(`failed to execute LoRain ingest failure fixture: ${error.message}`)));

    pendingChecks.push((async () => {
      const calls = [];
      const query = { topic: 'application/app-1/device/abc123/command/down', payload: { devEui: 'abc123', confirmed: false, fPort: 2, data: 'AA==' } };
      const result = await executeFunctionNodeById('lorain-ingest-fn', lorainUplink(), {
        env: { CHIRPSTACK_PROFILE_LORAIN: 'profile-lorain', OSI_LORAIN_CONFIG_QUERY: '1' },
        scope: { osiLib: lorainRainLib({ ...accepted, configQuery: query }, calls), osiDb: lorainTxDb([]) },
      });
      expectCondition((calls[0] || { opts: {} }).opts.configQueryEnabled === true && result && result.topic === query.topic
        && result.payload === JSON.stringify(query.payload),
        'LoRain configuration query leaves the node only when enabled and after the commit', 'LoRain configuration query output is wrong');
    })().catch((error) => fail(`failed to execute LoRain configuration query fixture: ${error.message}`)));

    pendingChecks.push((async () => {
      const processedMsg = await executeFunctionNodeById(
        'strega-process-fn',
        {
          payload: {
            deviceInfo: {
              devEui: '70B3D57708000334',
              deviceProfileName: 'STREGA',
              deviceProfileId: 'strega-profile',
            },
            object: {
              Battery: 100,
              Valve: '0',
              Temperature: 125,
              Hygrometry: 100,
            },
            fPort: 4,
            time: '2026-04-22T00:00:00.000Z',
          },
        },
        {
          scope: {
            osiDb: createMockOsiDb((sql) => {
              if (sql.includes('SELECT type_id FROM devices')) {
                return [{ type_id: 'STREGA_VALVE' }];
              }
              return [];
            }),
          },
        }
      );
      const formatted = processedMsg.formattedData || {};
      expectEqual(formatted.batteryRaw, 100, 'STREGA process fixture preserves the raw battery value');
      expectEqual(formatted.batPct, 100, 'STREGA process fixture preserves the normalized battery percent');
      expectEqual(formatted.ambientTemperature, null, 'STREGA process fixture drops the sentinel ambient temperature');
      expectEqual(formatted.relativeHumidity, null, 'STREGA process fixture drops the sentinel relative humidity');
      expectEqual(formatted.currentState, 'CLOSED', 'STREGA process fixture preserves the valve state');
    })().catch((error) => {
      fail(`failed to execute STREGA process fixture: ${error.message}`);
    }));

    pendingChecks.push((async () => {
      const telemetryMsg = await executeFunctionNodeById(
        '8809bb5239dfb3d4',
        {
          payload: {
            deviceInfo: {
              devEui: '70B3D57708000334',
              deviceProfileName: 'STREGA',
              deviceProfileId: 'strega-profile',
            },
            object: {
              Battery: 100,
              Valve: '0',
              Temperature: 125,
              Hygrometry: 100,
            },
            time: '2026-04-22T00:00:00.000Z',
          },
        },
        {
          env: {
            DEVICE_EUI: '70B3D57708000334',
            CHIRPSTACK_PROFILE_STREGA: 'strega-profile',
          },
        }
      );
      const payload = JSON.parse(String(telemetryMsg && telemetryMsg.payload ? telemetryMsg.payload : '{}'));
      expectEqual(payload.battery_raw, 100, 'STREGA telemetry fixture preserves the raw battery value');
      expectEqual(payload.bat_pct, 100, 'STREGA telemetry fixture preserves the normalized battery percent');
      expectEqual(payload.ambient_temperature, null, 'STREGA telemetry fixture drops the sentinel ambient temperature');
      expectEqual(payload.relative_humidity, null, 'STREGA telemetry fixture drops the sentinel relative humidity');
      expectEqual(payload.current_state, 'CLOSED', 'STREGA telemetry fixture preserves the valve state');
    })().catch((error) => {
      fail(`failed to execute STREGA telemetry fixture: ${error.message}`);
    }));

    // S2120 measurement mapping and counter rules, now in osi-rain (moved from the
    // former Process S2120 node); behaviour on a real database:
    // scripts/test-s2120-rain-ingest.js and scripts/test-s2120-ingest-concurrency.js.
    {
      const rain = require(path.join(path.dirname(flowPath), 'node-red/osi-rain/index.js'));
      const parsed = rain.parseS2120Measurements(buildS2120Fixture().payload.object);
      expectEqual(parsed.rainGaugeCumulativeMm, 12.4, 'S2120 fixture maps measurement 4213 to cumulative rain');
      expectEqual(parsed.rainMmPerHour, 8.4, 'S2120 fixture keeps measurement 4113 as the reported rain intensity');
      expectEqual(parsed.windGustMps, 7.6, 'S2120 fixture maps measurement 4191 to wind gust, ignoring the 4213 (Rain Accumulation) distractor');
      expectEqual(parsed.batPct, 84, 'S2120 fixture maps measurement 4103 to battery percent');
      expectApprox(parsed.barometricPressureHpa, 1008.7, 0.000001, 'S2120 fixture normalizes pressure to hPa');
      const baseline = rain.deriveS2120Counter(null, 12.4, { hasBaseline: false });
      expectEqual(baseline.status, 'cumulative_baseline', 'S2120 fixture marks the first cumulative-rain sample as the counter baseline without fabricating a delta');
      expectEqual(baseline.deltaMm, null, 'S2120 first-sample fixture stores no rain increment');
      const valid = rain.deriveS2120Counter(10.0, 11.4, { intervalSeconds: 600 });
      expectEqual(valid.status, 'ok', 'S2120 fixture marks increasing cumulative rain as valid');
      expectApprox(valid.deltaMm, 1.4, 0.000001, 'S2120 fixture computes rain deltas from cumulative rain');
    }

    // s2120-ingest-fn's contract with osi-rain: only an S2120 opens a transaction, the
    // uplink it hands over, one transaction, nothing emitted, and a rollback that is
    // reported and forgets the cached counter-baseline marker.
    function s2120RainLib(result, calls) {
      return {
        require(name) {
          if (name !== 'rain') return { ok: false, error: 'unexpected module ' + name };
          return { ok: true, value: { async ingestS2120Uplink(t, uplink, opts) {
            calls.push({ t, uplink, opts });
            if (opts && opts.markerCache) opts.markerCache.set(uplink.deveui, '2026-04-21T09:00:00.000Z');
            if (result instanceof Error) throw result;
            return result;
          } } };
        },
      };
    }
    function s2120TxDb(log, typeId) {
      return { Database: class S2120TxDatabase {
        get(sql, params) { log.push('GET'); return Promise.resolve(typeId ? { type_id: typeId } : undefined); }
        transaction(fn) {
          log.push('BEGIN');
          return Promise.resolve().then(() => fn({ scope: 'tx' })).then(
            (value) => { log.push('COMMIT'); return value; },
            (error) => { log.push('ROLLBACK'); throw error; });
        }
        close(callback) { log.push('CLOSE'); if (callback) callback(); }
      } };
    }
    function s2120Context() {
      const store = new Map();
      return { store, get: (key) => store.get(key), set: (key, value) => store.set(key, value) };
    }
    const s2120Uplink = () => {
      const msg = buildS2120Fixture();
      Object.assign(msg.payload, { deduplicationId: 'ev-s1', devAddr: '01000002', fCnt: 9, fPort: 3, data: 'TAALAAAwcA==' });
      return msg;
    };
    const s2120Accepted = { outcome: 'accepted', status: 'accepted', observationId: 1, deviceDataId: 1, zoneDays: [], configQuery: null, rainDeltaStatus: 'ok', rainMmDelta: 1.4 };

    pendingChecks.push((async () => {
      const calls = [];
      const log = [];
      const result = await executeFunctionNodeById('s2120-ingest-fn', s2120Uplink(), {
        scope: { osiLib: s2120RainLib(s2120Accepted, calls), osiDb: s2120TxDb(log, 'DRAGINO_LSN50') },
      });
      expectCondition(result === null && calls.length === 0 && JSON.stringify(log) === JSON.stringify(['GET', 'CLOSE']),
        'S2120 ingest opens no transaction for another device type', `S2120 ingest handled another device type: ${JSON.stringify(log)}`);
    })().catch((error) => fail(`failed to execute non-S2120 rejection fixture: ${error.message}`)));

    pendingChecks.push((async () => {
      const calls = [];
      const log = [];
      const ctx = s2120Context();
      const result = await executeFunctionNodeById('s2120-ingest-fn', s2120Uplink(), {
        scope: { osiLib: s2120RainLib(s2120Accepted, calls), osiDb: s2120TxDb(log, 'SENSECAP_S2120') },
        context: ctx,
      });
      const call = calls[0] || { uplink: {}, opts: {} };
      expectCondition(result === null && calls.length === 1 && call.t && call.t.scope === 'tx',
        'S2120 ingest runs osi-rain once inside the transaction and emits nothing', 'S2120 ingest did not run osi-rain once inside the transaction');
      expectCondition(JSON.stringify(log) === JSON.stringify(['GET', 'BEGIN', 'COMMIT', 'CLOSE']),
        'S2120 ingest commits then closes its handle', `S2120 ingest transaction log ${JSON.stringify(log)}`);
      expectCondition(call.uplink.deveui === 'ABC123' && call.uplink.eventId === 'ev-s1' && call.uplink.devAddr === '01000002'
        && call.uplink.fCnt === 9 && call.uplink.fPort === 3 && call.uplink.data === 'TAALAAAwcA==' && call.uplink.time === '2026-04-21T10:00:00.000Z'
        && Array.isArray(call.uplink.object.messages),
        'S2120 ingest hands osi-rain the identity, session, payload and decoded object', `S2120 ingest uplink ${JSON.stringify(call.uplink)}`);
      expectCondition((ctx.store.get('s2120CounterBaseline') || {}).ABC123 === '2026-04-21T09:00:00.000Z',
        'S2120 ingest keeps the counter-baseline marker cache in node context', 'S2120 ingest did not keep the marker cache in node context');
    })().catch((error) => fail(`failed to execute S2120 ingest fixture: ${error.message}`)));

    pendingChecks.push((async () => {
      const errors = [];
      const log = [];
      const ctx = s2120Context();
      const result = await executeFunctionNodeById('s2120-ingest-fn', s2120Uplink(), {
        scope: { osiLib: s2120RainLib(new Error('disk I/O error'), []), osiDb: s2120TxDb(log, 'SENSECAP_S2120') },
        context: ctx,
        node: { error: (message) => errors.push(String(message)) },
      });
      expectCondition(result === null && JSON.stringify(log) === JSON.stringify(['GET', 'BEGIN', 'ROLLBACK', 'CLOSE'])
        && errors.some((m) => m.includes('rolled back') && m.includes('disk I/O error'))
        && !Object.prototype.hasOwnProperty.call(ctx.store.get('s2120CounterBaseline') || {}, 'ABC123'),
        'S2120 ingest failure rolls back, reports, forgets the cached marker and emits nothing', `S2120 ingest failure handling: ${JSON.stringify({ log, errors })}`);
    })().catch((error) => fail(`failed to execute S2120 ingest failure fixture: ${error.message}`)));
  }
}

function assertCommandRegistry(flows) {
    const registry = flows.find(n =>
        n.type === 'function' && n.name === 'Command Type Registry'
    );
    if (!registry) {
        throw new Error('Missing function node named "Command Type Registry"');
    }
    const required = [
        'OPEN_FOR_DURATION',
        'SET_STREGA_TIMED_ACTION',
        'CLOSE',
        'SET_CHAMELEON_CONFIG',
        'REGISTER_DEVICE',
        'REBOOT_DEVICE',
        'SET_SDI12_IDENTIFY',
    ];
    for (const cmd of required) {
        if (!registry.func.includes(cmd)) {
            throw new Error(`Command Type Registry missing entry: ${cmd}`);
        }
    }
    if (/['"]OPEN['"]\s*:/.test(registry.func)) {
        throw new Error('Command Type Registry must NOT contain indefinite "OPEN" key — only OPEN_FOR_DURATION');
    }
    console.log('  ok Command Type Registry node present with required entries');
}

// --- Build Heartbeat: fan_available through the shared fan helper ---
expectIncludesById('062a0f9bf66d9789', 'fan_available:', 'heartbeat payload includes fan_available field');
expectIncludesById('062a0f9bf66d9789', 'osiHealth.readFanState', 'heartbeat reads the fan through the shared fan helper');

// --- Fan Control API and SET_FAN: one applyFanSpeed in osi-health-helper ---
expectIncludes('Fan Control', "osiLib.require('health-helper')", 'loads the shared fan helper through osiLib');
expectIncludes('Fan Control', 'applyFanSpeed', 'sets the fan through the shared fan helper');
expectExcludes('Fan Control', 'pwm1_enable', 'keeps no sysfs fan writes of its own');
expectFileIncludes('osi-command-ingress/command-routing.js', fs.readFileSync(path.join(nodeRedRoot, 'osi-command-ingress', 'command-routing.js'), 'utf8'), 'applyFanSpeed', 'SET_FAN sets the fan through the shared fan helper');
expectFileIncludes('osi-health-helper', healthHelperSource, "'/pwm1_enable', '1'", 'a manual speed sets hwmon pwm1_enable to 1');
expectFileIncludes('osi-health-helper', healthHelperSource, "'/policy', 'user_space'", 'a manual speed takes thermal_zone0 out of the governor loop through the user_space policy');
expectFileIncludes('osi-health-helper', healthHelperSource, 'manual_unsupported', 'a kernel without user_space refuses a manual speed explicitly');
expectFileIncludes('osi-health-helper', healthHelperSource, "'/policy', 'step_wise'", 'handing the fan back restores the step_wise policy');
expectFileIncludes('osi-health-helper', healthHelperSource, "'/mode', 'enabled'", 'handing the fan back re-enables thermal_zone0');
expectFileIncludes('osi-health-helper', healthHelperSource, 'enforceThermalSafety', 'the health tick restores kernel thermal control at the restore threshold');
if (/'\/mode',\s*'disabled'/.test(healthHelperSource)) throw new Error('osi-health-helper must never write thermal_zone0 mode=disabled: a disabled zone runs no trips, the critical one included');
console.log('  ok osi-health-helper never writes thermal_zone0 mode=disabled');

// --- Route Command SET_SDI12_IDENTIFY: dispatches into the existing
// sdi12-identify-trigger-fn machinery (wave 3, osi-server main issues this as
// a cloud pending command; the edge dispatcher had no case for it before,
// so it queued and aged out). Deep functional round-trip coverage (downlink
// bytes + SUCCESS/FAILED ack) lives in test-sdi12-recipe-flow.js.
expectWireById('934bf2bc19a8ce22', 'd4b7fd0b0422426f', 'SET_SDI12_IDENTIFY routes to its link-out into the sdi12-identify machinery');
expectIncludesById('934bf2bc19a8ce22', "commandType === 'SET_SDI12_IDENTIFY'", 'Route Command has a SET_SDI12_IDENTIFY case');
expectIncludesById('4f4a765f36cee6f3', "commandType === 'SET_SDI12_IDENTIFY'", 'Build UPDATE SQL acks SET_SDI12_IDENTIFY');
// Structural link-out -> link-in wiring (link nodes use `links`, not `wires`,
// so the direct target isn't checkable via expectWireById) is covered by
// test-sdi12-recipe-flow.js's "Route Command wires SET_SDI12_IDENTIFY..." test.

Promise.all(pendingChecks).finally(() => {
  if (!process.exitCode) {
    console.log('Sync flow verification passed');
  }

  // Profile parity (bcm2709 ↔ bcm2712)
  const { spawnSync } = require('child_process');
  const liveIdentityResult = spawnSync(
    process.execPath,
    [path.resolve(__dirname, 'verify-live-gateway-identity.js')],
    { stdio: 'inherit' }
  );
  if (liveIdentityResult.status !== 0) {
    console.error('verify-live-gateway-identity.js failed');
    process.exitCode = liveIdentityResult.status || 1;
  }

  const parityResult = spawnSync(
    process.execPath,
    [path.resolve(__dirname, 'verify-profile-parity.js')],
    { stdio: 'inherit' }
  );
  if (parityResult.status !== 0) {
    console.error('verify-profile-parity.js failed');
    process.exitCode = parityResult.status || 1;
  }
  if (process.exitCode) {
    console.error('FAILED: sync flow verification (exit ' + process.exitCode + ') - see FAIL lines above');
  }
});
