import '@testing-library/jest-dom/vitest';
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { beforeEach, describe, expect, it, vi } from 'vitest';

import enCommon from '../../../../public/locales/en/common.json';
import enDevices from '../../../../public/locales/en/devices.json';
import enValves from '../../../../public/locales/en/valves.json';
import { StregaValveCard } from '../StregaValveCard';
import { devicesAPI, stregaAPI, valvesAPI } from '../../../services/api';
import { holdValveOpen, resetValveCommandHoldsForTest } from '../../../services/valveCommandHold';
import type { Device, ValveSummary } from '../../../types/farming';

// UI FIX-LIST 72 (B8): opening from the devices-tab STREGA card must be confirmed in a dialog
// that can be cancelled. Every way out before submission sends nothing; a confirmation sends
// the same single command the card sends today. Every command client is intercepted.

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

vi.mock('../../../services/api', () => ({
  devicesAPI: { controlValve: vi.fn(), cancelIrrigation: vi.fn(), rename: vi.fn(), remove: vi.fn() },
  stregaAPI: {
    setUplinkInterval: vi.fn(), setModel: vi.fn(), setTimedAction: vi.fn(),
    setMagnetEnabled: vi.fn(), setPartialOpening: vi.fn(), setFlushing: vi.fn(),
  },
  valvesAPI: { list: vi.fn(), updateSettings: vi.fn(), setSchedulerStatus: vi.fn(), resendPlan: vi.fn() },
  valveAPI: { getTodayLiters: vi.fn().mockResolvedValue({ liters: null, source: 'unknown' }) },
  sensorAPI: { getHistory: vi.fn().mockResolvedValue([]) },
}));

Object.assign(resources, { common: enCommon, devices: enDevices, valves: enValves });

const EUI = '0016C001F1000001';
const device = {
  deveui: EUI, name: 'North Valve', type_id: 'STREGA_VALVE', latest_data: {}, current_state: 'CLOSED', target_state: 'CLOSED',
} as unknown as Device;
const valveRow = {
  deviceEui: EUI, name: 'North Valve', zoneId: 1, zoneName: 'North Block', zoneUuid: 'uuid-1',
  timezone: 'Europe/Zurich', currentState: 'CLOSED', targetState: null, stregaGeneration: 'GEN1',
  // A saved default that differs from the card's own 5 min: it must not change what the card sends.
  flowRateLpm: 12, flowRateSource: 'measured', defaultOpenMinutes: 45, schedulerStatus: 'ACTIVE',
  skipTodayDate: null, lastUplinkAt: null, activeActuation: null, recentStaleState: null, nextRun: null,
  scheduleCount: 0, pushState: { queued: 0, acked: 0, failed: 0, lastPlanQueuedAt: null, lastPlanAckedAt: null },
  lastClockSyncAckedAt: null, enclosureTemperatureC: null, enclosureHumidityPct: null, enclosureMeasuredAt: null,
} as ValveSummary;

const FIVE_MINUTES = { action: 'OPEN_FOR_DURATION', duration_seconds: 300 };

function expectNothingSent() {
  for (const client of [devicesAPI, stregaAPI, valvesAPI]) {
    for (const [name, method] of Object.entries(client)) expect(method, name).not.toHaveBeenCalled();
  }
}

function expectOneOpen(payload = FIVE_MINUTES) {
  expect(vi.mocked(devicesAPI.controlValve).mock.calls).toEqual([[EUI, payload]]);
  vi.mocked(devicesAPI.controlValve).mockClear();
  expectNothingSent();
}

function card(props: Partial<React.ComponentProps<typeof StregaValveCard>> = {}) {
  return <StregaValveCard device={device} onUpdate={vi.fn()} removeContext="farm" valve={valveRow} {...props} />;
}

// The opener is the only card control whose label starts with "Open"; a disabled one counts too.
const opener = () => screen.getByRole('button', { name: /^Open \d+ min$/ });
const dialog = () => screen.getByRole('dialog', { name: 'Open North Valve' });
// Keyboard-equivalent activation (click detail 0), independent of the pointer settle window.
const confirm = () => fireEvent.click(within(dialog()).getByRole('button', { name: /^Open for/ }));

