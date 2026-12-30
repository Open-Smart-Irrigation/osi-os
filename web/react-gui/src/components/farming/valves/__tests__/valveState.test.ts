import { describe, it, expect } from 'vitest';
import { deriveValveGlyphState, estimateLiters, weekdaysFromMask, maskFromWeekdays, sortWeekdaysForDisplay, windowEnd } from '../valveState';
import type { IrrigationActuation } from '../../../../services/api';
import type { ValveSummary } from '../../../../types/farming';

const base: ValveSummary = { deviceEui: '0016C001F1000001', name: 'A', zoneId: 1, zoneName: 'Z', zoneUuid: 'u', timezone: 'Europe/Zurich', currentState: 'CLOSED', targetState: null, stregaGeneration: 'GEN1', flowRateLpm: null, flowRateSource: null, defaultOpenMinutes: null, schedulerStatus: 'ACTIVE', skipTodayDate: null, lastUplinkAt: null, activeActuation: null, recentStaleState: null, nextRun: null, scheduleCount: 0, pushState: { queued: 0, acked: 0, failed: 0, lastPlanQueuedAt: null, lastPlanAckedAt: null }, lastClockSyncAckedAt: null, enclosureTemperatureC: null, enclosureHumidityPct: null, enclosureMeasuredAt: null };
const now = Date.parse('2026-08-19T10:00:00Z');

describe('deriveValveGlyphState', () => {
  it('closed when no actuation and state CLOSED', () => { expect(deriveValveGlyphState(base, now).state).toBe('closed'); });
  it('pending while PENDING_OBSERVATION', () => {
    const v = { ...base, activeActuation: { expectationId: 'e', reconciliationState: 'PENDING_OBSERVATION', commandedAt: '2026-08-19T09:59:00Z', expectedCloseAt: '2026-08-19T10:31:00Z', durationSeconds: 1800, trigger: 'manual' } };
    expect(deriveValveGlyphState(v, now).state).toBe('pending');
  });
  it('open with progress and remaining while OBSERVED_RUNNING before expected close', () => {
    const v = { ...base, currentState: 'OPEN' as const, activeActuation: { expectationId: 'e', reconciliationState: 'OBSERVED_RUNNING', commandedAt: '2026-08-19T09:50:00Z', expectedCloseAt: '2026-08-19T10:22:00Z', durationSeconds: 1800, trigger: 'on_valve_schedule' } };
    const r = deriveValveGlyphState(v, now);
    expect(r.state).toBe('open'); expect(r.remainingSeconds).toBe(1200); expect(r.progress).toBeCloseTo(1 / 3, 2);
  });
  it('closing after expected close while still OBSERVED_RUNNING', () => {
    const v = { ...base, currentState: 'OPEN' as const, activeActuation: { expectationId: 'e', reconciliationState: 'OBSERVED_RUNNING', commandedAt: '2026-08-19T09:00:00Z', expectedCloseAt: '2026-08-19T09:32:00Z', durationSeconds: 1800, trigger: 'manual' } };
    expect(deriveValveGlyphState(v, now).state).toBe('closing');
  });
  it('raises the alarm state for a STALE reconciliation, but NOT for an unacknowledged push', () => {
    // A STALE_* state is the valve contradicting itself — genuine malfunction.
    expect(deriveValveGlyphState({ ...base, recentStaleState: 'STALE_NO_OBSERVATION' }, now).state).toBe('failed');
    // An undelivered plan downlink is not a malfunction: the valve is fine and the fix is a
    // tap on Resend. Alarming on it turned one stale bookkeeping row into a headline
    // "Attention" on a healthy valve, which teaches farmers to ignore real alarms.
    expect(deriveValveGlyphState({ ...base, pushState: { ...base.pushState, failed: 1 } }, now).state).toBe('closed');
  });
  it('open with unknown duration (unexplained) has null progress', () => {
    const v = { ...base, currentState: 'OPEN' as const, activeActuation: { expectationId: 'e', reconciliationState: 'OBSERVED_RUNNING', commandedAt: '2026-08-19T09:50:00Z', expectedCloseAt: '2026-08-20T09:50:00Z', durationSeconds: 0, trigger: 'unexplained' } };
    const r = deriveValveGlyphState(v, now); expect(r.state).toBe('open'); expect(r.progress).toBeNull(); expect(r.remainingSeconds).toBeNull();
  });
});

