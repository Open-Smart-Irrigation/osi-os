import '@testing-library/jest-dom/vitest';
import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { beforeEach, describe, expect, it, vi } from 'vitest';

import { StregaValveCard } from '../StregaValveCard';
import { devicesAPI, stregaAPI } from '../../../services/api';
import { resetValveCommandHoldsForTest } from '../../../services/valveCommandHold';
import type { Device } from '../../../types/farming';

// B8 finding F1 (held for disposition, see the plan): the card's settings panel sends the three
// water-moving service commands on one activation. ValveServiceDialog confirms the same three.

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
    method: 'setTimedAction', payload: { action: 'OPEN', unit: 'minutes', amount: 7 } },
  { name: 'partial open', placeholder: '50', value: '40', send: 'stregaValve.applyPartial', keyPrefix: 'partial',
    method: 'setPartialOpening', payload: { action: 'OPEN', percentage: 40 } },
  { name: 'flush', placeholder: '30', value: '20', send: 'stregaValve.applyFlush', keyPrefix: 'flush',
    method: 'setFlushing', payload: { returnPosition: 'OPEN', percentage: 20 } },
] as const;

function expectNothingSent() {
  for (const client of [devicesAPI, stregaAPI]) {
    for (const [name, method] of Object.entries(client)) expect(method, name).not.toHaveBeenCalled();
  }
}

describe.each(CASES)('STREGA settings panel: $name', ({ placeholder, value, send, keyPrefix, method, payload }) => {
  beforeEach(() => {
    resetValveCommandHoldsForTest();
    vi.clearAllMocks();
    for (const command of Object.values(stregaAPI)) vi.mocked(command as () => Promise<void>).mockResolvedValue(undefined);
  });

  const arm = () => {
    fireEvent.change(screen.getByPlaceholderText(placeholder), { target: { value } });
    fireEvent.click(screen.getByRole('button', { name: send }));
  };

  it('asks before sending, cancel sends nothing, and one confirmation sends the same payload once', async () => {
    render(<StregaValveCard device={device} onUpdate={vi.fn()} removeContext="farm" />);
    fireEvent.click(screen.getByTitle('stregaValve.settings'));
    arm();
    expectNothingSent();

    fireEvent.click(screen.getByRole('button', { name: 'cancel' }));
    expectNothingSent();

    fireEvent.click(screen.getByRole('button', { name: send }));
    fireEvent.click(screen.getByRole('button', { name: `serviceDialog.${keyPrefix}.confirmButton` }));
    await waitFor(() => expect(vi.mocked(stregaAPI[method]).mock.calls).toEqual([[EUI, payload]]));
  });
});
