#!/usr/bin/env node

const assert = require('assert');
const fs = require('fs');
const path = require('path');
const vm = require('vm');

const codecPath = path.join(
  __dirname,
  '..',
  'conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/codecs/dragino_lsn50_im6_decoder.js'
);

const source = fs.readFileSync(codecPath, 'utf8');
assert.strictEqual(
  fs.readFileSync(codecPath.replace('_bcm2712/', '_bcm2709/'), 'utf8'),
  source,
  'IM6 qualification decoder matches across both profiles'
);
const sandbox = {};
vm.createContext(sandbox);
vm.runInContext(source, sandbox, { filename: codecPath });

assert.strictEqual(typeof sandbox.decodeUplink, 'function', 'decodeUplink is exported');

function decode(bytes) {
  return sandbox.decodeUplink({ fPort: 2, bytes }).data;
}

const stockMod3Frame = [
  0x03, 0xf2, // ADC CH0 = 1.010 V
  0x07, 0xe4, // ADC CH1 = 2.020 V
  0x0b, 0xd6, // ADC CH4 = 3.030 V
  0x08,       // mode code 2 => stock Work_mode "3ADC+IIC"
  0x12, 0x34, // BH1750 illumination = 0x1234
  0x00, 0x00, // no SHT sample present
  0x21        // stock battery = 3.3 V
];

const stock = decode(stockMod3Frame);
assert.strictEqual(stock.Work_mode, '3ADC+IIC');
assert.strictEqual(stock.BatV, 3.3);
assert.strictEqual(stock.ADC_CH0V, 1.01);
assert.strictEqual(stock.ADC_CH1V, 2.02);
assert.strictEqual(stock.ADC_CH4V, 3.03);
assert.strictEqual(stock.Illum, 0x1234);
assert.strictEqual(stock.Chameleon_Payload_Version, undefined);

const chameleonFrame = [
  0x03, 0xf2, // ADC PA0 = 1010 mV
  0x07, 0xe4, // ADC PA1 = 2020 mV
  0x0b, 0xd6, // ADC PA4 = 3030 mV
  0x08,       // stock status/mode byte, mode code 2
  0x21,       // battery / 100 = 3.3 V
  0x01,       // Chameleon payload version
  0x00,       // Chameleon status flags
  0x07, 0xc3, // soil temperature = 19.87 C
  0x00, 0x00, 0x04, 0x4c, // R1 compensated = 1100 ohm
  0x00, 0x00, 0x27, 0x74, // R2 compensated = 10100 ohm
  0x00, 0x01, 0x8b, 0x50, // R3 compensated = 101200 ohm
  0x00, 0x00, 0x04, 0xb0, // R1 raw = 1200 ohm
  0x00, 0x00, 0x27, 0xd8, // R2 raw = 10200 ohm
  0x00, 0x01, 0x8f, 0x38, // R3 raw = 102200 ohm
  0x28, 0x6d, 0x6a, 0xdb, 0x0f, 0x00, 0x00, 0xf1
];

const chameleon = decode(chameleonFrame);
assert.strictEqual(chameleon.Work_mode, '3ADC+IIC');
assert.strictEqual(chameleon.BatV, 3.3);
assert.strictEqual(chameleon.ADC_CH0V, 1.01);
assert.strictEqual(chameleon.ADC_CH1V, 2.02);
assert.strictEqual(chameleon.ADC_CH4V, 3.03);
assert.strictEqual(chameleon.Illum, undefined);
assert.strictEqual(chameleon.TempC_SHT, undefined);
assert.strictEqual(chameleon.Hum_SHT, undefined);
assert.strictEqual(chameleon.Chameleon_Payload_Version, 1);
assert.strictEqual(chameleon.Chameleon_Status_Flags, 0);
assert.strictEqual(chameleon.Chameleon_I2C_Missing, false);
assert.strictEqual(chameleon.Chameleon_Timeout, false);
assert.strictEqual(chameleon.Chameleon_Temp_Fault, false);
assert.strictEqual(chameleon.Chameleon_ID_Fault, false);
assert.strictEqual(chameleon.Chameleon_CH1_Open, false);
assert.strictEqual(chameleon.Chameleon_CH2_Open, false);
assert.strictEqual(chameleon.Chameleon_CH3_Open, false);
assert.strictEqual(chameleon.Chameleon_TempC, 19.87);
assert.strictEqual(chameleon.Chameleon_R1_Ohm_Comp, 1100);
assert.strictEqual(chameleon.Chameleon_R2_Ohm_Comp, 10100);
assert.strictEqual(chameleon.Chameleon_R3_Ohm_Comp, 101200);
assert.strictEqual(chameleon.Chameleon_R1_Ohm_Raw, 1200);
assert.strictEqual(chameleon.Chameleon_R2_Ohm_Raw, 10200);
assert.strictEqual(chameleon.Chameleon_R3_Ohm_Raw, 102200);
assert.strictEqual(chameleon.Chameleon_Array_ID, '286D6ADB0F0000F1');

const chameleonV2Frame = [
  0x03, 0xf2,
  0x07, 0xe4,
  0x0b, 0xd6,
  0x08,
  0x21,
  0x02,
  0x00,
  0x07, 0xc3,
  0x00, 0x00, 0x04, 0x4c,
  0x00, 0x00, 0x27, 0x74,
  0x00, 0x01, 0x8b, 0x50,
  0x28, 0x6d, 0x6a, 0xdb, 0x0f, 0x00, 0x00, 0xf1
];

