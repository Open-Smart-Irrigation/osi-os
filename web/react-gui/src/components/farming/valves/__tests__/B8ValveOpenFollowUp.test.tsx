import '@testing-library/jest-dom/vitest';
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { SWRConfig, useSWRConfig } from 'swr';
import { afterAll, beforeEach, describe, expect, it, vi } from 'vitest';

import enCommon from '../../../../../public/locales/en/common.json';
import enDevices from '../../../../../public/locales/en/devices.json';
import enValves from '../../../../../public/locales/en/valves.json';
import { ValveControlPanel } from '../ValveControlPanel';
import { ValveOpenDialog } from '../ValveOpenDialog';
import { devicesAPI, valvesAPI } from '../../../../services/api';
import { isValveOpenHeld, resetValveCommandHoldsForTest } from '../../../../services/valveCommandHold';
import type { ValveSummary } from '../../../../types/farming';

// B8 addendum 2 (CTO ruling on the lock length): the open dialog is locked for the command
// request only. The default-duration save and the list refresh follow on their own: they never
// lock a dialog, close one, or change what the command reported. Every client is intercepted.

const { resources } = vi.hoisted(() => ({ resources: {} as Record<string, unknown> }));

vi.mock('react-i18next', () => {
  const translate = (ns: string) => (key: string, options?: Record<string, unknown>): string => {
    const found = key.split('.').reduce<unknown>(
      (node, part) => (node && typeof node === 'object' ? (node as Record<string, unknown>)[part] : undefined),
      resources[ns],
    );
    const template = typeof found === 'string' ? found : String(options?.defaultValue ?? key);
    return template.replace(/\{\{\s*(\w+)\s*\}\}/g, (_match, name) => String(options?.[name] ?? ''));
  };
  return { useTranslation: (ns: string) => ({ t: translate(ns), i18n: { language: 'en' } }) };
});

vi.mock('../../../../services/api', () => ({
  devicesAPI: { controlValve: vi.fn(), cancelIrrigation: vi.fn(), rename: vi.fn(), remove: vi.fn(), getAll: vi.fn() },
  stregaAPI: {},
  valvesAPI: { list: vi.fn(), updateSettings: vi.fn(), setSchedulerStatus: vi.fn(), resendPlan: vi.fn() },
}));
vi.mock('../ValveScheduleDialog', () => ({ ValveScheduleDialog: () => null }));
vi.mock('../ValveServiceDialog', () => ({ ValveServiceDialog: () => null }));
vi.mock('../ValveScheduleOverview', () => ({ ValveScheduleOverview: () => null }));

Object.assign(resources, { common: enCommon, devices: enDevices, valves: enValves });

const EUI = '0016C001F1000001';
const OTHER_EUI = '0016C001F1000002';
function row(overrides: Partial<ValveSummary> = {}): ValveSummary {
  return {
    deviceEui: EUI, name: 'North Valve', zoneId: 1, zoneName: 'North Block', zoneUuid: 'uuid-1',
    timezone: 'Europe/Zurich', currentState: 'CLOSED', targetState: null, stregaGeneration: 'GEN1',
    flowRateLpm: null, flowRateSource: null, defaultOpenMinutes: null, schedulerStatus: 'ACTIVE',
    skipTodayDate: null, lastUplinkAt: null, activeActuation: null, recentStaleState: null, nextRun: null,
    scheduleCount: 0, pushState: { queued: 0, acked: 0, failed: 0, lastPlanQueuedAt: null, lastPlanAckedAt: null },
    lastClockSyncAckedAt: null, enclosureTemperatureC: null, enclosureHumidityPct: null, enclosureMeasuredAt: null,
    ...overrides,
  } as ValveSummary;
}

interface Deferred<T> { promise: Promise<T>; resolve: (value: T) => void; reject: (reason: unknown) => void }
function deferred<T>(): Deferred<T> {
  let resolve: (value: T) => void = () => undefined;
  let reject: (reason: unknown) => void = () => undefined;
  const promise = new Promise<T>((yes, no) => { resolve = yes; reject = no; });
  return { promise, resolve, reject };
}

/** Takes the next call of a mocked client and leaves it pending. */
function holdNext<T>(client: unknown): Deferred<T> {
  const next = deferred<T>();
  vi.mocked(client as () => Promise<T>).mockReturnValueOnce(next.promise);
  return next;
}
const settle = (work: () => void) => act(async () => { work(); });

