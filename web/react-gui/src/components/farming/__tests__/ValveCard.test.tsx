import { describe, it, expect, vi } from 'vitest';
import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import '@testing-library/jest-dom';
import React from 'react';

import { StregaValveCard, getStregaTargetIntent } from '../StregaValveCard';
import { deriveValveGlyphState } from '../valves/valveState';
import { valveGlyphLabel } from '../valves/ValveGlyph';
import { devicesAPI } from '../../../services/api';
import type { IrrigationActuation } from '../../../services/api';
import type { Device, ValveSummary } from '../../../types/farming';

const { translateForTest } = vi.hoisted(() => {
    const testTranslations: Record<string, string> = {
        'stregaValve.actuationFeedback.closed': 'Translated closed',
        'stregaValve.actuationFeedback.closedAt': 'Translated closed at {{time}}',
        'stregaValve.actuationFeedback.open': 'Translated open',
        'stregaValve.actuationFeedback.openClosesAt': 'Translated open closes at {{time}}',
        'stregaValve.actuationFeedback.openQueued': 'Translated queued',
        'stregaValve.actuationFeedback.waitingForUplink': 'Translated waiting {{minutes}} min',
    };

    return {
        translateForTest: (key: string, options?: { defaultValue?: string; [key: string]: unknown }): string => {
            const template = testTranslations[key] ?? options?.defaultValue ?? key;
            return template.replace(/\{\{(\w+)\}\}/g, (_, name) => String(options?.[name] ?? ''));
        },
    };
});

vi.mock('react-i18next', () => ({
    useTranslation: () => ({
        t: translateForTest,
        tc: translateForTest,
        i18n: { language: 'en' },
    }),
}));

vi.mock('../../../services/api', () => ({
    devicesAPI: {
        controlValve: vi.fn().mockResolvedValue(undefined),
        cancelIrrigation: vi.fn().mockResolvedValue(undefined),
        remove: vi.fn().mockResolvedValue(undefined),
    },
    valveAPI: {
        getTodayLiters: vi.fn().mockResolvedValue({ liters: null, source: 'unknown' }),
    },
    sensorAPI: { getHistory: vi.fn().mockResolvedValue([]) },
}));

const mockDevice: Device = {
    id: 1,
    deveui: '0016C001F1000001',
    name: 'Valve White',
    type_id: 'STREGA_VALVE',
    current_state: 'CLOSED',
    created_at: '2026-01-01T00:00:00Z',
    updated_at: '2026-05-01T00:00:00Z',
    irrigation_zone_id: null,
    is_claimed: true,
    claimed_by_username: 'test',
    claimed_by_user_uuid: 'uuid-1',
    strega_model: 'STREGA_VALVE',
    dendro_ratio_at_retracted: null,
    dendro_ratio_at_extended: null,
    dendro_baseline_pending: 0,
    last_seen: '2026-05-17T12:00:00Z',
} as unknown as Device;

function makeValveSummary(overrides: Partial<ValveSummary> = {}): ValveSummary {
    return {
        deviceEui: mockDevice.deveui,
        name: mockDevice.name,
        zoneId: null,
        zoneName: null,
        zoneUuid: null,
        timezone: 'UTC',
        currentState: 'CLOSED',
        targetState: null,
        stregaGeneration: 'GEN1',
        flowRateLpm: null,
        flowRateSource: null,
        defaultOpenMinutes: null,
        schedulerStatus: 'ACTIVE',
        skipTodayDate: null,
        lastUplinkAt: null,
        activeActuation: null,
        recentStaleState: null,
        nextRun: null,
        scheduleCount: 0,
        pushState: { queued: 0, acked: 0, failed: 0, lastPlanQueuedAt: null, lastPlanAckedAt: null },
        lastClockSyncAckedAt: null,
        enclosureTemperatureC: null,
        enclosureHumidityPct: null,
        enclosureMeasuredAt: null,
        ...overrides,
    };
}

function actuationFixture(overrides: Partial<IrrigationActuation> = {}): IrrigationActuation {
    return {
        expectationId: 'exp-1',
        deviceEui: mockDevice.deveui,
        deviceName: mockDevice.name,
        zoneId: 1,
        zoneName: 'North block',
        commandId: 'cmd-1',
        commandedAt: '2026-05-29T10:00:00Z',
        commandedDurationSeconds: 600,
        expectedCloseAt: '2026-05-29T10:10:00Z',
        observedOpenAt: null,
        observedCloseAt: null,
        estimatedGrossLiters: null,
        flowRateLpm: null,
        reconciliationState: 'PENDING_OBSERVATION',
        cancelReason: null,
        trigger: null,
        commandResult: null,
        commandResultDetail: null,
        commandAppliedAt: null,
        status: 'PENDING_OPEN',
        ...overrides,
    };
}