const chameleonV2 = decode(chameleonV2Frame);
assert.strictEqual(chameleonV2.Work_mode, '3ADC+IIC');
assert.strictEqual(chameleonV2.BatV, 3.3);
assert.strictEqual(chameleonV2.ADC_CH0V, 1.01);
assert.strictEqual(chameleonV2.ADC_CH1V, 2.02);
assert.strictEqual(chameleonV2.ADC_CH4V, 3.03);
assert.strictEqual(chameleonV2.Chameleon_Payload_Version, 2);
assert.strictEqual(chameleonV2.Chameleon_Status_Flags, 0);
assert.strictEqual(chameleonV2.Chameleon_Data_Invalid, false);
assert.strictEqual(chameleonV2.Chameleon_I2C_Missing, undefined);
assert.strictEqual(chameleonV2.Chameleon_Timeout, undefined);
assert.strictEqual(chameleonV2.Chameleon_TempC, 19.87);
assert.strictEqual(chameleonV2.Chameleon_R1_Ohm_Comp, 1100);
assert.strictEqual(chameleonV2.Chameleon_R2_Ohm_Comp, 10100);
assert.strictEqual(chameleonV2.Chameleon_R3_Ohm_Comp, 101200);
assert.strictEqual(chameleonV2.Chameleon_R1_Ohm_Raw, undefined);
assert.strictEqual(chameleonV2.Chameleon_R2_Ohm_Raw, undefined);
assert.strictEqual(chameleonV2.Chameleon_R3_Ohm_Raw, undefined);
assert.strictEqual(chameleonV2.Chameleon_Array_ID, '286D6ADB0F0000F1');

const chameleonV2FaultFrame = chameleonV2Frame.slice();
chameleonV2FaultFrame[9] = 0x07;
for (let i = 10; i < chameleonV2FaultFrame.length; i += 1) {
  chameleonV2FaultFrame[i] = 0x00;
}
const chameleonV2Fault = decode(chameleonV2FaultFrame);
assert.strictEqual(chameleonV2Fault.Chameleon_Payload_Version, 2);
assert.strictEqual(chameleonV2Fault.Chameleon_Status_Flags, 0x07);
assert.strictEqual(chameleonV2Fault.Chameleon_Data_Invalid, true);
assert.strictEqual(chameleonV2Fault.Chameleon_Temp_Fault, true);
assert.strictEqual(chameleonV2Fault.Chameleon_ID_Fault, true);
assert.strictEqual(chameleonV2Fault.Chameleon_CH1_Open, null);
assert.strictEqual(chameleonV2Fault.Chameleon_CH2_Open, null);
assert.strictEqual(chameleonV2Fault.Chameleon_CH3_Open, null);
assert.strictEqual(chameleonV2Fault.Chameleon_TempC, 'NULL');
assert.strictEqual(chameleonV2Fault.Chameleon_R1_Ohm_Comp, 'NULL');
assert.strictEqual(chameleonV2Fault.Chameleon_Array_ID, 'NULL');

const chameleonV2OpenFrame = chameleonV2Frame.slice();
chameleonV2OpenFrame.splice(12, 4, 0x00, 0x98, 0x96, 0x80);
const chameleonV2Open = decode(chameleonV2OpenFrame);
assert.strictEqual(chameleonV2Open.Chameleon_CH1_Open, true);
assert.strictEqual(chameleonV2Open.Chameleon_CH2_Open, false);
assert.strictEqual(chameleonV2Open.Chameleon_R1_Ohm_Comp, 'NULL');
assert.strictEqual(chameleonV2Open.Chameleon_R2_Ohm_Comp, 10100);

const faultFrame = chameleonFrame.slice();
faultFrame[9] = 0x07; // I2C missing + timeout + temperature fault
for (let i = 10; i < faultFrame.length; i += 1) {
  faultFrame[i] = 0x00;
}

const fault = decode(faultFrame);
assert.strictEqual(fault.Chameleon_Status_Flags, 0x07);
assert.strictEqual(fault.Chameleon_I2C_Missing, true);
assert.strictEqual(fault.Chameleon_Timeout, true);
assert.strictEqual(fault.Chameleon_Temp_Fault, true);
assert.strictEqual(fault.Chameleon_TempC, 'NULL');
assert.strictEqual(fault.Chameleon_R1_Ohm_Comp, 'NULL');
assert.strictEqual(fault.Chameleon_R1_Ohm_Raw, 'NULL');
assert.strictEqual(fault.Chameleon_Array_ID, 'NULL');

const missingOnlyFrame = chameleonFrame.slice();
missingOnlyFrame[9] = 0x01; // I2C missing, no temperature fault bit
for (let i = 10; i < missingOnlyFrame.length; i += 1) {
  missingOnlyFrame[i] = 0x00;
}

const missingOnly = decode(missingOnlyFrame);
assert.strictEqual(missingOnly.Chameleon_Status_Flags, 0x01);
assert.strictEqual(missingOnly.Chameleon_Temp_Fault, false);
assert.strictEqual(missingOnly.Chameleon_TempC, 'NULL');
assert.strictEqual(missingOnly.Chameleon_R1_Ohm_Comp, 'NULL');
assert.strictEqual(missingOnly.Chameleon_R2_Ohm_Comp, 'NULL');
assert.strictEqual(missingOnly.Chameleon_R3_Ohm_Comp, 'NULL');
assert.strictEqual(missingOnly.Chameleon_R1_Ohm_Raw, 'NULL');
assert.strictEqual(missingOnly.Chameleon_R2_Ohm_Raw, 'NULL');
assert.strictEqual(missingOnly.Chameleon_R3_Ohm_Raw, 'NULL');
assert.strictEqual(missingOnly.Chameleon_Array_ID, 'NULL');

const openFrame = chameleonFrame.slice();
openFrame[9] = 0x10; // CH1 open
openFrame.splice(12, 4, 0x00, 0x98, 0x96, 0x80); // R1 compensated = 10000000 ohm

