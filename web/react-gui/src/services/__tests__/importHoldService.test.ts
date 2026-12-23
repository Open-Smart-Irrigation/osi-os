// @vitest-environment jsdom
import { AxiosError, type InternalAxiosRequestConfig } from 'axios';
import { afterEach, beforeEach, describe, expect, it } from 'vitest';
import { api } from '../api';
import { importHoldAPI } from '../importHoldService';

const originalAdapter = api.defaults.adapter;
let requests: InternalAxiosRequestConfig[] = [];

function answer(status: number, data: unknown) {
  api.defaults.adapter = async (config) => {
    requests.push(config);
    const response = { status, data, statusText: '', headers: {}, config };
    if (status >= 400) throw new AxiosError('refused', 'ERR_BAD_REQUEST', config, undefined, response);
    return response;
  };
}

beforeEach(() => { requests = []; });
afterEach(() => { api.defaults.adapter = originalAdapter; });

describe('importHoldAPI.get', () => {
  it('reads a gateway without the route (0.9) as not held', async () => {
    answer(404, 'Cannot GET /api/system/import');
    await expect(importHoldAPI.get()).resolves.toEqual({ held: false });
    expect(requests[0].url).toBe('/api/system/import');
  });

  it.each([[{ held: false }], ['<!doctype html>'], [null]])('reads %j as not held', async (body) => {
    answer(200, body);
    await expect(importHoldAPI.get()).resolves.toEqual({ held: false });
  });

  it('does not turn a failed request into "not held"', async () => {
    answer(500, { error: 'internal_error' });
    await expect(importHoldAPI.get()).rejects.toBeInstanceOf(AxiosError);
  });

  it('normalizes both field spellings, EUIs, kinds and SQLite UTC times', async () => {
    answer(200, {
      held: true, digest: 'd1',
      schedules: [
        { kind: 'WEEKLY', device_eui: 'a840410000000001', enabled: 0, weekdays_mask: 2, start_time: '06:00', duration_minutes: 15 },
        { kind: 'once', deviceEui: 'A840410000000001', enabled: true, fireAt: '2026-12-24 05:00:00' },
        { kind: 'something_new' },
      ],
      pendingOpenings: [
        { state: 'PENDING_OBSERVATION' }, { state: 'OBSERVED_RUNNING' }, { state: 'SENT', kind: 'conditional' }, { state: 'brand_new' },
      ],
      queuedDownlinks: [], queuedSchedulePushes: [], valveExceptions: [],
    });
    const status = await importHoldAPI.get();
    if (!status.held) throw new Error('expected the held state');
    expect(status.schedules).toMatchObject([
      { kind: 'weekly', deviceEui: 'A840410000000001', enabled: false, weekdaysMask: 2, startTime: '06:00', durationMinutes: 15 },
      { kind: 'once', enabled: true, fireAt: '2026-12-24T05:00:00Z' },
      { kind: null, enabled: null },
    ]);
    expect(status.pendingOpenings?.map((opening) => opening.state)).toEqual(['pending', 'running', 'uncertain', 'uncertain']);
    expect(status.pendingOpenings?.[2].conditional).toBe(true);
  });

  it('keeps a missing list apart from an empty one and never drops an unreadable entry', async () => {
    answer(200, { held: true, digest: 'd1', schedules: [], queuedDownlinks: ['odd'] });
    const status = await importHoldAPI.get();
    if (!status.held) throw new Error('expected the held state');
    expect(status.schedules).toEqual([]);
    expect(status.pendingOpenings).toBeNull();
    expect(status.queuedDownlinks).toHaveLength(1);
  });
});

describe('importHoldAPI.confirm', () => {
  it('sends the digest with old_card_retired and returns the confirmation', async () => {
    answer(200, { confirmedAt: '2026-12-23T11:00:00.000Z', clock: 'trusted' });
    await expect(importHoldAPI.confirm('d1', true)).resolves.toEqual({
      outcome: 'confirmed', confirmation: { confirmedAt: '2026-12-23T11:00:00.000Z', clock: 'trusted' },
    });
    expect(requests[0]).toMatchObject({ method: 'post', url: '/api/system/import/confirm' });
    expect(JSON.parse(requests[0].data)).toEqual({ old_card_retired: true, digest: 'd1' });
  });

  it('returns the new lists of a list_changed refusal', async () => {
    answer(409, { error: 'list_changed', digest: 'd2', schedules: [{ kind: 'weekly' }] });
    await expect(importHoldAPI.confirm('d1', true)).resolves.toMatchObject({
      outcome: 'refused', code: 'list_changed', lists: { digest: 'd2', schedules: [{ kind: 'weekly' }] },
    });
  });

  it.each([
    [{ reason: 'list_changed' }, 'list_changed'],
    [{ error: 'conflict', reason: 'clock_untrusted' }, 'clock_untrusted'],
    [{ code: 'water_pending' }, 'water_pending'],
    [{}, 'internal_error'],
  ])('reads the reason of the 409 body %j', async (body, code) => {
    answer(409, { ...body, digest: 'd2', schedules: [] });
    await expect(importHoldAPI.confirm('d1', true)).resolves.toMatchObject({
      outcome: 'refused', code, lists: { digest: 'd2', schedules: [] },
    });
  });

  it.each([502, 503, 504])('reads a proxy %i during the restart as no answer', async (status) => {
    answer(status, '<html>');
    await expect(importHoldAPI.confirm('d1', true)).resolves.toEqual({ outcome: 'no_answer' });
  });

  it('maps 403, a server error and a missing answer', async () => {
    answer(403, { error: 'forbidden' });
    await expect(importHoldAPI.confirm('d1', true)).resolves.toEqual({ outcome: 'forbidden' });
    answer(500, {});
    await expect(importHoldAPI.confirm('d1', true)).resolves.toMatchObject({ outcome: 'refused', code: 'internal_error', lists: null });
    api.defaults.adapter = async (config) => { throw new AxiosError('timeout', 'ECONNABORTED', config); };
    await expect(importHoldAPI.confirm('d1', true)).resolves.toEqual({ outcome: 'no_answer' });
  });
});