function renderCard(overrides: Partial<Device> = {}, props: Record<string, unknown> = {}) {
    const onUpdate = vi.fn();
    const onRemove = vi.fn();
    const todayLiters = { value: 42.5, source: 'estimated_duration_flow_rate' as const };
    const device = { ...mockDevice, ...overrides, type_id: mockDevice.type_id } as Device;
    const result = render(
        // removeContext has no default on the card any more (a missing context was the
        // bug); 'farm' is the pre-existing behaviour every test here was written against.
        React.createElement(StregaValveCard, { device, onUpdate, onRemove, todayLiters, removeContext: 'farm' as const, ...props }),
    );
    return { ...result, onUpdate, onRemove, todayLiters };
}

describe('StregaValveCard', () => {
    it('does not move water on a single tap — Open must be confirmed', async () => {
        // osi-os#171: the Valve control panel requires an explicit confirm
        // (ValveOpenDialog) before opening. This card went straight to controlValve, so the
        // same valve was laxer here than on the panel. First tap arms only.
        renderCard();
        fireEvent.click(await screen.findByText(/5 min/));
        expect(devicesAPI.controlValve).not.toHaveBeenCalled();
    });

    it('keeps valve status visible but removes mutation controls in read-only mode', async () => {
        renderCard(
            {
                current_state: 'OPEN',
                activeValveActuation: {
                    expectationId: 'vae-read-only',
                    reconciliationState: 'PENDING_OBSERVATION',
                },
            } as Partial<Device>,
            { readOnly: true },
        );

        expect(await screen.findByText('stregaValve.open')).toBeInTheDocument();
        expect(screen.queryByText(/5 min/)).not.toBeInTheDocument();
        expect(screen.queryByRole('button', { name: /cancel queued open/i })).not.toBeInTheDocument();
        expect(screen.queryByTitle('Remove device')).not.toBeInTheDocument();
    });

    it('sends timed OPEN with duration_seconds once confirmed', async () => {
        const { onUpdate } = renderCard();
        fireEvent.click(await screen.findByText(/5 min/));           // arm
        fireEvent.click(await screen.findByText(/Confirm/i));        // confirm
        await waitFor(() => {
            expect(devicesAPI.controlValve).toHaveBeenCalledWith(mockDevice.deveui, {
                action: 'OPEN_FOR_DURATION',
                duration_seconds: 300,
            });
        });
        expect(onUpdate).toHaveBeenCalled();
    });

    it('does not render cancel control without an active actuation expectation', async () => {
        renderCard({ current_state: 'OPEN' });
        expect(screen.queryByRole('button', { name: /cancel queued open/i })).not.toBeInTheDocument();
    });

    it('describes the legacy cancel button with the verbatim D04 text and offers it in a help button', async () => {
        renderCard({
            current_state: 'OPEN',
            activeValveActuation: {
                expectationId: 'vae-1',
                reconciliationState: 'PENDING_OBSERVATION',
            },
        } as Partial<Device>);
        const cancelBtn = await screen.findByRole('button', { name: /cancel queued open/i });
        expect(cancelBtn).toHaveAccessibleDescription('Cancel deletes the pending command. It does not close a valve that is already open.');
        expect(screen.getByRole('button', { name: 'About cancel' })).toBeInTheDocument();
    });

    it('calls cancelIrrigation API for an active queued open without sending CLOSE', async () => {
        renderCard({
            current_state: 'OPEN',
            activeValveActuation: {
                expectationId: 'vae-1',
                reconciliationState: 'PENDING_OBSERVATION',
            },
        } as Partial<Device>);
        const cancelBtn = await screen.findByRole('button', { name: /cancel queued open/i });
        fireEvent.click(cancelBtn);
        await waitFor(() => {
            expect(devicesAPI.cancelIrrigation).toHaveBeenCalledWith(mockDevice.deveui);
        });
        expect(devicesAPI.controlValve).not.toHaveBeenCalledWith(mockDevice.deveui, {
            action: 'CLOSE',
        });
    });

    it('displays estimated liters with label', async () => {
        renderCard();
        expect(await screen.findByText(/42.5 L/)).toBeInTheDocument();
        expect(screen.getByText(/Estimated/)).toBeInTheDocument();
    });

    it('shows persistent queued feedback from a pending VAE row', async () => {
        renderCard({}, {
            irrigationActuations: [
                actuationFixture({
                    status: 'PENDING_OPEN',
                    commandedDurationSeconds: 900,
                    expectedCloseAt: '2026-05-29T10:15:00Z',
                }),
            ],
        });

        expect(await screen.findByText(/Translated queued/i)).toBeInTheDocument();
        expect(screen.getByText(/Translated waiting/i)).toBeInTheDocument();
        expect(document.body.textContent).toMatch(/15 min/);
    });

    it('shows running feedback with the close time counted from the reported opening, not from the click', async () => {
        const expectedCloseLabel = new Intl.DateTimeFormat(undefined, {
            hour: '2-digit',
            minute: '2-digit',
            timeZone: 'America/New_York',
        }).format(new Date('2026-05-29T10:19:00Z'));

        renderCard({}, {
            timeZone: 'America/New_York',
            irrigationActuations: [
                actuationFixture({
                    status: 'RUNNING',
                    observedOpenAt: '2026-05-29T10:09:00Z',
                    expectedCloseAt: '2026-05-29T10:10:00Z',
                }),
            ],
        });

        expect(await screen.findByText(`Translated open closes at ${expectedCloseLabel}`)).toBeInTheDocument();
    });

    it('shows closed feedback once the VAE row has observed close', async () => {
        renderCard({}, {
            irrigationActuations: [
                actuationFixture({
                    status: 'COMPLETED',
                    observedOpenAt: '2026-05-29T10:01:00Z',
                    observedCloseAt: '2026-05-29T10:09:00Z',
                }),
            ],
        });

        const expectedCloseLabel = new Intl.DateTimeFormat(undefined, {
            hour: '2-digit',
            minute: '2-digit',
        }).format(new Date('2026-05-29T10:09:00Z'));
        expect(await screen.findByText(`Translated closed at ${expectedCloseLabel}`)).toBeInTheDocument();
    });

    // Valve-state honesty fix (polish scan 2026-09-17, Cat 6 "valve state language"):
    // getDisplayedStregaState used to fall back from current_state (a decoded uplink --
    // physical confirmation) to target_state (set the instant a downlink command is queued
    // -- a network write, not a report from the valve). A valve that had only been sent an
    // open command, and never actually reported it, rendered as a headline OPEN.
    it('reads a commanded-but-never-reported valve as unknown, never as OPEN, with its still-unacknowledged target shown as pending intent', async () => {
        renderCard({
            current_state: undefined,
            target_state: 'OPEN',
            activeValveActuation: { expectationId: 'vae-pending', reconciliationState: 'PENDING_OBSERVATION' },
        } as Partial<Device>);
        expect(await screen.findByText('stregaValve.neverSeen')).toBeInTheDocument();
        expect(screen.queryByText('stregaValve.open')).not.toBeInTheDocument();
        expect(screen.queryByText('stregaValve.closed')).not.toBeInTheDocument();
        expect(document.body.textContent).toMatch(/stregaValve\.targetIntent\.pending/);
    });

    it('shows the last-reported CLOSED state as closed, with a still-unacknowledged OPEN target shown as pending intent underneath', async () => {
        renderCard({
            current_state: 'CLOSED',
            target_state: 'OPEN',
            activeValveActuation: { expectationId: 'vae-pending', reconciliationState: 'PENDING_OBSERVATION' },
        } as Partial<Device>);
        expect(await screen.findByText('stregaValve.closed')).toBeInTheDocument();
        expect(screen.queryByText('stregaValve.open')).not.toBeInTheDocument();
        expect(document.body.textContent).toMatch(/stregaValve\.targetIntent\.pending/);
    });

    it('shows an observed OPEN state as open, with no target-intent line once nothing is left unconfirmed', async () => {
        renderCard({ current_state: 'OPEN' } as Partial<Device>);
        expect(await screen.findByText('stregaValve.open')).toBeInTheDocument();
        expect(document.body.textContent).not.toMatch(/stregaValve\.targetIntent/);
    });

    it('classifies an OBSERVED_RUNNING active actuation as an acknowledged target, not a bare pending', async () => {
        renderCard({
            current_state: 'CLOSED',
            target_state: 'OPEN',
            activeValveActuation: { expectationId: 'vae-ack', reconciliationState: 'OBSERVED_RUNNING' },
        } as Partial<Device>);
        expect(document.body.textContent).toMatch(/stregaValve\.targetIntent\.acknowledged/);
    });

    it('classifies a COMMAND_FAILED actuation-history row as a failed target', async () => {
        renderCard({ current_state: 'CLOSED', target_state: 'OPEN' } as Partial<Device>, {
            irrigationActuations: [actuationFixture({ status: 'COMMAND_FAILED' })],
        });
        expect(document.body.textContent).toMatch(/stregaValve\.targetIntent\.failed/);
    });

    it('classifies an OPEN_TIMEOUT actuation-history row as an expired target', async () => {
        renderCard({ current_state: 'CLOSED', target_state: 'OPEN' } as Partial<Device>, {
            irrigationActuations: [actuationFixture({ status: 'OPEN_TIMEOUT' })],
        });
        expect(document.body.textContent).toMatch(/stregaValve\.targetIntent\.expired/);
    });

    // Follow-up fix (independent-verifier defect on PR #256): target_state is only ever reset
    // by an explicit cancel (osi-valve-control/cancel.js), never by a normal self-closing
    // OPEN_FOR_DURATION -- so after an ordinary open/close cycle, target_state stays OPEN
    // while current_state correctly settles to CLOSED and the active VAE row clears. Without
    // this fix, getStregaTargetIntent fell through its old unconditional default and returned
    // 'pending' forever for the latest actuation's COMPLETED row -- "Target: Open · pending"
    // never went away for any valve, on any farm, after its very first successful watering.
    describe('getStregaTargetIntent (resolved/stale actuations carry no live intent)', () => {
        it('(a) returns no intent for a COMPLETED actuation, even though target_state was never reset back to CLOSED', () => {
            const device = { ...mockDevice, current_state: 'CLOSED', target_state: 'OPEN' } as Device;
            const rows = [actuationFixture({
                status: 'COMPLETED',
                observedOpenAt: '2026-05-29T10:01:00Z',
                observedCloseAt: '2026-05-29T10:09:00Z',
            })];
            expect(getStregaTargetIntent(device, rows)).toBeNull();
        });

        it('(b) returns no intent for a CANCELLED actuation', () => {
            const device = { ...mockDevice, current_state: 'CLOSED', target_state: 'OPEN' } as Device;
            const rows = [actuationFixture({ status: 'CANCELLED', cancelReason: 'user requested' })];
            expect(getStregaTargetIntent(device, rows)).toBeNull();
        });

        it('(c) reports an OPEN_TIMEOUT as expired while the device has not reported again since', () => {
            const device = {
                ...mockDevice,
                current_state: 'CLOSED',
                target_state: 'OPEN',
                last_seen: '2026-05-29T09:00:00Z', // before the timeout's expectedCloseAt -- no newer observation
            } as Device;
            const rows = [actuationFixture({ status: 'OPEN_TIMEOUT', expectedCloseAt: '2026-05-29T10:10:00Z' })];
            expect(getStregaTargetIntent(device, rows)).toBe('expired');
        });

        it('never leaves an expired actuation stuck once the device has reported again since the timeout', () => {
            const device = {
                ...mockDevice,
                current_state: 'CLOSED',
                target_state: 'OPEN',
                last_seen: '2026-05-29T12:00:00Z', // after expectedCloseAt -- we've heard from it since
            } as Device;
            const rows = [actuationFixture({ status: 'OPEN_TIMEOUT', expectedCloseAt: '2026-05-29T10:10:00Z' })];
            expect(getStregaTargetIntent(device, rows)).toBeNull();
        });

        // Follow-up fix (2nd independent-verifier defect on PR #256): an OPEN_TIMEOUT/
        // CLOSE_TIMEOUT row cannot even exist until the backend's own 1800s
        // (RECONCILIATION_GRACE_SEC / GRACE_MS) grace has elapsed past expectedCloseAt -- see
        // flows.json's "STREGA Reconciliation Monitor" and "Compute derived per-row status".
        // Comparing device.last_seen against the *bare* expectedCloseAt meant any device
        // reporting on a normal cadence (2 min default) already had last_seen past
        // expectedCloseAt long before the row could ever be classified as a timeout in the
        // first place -- 'expired' was suppressed the instant it could first appear, hiding
        // the one case that matters most: an otherwise-alive valve that silently missed a
        // command.
        it('keeps an OPEN_TIMEOUT shown as expired for a device that reported shortly after the timeout window, within the backend grace', () => {
            const device = {
                ...mockDevice,
                current_state: 'CLOSED',
                target_state: 'OPEN',
                last_seen: '2026-05-29T10:20:00Z', // expectedCloseAt + 10 min -- inside the 30 min grace
            } as Device;
            const rows = [actuationFixture({ status: 'OPEN_TIMEOUT', expectedCloseAt: '2026-05-29T10:10:00Z' })];
            expect(getStregaTargetIntent(device, rows)).toBe('expired');
        });

        it('clears an OPEN_TIMEOUT once the device has reported past the backend grace window', () => {
            const device = {
                ...mockDevice,
                current_state: 'CLOSED',
                target_state: 'OPEN',
                last_seen: '2026-05-29T10:41:00Z', // expectedCloseAt + 31 min -- past the 30 min grace
            } as Device;
            const rows = [actuationFixture({ status: 'OPEN_TIMEOUT', expectedCloseAt: '2026-05-29T10:10:00Z' })];
            expect(getStregaTargetIntent(device, rows)).toBeNull();
        });

        it('(d) reports an active PENDING_OBSERVATION actuation as pending regardless of actuation history', () => {
            const device = {
                ...mockDevice,
                current_state: 'CLOSED',
                target_state: 'OPEN',
                activeValveActuation: { expectationId: 'vae-live', reconciliationState: 'PENDING_OBSERVATION' },
            } as Device;
            expect(getStregaTargetIntent(device, [])).toBe('pending');
        });
    });

    it('shows the labelled enclosure reading when the valve-list row carries one', async () => {
        renderCard({}, {
            valve: makeValveSummary({ enclosureTemperatureC: 21.5, enclosureHumidityPct: 48.2 }),
        });
        expect(await screen.findByText('21.5 °C · 48.2 % RH')).toBeInTheDocument();
    });

    it('renders a measured zero enclosure reading rather than treating it as missing', async () => {
        renderCard({}, {
            valve: makeValveSummary({ enclosureTemperatureC: 0, enclosureHumidityPct: 0 }),
        });
        expect(await screen.findByText('0 °C · 0 % RH')).toBeInTheDocument();
    });

    it('shows "no reading yet" for a GEN1 valve whose list row has no enclosure values', async () => {
        renderCard({}, {
            valve: makeValveSummary({ stregaGeneration: 'GEN1', enclosureTemperatureC: null, enclosureHumidityPct: null }),
        });
        expect(await screen.findByText('no reading yet')).toBeInTheDocument();
    });

    it('shows "not measured on Gen2" for a GEN2 valve, even if the row somehow carries a value', async () => {
        renderCard({}, {
            valve: makeValveSummary({ stregaGeneration: 'GEN2', enclosureTemperatureC: 21.5, enclosureHumidityPct: 48 }),
        });
        expect(await screen.findByText('not measured on Gen2')).toBeInTheDocument();
        expect(screen.queryByText('21.5 °C · 48 % RH')).not.toBeInTheDocument();
        expect(screen.queryByText('no reading yet')).not.toBeInTheDocument();
    });

    it('renders nothing for the enclosure row when no valve-list row exists for this device', async () => {
        const { container } = renderCard();
        await screen.findByText(/5 min/); // wait for the card to finish its initial render
        expect(container.textContent).not.toMatch(/Enclosure|no reading yet|not measured on Gen2|°C/);
    });

    // C-1 (final fix wave review): the confirm-remove flow's own devicesAPI.remove
    // call must be gated on removeContext, not unconditional -- the zone-card placement
    // (removeContext="zone") relies on the caller's onRemove to do the actual
    // irrigationZonesAPI.removeDevice zone-detach; it must never also unclaim the device
    // from the whole farm.
    it('removeContext="zone": confirming remove only calls onRemove, never devicesAPI.remove', async () => {
        const { onRemove } = renderCard({}, { removeContext: 'zone' });
        fireEvent.click(await screen.findByTitle('stregaValve.removeDeviceTitle'));
        fireEvent.click(await screen.findByText('stregaValve.yesRemove'));
        await waitFor(() => {
            expect(onRemove).toHaveBeenCalled();
        });
        expect(devicesAPI.remove).not.toHaveBeenCalled();
    });

    it('removeContext="farm": confirming remove calls devicesAPI.remove, then onRemove', async () => {
        const { onRemove } = renderCard();
        fireEvent.click(await screen.findByTitle('stregaValve.removeDeviceTitle'));
        fireEvent.click(await screen.findByText('stregaValve.yesRemove'));
        await waitFor(() => {
            expect(devicesAPI.remove).toHaveBeenCalledWith(mockDevice.deveui);
        });
        expect(onRemove).toHaveBeenCalled();
    });
});