const open = decode(openFrame);
assert.strictEqual(open.Chameleon_CH1_Open, true);
assert.strictEqual(open.Chameleon_CH2_Open, false);
assert.strictEqual(open.Chameleon_R1_Ohm_Comp, 'NULL');
assert.strictEqual(open.Chameleon_R1_Ohm_Raw, 'NULL');
assert.strictEqual(open.Chameleon_R2_Ohm_Comp, 10100);
assert.strictEqual(open.Chameleon_R2_Ohm_Raw, 10200);

const dryConnectedFrame = chameleonFrame.slice();
dryConnectedFrame[9] = 0x00;
dryConnectedFrame.splice(24, 4, 0x00, 0x98, 0x96, 0x7f); // 9999999
dryConnectedFrame.splice(28, 4, 0x00, 0x98, 0x96, 0x7f);
dryConnectedFrame.splice(32, 4, 0x00, 0x98, 0x96, 0x7f);
const dryConnected = decode(dryConnectedFrame);
assert.strictEqual(dryConnected.Chameleon_CH1_Open, false);
assert.strictEqual(dryConnected.Chameleon_CH2_Open, false);
assert.strictEqual(dryConnected.Chameleon_CH3_Open, false);
assert.strictEqual(dryConnected.Chameleon_R1_Ohm_Raw, 9999999);
assert.strictEqual(dryConnected.Chameleon_R2_Ohm_Raw, 9999999);
assert.strictEqual(dryConnected.Chameleon_R3_Ohm_Raw, 9999999);