describe('StregaValveCard: cancellable open confirmation (FIX-LIST 72)', () => {
  beforeEach(() => {
    resetValveCommandHoldsForTest();
    vi.clearAllMocks();
    vi.mocked(devicesAPI.controlValve).mockResolvedValue(undefined);
  });

  describe('activating Open twice sends nothing', () => {
    it.each<[string, (user: ReturnType<typeof userEvent.setup>) => Promise<void>]>([
      ['double click', user => user.dblClick(opener())],
      ['Enter twice', async user => { opener().focus(); await user.keyboard('{Enter}{Enter}'); }],
      ['held Enter', async user => { opener().focus(); await user.keyboard('{Enter>6/}'); }],
      ['Space twice', async user => { opener().focus(); await user.keyboard('[Space][Space]'); }],
    ])('%s', async (_name, activate) => {
      const user = userEvent.setup();
      render(card());
      await activate(user);
      expectNothingSent();

      // The mock is live: one explicit confirmation sends exactly one command.
      confirm();
      await waitFor(() => expect(devicesAPI.controlValve).toHaveBeenCalled());
      expectOneOpen();
    });
  });

  describe('every way out before submission sends nothing and disarms', () => {
    it.each<[string, (user: ReturnType<typeof userEvent.setup>) => Promise<void>]>([
      ['Cancel', user => user.click(within(dialog()).getByRole('button', { name: 'Cancel' }))],
      ['Cancel by keyboard', async user => {
        within(dialog()).getByRole('button', { name: 'Cancel' }).focus();
        await user.keyboard('{Enter}');
      }],
      ['header close', user => user.click(within(dialog()).getByRole('button', { name: 'Close' }))],
      ['Escape', user => user.keyboard('{Escape}')],
      ['backdrop', user => user.click(dialog().parentElement as HTMLElement)],
    ])('%s', async (_name, leave) => {
      const user = userEvent.setup();
      render(card());
      opener().focus();
      await user.keyboard('{Enter}');
      expect(screen.queryByRole('dialog'), 'Open must offer a cancellable dialog').toBeInTheDocument();

      await leave(user);
      expect(screen.queryByRole('dialog')).not.toBeInTheDocument();
      expect(opener()).toHaveFocus();
      expectNothingSent();

      // Nothing stays armed: the next activation asks again instead of sending.
      await user.keyboard('{Enter}');
      expectNothingSent();
      confirm();
      await waitFor(() => expect(devicesAPI.controlValve).toHaveBeenCalled());
      expectOneOpen();
    });
  });

  it('never puts initial focus on a control that sends, and keeps Tab inside the dialog', async () => {
    const user = userEvent.setup();
    render(card());
    opener().focus();
    await user.keyboard('{Enter}');
    expect(within(dialog()).getByRole('spinbutton')).toHaveFocus();
    for (let presses = 0; presses < 12; presses += 1) {
      await user.tab();
      expect(dialog()).toContainElement(document.activeElement as HTMLElement);
    }
    expectNothingSent();
  });

  it('starts from the minutes on the card, not the saved default, and sends only the timed open', async () => {
    const user = userEvent.setup();
    const onUpdate = vi.fn();
    render(card({ onUpdate }));
    const minutes = screen.getByLabelText('Duration (min)');
    await user.clear(minutes);
    await user.type(minutes, '12');
    await user.click(opener());
    expect(within(dialog()).getByRole('spinbutton')).toHaveValue(12);
    expectNothingSent();

    confirm();
    await waitFor(() => expect(onUpdate).toHaveBeenCalledTimes(1));
    expectOneOpen({ action: 'OPEN_FOR_DURATION', duration_seconds: 720 });
    await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument());
    expect(opener()).toHaveFocus();
  });

  it('works for a valve that has no valve-list row yet', async () => {
    const user = userEvent.setup();
    render(card({ valve: null }));
    await user.click(opener());
    expect(dialog()).toBeInTheDocument();
    confirm();
    await waitFor(() => expect(devicesAPI.controlValve).toHaveBeenCalled());
    expectOneOpen();
  });

  it('does not open the confirmation for an invalid duration', async () => {
    const user = userEvent.setup();
    render(card());
    const minutes = screen.getByLabelText('Duration (min)');
    await user.clear(minutes);
    await user.type(minutes, '256');
    await user.click(opener());
    expect(screen.getByText('Enter an open duration between 1 and 255 minutes.')).toBeInTheDocument();
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument();
    expectNothingSent();
  });

  it('drops the confirmation unsent when the card becomes read-only', async () => {
    const user = userEvent.setup();
    const view = render(card());
    await user.click(opener());
    expect(dialog()).toBeInTheDocument();
    view.rerender(card({ readOnly: true }));
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument();
    view.rerender(card());
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument();
    expectNothingSent();
  });

  it('sends nothing when another surface starts the open hold while the confirmation is up', async () => {
    const user = userEvent.setup();
    render(card());
    await user.click(opener());
    act(() => { holdValveOpen(EUI); });
    expect(within(dialog()).getByRole('button', { name: /^Open for/ })).toBeDisabled();
    confirm();
    expectNothingSent();
  });

  it('keeps the confirmation up, undismissable and unrepeatable, while the command is in flight', async () => {
    const user = userEvent.setup();
    let answer: () => void = () => undefined;
    vi.mocked(devicesAPI.controlValve).mockImplementation(() => new Promise<void>(resolve => { answer = resolve; }));
    render(card());
    await user.click(opener());
    confirm();
    await user.keyboard('{Escape}');
    fireEvent.click(dialog().parentElement as HTMLElement);
    confirm();
    expect(dialog()).toBeInTheDocument();
    expect(devicesAPI.controlValve).toHaveBeenCalledTimes(1);
    await act(async () => { answer(); });
    await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument());
    expectOneOpen();
  });

  it("shows the gateway's refusal on the card once, without a resend", async () => {
    const user = userEvent.setup();
    vi.mocked(devicesAPI.controlValve).mockRejectedValueOnce({ response: { data: { message: 'Valve is busy' } } });
    render(card());
    await user.click(opener());
    confirm();
    expect(await screen.findByText('Valve is busy')).toBeInTheDocument();
    await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument());
    expectOneOpen();
  });

  it('returns focus to Settings when another surface holds Open before Cancel', async () => {
    const user = userEvent.setup();
    render(card());
    await user.click(opener());
    await act(async () => { holdValveOpen(EUI); });
    expect(opener()).toBeDisabled();
    expect(screen.queryByRole('alert')).not.toBeInTheDocument();
    await user.click(within(dialog()).getByRole('button', { name: 'Cancel' }));
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument();
    expect(screen.getByTitle(enDevices.stregaValve.settings)).toHaveFocus();
    expectNothingSent();
  });

  it('after no answer it closes, says so, holds Open and moves focus to the message', async () => {
    const user = userEvent.setup();
    vi.mocked(devicesAPI.controlValve).mockRejectedValueOnce(Object.assign(new Error('timeout'), { code: 'ECONNABORTED' }));
    render(card());
    await user.click(opener());
    confirm();
    const message = await screen.findByText(enValves.commandNoAnswer.open);
    await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument());
    expect(opener()).toBeDisabled();
    // A disabled opener cannot take focus back.
    expect(message).toHaveFocus();
    expectOneOpen();
  });
});