describe('StregaValveCard enclosure history', () => {
    it('opens the enclosure temperature series, with humidity one switch away', async () => {
        const { sensorAPI } = await import('../../../services/api');
        vi.mocked(sensorAPI.getHistory).mockClear();
        renderCard({}, {
            valve: makeValveSummary({ enclosureTemperatureC: 21.5, enclosureHumidityPct: 48.2 }),
        });
        const control = await screen.findByRole('button', { name: '21.5 °C · 48.2 % RH' });
        expect(control).toHaveAttribute('title', 'View history');
        fireEvent.click(control);
        expect(await screen.findByRole('dialog', { name: 'Enclosure · Air Temp' })).toBeInTheDocument();
        await waitFor(() => expect(sensorAPI.getHistory).toHaveBeenCalledWith(mockDevice.deveui, 'ambient_temperature', 24));
        fireEvent.click(screen.getByRole('button', { name: 'Enclosure · Humidity' }));
        await waitFor(() => expect(sensorAPI.getHistory).toHaveBeenCalledWith(mockDevice.deveui, 'relative_humidity', 24));
    });

    it('offers no enclosure history on Gen2 or without a reading', async () => {
        renderCard({}, {
            valve: makeValveSummary({ stregaGeneration: 'GEN2', enclosureTemperatureC: 21.5, enclosureHumidityPct: 48 }),
        });
        await screen.findByText('not measured on Gen2');
        expect(screen.queryByTitle('View history')).not.toBeInTheDocument();
    });

    // R19 finding 1: removing a valve whose plan is still being cleared must say so instead of
    // vanishing as a plain success; the card stays until the farmer acknowledges.
    it.each([
        ['clearing_scheduled', 'stregaValve.removedClearingScheduled'],
        ['failed', 'stregaValve.removedClearingFailed'],
    ])('after removal with valve_cleanup %s, shows the clearing state and waits for acknowledgement', async (outcome, key) => {
        vi.mocked(devicesAPI.remove).mockResolvedValueOnce({ message: 'x', valve_cleanup: { outcome, may_still_hold_plan: true } } as never);
        const { onRemove } = renderCard();
        fireEvent.click(screen.getByTitle('stregaValve.removeDeviceTitle'));
        fireEvent.click(screen.getByText('stregaValve.yesRemove'));
        const notice = await screen.findByRole('status');
        expect(notice).toHaveTextContent(key);
        expect(onRemove).not.toHaveBeenCalled();
        fireEvent.click(screen.getByText('stregaValve.removedNoticeOk'));
        expect(onRemove).toHaveBeenCalledTimes(1);
    });

    it('after removal with nothing to clear, calls onRemove at once', async () => {
        vi.mocked(devicesAPI.remove).mockResolvedValueOnce({ message: 'Device removed successfully', valve_cleanup: { outcome: 'no_plan_to_clear', may_still_hold_plan: null } } as never);
        const { onRemove } = renderCard();
        fireEvent.click(screen.getByTitle('stregaValve.removeDeviceTitle'));
        fireEvent.click(screen.getByText('stregaValve.yesRemove'));
        await waitFor(() => expect(onRemove).toHaveBeenCalledTimes(1));
    });
});