let setRows: (rows: ValveSummary[]) => Promise<unknown>;
function CacheHandle() {
  const { mutate } = useSWRConfig();
  setRows = rows => mutate('/api/valves', rows, { revalidate: false });
  return null;
}

type User = ReturnType<typeof userEvent.setup>;
const dialog = () => screen.getByRole('dialog');
const openDialog = () => screen.getByRole('dialog', { name: 'Open North Valve' });
const noDialog = () => expect(screen.queryByRole('dialog')).not.toBeInTheDocument();
const openButton = () => screen.getAllByRole('button', { name: 'Open' })[0];
const minutes = () => within(openDialog()).getByRole('spinbutton');
const confirm = () => fireEvent.click(within(openDialog()).getByRole('button', { name: /^Open for/ }));
const commands = () => vi.mocked(devicesAPI.controlValve).mock.calls;
const saves = () => vi.mocked(valvesAPI.updateSettings).mock.calls;
const lists = () => vi.mocked(valvesAPI.list).mock.calls.length;
const FIVE = [EUI, { action: 'OPEN_FOR_DURATION', duration_seconds: 300 }];
const noAnswer = () => Object.assign(new Error('timeout of 30000ms exceeded'), { code: 'ECONNABORTED' });
const COULD_NOT_SEND = enValves.openDialog.error;

const LEAVE: Array<[string, (user: User) => Promise<void>]> = [
  ['Cancel', user => user.click(within(dialog()).getByRole('button', { name: 'Cancel' }))],
  ['header close', user => user.click(within(dialog()).getByRole('button', { name: 'Close' }))],
  ['Escape', user => user.keyboard('{Escape}')],
  ['backdrop', user => user.click(dialog().parentElement as HTMLElement)],
];

async function renderPanel(rows: ValveSummary[] = [row()], onUpdate: () => void = vi.fn()) {
  vi.mocked(valvesAPI.list).mockResolvedValueOnce(rows);
  const panel = (key: number) => (
    <SWRConfig value={{ provider: () => new Map(), dedupingInterval: 0, refreshInterval: 0, revalidateOnFocus: false }}>
      <CacheHandle />
      <ValveControlPanel key={key} onUpdate={onUpdate} canWrite />
    </SWRConfig>
  );
  const view = render(panel(0));
  await screen.findAllByRole('button', { name: 'Open' });
  return () => view.rerender(panel(1));
}

/** Opens the dialog and confirms five minutes; the command answers at once unless it is held. */
function openAndConfirm() {
  fireEvent.click(openButton());
  confirm();
}

const warn = vi.spyOn(console, 'warn');
beforeEach(() => {
  resetValveCommandHoldsForTest();
  vi.resetAllMocks();
  warn.mockImplementation(() => undefined);
  vi.mocked(valvesAPI.list).mockResolvedValue([row()]);
  vi.mocked(devicesAPI.controlValve).mockResolvedValue(undefined);
  vi.mocked(valvesAPI.updateSettings).mockResolvedValue(undefined as never);
});
afterAll(() => { warn.mockRestore(); });

describe('ValveOpenDialog', () => {
  it('releases its lock and closes before the follow-up starts', async () => {
    const order: string[] = [];
    const onClose = vi.fn(() => { order.push('close'); });
    const followUp = () => {
      order.push('follow-up');
      // The lock is gone: Escape reaches onClose again.
      fireEvent.keyDown(document.body, { key: 'Escape' });
    };
    render(<ValveOpenDialog valve={row()} open onClose={onClose} onSubmit={() => Promise.resolve(followUp)} />);
    confirm();
    await waitFor(() => expect(order).toEqual(['close', 'follow-up', 'close']));
  });
});