// ---- V1/V2 snapshots, captured from the decoder before V3 support was added.
const V1V2_SNAPSHOT = {
  "v1_healthy": {
    "Digital_IStatus": "L",
    "EXTI_Trigger": "FALSE",
    "Door_status": "OPEN",
    "Work_mode": "3ADC+IIC",
    "ADC_CH0V": 1.01,
    "ADC_CH1V": 2.02,
    "ADC_CH4V": 3.03,
    "BatV": 3.3,
    "Chameleon_Payload_Version": 1,
    "Chameleon_Status_Flags": 0,
    "Chameleon_I2C_Missing": false,
    "Chameleon_Timeout": false,
    "Chameleon_Temp_Fault": false,
    "Chameleon_ID_Fault": false,
    "Chameleon_CH1_Open": false,
    "Chameleon_CH2_Open": false,
    "Chameleon_CH3_Open": false,
    "Chameleon_TempC": 19.87,
    "Chameleon_R1_Ohm_Comp": 1100,
    "Chameleon_R2_Ohm_Comp": 10100,
    "Chameleon_R3_Ohm_Comp": 101200,
    "Chameleon_R1_Ohm_Raw": 1200,
    "Chameleon_R2_Ohm_Raw": 10200,
    "Chameleon_R3_Ohm_Raw": 102200,
    "Chameleon_Array_ID": "286D6ADB0F0000F1",
    "Node_type": "LSN50"
  },
  "v1_9999999": {
    "Digital_IStatus": "L",
    "EXTI_Trigger": "FALSE",
    "Door_status": "OPEN",
    "Work_mode": "3ADC+IIC",
    "ADC_CH0V": 1.01,
    "ADC_CH1V": 2.02,
    "ADC_CH4V": 3.03,
    "BatV": 3.3,
    "Chameleon_Payload_Version": 1,
    "Chameleon_Status_Flags": 0,
    "Chameleon_I2C_Missing": false,
    "Chameleon_Timeout": false,
    "Chameleon_Temp_Fault": false,
    "Chameleon_ID_Fault": false,
    "Chameleon_CH1_Open": false,
    "Chameleon_CH2_Open": false,
    "Chameleon_CH3_Open": false,
    "Chameleon_TempC": 19.87,
    "Chameleon_R1_Ohm_Comp": 9999999,
    "Chameleon_R2_Ohm_Comp": 9999999,
    "Chameleon_R3_Ohm_Comp": 9999999,
    "Chameleon_R1_Ohm_Raw": 9999999,
    "Chameleon_R2_Ohm_Raw": 9999999,
    "Chameleon_R3_Ohm_Raw": 9999999,
    "Chameleon_Array_ID": "286D6ADB0F0000F1",
    "Node_type": "LSN50"
  },
  "v1_ch1open": {
    "Digital_IStatus": "L",
    "EXTI_Trigger": "FALSE",
    "Door_status": "OPEN",
    "Work_mode": "3ADC+IIC",
    "ADC_CH0V": 1.01,
    "ADC_CH1V": 2.02,
    "ADC_CH4V": 3.03,
    "BatV": 3.3,
    "Chameleon_Payload_Version": 1,
    "Chameleon_Status_Flags": 16,
    "Chameleon_I2C_Missing": false,
    "Chameleon_Timeout": false,
    "Chameleon_Temp_Fault": false,
    "Chameleon_ID_Fault": false,
    "Chameleon_CH1_Open": true,
    "Chameleon_CH2_Open": false,
    "Chameleon_CH3_Open": false,
    "Chameleon_TempC": 19.87,
    "Chameleon_R1_Ohm_Comp": "NULL",
    "Chameleon_R2_Ohm_Comp": 10100,
    "Chameleon_R3_Ohm_Comp": 101200,
    "Chameleon_R1_Ohm_Raw": "NULL",
    "Chameleon_R2_Ohm_Raw": 10200,
    "Chameleon_R3_Ohm_Raw": 102200,
    "Chameleon_Array_ID": "286D6ADB0F0000F1",
    "Node_type": "LSN50"
  },
  "v1_fault": {
    "Digital_IStatus": "L",
    "EXTI_Trigger": "FALSE",
    "Door_status": "OPEN",
    "Work_mode": "3ADC+IIC",
    "ADC_CH0V": 1.01,
    "ADC_CH1V": 2.02,
    "ADC_CH4V": 3.03,
    "BatV": 3.3,
    "Chameleon_Payload_Version": 1,
    "Chameleon_Status_Flags": 7,
    "Chameleon_I2C_Missing": true,
    "Chameleon_Timeout": true,
    "Chameleon_Temp_Fault": true,
    "Chameleon_ID_Fault": false,
    "Chameleon_CH1_Open": false,
    "Chameleon_CH2_Open": false,
    "Chameleon_CH3_Open": false,
    "Chameleon_TempC": "NULL",
    "Chameleon_R1_Ohm_Comp": "NULL",
    "Chameleon_R2_Ohm_Comp": "NULL",
    "Chameleon_R3_Ohm_Comp": "NULL",
    "Chameleon_R1_Ohm_Raw": "NULL",
    "Chameleon_R2_Ohm_Raw": "NULL",
    "Chameleon_R3_Ohm_Raw": "NULL",
    "Chameleon_Array_ID": "NULL",
    "Node_type": "LSN50"
  },
  "v2_healthy": {
    "Digital_IStatus": "L",
    "EXTI_Trigger": "FALSE",
    "Door_status": "OPEN",
    "Work_mode": "3ADC+IIC",
    "ADC_CH0V": 1.01,
    "ADC_CH1V": 2.02,
    "ADC_CH4V": 3.03,
    "BatV": 3.3,
    "Chameleon_Payload_Version": 2,
    "Chameleon_Status_Flags": 0,
    "Chameleon_Data_Invalid": false,
    "Chameleon_Temp_Fault": false,
    "Chameleon_ID_Fault": false,
    "Chameleon_CH1_Open": false,
    "Chameleon_CH2_Open": false,
    "Chameleon_CH3_Open": false,
    "Chameleon_TempC": 19.87,
    "Chameleon_R1_Ohm_Comp": 1100,
    "Chameleon_R2_Ohm_Comp": 10100,
    "Chameleon_R3_Ohm_Comp": 101200,
    "Chameleon_Array_ID": "286D6ADB0F0000F1",
    "Node_type": "LSN50"
  },
  "v2_9999999": {
    "Digital_IStatus": "L",
    "EXTI_Trigger": "FALSE",
    "Door_status": "OPEN",
    "Work_mode": "3ADC+IIC",
    "ADC_CH0V": 1.01,
    "ADC_CH1V": 2.02,
    "ADC_CH4V": 3.03,
    "BatV": 3.3,
    "Chameleon_Payload_Version": 2,
    "Chameleon_Status_Flags": 0,
    "Chameleon_Data_Invalid": false,
    "Chameleon_Temp_Fault": false,
    "Chameleon_ID_Fault": false,
    "Chameleon_CH1_Open": false,
    "Chameleon_CH2_Open": false,
    "Chameleon_CH3_Open": false,
    "Chameleon_TempC": 19.87,
    "Chameleon_R1_Ohm_Comp": 9999999,
    "Chameleon_R2_Ohm_Comp": 9999999,
    "Chameleon_R3_Ohm_Comp": 9999999,
    "Chameleon_Array_ID": "286D6ADB0F0000F1",
    "Node_type": "LSN50"
  },
  "v2_open": {
    "Digital_IStatus": "L",
    "EXTI_Trigger": "FALSE",
    "Door_status": "OPEN",
    "Work_mode": "3ADC+IIC",
    "ADC_CH0V": 1.01,
    "ADC_CH1V": 2.02,
    "ADC_CH4V": 3.03,
    "BatV": 3.3,
    "Chameleon_Payload_Version": 2,
    "Chameleon_Status_Flags": 0,
    "Chameleon_Data_Invalid": false,
    "Chameleon_Temp_Fault": false,
    "Chameleon_ID_Fault": false,
    "Chameleon_CH1_Open": true,
    "Chameleon_CH2_Open": false,
    "Chameleon_CH3_Open": false,
    "Chameleon_TempC": 19.87,
    "Chameleon_R1_Ohm_Comp": "NULL",
    "Chameleon_R2_Ohm_Comp": 10100,
    "Chameleon_R3_Ohm_Comp": 101200,
    "Chameleon_Array_ID": "286D6ADB0F0000F1",
    "Node_type": "LSN50"
  },
  "v2_fault": {
    "Digital_IStatus": "L",
    "EXTI_Trigger": "FALSE",
    "Door_status": "OPEN",
    "Work_mode": "3ADC+IIC",
    "ADC_CH0V": 1.01,
    "ADC_CH1V": 2.02,
    "ADC_CH4V": 3.03,
    "BatV": 3.3,
    "Chameleon_Payload_Version": 2,
    "Chameleon_Status_Flags": 7,
    "Chameleon_Data_Invalid": true,
    "Chameleon_Temp_Fault": true,
    "Chameleon_ID_Fault": true,
    "Chameleon_CH1_Open": null,
    "Chameleon_CH2_Open": null,
    "Chameleon_CH3_Open": null,
    "Chameleon_TempC": "NULL",
    "Chameleon_R1_Ohm_Comp": "NULL",
    "Chameleon_R2_Ohm_Comp": "NULL",
    "Chameleon_R3_Ohm_Comp": "NULL",
    "Chameleon_Array_ID": "NULL",
    "Node_type": "LSN50"
  }
};

