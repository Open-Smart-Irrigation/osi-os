import '@testing-library/jest-dom/vitest';
import { fireEvent, render, screen } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import en from '../../../../public/locales/en/devices.json';
import type { Device } from '../../../types/farming';
import { KiwiSensorCard } from '../KiwiSensorCard';

const STATUS_LABELS: Record<string, string> = {
  'history.soil.state.wet': 'Wet',
  'history.soil.state.moist': 'Moist',
  'history.soil.state.dry': 'Dry',
};

vi.mock('react-i18next', () => ({
  useTranslation: () => ({ t: (key: string, options?: Record<string, unknown>) => {
    const [group, leaf] = key.split('.');
    const text = STATUS_LABELS[key] ?? (en as unknown as Record<string, Record<string, string>>)[group]?.[leaf] ?? options?.defaultValue ?? key;
    return String(text).replace(/\{\{(\w+)\}\}/g, (_m, name) => String(options?.[name] ?? ''));
  } }),
}));

const NOW = Date.parse('2026-09-24T08:00:00.000Z');
const FRESH = new Date(NOW - 30 * 60 * 1000).toISOString();
const DAYS_OLD = new Date(NOW - 5 * 24 * 60 * 60 * 1000).toISOString();
beforeEach(() => {
  vi.spyOn(Date, 'now').mockReturnValue(NOW);
  window.localStorage.clear();
});
afterEach(() => vi.restoreAllMocks());

vi.mock('../../../services/api', () => ({
  devicesAPI: { remove: vi.fn().mockResolvedValue(undefined) },
  deviceMetadataAPI: { setSoilMoistureDepths: vi.fn().mockResolvedValue(undefined) },
  kiwiAPI: {
    setUplinkInterval: vi.fn().mockResolvedValue(undefined),
    enableTemperatureHumidity: vi.fn().mockResolvedValue(undefined),
  },
  sensorAPI: { getHistory: vi.fn().mockResolvedValue([]) },
  getApiErrorMessage: (_err: unknown, fallback: string) => fallback,
}));

const kiwiDevice: Device = {
  id: 1,
  deveui: '70B3D5E75E004202',
  name: 'Kiwi row 3',
  type_id: 'KIWI_SENSOR',
  created_at: '2026-01-01T00:00:00Z',
  updated_at: '2026-07-01T00:00:00Z',
  irrigation_zone_id: null,
  is_claimed: true,
  claimed_by_username: 'test',
  claimed_by_user_uuid: 'uuid-1',
  last_seen: '2026-07-05T12:00:00Z',
  latest_data: {
    swt_1: 30,
  },
} as unknown as Device;