describe('phase 1: the command is pending', () => {
  it.each(LEAVE)('%s does not leave, and nothing else has started', async (_name, leave) => {
    const user = userEvent.setup();
    const command = holdNext<void>(devicesAPI.controlValve);
    await renderPanel();
    const before = lists();
    openAndConfirm();
    await leave(user);
    expect(openDialog()).toBeInTheDocument();
    confirm();
    expect(commands()).toEqual([FIVE]);
    expect(saves()).toEqual([]);
    expect(lists()).toBe(before);

    await settle(() => command.resolve());
    await waitFor(noDialog);
    expect(commands()).toEqual([FIVE]);
  });

  it('keeps one command per valve when the row drops out of the list and comes back', async () => {
    const command = holdNext<void>(devicesAPI.controlValve);
    await renderPanel();
    openAndConfirm();
    await act(async () => { await setRows([]); });
    noDialog();
    await act(async () => { await setRows([row()]); });
    // The dialog is back as a new instance without the first one's lock.
    confirm();
    expect(await within(openDialog()).findByText(COULD_NOT_SEND)).toBeInTheDocument();
    expect(commands()).toEqual([FIVE]);

    await settle(() => command.resolve());
    await waitFor(noDialog);
    expect(commands()).toEqual([FIVE]);
    await waitFor(() => expect(saves()).toEqual([[EUI, { defaultOpenMinutes: 5 }]]));
  });

  it('does not close a newer dialog of another valve when it answers late', async () => {
    const command = holdNext<void>(devicesAPI.controlValve);
    const other = row({ deviceEui: OTHER_EUI, name: 'South Valve' });
    await renderPanel([row(), other]);
    vi.mocked(valvesAPI.list).mockResolvedValue([row(), other]);
    openAndConfirm();
    await act(async () => { await setRows([other]); });
    noDialog();
    fireEvent.click(openButton());
    expect(screen.getByRole('dialog', { name: 'Open South Valve' })).toBeInTheDocument();

    await settle(() => command.resolve());
    await waitFor(() => expect(lists()).toBe(2));
    await act(async () => undefined);
    expect(screen.getByRole('dialog', { name: 'Open South Valve' })).toBeInTheDocument();
    expect(commands()).toEqual([FIVE]);
  });
});

describe('phase 2: the save is pending', () => {
  it('has closed the dialog, returned focus and not started the refresh', async () => {
    const save = holdNext<void>(valvesAPI.updateSettings);
    await renderPanel();
    const before = lists();
    openButton().focus();
    openAndConfirm();
    await waitFor(noDialog);
    expect(openButton()).toHaveFocus();
    expect(saves()).toEqual([[EUI, { defaultOpenMinutes: 5 }]]);
    expect(lists()).toBe(before);
    await settle(() => save.resolve());
    await waitFor(() => expect(lists()).toBe(before + 1));
  });

  it.each(LEAVE)('%s leaves a newly opened dialog and sends nothing', async (_name, leave) => {
    const user = userEvent.setup();
    const save = holdNext<void>(valvesAPI.updateSettings);
    await renderPanel();
    openAndConfirm();
    await waitFor(noDialog);
    fireEvent.click(openButton());
    expect(openDialog()).toBeInTheDocument();
    await leave(user);
    noDialog();
    expect(commands()).toEqual([FIVE]);
    await settle(() => save.resolve());
  });

  it.each(['same panel', 'remounted panel'])('saves the second duration last with the %s', async (placement) => {
    const first = holdNext<void>(valvesAPI.updateSettings);
    const remount = await renderPanel();
    openAndConfirm();
    await waitFor(noDialog);
    if (placement === 'remounted panel') remount();
    fireEvent.click(openButton());
    fireEvent.change(minutes(), { target: { value: '22' } });
    confirm();
    await waitFor(noDialog);
    const firstSave = [EUI, { defaultOpenMinutes: 5 }];
    try {
      expect(commands()).toEqual([FIVE, [EUI, { action: 'OPEN_FOR_DURATION', duration_seconds: 1320 }]]);
      expect(saves()).toEqual([firstSave]);
    } finally {
      await settle(() => first.resolve());
    }
    await waitFor(() => expect(saves()).toEqual([firstSave, [EUI, { defaultOpenMinutes: 22 }]]));
  });
});

describe('phase 3: the refresh is pending', () => {
  it.each(LEAVE)('%s leaves a newly opened dialog and sends nothing', async (_name, leave) => {
    const user = userEvent.setup();
    await renderPanel();
    const refresh = holdNext<ValveSummary[]>(valvesAPI.list);
    openAndConfirm();
    await waitFor(noDialog);
    await waitFor(() => expect(lists()).toBe(2));
    fireEvent.click(openButton());
    expect(openDialog()).toBeInTheDocument();
    await leave(user);
    noDialog();
    expect(commands()).toEqual([FIVE]);
    await settle(() => refresh.resolve([row()]));
  });

  it('late completion neither closes, locks nor refills a newly opened dialog', async () => {
    const save = holdNext<void>(valvesAPI.updateSettings);
    const onUpdate = vi.fn();
    await renderPanel([row()], onUpdate);
    const refresh = holdNext<ValveSummary[]>(valvesAPI.list);
    openAndConfirm();
    await waitFor(noDialog);
    fireEvent.click(openButton());
    fireEvent.change(minutes(), { target: { value: '22' } });

    await settle(() => save.resolve());
    await waitFor(() => expect(lists()).toBe(2));
    await settle(() => refresh.resolve([row({ defaultOpenMinutes: 5 })]));
    await waitFor(() => expect(onUpdate).toHaveBeenCalledTimes(1));
    expect(minutes()).toHaveValue(22);
    expect(within(openDialog()).getByRole('button', { name: 'Open for 22 min' })).toBeEnabled();
    expect(commands()).toEqual([FIVE]);
  });
});