describe('plain CLOSE feedback', () => {
    const close = (overrides: Partial<IrrigationActuation> = {}) =>
        actuationFixture({ commandedDurationSeconds: 0, ...overrides });

    it.each(['CLOSED', undefined] as const)('waits for evidence with last state %s', (current_state) => {
        renderCard({ current_state, target_state: 'CLOSED' }, {
            irrigationActuations: [actuationFixture({ commandedAt: '2026-05-28T10:00:00Z' }), close()],
        });
        expect(screen.getByText('Close requested · waiting for the valve to report')).toBeInTheDocument();
        if (!current_state) expect(screen.getByText('stregaValve.neverSeen')).toBeInTheDocument();
        expect(screen.queryByText('Translated queued')).toBeNull();
    });

    it.each(['2026-05-29T09:59:59Z', '2026-05-29T10:00:00Z', undefined])(
        'keeps OPEN and waits when last_seen is %s, no later than CLOSE', (last_seen) => {
            renderCard({ current_state: 'OPEN', target_state: 'CLOSED', last_seen }, {
                irrigationActuations: [close()],
            });
            expect(screen.getByText('stregaValve.open')).toBeInTheDocument();
            expect(screen.getByText('Close requested · waiting for the valve to report')).toBeInTheDocument();
            expect(screen.queryByText(/still reporting open/)).toBeNull();
        },
    );

    it('clears a failed CLOSE after a newer report without crediting a closure', () => {
        renderCard({ current_state: 'OPEN', target_state: 'CLOSED', last_seen: '2026-05-29T10:01:00Z' }, {
            irrigationActuations: [close({ status: 'COMMAND_FAILED' })],
        });
        expect(screen.getByText('stregaValve.open')).toBeInTheDocument();
        expect(screen.queryByText(/Command failed|Translated closed|Close requested/)).toBeNull();
    });

    it('shows credited closure even when the CLOSE command says failed', () => {
        renderCard({ current_state: 'CLOSED', last_seen: '2026-05-29T10:01:00Z' }, {
            irrigationActuations: [close({ status: 'COMMAND_FAILED', reconciliationState: 'OBSERVED_CLOSED',
                observedCloseAt: '2026-05-29T10:01:00Z' })],
        });
        expect(screen.getByText(/Translated closed at/)).toBeInTheDocument();
        expect(screen.queryByText(/Command failed|Close requested/)).toBeNull();
    });

    it('shows an unconfirmed close while the valve still reports OPEN', () => {
        renderCard({ current_state: 'OPEN', target_state: 'CLOSED', last_seen: '2026-05-29T10:01:00Z' }, {
            irrigationActuations: [close({ status: 'OPEN_TIMEOUT', reconciliationState: 'STALE_NO_OBSERVATION' })],
        });
        expect(screen.getByText('stregaValve.open')).toBeInTheDocument();
        expect(screen.getByText('Close requested · still reporting open')).toBeInTheDocument();
        expect(screen.getByText('If it still reports open after the next report, close it again.')).toBeInTheDocument();
        expect(document.body.textContent).not.toMatch(/Translated closed|targetIntent.expired/);
    });

    it('shows only OPEN when the valve reopens after a credited close', () => {
        renderCard({ current_state: 'OPEN', target_state: 'CLOSED' }, {
            irrigationActuations: [close({ status: 'OPEN_TIMEOUT', observedCloseAt: '2026-05-29T10:01:00Z',
                reconciliationState: 'OBSERVED_CLOSED' })],
        });
        expect(screen.getByText('stregaValve.open')).toBeInTheDocument();
        expect(document.body.textContent).not.toMatch(/Close requested|Translated closed|Translated queued|targetIntent.expired/);
    });

    it.each(['OPEN', 'CLOSED', null] as const)('keeps Attention for a stale close with last report %s', (currentState) => {
        const summary = makeValveSummary({ currentState, targetState: 'CLOSED', recentStaleState: 'STALE_NO_OBSERVATION' });
        const glyph = deriveValveGlyphState(summary, Date.now());
        expect(valveGlyphLabel(glyph.state, translateForTest)).toBe('state.failed');
    });

    it.each([null, undefined])('does not infer CLOSE from duration %s', (duration) => {
        const row = actuationFixture();
        if (duration === null) Object.assign(row, { commandedDurationSeconds: null });
        else Reflect.deleteProperty(row, 'commandedDurationSeconds');
        renderCard({}, { irrigationActuations: [row] });
        expect(screen.getByText('Translated queued')).toBeInTheDocument();
        expect(screen.queryByText(/Close requested/)).toBeNull();
    });

    it('does not credit a timestamp alone while CLOSE is pending', () => {
        renderCard({ current_state: 'CLOSED' }, {
            irrigationActuations: [close({ observedCloseAt: '2026-05-29T10:01:00Z' })],
        });
        expect(screen.getByText('Close requested · waiting for the valve to report')).toBeInTheDocument();
        expect(screen.queryByText(/Translated closed at/)).toBeNull();
    });

    it('clears the request badge for a cancelled CLOSE', () => {
        renderCard({ current_state: 'OPEN' }, { irrigationActuations: [close({ status: 'CANCELLED' })] });
        expect(screen.getByText('stregaValve.open')).toBeInTheDocument();
        expect(screen.queryByText(/Close requested|Translated queued/)).toBeNull();
    });

    it('requires credited closure even when the irrigation projection says timeout', () => {
        renderCard({ current_state: 'CLOSED' }, {
            irrigationActuations: [close({ status: 'OPEN_TIMEOUT', reconciliationState: 'OBSERVED_CLOSED',
                observedCloseAt: '2026-05-29T10:01:00Z' })],
        });
        expect(screen.getByText(/Translated closed at/)).toBeInTheDocument();
    });

    it('keeps an unbounded pending CLOSE waiting past the opening timeout', () => {
        renderCard({ current_state: 'CLOSED' }, {
            irrigationActuations: [close({ status: 'OPEN_TIMEOUT', reconciliationState: 'PENDING_OBSERVATION' })],
        });
        expect(screen.getByText('Close requested · waiting for the valve to report')).toBeInTheDocument();
        expect(screen.queryByText(/Translated closed at/)).toBeNull();
    });

    it('does not infer a close from a target alone when history is missing', () => {
        renderCard({ current_state: 'OPEN', target_state: 'CLOSED' }, { irrigationActuations: [] });
        expect(screen.getByText('stregaValve.open')).toBeInTheDocument();
        expect(screen.queryByText(/Translated closed at|Close requested/)).toBeNull();
    });

    it('does not treat a failed command as waiting', () => {
        renderCard({ current_state: 'OPEN', target_state: 'CLOSED' }, {
            irrigationActuations: [close({ status: 'COMMAND_FAILED' })],
        });
        expect(screen.getByText('Command failed')).toBeInTheDocument();
        expect(screen.queryByText(/Close requested|Translated queued/)).toBeNull();
    });
});