const SNAP_PREFIX = [0x03, 0xf2, 0x07, 0xe4, 0x0b, 0xd6, 0x08, 0x21];
const SNAP_ID = [0x28, 0x6d, 0x6a, 0xdb, 0x0f, 0x00, 0x00, 0xf1];
function be32(n) { return [(n >>> 24) & 255, (n >>> 16) & 255, (n >>> 8) & 255, n & 255]; }
function snapV1(flags, comp, raw) {
  return SNAP_PREFIX.concat([1, flags, 0x07, 0xc3], comp.flatMap(be32), raw.flatMap(be32), SNAP_ID);
}
function snapV2(flags, comp) {
  return SNAP_PREFIX.concat([2, flags, 0x07, 0xc3], comp.flatMap(be32), SNAP_ID);
}
const OPEN_VALUE = 9999999;
const snapCases = {
  v1_healthy: snapV1(0, [1100, 10100, 101200], [1200, 10200, 102200]),
  v1_9999999: snapV1(0, [OPEN_VALUE, OPEN_VALUE, OPEN_VALUE], [OPEN_VALUE, OPEN_VALUE, OPEN_VALUE]),
  v1_ch1open: snapV1(0x10, [10000000, 10100, 101200], [1200, 10200, 102200]),
  v1_fault: snapV1(7, [0, 0, 0], [0, 0, 0]),
  v2_healthy: snapV2(0, [1100, 10100, 101200]),
  v2_9999999: snapV2(0, [OPEN_VALUE, OPEN_VALUE, OPEN_VALUE]),
  v2_open: snapV2(0, [10000000, 10100, 101200]),
  v2_fault: snapV2(7, [0, 0, 0])
};
// v1 9999999 unchanged, v2 9999999 unchanged, v1/v2 snapshots identical
Object.keys(snapCases).forEach((name) => {
  assert.strictEqual(JSON.stringify(decode(snapCases[name])), JSON.stringify(V1V2_SNAPSHOT[name]), 'snapshot ' + name);
});
assert.strictEqual(decode(snapCases.v1_9999999).Chameleon_R1_Ohm_Comp, OPEN_VALUE, 'v1 9999999 unchanged');
assert.strictEqual(decode(snapCases.v2_9999999).Chameleon_R2_Ohm_Comp, OPEN_VALUE, 'v2 9999999 unchanged');

// ---- V3 (VIA IM6) frames.
// V3_HEALTHY_R2_OPEN is the shared healthy vector: the Chameleon firmware task
// copies these exact 41 bytes into its own tests. Keep it a single constant.
// Flags 0x20 = CH2_OPEN: the firmware encoder derives the open bits from the values.
// Layout: 0-7 stock prefix, 8 version 3, 9 flags, 10-11 temp x100, 12-20 comp R1-R3 (u24),
// 21-29 raw R1-R3 (u24), 30-37 array ID, 38 IM6 status, 39-40 reference ohm (u16, 0xFFFF = not read).
const V3_HEALTHY_R2_OPEN = [
  0x03, 0xf2, 0x07, 0xe4, 0x0b, 0xd6, 0x08, 0x21,
  0x03,
  0x20,
  0x07, 0xc3,
  0x00, 0x04, 0x4c,
  0x98, 0x96, 0x7f,
  0x01, 0x8b, 0x50,
  0x00, 0x04, 0xb0,
  0x98, 0x96, 0x7f,
  0x01, 0x8f, 0x38,
  0x28, 0x6d, 0x6a, 0xdb, 0x0f, 0x00, 0x00, 0xf1,
  0x07,
  0x27, 0x10
];
assert.strictEqual(V3_HEALTHY_R2_OPEN.length, 41);

function v3(mods) {
  const f = V3_HEALTHY_R2_OPEN.slice();
  Object.keys(mods).forEach((k) => { f[Number(k)] = mods[k]; });
  return f;
}
function u24(n) { return [(n >>> 16) & 255, (n >>> 8) & 255, n & 255]; }
function put(frame, offset, bytes) {
  bytes.forEach((b, i) => { frame[offset + i] = b; });
  return frame;
}

const v3Healthy = decode(V3_HEALTHY_R2_OPEN);
assert.strictEqual(v3Healthy.Work_mode, '3ADC+IIC');
assert.strictEqual(v3Healthy.BatV, 3.3);
assert.strictEqual(v3Healthy.Illum, undefined);
assert.strictEqual(v3Healthy.Chameleon_Payload_Version, 3);
assert.strictEqual(v3Healthy.Chameleon_Status_Flags, 0x20);
assert.strictEqual(v3Healthy.Chameleon_I2C_Missing, false);
assert.strictEqual(v3Healthy.Chameleon_Timeout, false);
assert.strictEqual(v3Healthy.Chameleon_Temp_Fault, false);
assert.strictEqual(v3Healthy.Chameleon_ID_Fault, false);
assert.strictEqual(v3Healthy.Chameleon_Data_Invalid, false);
assert.strictEqual(v3Healthy.Chameleon_CH1_Open, false);
assert.strictEqual(v3Healthy.Chameleon_CH2_Open, true);
assert.strictEqual(v3Healthy.Chameleon_CH3_Open, false);
assert.strictEqual(v3Healthy.Chameleon_TempC, 19.87);
assert.strictEqual(v3Healthy.Chameleon_R1_Ohm_Comp, 1100);
assert.strictEqual(v3Healthy.Chameleon_R2_Ohm_Comp, 'NULL');
assert.strictEqual(v3Healthy.Chameleon_R3_Ohm_Comp, 101200);
assert.strictEqual(v3Healthy.Chameleon_R1_Ohm_Raw, 1200);
assert.strictEqual(v3Healthy.Chameleon_R2_Ohm_Raw, 'NULL');
assert.strictEqual(v3Healthy.Chameleon_R3_Ohm_Raw, 102200);
assert.strictEqual(v3Healthy.Chameleon_Array_ID, '286D6ADB0F0000F1');
assert.strictEqual(v3Healthy.Chameleon_Module_Status, 0x07);
assert.strictEqual(v3Healthy.Chameleon_Ref_Ohm, 10000);
assert.strictEqual(v3Healthy.Chameleon_Ref_OK, true);

