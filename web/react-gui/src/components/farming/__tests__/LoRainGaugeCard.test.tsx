import '@testing-library/jest-dom/vitest';
import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { devicesAPI } from '../../../services/api';
import type { Device } from '../../../types/farming';
import { LoRainGaugeCard } from '../LoRainGaugeCard';

// t() returns the key itself, matching this codebase's convention; a count is appended
// so the tip line can be asserted.
vi.mock('react-i18next', () => ({
  useTranslation: () => ({
    t: (key: string, options?: { count?: number }) => (options && options.count != null ? `${options.count} ${key}` : key),
  }),
}));

vi.mock('../../../services/api', () => ({
  devicesAPI: {
    remove: vi.fn().mockResolvedValue(undefined),
  },
  sensorAPI: { getHistory: vi.fn().mockResolvedValue([]) },
  getApiErrorMessage: (_err: unknown, fallback: string) => fallback,
}));

const lorainDevice: Device = {
  id: 1,
  deveui: '70B3D5E75E004201',
  name: 'North rain gauge',
  type_id: 'AQUASCOPE_LORAIN',
  created_at: '2026-01-01T00:00:00Z',
  updated_at: '2026-05-01T00:00:00Z',
  irrigation_zone_id: null,
  is_claimed: true,
  claimed_by_username: 'test',
  claimed_by_user_uuid: 'uuid-1',
  dendro_ratio_at_retracted: null,
  dendro_ratio_at_extended: null,
  dendro_baseline_pending: 0,
  last_seen: '2026-05-17T12:00:00Z',
  latest_data: {
    ambient_temperature: 20.5,
    bat_v: 3.3,
    rain_tips_delta: 3,
    rain_mm_delta: 1.5,
    rain_mm_per_10min: 1.5,
    rain_mm_today: 2.7,
    rain_day: '2026-05-17',
    rain_day_timezone: 'UTC',
    rain_day_timezone_basis: 'zone',
    counter_interval_seconds: 600,
    rain_delta_status: 'ok',
  },
} as unknown as Device;

// The "today" tile compares rain_day with the farm date of Date.now().
const NOW = Date.parse('2026-05-17T12:30:00Z');
beforeEach(() => {
  vi.spyOn(Date, 'now').mockReturnValue(NOW);
});
afterEach(() => vi.restoreAllMocks());