describe('what the card says while water runs or without internet time', () => {
    const active = (reconciliationState: string) => ({
        activeValveActuation: { expectationId: 'exp-1', reconciliationState, commandedAt: '2026-05-29T10:00:00Z' },
    } as Partial<Device>);
    const cancelButton = () => screen.queryByRole('button', { name: /cancel queued open/i });

    it('offers no "Cancel queued open" for a running open: it would be booked as cancelled', () => {
        renderCard({ current_state: 'OPEN', target_state: 'OPEN', ...active('OBSERVED_RUNNING') });
        expect(cancelButton()).toBeNull();
    });

    it.each([
        ['the open still waits for the valve', {}],
        ['the valve is open for another reason', { current_state: 'OPEN', last_seen: '2026-05-29T10:01:00Z' }],
    ] as const)('offers it while %s', (_name, device) => {
        renderCard({ target_state: 'OPEN', ...active('PENDING_OBSERVATION'), ...device } as Partial<Device>, { irrigationActuations: [actuationFixture()] });
        expect(cancelButton()).toBeInTheDocument();
    });

    it.each([
        ['the gateway noted the open report', { current_state: 'CLOSED' }, [actuationFixture({ untimedReport: 'OPEN' })]],
        ['the gateway noted the closed report', { current_state: 'CLOSED' }, [actuationFixture({ untimedReport: 'CLOSED' })]],
        ['a Close is waiting', { current_state: 'OPEN' }, [actuationFixture({ commandedDurationSeconds: 0 })]],
    ] as const)('offers none when %s', (_name, device, irrigationActuations) => {
        renderCard({ target_state: 'OPEN', ...active('PENDING_OBSERVATION'), ...device } as Partial<Device>, { irrigationActuations });
        expect(cancelButton()).toBeNull();
    });

    it('never calls a requested close acknowledged because the open before it runs', () => {
        const device = { ...mockDevice, current_state: 'OPEN', target_state: 'CLOSED', ...active('OBSERVED_RUNNING') } as Device;
        const running = actuationFixture({ expectationId: 'open', commandedAt: '2026-05-29T09:00:00Z', status: 'RUNNING' });
        expect(getStregaTargetIntent(device, [running])).toBe('pending');
        expect(getStregaTargetIntent(device, [running, actuationFixture({ commandedDurationSeconds: 0 })])).toBeNull();
    });

    it('shows a run without internet time as reported, not as confirmed or waiting', () => {
        renderCard({ current_state: 'OPEN', target_state: 'OPEN' }, { irrigationActuations: [actuationFixture({ untimedReport: 'OPEN' })] });
        expect(screen.getByText('Translated open')).toBeInTheDocument();
        expect(screen.getByText('time not confirmed')).toBeInTheDocument();
        expect(screen.queryByText('Translated queued')).toBeNull();
    });

    it.each(['PENDING_OPEN', 'OPEN_TIMEOUT'] as const)('shows it as closed after the closed report, row status %s', (status) => {
        renderCard({ current_state: 'CLOSED', target_state: 'OPEN' }, { irrigationActuations: [actuationFixture({ status, untimedReport: 'CLOSED' })] });
        expect(screen.getByText('Translated closed')).toBeInTheDocument();
        expect(screen.getByText('time not confirmed')).toBeInTheDocument();
        expect(document.body.textContent).not.toMatch(/targetIntent|Translated queued|Translated closed at/);
    });

    it.each(['PENDING_OPEN', 'OPEN_TIMEOUT'] as const)('does not call it queued again when no closed report comes, row status %s', (status) => {
        renderCard({ current_state: 'OPEN', target_state: 'OPEN' }, { irrigationActuations: [actuationFixture({ status, untimedReport: 'OPEN' })] });
        expect(screen.getByText('time not confirmed')).toBeInTheDocument();
        expect(screen.queryByText('Translated queued')).toBeNull();
    });

    it.each([['OPEN', 'CLOSED'], ['CLOSED', 'OPEN']] as const)('leaves the note away when the valve reports %s and the run %s', (current_state, untimedReport) => {
        renderCard({ current_state, target_state: 'OPEN' }, { irrigationActuations: [actuationFixture({ untimedReport })] });
        expect(screen.queryByText('time not confirmed')).toBeNull();
        expect(document.body.textContent).not.toMatch(/Translated (open|closed|queued)|targetIntent/);
    });

    it('takes a newer CLOSED report as the answer to a close the gateway cannot credit', () => {
        renderCard({ current_state: 'CLOSED', target_state: 'CLOSED', last_seen: '2026-05-29T10:01:00Z' }, {
            irrigationActuations: [actuationFixture({ commandedDurationSeconds: 0 })],
        });
        expect(screen.getByText('Translated closed')).toBeInTheDocument();
        expect(screen.queryByText(/Close requested/)).toBeNull();
    });
});
