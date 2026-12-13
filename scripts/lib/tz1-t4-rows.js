'use strict';
// F-TZ-1 r6 section 3 instants. test-tz1-s1-changeover.js proves the scheduler
// produces them; test-tz1-s2-twelve-hour.js decides at them.

const at = (s) => `2026-${s}:00.000Z`;

// [name, old zone (null: none saved, process UTC), new zone, A, B, N]
const rows = [
  ['UTC_ZURICH_SUMMER', null, 'Europe/Zurich', at('07-01T06:00'), at('07-02T04:00'), at('07-03T04:00')],
  ['UTC_CET_WINTER', null, 'CET', at('12-01T06:00'), at('12-02T05:00'), at('12-03T05:00')],
  ['UTC_CET_OVER_SPRING', null, 'CET', '2027-03-26T06:00:00.000Z', '2027-03-27T05:00:00.000Z', '2027-03-28T04:00:00.000Z'],
  ['UTC_KAMPALA', null, 'Africa/Kampala', at('07-01T06:00'), at('07-02T03:00'), at('07-03T03:00')],
  ['ZURICH_KAMPALA', 'Europe/Zurich', 'Africa/Kampala', at('07-01T04:00'), at('07-02T03:00'), at('07-03T03:00')],
  ['KAMPALA_ZURICH', 'Africa/Kampala', 'Europe/Zurich', at('07-01T03:00'), at('07-01T04:00'), at('07-02T04:00')],
  ['KAMPALA_CET_WINTER', 'Africa/Kampala', 'CET', at('12-01T03:00'), at('12-01T05:00'), at('12-02T05:00')],
  ['UTC_NEW_YORK', null, 'America/New_York', at('07-01T06:00'), at('07-01T10:00'), at('07-02T10:00')],
  ['ZURICH_LOS_ANGELES', 'Europe/Zurich', 'America/Los_Angeles', at('07-01T04:00'), at('07-01T13:00'), at('07-02T13:00')],
  ['BANGKOK_KOLKATA', 'Asia/Bangkok', 'Asia/Kolkata', at('06-30T23:00'), at('07-01T00:30'), at('07-02T00:30')],
  ['KOLKATA_BANGKOK', 'Asia/Kolkata', 'Asia/Bangkok', at('07-01T00:30'), at('07-01T23:00'), at('07-02T23:00')],
  ['KAMPALA_KIRITIMATI', 'Africa/Kampala', 'Pacific/Kiritimati', at('07-01T03:00'), at('07-01T16:00'), at('07-02T16:00')],
  ['YANGON_CHICAGO', 'Asia/Yangon', 'America/Chicago', at('10-30T23:30'), at('10-31T11:00'), at('11-01T12:00')],
  ['CHATHAM_ZURICH', 'Pacific/Chatham', 'Europe/Zurich', '2029-10-26T16:15:00.000Z', '2029-10-27T04:00:00.000Z', '2029-10-28T05:00:00.000Z'],
];

// UTC -> Zurich, the saved zone removed again between A and B: A, B, C, D.
const reverted = [at('07-01T06:00'), at('07-02T04:00'), at('07-02T06:00'), at('07-03T06:00')];

// T8 stale row (section 4 and traces a-c): B's row was never stored, then a
// restart. The checks that run, as [instant, flagged].
// test-tz1-s1-changeover.js proves them; test-tz1-s2-twelve-hour.js decides.
const stale = {
  SAME_UTC_DATE: [[at('07-01T06:00'), false], [at('07-02T04:00'), true], [at('07-02T06:00'), false], [at('07-03T04:00'), true]],
  OTHER_UTC_DATE: [[at('07-01T00:30'), false], [at('07-01T23:00'), true], [at('07-02T00:30'), false], [at('07-02T23:00'), true]],
  TRACE_A: [[at('10-23T04:00'), false], [at('10-25T06:00'), false]],
  TRACE_B: [[at('10-31T11:00'), false], [at('11-02T11:00'), false]],
  TRACE_C: [[at('07-02T04:00'), false], [at('07-04T04:00'), false]],
};

module.exports = { rows, reverted, stale };
