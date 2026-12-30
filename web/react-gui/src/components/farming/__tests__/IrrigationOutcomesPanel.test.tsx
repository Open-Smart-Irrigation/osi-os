import '@testing-library/jest-dom/vitest';
import { render, screen, within } from '@testing-library/react';
import { describe, expect, it, vi } from 'vitest';

import { IrrigationOutcomesPanel } from '../IrrigationOutcomesPanel';
import type { IrrigationActuation, IrrigationActuationsResponse } from '../../../services/api';

const { translateForTest } = vi.hoisted(() => {
  const table: Record<string, string> = {
    'trigger.manual': 'Manual',
    'trigger.on_valve_schedule': 'Scheduled (on valve)',
  };
  return {
    translateForTest: (key: string, options?: { defaultValue?: string; [k: string]: unknown }): string => {
      const template = table[key] ?? options?.defaultValue ?? key;
      return template.replace(/\{\{(\w+)\}\}/g, (_match, name) => String(options?.[name] ?? ''));
    },
  };
});

vi.mock('react-i18next', () => ({
  useTranslation: () => ({ t: translateForTest, i18n: { language: 'en' } }),
}));

function makeActuation(overrides: Partial<IrrigationActuation> = {}): IrrigationActuation {
  return {
    expectationId: 'exp-1',
    deviceEui: '0016C001F1000001',
    deviceName: 'North Valve',
    zoneId: 1,
    zoneName: 'North Block',
    commandId: 'cmd-1',
    commandedAt: '2026-08-20T06:00:00Z',
    commandedDurationSeconds: 1800,
    expectedCloseAt: '2026-08-20T06:30:00Z',
    observedOpenAt: null,
    observedCloseAt: null,
    estimatedGrossLiters: null,
    flowRateLpm: null,
    reconciliationState: 'OBSERVED_RUNNING',
    cancelReason: null,
    trigger: null,
    commandResult: null,
    commandResultDetail: null,
    commandAppliedAt: null,
    status: 'COMPLETED',
    ...overrides,
  };
}

function response(actuations: IrrigationActuation[]): IrrigationActuationsResponse {
  return { generatedAt: '2026-08-20T06:31:00Z', actuations };
}

describe('IrrigationOutcomesPanel compact row', () => {
  it('shows the device/valve name alongside the zone name', () => {
    render(<IrrigationOutcomesPanel response={response([makeActuation()])} loading={false} error={null} />);
    const row = screen.getByText('North Block').closest('li');
    expect(row).not.toBeNull();
    expect(within(row as HTMLElement).getByText('North Valve')).toBeInTheDocument();
  });

  it('shows the trigger chip when the actuation has a trigger', () => {
    render(
      <IrrigationOutcomesPanel
        response={response([makeActuation({ trigger: 'on_valve_schedule' })])}
        loading={false}
        error={null}
      />,
    );
    expect(screen.getByText('Scheduled (on valve)')).toBeInTheDocument();
  });

  it('renders no trigger chip when the actuation has no trigger', () => {
    render(<IrrigationOutcomesPanel response={response([makeActuation({ trigger: null })])} loading={false} error={null} />);
    expect(screen.queryByText('Manual')).not.toBeInTheDocument();
    expect(screen.queryByText('Scheduled (on valve)')).not.toBeInTheDocument();
  });

  it('visibly labels a pending (not-yet-completed) actuation instead of omitting it or showing it as complete', () => {
    render(
      <IrrigationOutcomesPanel
        response={response([makeActuation({ status: 'PENDING_OPEN', trigger: 'manual' })])}
        loading={false}
        error={null}
      />,
    );
    expect(screen.getByText('Pending open')).toBeInTheDocument();
    expect(screen.queryByText('Completed')).not.toBeInTheDocument();
  });
});

it('omits plain closes before limiting recent irrigations and keeps real opening outcomes', () => {
  const closes = Array.from({ length: 5 }, (_, i) => makeActuation({
    expectationId: String(i), deviceName: 'Plain close', commandedDurationSeconds: 0,
    status: i ? 'OPEN_TIMEOUT' : 'PENDING_OPEN',
  }));
  const rows = [...closes, makeActuation({ status: 'PENDING_OPEN' }),
    makeActuation({ expectationId: 'exp-2', status: 'OPEN_TIMEOUT', deviceName: 'South Valve' })];
  render(<IrrigationOutcomesPanel response={response(rows)} loading={false} error={null} />);
  expect(screen.queryAllByText('Plain close')).toHaveLength(0);
  expect(screen.getByText('North Valve')).toBeInTheDocument();
  expect(screen.getByText('South Valve')).toBeInTheDocument();
});

it('retains irrigations with null or missing duration', () => {
  const unknown = makeActuation({ status: 'PENDING_OPEN' });
  Object.assign(unknown, { commandedDurationSeconds: null });
  const missing = makeActuation({ expectationId: 'exp-2', deviceName: 'South Valve', status: 'OPEN_TIMEOUT' });
  Reflect.deleteProperty(missing, 'commandedDurationSeconds');
  render(<IrrigationOutcomesPanel response={response([unknown, missing])} loading={false} error={null} />);
  expect(screen.getByText('North Valve')).toBeInTheDocument();
  expect(screen.getByText('South Valve')).toBeInTheDocument();
});

describe('a run the valve reported while the gateway had no internet time', () => {
  const show = (overrides: Partial<IrrigationActuation>) =>
    render(<IrrigationOutcomesPanel response={response([makeActuation({ estimatedGrossLiters: 20, ...overrides })])} loading={false} error={null} />);

  it('says the valve reports closed and that the time is not confirmed', () => {
    show({ status: 'PENDING_OPEN', reconciliationState: 'PENDING_OBSERVATION', untimedReport: 'CLOSED' });
    expect(screen.getByText('Valve reports closed')).toBeInTheDocument();
    expect(screen.getByText('time not confirmed')).toBeInTheDocument();
    expect(screen.queryByText(/Pending open|Completed|missing/)).toBeNull();
  });

  it('says so too after the run went stale, and that its litres are missing', () => {
    show({ status: 'OPEN_TIMEOUT', reconciliationState: 'STALE_NO_OBSERVATION', untimedReport: 'CLOSED' });
    expect(screen.getByText('Valve reports closed')).toBeInTheDocument();
    expect(screen.getByText(/time not confirmed · these litres are missing in the day's total/)).toBeInTheDocument();
    expect(screen.queryByText('Open timeout')).toBeNull();
  });

  it('says the valve reports open while the run lasts, and names a missing close afterwards', () => {
    show({ status: 'PENDING_OPEN', reconciliationState: 'PENDING_OBSERVATION', untimedReport: 'OPEN' });
    expect(screen.getByText('Valve reports open')).toBeInTheDocument();
    show({ status: 'OPEN_TIMEOUT', reconciliationState: 'STALE_NO_OBSERVATION', untimedReport: 'OPEN' });
    expect(screen.getByText('Close timeout')).toBeInTheDocument();
  });

  it('keeps "Open timeout" for an open the valve never reported', () => {
    show({ status: 'OPEN_TIMEOUT', reconciliationState: 'STALE_NO_OBSERVATION', untimedReport: null });
    expect(screen.getByText('Open timeout')).toBeInTheDocument();
    expect(screen.queryByText(/time not confirmed/)).toBeNull();
  });
});