// Decoder regression: a frame whose flags byte is zero (flag not set by the sender)
// still reads R2 as open from the value alone.
const v3ZeroFlag = decode(v3({ 9: 0x00 }));
assert.strictEqual(v3ZeroFlag.Chameleon_Status_Flags, 0);
assert.strictEqual(v3ZeroFlag.Chameleon_CH2_Open, true, 'open detected from value although flag unset');
assert.strictEqual(v3ZeroFlag.Chameleon_R2_Ohm_Comp, 'NULL');
assert.strictEqual(v3ZeroFlag.Chameleon_R2_Ohm_Raw, 'NULL');
assert.strictEqual(v3ZeroFlag.Chameleon_R1_Ohm_Comp, 1100);
assert.strictEqual(v3ZeroFlag.Chameleon_R3_Ohm_Comp, 101200);

// v3 partial open (comp): R2 comp is 9999999, R2 raw is finite. Flags byte 0: the open is
// detected from the value, not inherited from the healthy fixture's CH2_OPEN bit.
const v3OpenComp = decode(put(v3({ 9: 0x00 }), 24, u24(5000)));
assert.strictEqual(v3OpenComp.Chameleon_CH2_Open, true);
assert.strictEqual(v3OpenComp.Chameleon_R2_Ohm_Comp, 'NULL');
assert.strictEqual(v3OpenComp.Chameleon_R2_Ohm_Raw, 'NULL');
assert.strictEqual(v3OpenComp.Chameleon_R1_Ohm_Comp, 1100);

// v3 partial open (raw only): raw reaches the open value, compensated is finite. Flags byte 0.
const v3OpenRaw = decode(put(put(v3({ 9: 0x00 }), 15, u24(10100)), 24, u24(OPEN_VALUE)));
assert.strictEqual(v3OpenRaw.Chameleon_CH2_Open, true);
assert.strictEqual(v3OpenRaw.Chameleon_R2_Ohm_Comp, 'NULL');
assert.strictEqual(v3OpenRaw.Chameleon_R2_Ohm_Raw, 'NULL');
assert.strictEqual(v3OpenRaw.Chameleon_R3_Ohm_Comp, 101200);

// v3 flag-open: CH1_OPEN flag with finite values still nulls CH1
const v3FlagOpen = decode(v3({ 9: 0x10 }));
assert.strictEqual(v3FlagOpen.Chameleon_CH1_Open, true);
assert.strictEqual(v3FlagOpen.Chameleon_R1_Ohm_Comp, 'NULL');
assert.strictEqual(v3FlagOpen.Chameleon_R1_Ohm_Raw, 'NULL');

// v3 probe not ok: status bit0 (FRESH) set, bit1 (PROBE_OK) clear => temp and ID faults
const v3Probe = decode(v3({ 38: 0x01 }));
assert.strictEqual(v3Probe.Chameleon_Temp_Fault, true);
assert.strictEqual(v3Probe.Chameleon_ID_Fault, true);
assert.strictEqual(v3Probe.Chameleon_TempC, 'NULL');
assert.strictEqual(v3Probe.Chameleon_Array_ID, 'NULL');
assert.strictEqual(v3Probe.Chameleon_Data_Invalid, false);
assert.strictEqual(v3Probe.Chameleon_R1_Ohm_Comp, 1100);
assert.strictEqual(v3Probe.Chameleon_Module_Status, 0x01);

// v3 ref drift
const v3Drift = decode(v3({ 39: 0x27, 40: 0x74 }));
assert.strictEqual(v3Drift.Chameleon_Ref_Ohm, 10100);
assert.strictEqual(v3Drift.Chameleon_Ref_OK, false);
assert.strictEqual(v3Drift.Chameleon_Data_Invalid, false);
assert.strictEqual(v3Drift.Chameleon_R1_Ohm_Comp, 1100);
assert.strictEqual(v3Drift.Chameleon_R3_Ohm_Raw, 102200);

// v3 ref gross
const v3Gross = decode(v3({ 39: 0x2a, 40: 0xf8 }));
assert.strictEqual(v3Gross.Chameleon_Ref_Ohm, 11000);
assert.strictEqual(v3Gross.Chameleon_Ref_OK, false);
assert.strictEqual(v3Gross.Chameleon_Data_Invalid, true);
assert.strictEqual(v3Gross.Chameleon_R1_Ohm_Comp, 'NULL');
assert.strictEqual(v3Gross.Chameleon_R3_Ohm_Comp, 'NULL');
assert.strictEqual(v3Gross.Chameleon_R1_Ohm_Raw, 'NULL');
assert.strictEqual(v3Gross.Chameleon_Array_ID, 'NULL');

// v3 ref not read
const v3NoRef = decode(v3({ 39: 0xff, 40: 0xff }));
assert.strictEqual(v3NoRef.Chameleon_Ref_Ohm, 'NULL');
assert.strictEqual(v3NoRef.Chameleon_Ref_OK, 'NULL');
assert.strictEqual(v3NoRef.Chameleon_Data_Invalid, false);
assert.strictEqual(v3NoRef.Chameleon_R1_Ohm_Comp, 1100);

// v3 timeout: status 0x00 was read but FRESH (bit0) is clear, so no probe fault is raised
const v3Timeout = decode(v3({ 9: 0x02, 38: 0x00 }));
assert.strictEqual(v3Timeout.Chameleon_Timeout, true);
assert.strictEqual(v3Timeout.Chameleon_Data_Invalid, true);
assert.strictEqual(v3Timeout.Chameleon_Temp_Fault, false);
assert.strictEqual(v3Timeout.Chameleon_ID_Fault, false);
assert.strictEqual(v3Timeout.Chameleon_R1_Ohm_Comp, 'NULL');
assert.strictEqual(v3Timeout.Chameleon_Array_ID, 'NULL');

