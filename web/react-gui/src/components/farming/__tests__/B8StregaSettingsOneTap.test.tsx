import '@testing-library/jest-dom/vitest';
import { act, fireEvent, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { beforeEach, describe, expect, it, vi } from 'vitest';

import { StregaValveCard } from '../StregaValveCard';
import { devicesAPI, stregaAPI } from '../../../services/api';
import { holdValveOpen, isValveOpenHeld, resetValveCommandHoldsForTest } from '../../../services/valveCommandHold';
import type { Device } from '../../../types/farming';

// B8 F1 (CTO ruling, 3 December): the card's settings panel confirms the three water-moving
// service commands as ValveServiceDialog does, with the same protections.

vi.mock('react-i18next', () => ({
  useTranslation: () => ({ t: (key: string) => key, i18n: { language: 'en' } }),
}));

vi.mock('../../../services/api', () => ({
  devicesAPI: { controlValve: vi.fn(), cancelIrrigation: vi.fn(), rename: vi.fn(), remove: vi.fn() },
  stregaAPI: {
    setUplinkInterval: vi.fn(), setModel: vi.fn(), setTimedAction: vi.fn(),
    setMagnetEnabled: vi.fn(), setPartialOpening: vi.fn(), setFlushing: vi.fn(),
  },
  valveAPI: { getTodayLiters: vi.fn().mockResolvedValue({ liters: null, source: 'unknown' }) },
  sensorAPI: { getHistory: vi.fn().mockResolvedValue([]) },
}));

const EUI = '0016C001F1000001';
const device = {
  deveui: EUI, name: 'North Valve', type_id: 'STREGA_VALVE', strega_model: 'MOTORIZED', latest_data: {},
  current_state: 'CLOSED', target_state: 'CLOSED',
} as unknown as Device;

const CASES = [
  { name: 'timed open', placeholder: '10', value: '7', send: 'stregaValve.applyTimedAction', keyPrefix: 'timed',
    method: 'setTimedAction', payload: { action: 'OPEN', unit: 'minutes', amount: 7 }, failed: 'stregaValve.failedTimedAction',
    selects: [['stregaValve.actionOpen', 'CLOSE'], ['stregaValve.minutes', 'hours']], closeSelect: 'stregaValve.actionOpen' },
  { name: 'partial open', placeholder: '50', value: '40', send: 'stregaValve.applyPartial', keyPrefix: 'partial',
    method: 'setPartialOpening', payload: { action: 'OPEN', percentage: 40 }, failed: 'stregaValve.failedPartial',
    selects: [['stregaValve.partialOpen', 'CLOSE']], closeSelect: null },
  { name: 'flush', placeholder: '30', value: '20', send: 'stregaValve.applyFlush', keyPrefix: 'flush',
    method: 'setFlushing', payload: { returnPosition: 'OPEN', percentage: 20 }, failed: 'stregaValve.failedFlush',
    selects: [['stregaValve.returnOpen', 'CLOSE']], closeSelect: null },
] as const;

function expectNothingSent() {
  for (const client of [devicesAPI, stregaAPI]) {
    for (const [name, method] of Object.entries(client)) expect(method, name).not.toHaveBeenCalled();
  }
}

function pending(): { promise: Promise<void>; answer: () => void } {
  let answer: () => void = () => undefined;
  const promise = new Promise<void>(resolve => { answer = resolve; });
  return { promise, answer: () => answer() };
}

const noAnswer = () => Object.assign(new Error('timeout of 30000ms exceeded'), { code: 'ECONNABORTED' });
const gear = () => screen.getByTitle('stregaValve.settings');
const pressGear = () => { fireEvent.pointerDown(gear()); fireEvent.click(gear()); };
const panelOpen = () => screen.queryByText('stregaValve.quickAction') !== null;

function openPanel() {
  const onUpdate = vi.fn();
  render(<StregaValveCard device={device} onUpdate={onUpdate} removeContext="farm" />);
  fireEvent.click(gear());
  return onUpdate;
}

/** The select that currently shows the option with this label. */
function selectShowing(label: string): HTMLSelectElement {
  const select = screen.getByRole('option', { name: label }).closest('select');
  if (!select) throw new Error(`no select for ${label}`);
  return select;
}

beforeEach(() => {
  resetValveCommandHoldsForTest();
  vi.clearAllMocks();
  for (const command of Object.values(stregaAPI)) vi.mocked(command as () => Promise<void>).mockReset().mockResolvedValue(undefined);
});

describe.each(CASES)('STREGA settings panel: $name', ({ placeholder, value, send, keyPrefix, method, payload, failed, selects, closeSelect }) => {
  const command = () => vi.mocked(stregaAPI[method] as (...args: unknown[]) => Promise<void>);
  const fill = () => fireEvent.change(screen.getByPlaceholderText(placeholder), { target: { value } });
  const armButton = () => screen.getByRole('button', { name: send });
  const arm = () => { fill(); fireEvent.click(armButton()); };
  const confirm = () => screen.getByRole('button', { name: `serviceDialog.${keyPrefix}.confirmButton` });
  const expectOneSend = () => expect(command().mock.calls).toEqual([[EUI, payload]]);

  it('asks before sending, cancel sends nothing, and one confirmation sends the same payload once', async () => {
    openPanel();
    arm();
    expectNothingSent();

    fireEvent.click(screen.getByRole('button', { name: 'cancel' }));
    expectNothingSent();

    fireEvent.click(armButton());
    fireEvent.click(confirm());
    await waitFor(expectOneSend);
  });

  it('sends once when the confirmation is activated twice in one batch', async () => {
    const { promise, answer } = pending();
    command().mockReturnValue(promise);
    openPanel();
    arm();
    const button = confirm();
    act(() => { button.click(); button.click(); });
    expectOneSend();
    await act(async () => { answer(); });
  });

  it('ignores a pointer activation of the confirmation inside the settle window', async () => {
    openPanel();
    arm();
    fireEvent.click(confirm(), { detail: 2 });
    expectNothingSent();
    await act(async () => { await new Promise(resolve => setTimeout(resolve, 550)); });
    fireEvent.click(confirm(), { detail: 1 });
    await waitFor(expectOneSend);
  });

  it('moves focus to Cancel when armed, so a held Enter never sends', async () => {
    const user = userEvent.setup();
    openPanel();
    arm();
    expect(screen.getByRole('button', { name: 'cancel' })).toHaveFocus();
    await user.keyboard('{Enter}');
    expectNothingSent();

    armButton().focus();
    await user.keyboard('{Enter>6/}');
    expectNothingSent();
  });

  it('withdraws the confirmation when its number is edited', () => {
    openPanel();
    arm();
    expect(confirm()).toBeInTheDocument();
    fireEvent.change(screen.getByPlaceholderText(placeholder), { target: { value: '9' } });
    expect(screen.queryByRole('button', { name: `serviceDialog.${keyPrefix}.confirmButton` })).not.toBeInTheDocument();
    expectNothingSent();
  });

  it.each((selects as ReadonlyArray<readonly [string, string]>).map(([label, next]): [string, string] => [label, next]))(
    'withdraws the confirmation when the select showing %s changes to %s', (label, next) => {
      openPanel();
      arm();
      expect(confirm()).toBeInTheDocument();
      fireEvent.change(selectShowing(label), { target: { value: next } });
      expect(screen.queryByRole('button', { name: `serviceDialog.${keyPrefix}.confirmButton` })).not.toBeInTheDocument();
      expectNothingSent();
    });

  it('re-checks the open hold at the moment of sending', () => {
    openPanel();
    arm();
    const button = confirm();
    // The hold starts and the press lands before React can disable the button.
    act(() => { holdValveOpen(EUI); button.click(); });
    expectNothingSent();
    expect(screen.getByText('commandNoAnswer.open')).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: `serviceDialog.${keyPrefix}.confirmButton` })).not.toBeInTheDocument();
  });

  it('does not arm an invalid value', () => {
    openPanel();
    fireEvent.change(screen.getByPlaceholderText(placeholder), { target: { value: '0' } });
    fireEvent.click(armButton());
    expect(screen.getByText(/^stregaValve\.invalid/)).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'cancel' })).not.toBeInTheDocument();
    expectNothingSent();
  });

  it('stays open and unrepeatable while the command is in flight, then can be closed', async () => {
    const { promise, answer } = pending();
    command().mockReturnValue(promise);
    openPanel();
    arm();
    fireEvent.click(confirm());
    fireEvent.pointerDown(document.body);
    pressGear();
    expect(panelOpen(), 'an in-flight command must not look cancelled').toBe(true);
    expect(screen.getByRole('button', { name: 'cancel' })).toBeDisabled();
    expectOneSend();
    await act(async () => { answer(); });
    expect(panelOpen()).toBe(true);
    fireEvent.pointerDown(document.body);
    expect(panelOpen()).toBe(false);
    expectOneSend();
  });

  it('after no answer keeps the message on screen, holds opening and sends nothing more', async () => {
    command().mockRejectedValueOnce(noAnswer());
    const onUpdate = openPanel();
    arm();
    fireEvent.click(confirm());
    expect(await screen.findByText('commandNoAnswer.open')).toBeInTheDocument();
    expect(isValveOpenHeld(EUI)).toBe(true);
    expect(onUpdate).toHaveBeenCalledTimes(1);
    expect(armButton()).toBeDisabled();
    expect(screen.queryByRole('button', { name: 'cancel' })).not.toBeInTheDocument();
    expectOneSend();

    // Council R1-S1: a closing action armed and cancelled during the hold must not drop the warning.
    if (closeSelect) {
      const direction = selectShowing(closeSelect);
      fireEvent.change(direction, { target: { value: 'CLOSE' } });
      fireEvent.click(armButton());
      expect(confirm()).toBeInTheDocument();
      fireEvent.click(screen.getByRole('button', { name: 'cancel' }));
      expect(panelOpen()).toBe(true);
      expect(screen.getByText('commandNoAnswer.open')).toBeInTheDocument();
      expect(isValveOpenHeld(EUI)).toBe(true);
      fireEvent.change(direction, { target: { value: 'OPEN' } });
      expect(armButton()).toBeDisabled();
      expect(screen.getByText('commandNoAnswer.open')).toBeInTheDocument();
      expectOneSend();

      command().mockRejectedValueOnce(noAnswer());
      fireEvent.change(direction, { target: { value: 'CLOSE' } });
      fireEvent.click(armButton());
      fireEvent.click(confirm());
      expect(await screen.findByText('commandNoAnswer.other')).toBeInTheDocument();
      expect(screen.getByText('commandNoAnswer.open')).toBeInTheDocument();
      expect(isValveOpenHeld(EUI)).toBe(true);
      expect(command().mock.calls).toEqual([[EUI, payload], [EUI, { ...payload, action: 'CLOSE' }]]);
    }
  });

  it('shows a refusal and needs a new confirmation before anything is sent again', async () => {
    command().mockRejectedValueOnce({ response: { data: {} } });
    openPanel();
    arm();
    fireEvent.click(confirm());
    expect(await screen.findByText(failed)).toBeInTheDocument();
    expect(armButton()).toBeEnabled();
    expectOneSend();
  });
});