describe('KiwiSensorCard SWT unit preference', () => {
  beforeEach(() => {
    window.localStorage.clear();
    vi.clearAllMocks();
  });

  it('renders SWT in kPa by default', () => {
    render(<KiwiSensorCard device={kiwiDevice} removeContext="farm" />);
    expect(screen.getByText('30.0 kPa')).toBeInTheDocument();
    expect(screen.queryByText('2.48 pF')).not.toBeInTheDocument();
  });

  it('renders SWT in pF when the display preference is pF', () => {
    window.localStorage.setItem('osi.display.swtUnit', 'pF');
    render(<KiwiSensorCard device={kiwiDevice} removeContext="farm" />);
    expect(screen.getByText('2.48 pF')).toBeInTheDocument();
    expect(screen.queryByText('30.0 kPa')).not.toBeInTheDocument();
  });
  it('shows independently classified KIWI channels and keeps the status on an old reading', () => {
    const { rerender } = render(<KiwiSensorCard removeContext="farm" device={{
      ...kiwiDevice,
      last_seen: FRESH,
      latest_data: { swt_1: 10, swt_2: 55 },
    }} />);
    expect(screen.getByText('Wet')).toBeInTheDocument();
    expect(screen.getByText('Dry')).toBeInTheDocument();

    rerender(<KiwiSensorCard removeContext="farm" device={{
      ...kiwiDevice,
      last_seen: DAYS_OLD,
      latest_data: { swt_1: 10 },
    }} />);
    expect(screen.getByText('Wet')).toBeInTheDocument();
  });

  it('shows a measured zero as 0.0 kPa in pF mode next to its Wet status', () => {
    window.localStorage.setItem('osi.display.swtUnit', 'pF');
    render(<KiwiSensorCard removeContext="farm" device={{
      ...kiwiDevice,
      last_seen: FRESH,
      latest_data: { swt_1: 0 },
    }} />);
    expect(screen.getByRole('button', { name: '0.0 kPa' })).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'na' })).not.toBeInTheDocument();
    expect(screen.getAllByText('Wet')).toHaveLength(1);
  });

  it('opens the pF history chart from a negative pF value', async () => {
    window.localStorage.setItem('osi.display.swtUnit', 'pF');
    vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} });
    const { sensorAPI } = await import('../../../services/api');
    vi.mocked(sensorAPI.getHistory).mockResolvedValueOnce([
      { t: '2026-09-24T06:00:00.000Z', value: 0.05 },
      { t: '2026-09-24T07:00:00.000Z', value: 0 },
    ] as never);
    render(<KiwiSensorCard removeContext="farm" device={{
      ...kiwiDevice, last_seen: FRESH, latest_data: { swt_1: 0.05 },
    }} />);
    fireEvent.click(screen.getByRole('button', { name: '-0.30 pF' }));
    expect(await screen.findByRole('heading', { name: 'Soil water tension 1 (pF)' })).toBeInTheDocument();
    expect(screen.getAllByText('-0.30 pF').length).toBeGreaterThan(0);
    vi.unstubAllGlobals();
  });

  it('keeps the KIWI history control separate from its status pill', () => {
    render(<KiwiSensorCard removeContext="farm" device={{
      ...kiwiDevice,
      last_seen: FRESH,
      latest_data: { swt_1: 10 },
    }} />);
    const badge = screen.getByText('Wet').closest('[data-swt-status]');
    expect(badge?.closest('button')).toBeNull();
    expect(badge?.parentElement).toHaveClass('flex', 'flex-wrap');
    expect(screen.getByTitle('View history')).toBeInTheDocument();
  });

  it.each([-1, 1_000_001, null])('opens history even when the SWT value is unavailable: %s', async (value) => {
    render(<KiwiSensorCard removeContext="farm" device={{
      ...kiwiDevice, last_seen: FRESH, latest_data: { swt_1: value },
    }} />);
    const history = screen.getByTitle('View history');
    expect(history).toHaveTextContent('na');
    expect(screen.queryByText('Wet')).not.toBeInTheDocument();
    expect(screen.queryByText('Dry')).not.toBeInTheDocument();
    fireEvent.click(history);
    expect(screen.getByRole('heading', { name: 'Soil water tension 1' })).toBeInTheDocument();
    expect(await screen.findByText('No Soil water tension 1 data in the last 24 hours.')).toBeInTheDocument();
  });

  it('hides an unavailable light reading instead of crashing', () => {
    render(<KiwiSensorCard removeContext="farm" device={{
      ...kiwiDevice, latest_data: { swt_1: 30, light_lux: null },
    }} />);
    expect(screen.getByText('30.0 kPa')).toBeInTheDocument();
    expect(screen.queryByText(en.kiwiSensor.lightIntensity)).not.toBeInTheDocument();
    expect(screen.queryByText(/lux/)).not.toBeInTheDocument();
  });

  it('shows a measured zero of light', () => {
    render(<KiwiSensorCard removeContext="farm" device={{
      ...kiwiDevice, latest_data: { swt_1: 30, light_lux: 0 },
    }} />);
    expect(screen.getByRole('button', { name: '0 lux' })).toBeInTheDocument();
  });

  it('names the configured depth in the soil history dialog', async () => {
    render(<KiwiSensorCard removeContext="farm" device={{
      ...kiwiDevice, soilMoistureProbeDepths: {swt_1: 20}, last_seen: FRESH,
    }} />);
    fireEvent.click(screen.getByTitle('View history'));
    expect(screen.getByRole('dialog', {name: 'Soil water tension 1 (20 cm)'})).toBeInTheDocument();
    expect(await screen.findByText('No Soil water tension 1 (20 cm) data in the last 24 hours.')).toBeInTheDocument();
  });

  it('opens the second channel history when only that channel is invalid', async () => {
    render(<KiwiSensorCard removeContext="farm" device={{
      ...kiwiDevice, last_seen: FRESH, latest_data: { swt_1: 30, swt_2: 1_000_001 },
    }} />);
    fireEvent.click(screen.getByRole('button', { name: 'na' }));
    expect(screen.getByRole('heading', { name: 'Soil water tension 2' })).toBeInTheDocument();
    expect(await screen.findByText('No Soil water tension 2 data in the last 24 hours.')).toBeInTheDocument();
  });

});