// v3 i2c missing: status not read, no probe faults
const v3Missing = decode(v3({ 9: 0x01, 38: 0x00, 39: 0xff, 40: 0xff }));
assert.strictEqual(v3Missing.Chameleon_I2C_Missing, true);
assert.strictEqual(v3Missing.Chameleon_Data_Invalid, true);
assert.strictEqual(v3Missing.Chameleon_Temp_Fault, false);
assert.strictEqual(v3Missing.Chameleon_ID_Fault, false);
assert.strictEqual(v3Missing.Chameleon_TempC, 'NULL');
assert.strictEqual(v3Missing.Chameleon_R2_Ohm_Comp, 'NULL');
assert.strictEqual(v3Missing.Chameleon_Ref_Ohm, 'NULL');

// v3 short frame (40 bytes): stock decode, no Chameleon keys
const v3Short = decode(V3_HEALTHY_R2_OPEN.slice(0, 40));
assert.strictEqual(v3Short.Chameleon_Payload_Version, undefined);
assert.strictEqual(v3Short.Chameleon_Data_Invalid, undefined);
assert.strictEqual(v3Short.Work_mode, '3ADC+IIC');

// ---- A V3 frame under a profile whose codec predates V3 (the codec a gateway keeps
// when nothing replaces it in ChirpStack). That codec decodes the frame as stock MOD3.
// "Decode LSN50", "Build Telemetry" and the Agroscope forward must drop it, so the
// detector (osi-dendro-helper) has to name exactly the frames this codec reads as V3.
const dendroHelper = require(path.join(path.dirname(codecPath), '..', 'osi-dendro-helper'));
const isUnread = dendroHelper.isUnreadChameleonV3;
assert.strictEqual(typeof isUnread, 'function', 'osi-dendro-helper exports isUnreadChameleonV3');
assert.strictEqual(typeof dendroHelper.isChameleonV3Frame, 'function', 'osi-dendro-helper exports isChameleonV3Frame');

// Expected stock decode of V3_HEALTHY_R2_OPEN on FPort 2.
// The default bootstrap codec is exercised directly below.
const OLD_CODEC_V3_OBJECT = {
  Digital_IStatus: 'L',
  EXTI_Trigger: 'FALSE',
  Door_status: 'OPEN',
  Work_mode: '3ADC+IIC',
  ADC_CH0V: 1.01,
  ADC_CH1V: 2.02,
  ADC_CH4V: 3.03,
  BatV: 19.5,
  TempC_SHT: 845.1,
  Hum_SHT: 819.9,
  Node_type: 'LSN50'
};
const oldCodecSource = fs.readFileSync(path.join(path.dirname(codecPath), 'dragino_lsn50_decoder.js'), 'utf8');
const oldSandbox = {};
vm.createContext(oldSandbox);
vm.runInContext(oldCodecSource, oldSandbox);

const legacyCases = [
  ...Object.entries({ stock_mod3: stockMod3Frame, ...snapCases })
    .map(([name, bytes]) => [name, { fPort: 2, bytes }]),
  ['device configuration', { fPort: 5, bytes: [1, 0xff, 1, 0x23, 0, 0, 60] }],
  ['WATERMARK profile 3', {
    fPort: 11,
    bytes: [...Buffer.from('A2030CE404E209290220080008000800080021FFFFFFFF08000800', 'hex')]
  }]
];
for (const [name, input] of legacyCases) {
  assert.deepStrictEqual(
    JSON.parse(JSON.stringify(sandbox.decodeUplink(input))),
    JSON.parse(JSON.stringify(oldSandbox.decodeUplink(input))),
    name + ': qualification and default codecs agree'
  );
}
assert.deepStrictEqual(
  JSON.parse(JSON.stringify(oldSandbox.decodeUplink({ fPort: 2, bytes: V3_HEALTHY_R2_OPEN }).data)),
  OLD_CODEC_V3_OBJECT,
  'default codec still reproduces the stock mis-decode that the ingress guard rejects'
);

const b64 = (frame) => Buffer.from(frame).toString('base64');
function uplink(frame, object, fPort) {
  const event = { fPort: fPort === undefined ? 2 : fPort, data: b64(frame) };
  if (object !== undefined) event.object = object;
  return event;
}
const shipped = (frame) => JSON.parse(JSON.stringify(decode(frame)));

// The detector agrees with the shipped codec on which frames are V3, across the boundaries.
const V3_LONG = V3_HEALTHY_R2_OPEN.concat([0x00, 0x00, 0x00]);
const shapeMatrix = {
  'v3 41 bytes': V3_HEALTHY_R2_OPEN,
  'v3 44 bytes': V3_LONG,
  'v3 41 bytes, door and interrupt bits set in byte 6': v3({ 6: 0x8b }),
  'v3 tagged but 40 bytes': V3_HEALTHY_R2_OPEN.slice(0, 40),
  'byte 8 = 4': v3({ 8: 0x04 }),
  'byte 8 = 2 (V2 tag, 41 bytes)': v3({ 8: 0x02 }),
  'byte 8 = 1 (V1 tag, 41 bytes)': v3({ 8: 0x01 }),
  'byte 8 = 0': v3({ 8: 0x00 }),
  'mode 9': v3({ 6: 0x24 }),
  'mode 1': v3({ 6: 0x04 }),
  'v1 44 bytes': chameleonFrame,
  'v2 32 bytes': chameleonV2Frame,
  'stock mod3': stockMod3Frame
};
const { toAgroscopeUplink } = require(path.join(path.dirname(codecPath), 'agroscope_uplink_transform.js'));
function forward(frame, object, fPort = 2) {
  return toAgroscopeUplink({
    ...uplink(frame, object, fPort),
    deviceInfo: { devEui: 'A840410000000001', deviceProfileName: 'OSI Dragino LSN50' },
    time: '2026-12-01T07:00:00.000Z'
  });
}

