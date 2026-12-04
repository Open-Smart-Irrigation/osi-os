'use strict';

const fs = require('node:fs');
const NativeDate = Date;
const hostNow = () => Number(process.hrtime.bigint() / 1000000n);
const schedulerBoot = NativeDate.parse('2026-11-25T05:58:30.000Z');
const fixedAnchor = NativeDate.parse('2026-11-25T12:00:00.000Z');

function setClock(file, wall) {
  const transfer = file + '.' + process.pid;
  fs.writeFileSync(transfer, String(wall) + '\n');
  fs.renameSync(transfer, file);
}

function clockNow(file) {
  const value = fs.readFileSync(file, 'utf8').trim();
  const wall = Number(value);
  if (!value || !Number.isSafeInteger(wall)) throw new Error('invalid event-trace clock');
  return wall;
}

function installDate(file) {
  function TraceDate(...args) {
    if (!new.target) return new NativeDate(clockNow(file)).toString();
    return Reflect.construct(NativeDate, args.length ? args : [clockNow(file)], new.target);
  }
  Object.setPrototypeOf(TraceDate, NativeDate);
  TraceDate.prototype = NativeDate.prototype;
  TraceDate.now = () => clockNow(file);
  globalThis.Date = TraceDate;
}

module.exports = { NativeDate, hostNow, setClock, clockNow, installDate, schedulerBoot, fixedAnchor };
