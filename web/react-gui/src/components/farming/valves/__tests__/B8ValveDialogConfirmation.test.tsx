import '@testing-library/jest-dom/vitest';
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { SWRConfig } from 'swr';
import { beforeEach, describe, expect, it, vi } from 'vitest';

import enCommon from '../../../../../public/locales/en/common.json';
import enDevices from '../../../../../public/locales/en/devices.json';
import enValves from '../../../../../public/locales/en/valves.json';
import { ValveControlPanel } from '../ValveControlPanel';
import { ValveServiceDialog } from '../ValveServiceDialog';
import { ValveSettingsDialog } from '../ValveSettingsDialog';
import { devicesAPI, stregaAPI, valvesAPI } from '../../../../services/api';
import { resetValveCommandHoldsForTest } from '../../../../services/valveCommandHold';
import type { Device, ValveSummary } from '../../../../types/farming';

// B8: the valve dialogs' confirmations. Leaving before submission sends nothing; once a command
// is in flight, leaving is not offered (it would look like a cancel); a confirmation sends once,
// and sends what was confirmed. Every command client is intercepted.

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
  stregaAPI: {
    setUplinkInterval: vi.fn(), setModel: vi.fn(), setTimedAction: vi.fn(),
    setMagnetEnabled: vi.fn(), setPartialOpening: vi.fn(), setFlushing: vi.fn(),
  },
  valvesAPI: { list: vi.fn(), updateSettings: vi.fn(), setSchedulerStatus: vi.fn(), resendPlan: vi.fn() },
}));
vi.mock('../ValveScheduleDialog', () => ({ ValveScheduleDialog: () => null }));
vi.mock('../ValveScheduleOverview', () => ({ ValveScheduleOverview: () => null }));

Object.assign(resources, { common: enCommon, devices: enDevices, valves: enValves });

const EUI = '0016C001F1000001';
const valve = {
  deviceEui: EUI, name: 'North Valve', zoneId: 1, zoneName: 'North Block', zoneUuid: 'uuid-1',
  timezone: 'Europe/Zurich', currentState: 'CLOSED', targetState: null, stregaGeneration: 'GEN1',
  flowRateLpm: null, flowRateSource: null, defaultOpenMinutes: null, schedulerStatus: 'ACTIVE',
  skipTodayDate: null, lastUplinkAt: null, activeActuation: null, recentStaleState: null, nextRun: null,
  scheduleCount: 0, pushState: { queued: 0, acked: 0, failed: 0, lastPlanQueuedAt: null, lastPlanAckedAt: null },
  lastClockSyncAckedAt: null, enclosureTemperatureC: null, enclosureHumidityPct: null, enclosureMeasuredAt: null,
} as ValveSummary;
const motorized = { deveui: EUI, name: 'North Valve', type_id: 'STREGA_VALVE', latest_data: {}, strega_model: 'MOTORIZED' } as unknown as Device;

const READS = new Set(['getAll', 'list']);
function expectNothingSent() {
  for (const client of [devicesAPI, stregaAPI, valvesAPI]) {
    for (const [name, method] of Object.entries(client)) {
      if (!READS.has(name)) expect(method, name).not.toHaveBeenCalled();
    }
  }
}

function pending(): { promise: Promise<void>; answer: () => void } {
  let answer: () => void = () => undefined;
  const promise = new Promise<void>(resolve => { answer = resolve; });
  return { promise, answer: () => answer() };
}

/** Both activations reach the handler before React can re-render the control as disabled. */
function activateTwiceInOneBatch(button: HTMLElement) {
  act(() => { button.click(); button.click(); });
}

const wrap = (node: React.ReactElement) => (
  <SWRConfig value={{ provider: () => new Map(), dedupingInterval: 0 }}>{node}</SWRConfig>
);
const dialog = () => screen.getByRole('dialog');
const inDialog = (name: string | RegExp) => within(dialog()).getByRole('button', { name });

beforeEach(() => {
  resetValveCommandHoldsForTest();
  vi.resetAllMocks();
  vi.mocked(valvesAPI.list).mockResolvedValue([valve]);
  vi.mocked(devicesAPI.getAll).mockResolvedValue([motorized]);
});

const LEAVE: Array<[string, (user: ReturnType<typeof userEvent.setup>) => Promise<void>]> = [
  ['header close', user => user.click(inDialog('Close'))],
  ['Escape', user => user.keyboard('{Escape}')],
  ['backdrop', user => user.click(dialog().parentElement as HTMLElement)],
];