for (const [label, frame] of Object.entries(shapeMatrix)) {
  const decoded = shipped(frame);
  const isV3 = decoded.Chameleon_Payload_Version === 3;
  assert.strictEqual(
    dendroHelper.isChameleonV3Frame(2, b64(frame)),
    isV3,
    label + ': detector and shipped codec disagree on V3'
  );
  assert.strictEqual(isUnread(uplink(frame, decoded)), false, label + ': shipped codec output is never unread');
  // Hold the stock object constant to isolate the forwarder's raw shape check.
  const forwarded = forward(frame, OLD_CODEC_V3_OBJECT);
  assert.strictEqual(
    forwarded && forwarded.topic,
    isV3 ? null : 'OSI_dendro/A840410000000001/uplink',
    label + ': third-party forwarding checks the same V3 shape'
  );
}
assert.strictEqual(forward(V3_HEALTHY_R2_OPEN, shipped(V3_HEALTHY_R2_OPEN)), null, 'a decoded V3 also stays excluded');
assert.ok(forward(V3_HEALTHY_R2_OPEN, OLD_CODEC_V3_OBJECT, 3), 'the same bytes on a different port are forwarded');

// Dropped: V3 shape, the object does not say version 3.
assert.strictEqual(isUnread(uplink(V3_HEALTHY_R2_OPEN, OLD_CODEC_V3_OBJECT)), true, 'old codec output for a V3 frame');
assert.strictEqual(isUnread(uplink(V3_LONG, OLD_CODEC_V3_OBJECT)), true, '44-byte V3 under the old codec');
assert.strictEqual(isUnread(uplink(v3({ 6: 0x8b }), OLD_CODEC_V3_OBJECT)), true, 'V3 with the door and interrupt bits of byte 6 set');
assert.strictEqual(isUnread(Object.assign(uplink(V3_HEALTHY_R2_OPEN, OLD_CODEC_V3_OBJECT), { fPort: '2' })), true, 'FPort as text');
for (const absent of [undefined, null, {}, [], 'text', 7]) {
  assert.strictEqual(isUnread(uplink(V3_HEALTHY_R2_OPEN, absent)), true, 'object ' + JSON.stringify(absent) + ' is not decoded');
}
for (const version of [1, 2, 4, '3', null, undefined]) {
  assert.strictEqual(
    isUnread(uplink(V3_HEALTHY_R2_OPEN, { Chameleon_Payload_Version: version, ADC_CH0V: 1.01 })), true,
    'version ' + JSON.stringify(version) + ' is not V3'
  );
}

// Kept: the shipped codec's own V3 output, in every variant it can produce.
for (const [label, frame] of Object.entries({
  healthy: V3_HEALTHY_R2_OPEN, long: V3_LONG, timeout: v3({ 9: 0x02, 38: 0x00 }),
  'ref gross': v3({ 39: 0x2a, 40: 0xf8 }), 'i2c missing': v3({ 9: 0x01, 38: 0x00, 39: 0xff, 40: 0xff })
})) {
  assert.strictEqual(shipped(frame).Chameleon_Payload_Version, 3, label + ': shipped codec reads V3');
  assert.strictEqual(isUnread(uplink(frame, shipped(frame))), false, label + ': V3 read by the shipped codec is kept');
}
assert.strictEqual(isUnread(uplink(V3_HEALTHY_R2_OPEN, { Chameleon_Payload_Version: 3 })), false, 'only the version is read');

// Kept: everything else, whatever codec decoded it.
assert.strictEqual(isUnread(uplink(V3_HEALTHY_R2_OPEN.slice(0, 40), OLD_CODEC_V3_OBJECT)), false, '40-byte tagged frame stays a stock frame');
for (const port of [11, 1, 3, 0, '11', null]) {
  assert.strictEqual(isUnread(uplink(V3_HEALTHY_R2_OPEN, OLD_CODEC_V3_OBJECT, port)), false, 'FPort ' + port + ' is not an LSN50 FPort 2 frame');
}
const noPort = uplink(V3_HEALTHY_R2_OPEN, OLD_CODEC_V3_OBJECT);
delete noPort.fPort;
assert.strictEqual(isUnread(noPort), false, 'a missing FPort is not an LSN50 FPort 2 frame');
assert.strictEqual(isUnread(uplink(v3({ 6: 0x24 }), OLD_CODEC_V3_OBJECT)), false, 'MOD9 byte 6');
assert.strictEqual(isUnread(uplink(v3({ 6: 0x04 }), OLD_CODEC_V3_OBJECT)), false, 'MOD2 byte 6');
for (const tag of [0x00, 0x01, 0x02, 0x04, 0xff]) {
  assert.strictEqual(isUnread(uplink(v3({ 8: tag }), OLD_CODEC_V3_OBJECT)), false, 'byte 8 = ' + tag);
}
for (const [label, frame] of [['v1', chameleonFrame], ['v2', chameleonV2Frame], ['stock mod3', stockMod3Frame]]) {
  assert.strictEqual(isUnread(uplink(frame, OLD_CODEC_V3_OBJECT)), false, label + ' frame with any object');
}
for (const odd of [undefined, null, {}, { fPort: 2 }, { fPort: 2, data: '' }, { fPort: 2, data: '!!!' }, { fPort: 2, data: 12 }]) {
  assert.strictEqual(isUnread(odd), false, 'no readable frame: ' + JSON.stringify(odd));
}

console.log('LSN50 Chameleon codec checks passed');