describe('the command result does not depend on the follow-up', () => {
  it('after no answer: closes, says so, holds opening and starts no save', async () => {
    vi.mocked(devicesAPI.controlValve).mockRejectedValueOnce(noAnswer());
    await renderPanel();
    const reading = holdNext<ValveSummary[]>(valvesAPI.list);
    openAndConfirm();
    expect(await screen.findByText(enValves.commandNoAnswer.open)).toBeInTheDocument();
    noDialog();
    expect(isValveOpenHeld(EUI)).toBe(true);
    expect(openButton()).toBeDisabled();
    expect(saves()).toEqual([]);

    await settle(() => reading.resolve([row()]));
    await waitFor(() => expect(openButton()).toBeEnabled());
    expect(screen.getByText(enValves.commandNoAnswer.open)).toBeInTheDocument();
    expect(commands()).toEqual([FIVE]);
  });

  it('a refresh that began before a no-answer does not release its hold or clear its message', async () => {
    await renderPanel();
    const older = holdNext<ValveSummary[]>(valvesAPI.list);
    openAndConfirm();
    await waitFor(noDialog);
    await waitFor(() => expect(lists()).toBe(2));

    vi.mocked(devicesAPI.controlValve).mockRejectedValueOnce(noAnswer());
    const newer = holdNext<ValveSummary[]>(valvesAPI.list);
    openAndConfirm();
    expect(await screen.findByText(enValves.commandNoAnswer.open)).toBeInTheDocument();
    await waitFor(() => expect(lists()).toBe(3));

    await settle(() => older.resolve([row()]));
    expect(isValveOpenHeld(EUI)).toBe(true);
    expect(openButton()).toBeDisabled();
    expect(screen.getByText(enValves.commandNoAnswer.open)).toBeInTheDocument();

    await settle(() => newer.resolve([row()]));
    await waitFor(() => expect(isValveOpenHeld(EUI)).toBe(false));
    expect(screen.getByText(enValves.commandNoAnswer.open)).toBeInTheDocument();
    expect(saves()).toEqual([[EUI, { defaultOpenMinutes: 5 }]]);
  });

  it('a failed save is logged, still refreshes and is not an open failure', async () => {
    vi.mocked(valvesAPI.updateSettings).mockRejectedValueOnce(new Error('pref save failed'));
    const onUpdate = vi.fn();
    await renderPanel([row()], onUpdate);
    openAndConfirm();
    await waitFor(() => expect(onUpdate).toHaveBeenCalledTimes(1));
    await waitFor(noDialog);
    expect(lists()).toBe(2);
    expect(warn).toHaveBeenCalledWith('Failed to save the default open-minutes preference', expect.any(Error));
    expect(screen.queryByText(COULD_NOT_SEND)).not.toBeInTheDocument();
    expect(isValveOpenHeld(EUI)).toBe(false);
    expect(commands()).toEqual([FIVE]);
  });

  it('a failed reload is logged and never reads as "could not send"', async () => {
    const onUpdate = vi.fn(() => { throw new Error('dashboard reload failed'); });
    await renderPanel([row()], onUpdate);
    openAndConfirm();
    await waitFor(() => expect(onUpdate).toHaveBeenCalledTimes(1));
    await waitFor(noDialog);
    expect(screen.queryByText(COULD_NOT_SEND)).not.toBeInTheDocument();
    expect(warn).toHaveBeenCalledWith('Failed to refresh the valve list after an open', expect.any(Error));
    expect(commands()).toEqual([FIVE]);
  });

  it('a refused command still shows in the dialog, starts no follow-up and can be dismissed', async () => {
    const user = userEvent.setup();
    vi.mocked(devicesAPI.controlValve).mockRejectedValueOnce({ response: { status: 409, data: {} } });
    await renderPanel();
    const before = lists();
    openAndConfirm();
    expect(await within(openDialog()).findByText(COULD_NOT_SEND)).toBeInTheDocument();
    await user.keyboard('{Escape}');
    noDialog();
    expect(saves()).toEqual([]);
    expect(lists()).toBe(before);
    expect(commands()).toEqual([FIVE]);
  });
});