describe('ValveOpenDialog from the control panel', () => {
  async function openDialog(user: ReturnType<typeof userEvent.setup>) {
    render(wrap(<ValveControlPanel onUpdate={vi.fn()} canWrite />));
    const openButton = await screen.findByRole('button', { name: 'Open' });
    openButton.focus();
    await user.keyboard('{Enter}');
    return openButton;
  }
  const confirmButton = () => inDialog(/^Open for/);

  it.each([...LEAVE, ['Cancel', (user: ReturnType<typeof userEvent.setup>) => user.click(inDialog('Cancel'))] as (typeof LEAVE)[number]])(
    '%s before submission sends nothing and returns focus', async (_name, leave) => {
      const user = userEvent.setup();
      const openButton = await openDialog(user);
      await leave(user);
      expect(screen.queryByRole('dialog')).not.toBeInTheDocument();
      expect(openButton).toHaveFocus();
      expectNothingSent();
    });

  it.each(LEAVE.slice(1))('%s does not leave while the command is in flight', async (_name, leave) => {
    const user = userEvent.setup();
    const { promise, answer } = pending();
    vi.mocked(devicesAPI.controlValve).mockReturnValue(promise);
    await openDialog(user);
    fireEvent.click(confirmButton());
    await leave(user);
    expect(screen.queryByRole('dialog'), 'an in-flight command must not look cancelled').toBeInTheDocument();
    await act(async () => { answer(); });
    await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument());
    expect(vi.mocked(devicesAPI.controlValve).mock.calls).toEqual([[EUI, { action: 'OPEN_FOR_DURATION', duration_seconds: 300 }]]);
  });

  it('cannot be left and confirmed again while the first command is in flight', async () => {
    const user = userEvent.setup();
    const { promise, answer } = pending();
    vi.mocked(devicesAPI.controlValve).mockReturnValue(promise);
    const openButton = await openDialog(user);
    fireEvent.click(confirmButton());
    await user.keyboard('{Escape}');
    fireEvent.click(openButton);
    fireEvent.click(confirmButton());
    expect(devicesAPI.controlValve).toHaveBeenCalledTimes(1);
    await act(async () => { answer(); });
    await waitFor(() => expect(screen.queryByRole('dialog'), 'the accepted open must close its dialog').not.toBeInTheDocument());
  });

  it('sends once when Confirm is activated twice in one batch', async () => {
    const user = userEvent.setup();
    const { promise, answer } = pending();
    vi.mocked(devicesAPI.controlValve).mockReturnValue(promise);
    await openDialog(user);
    activateTwiceInOneBatch(confirmButton());
    expect(devicesAPI.controlValve).toHaveBeenCalledTimes(1);
    await act(async () => { answer(); });
  });

  it('ignores a pointer tap on Confirm that arrives in the settle window (second half of a double tap)', async () => {
    const user = userEvent.setup();
    vi.mocked(devicesAPI.controlValve).mockResolvedValue(undefined);
    await openDialog(user);
    fireEvent.click(confirmButton(), { detail: 1 });
    expectNothingSent();
    await act(async () => { await new Promise(resolve => setTimeout(resolve, 550)); });
    fireEvent.click(confirmButton(), { detail: 1 });
    expect(devicesAPI.controlValve).toHaveBeenCalledTimes(1);
    await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument());
  });
});

describe('ValveSettingsDialog close override', () => {
  function Host() {
    return wrap(<ValveSettingsDialog valve={valve} open onClose={onClose} onChanged={vi.fn()} />);
  }
  const onClose = vi.fn();
  const arm = () => fireEvent.click(inDialog('Close valve now'));

  it.each([...LEAVE, ['Cancel', (user: ReturnType<typeof userEvent.setup>) => user.click(inDialog('Cancel'))] as (typeof LEAVE)[number]])(
    '%s while armed sends nothing', async (_name, leave) => {
      const user = userEvent.setup();
      render(<Host />);
      arm();
      await leave(user);
      expectNothingSent();
    });

  it('moves focus to Cancel when armed', () => {
    render(<Host />);
    arm();
    expect(inDialog('Cancel')).toHaveFocus();
  });

  it('ignores a pointer tap on the confirmation that replaced the pressed button', () => {
    vi.mocked(devicesAPI.controlValve).mockResolvedValue(undefined);
    render(<Host />);
    arm();
    fireEvent.click(inDialog('Yes, close it'), { detail: 2 });
    expectNothingSent();
  });

  it('sends one CLOSE when the confirmation is activated twice in one batch', async () => {
    const { promise, answer } = pending();
    vi.mocked(devicesAPI.controlValve).mockReturnValue(promise);
    render(<Host />);
    arm();
    activateTwiceInOneBatch(inDialog('Yes, close it'));
    expect(vi.mocked(devicesAPI.controlValve).mock.calls).toEqual([[EUI, { action: 'CLOSE' }]]);
    await act(async () => { answer(); });
  });

  it.each(LEAVE.slice(1))('%s does not leave while the close is in flight', async (_name, leave) => {
    const user = userEvent.setup();
    const { promise, answer } = pending();
    vi.mocked(devicesAPI.controlValve).mockReturnValue(promise);
    render(<Host />);
    arm();
    fireEvent.click(inDialog('Yes, close it'));
    await leave(user);
    expect(onClose).not.toHaveBeenCalled();
    await act(async () => { answer(); });
  });
});