describe('LoRainGaugeCard', () => {
  beforeEach(() => {
    vi.clearAllMocks();
  });

  it('names the temperature as the gauge housing and dates it, only when there is a reading', () => {
    const { unmount } = render(<LoRainGaugeCard device={lorainDevice} removeContext="farm" />);
    expect(screen.getByText('loRain.temperature')).toBeInTheDocument();
    expect(screen.getByText('loRain.temperatureHint')).toBeInTheDocument();
    unmount();

    const noTemperature = { ...lorainDevice, latest_data: { ...lorainDevice.latest_data, ambient_temperature: null } } as unknown as Device;
    render(<LoRainGaugeCard device={noTemperature} removeContext="farm" />);
    expect(screen.getByText('loRain.temperature')).toBeInTheDocument();
    expect(screen.queryByText('loRain.temperatureHint')).not.toBeInTheDocument();
  });

  it('renders LoRain identity and rain telemetry', () => {
    render(<LoRainGaugeCard device={lorainDevice} removeContext="farm" />);

    expect(screen.getByText('North rain gauge')).toBeInTheDocument();
    expect(screen.getByText('LoRain')).toBeInTheDocument();
    expect(screen.getByText('70B3D5E75E004201')).toBeInTheDocument();
    expect(screen.getByText('1.5 mm')).toBeInTheDocument();
    expect(screen.getByText('2.7 mm')).toBeInTheDocument();
    expect(screen.getByText('20.5 °C')).toBeInTheDocument();
    // The LoRain reports a voltage only: no LSN50-curve percentage, the raw volts in the footer
    // (R16 M1), and no battery line in the body.
    expect(screen.getByTestId('device-card-battery')).toHaveTextContent(/3[.,]30 V$/);
    expect(screen.getAllByText(/3[.,]30? V/)).toHaveLength(1);
  });

  it('leads with amounts: no elapsed-time rate; the interval tile has amount and tips; the time is in the footer', () => {
    const { container } = render(<LoRainGaugeCard device={lorainDevice} removeContext="farm" />);

    expect(container.textContent).not.toMatch(/mm\/h|10 min/);
    const interval = screen.getByText('loRain.intervalRainfall').parentElement as HTMLElement;
    expect(interval).toHaveTextContent('1.5 mm');
    expect(interval).toHaveTextContent('3 loRain.tips');
    // No "Last report" tile in the body any more: the shared footer carries the last uplink.
    expect(screen.queryByTestId('lorain-last-report')).not.toBeInTheDocument();
    expect(screen.queryByText('loRain.lastReport')).not.toBeInTheDocument();
    const lastSeen = screen.getByTestId('device-card-last-seen');
    expect(lastSeen).toHaveTextContent('30 deviceCard.footer.lastSeenMinutes');
  });

  // The removed "Last report" tile dated the report in the farm timezone; the footer keeps that.
  it('dates a quiet gauge\'s last report in the farm timezone', () => {
    const quiet = { ...lorainDevice, last_seen: '2026-05-15T23:30:00Z', latest_data: { ...lorainDevice.latest_data, rain_day_timezone: 'Pacific/Auckland' } } as unknown as Device;
    render(<LoRainGaugeCard device={quiet} removeContext="farm" />);
    expect(screen.getByTestId('device-card-last-seen').getAttribute('title')).toMatch(/May 16, 2026.*11:30.*(GMT\+12|NZST)/);
  });

  it('the interval tile says when the tip count is unavailable; the footer says never seen without a report', () => {
    const noTips = { ...lorainDevice, latest_data: { ...lorainDevice.latest_data, rain_tips_delta: null } } as Device;
    const view = render(<LoRainGaugeCard device={noTips} removeContext="farm" />);
    expect(screen.getByText('loRain.intervalRainfall').parentElement).toHaveTextContent('loRain.tipsUnavailable');
    view.unmount();

    render(<LoRainGaugeCard device={{ ...lorainDevice, last_seen: null, latest_data: {} } as unknown as Device} removeContext="farm" />);
    expect(screen.getByTestId('device-card-last-seen')).toHaveTextContent('deviceCard.footer.neverSeen');
  });

  it('never labels a previous day\'s total as today', () => {
    const yesterday = { ...lorainDevice, latest_data: { ...lorainDevice.latest_data, rain_day: '2026-05-16' } } as Device;
    render(<LoRainGaugeCard device={yesterday} removeContext="farm" />);

    expect(screen.queryByText('2.7 mm')).not.toBeInTheDocument();
    expect(screen.getByText('rain.recordedToday')).toBeInTheDocument();
    expect(screen.getByText('rain.lastReportOn')).toBeInTheDocument();
  });

  it('a total without a farm day is not shown as today', () => {
    const undated = { ...lorainDevice, latest_data: { ...lorainDevice.latest_data, rain_day: undefined } } as Device;
    render(<LoRainGaugeCard device={undated} removeContext="farm" />);

    expect(screen.queryByText('2.7 mm')).not.toBeInTheDocument();
  });

  it('handles missing telemetry without throwing', () => {
    render(<LoRainGaugeCard device={{ ...lorainDevice, latest_data: {} }} removeContext="farm" />);

    expect(screen.getByText('North rain gauge')).toBeInTheDocument();
    expect(screen.getAllByText('—').length).toBeGreaterThan(0);
  });

  it('shows an unavailable interval amount as missing, and a measured zero as zero', () => {
    const amount = (rain_mm_delta: number | null) => {
      const view = render(<LoRainGaugeCard device={{
        ...lorainDevice, latest_data: { ...lorainDevice.latest_data, rain_mm_delta },
      } as unknown as Device} removeContext="farm" />);
      const text = within(screen.getByText('loRain.intervalRainfall').parentElement as HTMLElement).getByRole('button').textContent;
      view.unmount();
      return text;
    };

    expect(amount(null)).toBe('—');
    expect(amount(0)).toBe('0.0 mm');
  });

  it('renders invalid last-seen timestamps as never seen', () => {
    render(<LoRainGaugeCard device={{ ...lorainDevice, last_seen: 'not-a-date' }} removeContext="farm" />);

    expect(screen.getByTestId('device-card-last-seen')).toHaveTextContent('deviceCard.footer.neverSeen');
  });

  it('removes the device after confirmation', async () => {
    const onRemove = vi.fn();
    render(<LoRainGaugeCard device={lorainDevice} onRemove={onRemove} removeContext="farm" />);

    fireEvent.click(screen.getByTitle('deviceRemoval.buttonFarm'));
    fireEvent.click(screen.getByText('deviceRemoval.confirmFarm'));

    await waitFor(() => {
      expect(devicesAPI.remove).toHaveBeenCalledWith(lorainDevice.deveui);
    });
    expect(onRemove).toHaveBeenCalled();
  });

  it('clears confirmation state when removal succeeds without parent unmount', async () => {
    render(<LoRainGaugeCard device={lorainDevice} removeContext="farm" />);

    fireEvent.click(screen.getByTitle('deviceRemoval.buttonFarm'));
    fireEvent.click(screen.getByText('deviceRemoval.confirmFarm'));

    await waitFor(() => {
      expect(devicesAPI.remove).toHaveBeenCalledWith(lorainDevice.deveui);
    });
    await waitFor(() => {
      expect(screen.queryByText('deviceRemoval.confirmFarm')).not.toBeInTheDocument();
    });
    expect(screen.getByTitle('deviceRemoval.buttonFarm')).toBeEnabled();
  });
});