describe('deriveValveGlyphState with the recent runs', () => {
  const run = (overrides: Partial<IrrigationActuation> = {}): IrrigationActuation => ({ expectationId: 'e', deviceEui: base.deviceEui, deviceName: 'A', zoneId: 1, zoneName: 'Z', commandId: 'c', commandedAt: '2026-08-19T10:00:00Z', commandedDurationSeconds: 60, expectedCloseAt: '2026-08-19T10:01:00Z', observedOpenAt: null, observedCloseAt: null, estimatedGrossLiters: null, flowRateLpm: null, reconciliationState: 'PENDING_OBSERVATION', cancelReason: null, trigger: 'manual', commandResult: null, commandResultDetail: null, commandAppliedAt: null, status: 'PENDING_OPEN', ...overrides });
  const active = (reconciliationState: string) => ({ expectationId: 'e', reconciliationState, commandedAt: '2026-08-19T10:00:00Z', expectedCloseAt: '2026-08-19T10:01:00Z', durationSeconds: 60, trigger: 'manual' });
  const at = (iso: string) => Date.parse(iso);

  it('counts the minutes from the reported opening, not from the click', () => {
    const v = { ...base, currentState: 'OPEN' as const, activeActuation: active('OBSERVED_RUNNING') };
    const opened = [run({ observedOpenAt: '2026-08-19T10:09:40Z', status: 'RUNNING' })];
    expect(deriveValveGlyphState(v, at('2026-08-19T10:10:00Z'), opened)).toMatchObject({ state: 'open', remainingSeconds: 40, closesAt: '2026-08-19T10:10:40.000Z' });
    expect(deriveValveGlyphState(v, at('2026-08-19T10:10:41Z'), opened).state).toBe('closing');
  });
  it('shows a valve that reported open after the click as open, although the run stays pending without internet time', () => {
    const v = { ...base, currentState: 'OPEN' as const, activeActuation: active('PENDING_OBSERVATION') };
    const reported = { ...v, lastUplinkAt: '2026-08-19T10:00:39Z' };
    expect(deriveValveGlyphState(reported, now, [run({ untimedReport: 'OPEN' })])).toMatchObject({ state: 'open', timeUnconfirmed: true });
    expect(deriveValveGlyphState(reported, now)).toMatchObject({ state: 'open', timeUnconfirmed: false });
    expect(deriveValveGlyphState({ ...v, lastUplinkAt: '2026-08-19T09:59:00Z' }, now).state).toBe('pending');
  });
  it('raises no alarm for a stale run the valve reported as closed, but keeps it for one it never reported', () => {
    const v = { ...base, recentStaleState: 'STALE_NO_OBSERVATION', lastUplinkAt: '2026-08-19T11:30:00Z' };
    const stale = { reconciliationState: 'STALE_NO_OBSERVATION', status: 'OPEN_TIMEOUT' as const };
    expect(deriveValveGlyphState(v, now, [run({ ...stale, untimedReport: 'CLOSED' })]).state).toBe('closed');
    expect(deriveValveGlyphState(v, now, [run(stale)]).state).toBe('failed');
    expect(deriveValveGlyphState(v, now, [run({ ...stale, untimedReport: 'OPEN' })]).state).toBe('failed');
    // The newest stale run decides, and only this valve's.
    expect(deriveValveGlyphState(v, now, [run({ ...stale, untimedReport: 'CLOSED' }), run({ ...stale, commandedAt: '2026-08-19T10:30:00Z' })]).state).toBe('failed');
    expect(deriveValveGlyphState(v, now, [run({ ...stale, untimedReport: 'CLOSED', deviceEui: 'A840410000000002' })]).state).toBe('failed');
  });
  it('raises no alarm for a stale close once the valve reports closed after it', () => {
    const v = { ...base, recentStaleState: 'STALE_NO_OBSERVATION', lastUplinkAt: '2026-08-19T10:30:00Z' };
    const close = run({ commandedDurationSeconds: 0, reconciliationState: 'STALE_NO_OBSERVATION', status: 'OPEN_TIMEOUT' });
    expect(deriveValveGlyphState(v, now, [close]).state).toBe('closed');
    expect(deriveValveGlyphState({ ...v, currentState: 'OPEN' }, now, [close]).state).toBe('failed');
    expect(deriveValveGlyphState({ ...v, lastUplinkAt: '2026-08-19T09:59:00Z' }, now, [close]).state).toBe('failed');
  });
});

describe('helpers', () => {
  it('estimateLiters rounds to 10 L and keeps null', () => { expect(estimateLiters(12.5, 30)).toBe(380); expect(estimateLiters(null, 30)).toBeNull(); });
  it('mask round trip', () => { expect(weekdaysFromMask(0b1000101)).toEqual([0, 2, 6]); expect(maskFromWeekdays([1, 3, 5])).toBe(0b0101010); });
  it('windowEnd wraps midnight', () => { expect(windowEnd('23:05', 65)).toBe('00:10'); expect(windowEnd('06:00', 90)).toBe('07:30'); });
  it('sortWeekdaysForDisplay orders Monday-first while leaving STREGA indices untouched', () => {
    expect(sortWeekdaysForDisplay([0, 3, 1])).toEqual([1, 3, 0]);
    expect(sortWeekdaysForDisplay([0, 1, 2, 3, 4, 5, 6])).toEqual([1, 2, 3, 4, 5, 6, 0]);
    expect(sortWeekdaysForDisplay([6, 0])).toEqual([6, 0]);
    expect(sortWeekdaysForDisplay([])).toEqual([]);
    // Does not mutate the input array.
    const input = [0, 3, 1];
    sortWeekdaysForDisplay(input);
    expect(input).toEqual([0, 3, 1]);
  });
});