it('explains the opening time and points to the plain close button', async () => {
  render(wrap(<ValveServiceDialog valve={valve} open onClose={vi.fn()} onChanged={vi.fn()} />));
  const section = (await screen.findByText('Timed action')).closest('section')!;
  expect(section.querySelector('option[value="CLOSE"]')).toBeNull();
  expect(section).toHaveTextContent('This opens the valve for the selected time.');
  expect(section).toHaveTextContent(enValves.settingsDialog.closeValve);
});

const SERVICE = [
  { name: 'timed', field: `#service-timed-amount-${EUI}`, send: 'Send timed action', method: 'setTimedAction',
    payload: { action: 'OPEN', unit: 'minutes', amount: 20 }, title: 'Send this timed action?',
    selects: [['Minutes', 'hours']] },
  { name: 'partial', field: `#service-partial-percentage-${EUI}`, send: 'Send partial opening', method: 'setPartialOpening',
    payload: { action: 'OPEN', percentage: 20 }, title: 'Send this partial opening?',
    selects: [['Partial opening', 'CLOSE']] },
  { name: 'flush', field: `#service-flush-percentage-${EUI}`, send: 'Send flushing', method: 'setFlushing',
    payload: { returnPosition: 'OPEN', percentage: 20 }, title: 'Send this flush?',
    selects: [['Return to', 'CLOSE']] },
] as const;

describe.each(SERVICE)('ValveServiceDialog $name confirmation', ({ field, send, method, payload, title, selects }) => {
  const onClose = vi.fn();
  const input = () => dialog().querySelector(field) as HTMLInputElement;
  async function arm() {
    render(wrap(<ValveServiceDialog valve={valve} open onClose={onClose} onChanged={vi.fn()} />));
    await waitFor(() => expect(inDialog('Send flushing')).toBeEnabled());
    fireEvent.change(input(), { target: { value: '20' } });
    fireEvent.click(inDialog(send));
    expect(screen.getByText(title)).toBeInTheDocument();
  }
  const confirm = () => inDialog('Yes, send it');

  it.each([...LEAVE, ['Cancel', (user: ReturnType<typeof userEvent.setup>) => user.click(inDialog('Cancel'))] as (typeof LEAVE)[number]])(
    '%s while armed sends nothing', async (_name, leave) => {
      const user = userEvent.setup();
      await arm();
      await leave(user);
      expectNothingSent();
    });

  it('moves focus to Cancel when armed', async () => {
    await arm();
    expect(inDialog('Cancel')).toHaveFocus();
  });

  it('withdraws the confirmation when its value is edited', async () => {
    await arm();
    fireEvent.change(input(), { target: { value: '90' } });
    expect(screen.queryByText(title)).not.toBeInTheDocument();
    expectNothingSent();
  });

  it.each((selects as ReadonlyArray<readonly [string, string]>).map(([label, value]): [string, string] => [label, value]))('withdraws the confirmation when "%s" changes to %s', async (label, value) => {
    await arm();
    fireEvent.change(within(dialog()).getByRole('combobox', { name: label }), { target: { value } });
    expect(screen.queryByText(title)).not.toBeInTheDocument();
    expectNothingSent();
  });

  it('sends the confirmed payload once when activated twice in one batch', async () => {
    const { promise, answer } = pending();
    vi.mocked(stregaAPI[method]).mockReturnValue(promise);
    await arm();
    activateTwiceInOneBatch(confirm());
    expect(vi.mocked(stregaAPI[method]).mock.calls).toEqual([[EUI, payload]]);
    await act(async () => { answer(); });
  });

  it('ignores a pointer tap on the confirmation in the settle window', async () => {
    vi.mocked(stregaAPI[method]).mockResolvedValue(undefined);
    await arm();
    fireEvent.click(confirm(), { detail: 2 });
    expectNothingSent();
  });

  it.each(LEAVE)('%s does not leave while the command is in flight', async (_name, leave) => {
    const user = userEvent.setup();
    const { promise, answer } = pending();
    vi.mocked(stregaAPI[method]).mockReturnValue(promise);
    await arm();
    fireEvent.click(confirm());
    await leave(user).catch(() => undefined); // a disabled control may refuse the pointer
    expect(onClose).not.toHaveBeenCalled();
    await act(async () => { answer(); });
  });
});