describe('LoRainGaugeCard history', () => {
  beforeEach(() => {
    vi.clearAllMocks();
  });

  async function openFrom(text: string) {
    const { sensorAPI } = await import('../../../services/api');
    render(<LoRainGaugeCard device={lorainDevice} removeContext="farm" />);
    fireEvent.click(screen.getByText(text));
    expect(await screen.findByRole('dialog')).toBeInTheDocument();
    return sensorAPI.getHistory;
  }

  it('every value on the card is a history control', () => {
    render(<LoRainGaugeCard device={lorainDevice} removeContext="farm" />);
    // Interval, today and temperature; the last report is a time, not a series.
    expect(screen.getAllByTitle('common.viewHistory')).toHaveLength(3);
  });

  it('the rain history offers the interval amount and the daily total only', async () => {
    await openFrom('1.5 mm');
    const dialog = await screen.findByRole('dialog');
    expect(dialog.textContent).not.toMatch(/10 min|mm\/h/);
    expect(within(dialog).getAllByText('loRain.intervalRainfall').length).toBeGreaterThan(0);
    expect(within(dialog).getAllByText('rain.recordedToday').length).toBeGreaterThan(0);
  });

  it('opens the interval series from the interval value', async () => {
    const getHistory = await openFrom('1.5 mm');
    await waitFor(() => expect(getHistory).toHaveBeenCalledWith(lorainDevice.deveui, 'rain_mm_delta', 24));
  });

  it('opens the daily total series from the today value', async () => {
    const getHistory = await openFrom('2.7 mm');
    await waitFor(() => expect(getHistory).toHaveBeenCalledWith(lorainDevice.deveui, 'rain_mm_today', 24));
  });

  it('opens the temperature series from the temperature value', async () => {
    const getHistory = await openFrom('20.5 °C');
    await waitFor(() => expect(getHistory).toHaveBeenCalledWith(lorainDevice.deveui, 'ambient_temperature', 24));
  });
});
