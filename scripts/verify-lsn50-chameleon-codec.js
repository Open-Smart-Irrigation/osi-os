#!/usr/bin/env node

const assert = require('assert');
const fs = require('fs');
const path = require('path');
const vm = require('vm');

const codecPath = path.join(
  __dirname,
  '..',
  'conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/codecs/dragino_lsn50_decoder.js'
);

const source = fs.readFileSync(codecPath, 'utf8');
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

console.log('LSN50 Chameleon codec checks passed');