describe.each([
  { name: 'timed close', placeholder: '10', value: '7', select: 'stregaValve.actionOpen', send: 'stregaValve.applyTimedAction',
    keyPrefix: 'timed', method: 'setTimedAction', payload: { action: 'CLOSE', unit: 'minutes', amount: 7 } },
  { name: 'partial close', placeholder: '50', value: '40', select: 'stregaValve.partialOpen', send: 'stregaValve.applyPartial',
    keyPrefix: 'partial', method: 'setPartialOpening', payload: { action: 'CLOSE', percentage: 40 } },
] as const)('STREGA settings panel: $name', ({ placeholder, value, select, send, keyPrefix, method, payload }) => {
  it('is confirmed too and is not stopped by the open hold', async () => {
    openPanel();
    fireEvent.change(selectShowing(select), { target: { value: 'CLOSE' } });
    fireEvent.change(screen.getByPlaceholderText(placeholder), { target: { value } });
    act(() => { holdValveOpen(EUI); });
    fireEvent.click(screen.getByRole('button', { name: send }));
    expectNothingSent();
    fireEvent.click(screen.getByRole('button', { name: `serviceDialog.${keyPrefix}.confirmButton` }));
    await waitFor(() => expect(vi.mocked(stregaAPI[method]).mock.calls).toEqual([[EUI, payload]]));
  });
});

describe('STREGA settings panel: configuration commands', () => {
  it('keep their single activation and hold the panel open while in flight', async () => {
    const { promise, answer } = pending();
    vi.mocked(stregaAPI.setModel).mockReturnValue(promise);
    openPanel();
    fireEvent.click(screen.getByRole('button', { name: 'stregaValve.applyModel' }));
    expect(stregaAPI.setModel).toHaveBeenCalledTimes(1);
    fireEvent.pointerDown(document.body);
    expect(panelOpen(), 'an outside press must leave the in-flight panel open').toBe(true);
    pressGear();
    expect(panelOpen()).toBe(true);
    await act(async () => { answer(); });
    fireEvent.pointerDown(document.body);
    expect(panelOpen()).toBe(false);
  });
});