describe('KiwiSensorCard Clover wording', () => {
  const cloverDevice = {
    ...kiwiDevice,
    deveui: '647FDA0000000001',
    name: 'Clover row 1',
    type_id: 'TEKTELIC_CLOVER',
    last_seen: FRESH,
    latest_data: { ambient_temperature: 21.5, relative_humidity: 55 },
  } as unknown as Device;

  beforeEach(() => vi.clearAllMocks());

  it('badges a Clover as CLOVER SENSOR and a Kiwi as KIWI SENSOR', () => {
    const { unmount } = render(<KiwiSensorCard device={cloverDevice} removeContext="farm" />);
    expect(screen.getByText('CLOVER SENSOR')).toBeInTheDocument();
    expect(screen.queryByText('KIWI SENSOR')).not.toBeInTheDocument();
    unmount();
    render(<KiwiSensorCard device={kiwiDevice} removeContext="farm" />);
    expect(screen.getByText('KIWI SENSOR')).toBeInTheDocument();
    expect(screen.queryByText('CLOVER SENSOR')).not.toBeInTheDocument();
  });

  it('words the FPort 100 note for a Clover without naming Kiwi', () => {
    render(<KiwiSensorCard device={cloverDevice} removeContext="farm" />);
    fireEvent.click(screen.getByTitle('SETTINGS'));
    expect(screen.getByText(/Clover interval changes use LoRaWAN FPort 100/)).toBeInTheDocument();
    expect(screen.queryByText(/Kiwi/)).not.toBeInTheDocument();
  });

  it('keeps the Kiwi FPort 100 note on a Kiwi', () => {
    render(<KiwiSensorCard device={kiwiDevice} removeContext="farm" />);
    fireEvent.click(screen.getByTitle('SETTINGS'));
    expect(screen.getByText(/Kiwi interval changes use LoRaWAN FPort 100/)).toBeInTheDocument();
    expect(screen.queryByText(/Clover/)).not.toBeInTheDocument();
  });

  it.each([
    ['interval', 'Failed to change Clover uplink interval', 'Failed to change Kiwi uplink interval'],
    ['enable', 'Failed to enable Clover temperature and humidity', 'Failed to enable Kiwi temperature and humidity'],
  ])('shows the device-specific %s error when the request fails', async (kind, cloverText, kiwiText) => {
    const { kiwiAPI } = await import('../../../services/api');
    vi.mocked(kiwiAPI.setUplinkInterval).mockRejectedValue(new Error('x'));
    vi.mocked(kiwiAPI.enableTemperatureHumidity).mockRejectedValue(new Error('x'));
    const submit = async (device: Device) => {
      const view = render(<KiwiSensorCard device={device} removeContext="farm" />);
      fireEvent.click(screen.getByTitle('SETTINGS'));
      fireEvent.change(screen.getByRole('spinbutton', { name: /interval/i }), { target: { value: '15' } });
      const button = kind === 'interval'
        ? screen.getByRole('button', { name: en.kiwiSensor.applyInterval })
        : screen.getByRole('button', { name: en.kiwiSensor.enableTempHumidity });
      fireEvent.click(button);
      return view;
    };
    const clover = await submit(cloverDevice);
    expect(await screen.findByText(cloverText)).toBeInTheDocument();
    clover.unmount();
    await submit(kiwiDevice);
    expect(await screen.findByText(kiwiText)).toBeInTheDocument();
  });

  it('never shows raw Clover soil temperature (#442) and keeps missing soil tension unavailable', () => {
    render(<KiwiSensorCard removeContext="farm" device={{
      ...cloverDevice,
      latest_data: { soil_temp_1: 23.4, ambient_temperature: 21.5 },
    } as unknown as Device} />);
    expect(screen.queryByText(/23\.4/)).not.toBeInTheDocument();
    expect(screen.getByText('21.5 °C')).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'na' })).toBeInTheDocument();
  });
});
