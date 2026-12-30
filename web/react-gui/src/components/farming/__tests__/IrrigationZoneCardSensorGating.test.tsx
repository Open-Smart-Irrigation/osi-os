import '@testing-library/jest-dom/vitest';
import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { MemoryRouter } from 'react-router-dom';
import i18next from 'i18next';
import { I18nextProvider, initReactI18next } from 'react-i18next';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import enHistory from '../../../../public/locales/en/history.json';
import deChDevices from '../../../../public/locales/de-CH/devices.json';
import enDevices from '../../../../public/locales/en/devices.json';
import esDevices from '../../../../public/locales/es/devices.json';
import frDevices from '../../../../public/locales/fr/devices.json';
import itDevices from '../../../../public/locales/it/devices.json';
import lgDevices from '../../../../public/locales/lg/devices.json';
import ptDevices from '../../../../public/locales/pt/devices.json';

import { IrrigationZoneCard } from '../IrrigationZoneCard';
import type { Device, IrrigationZone, ZoneEnvironmentSummary } from '../../../types/farming';
import { createDateFormatter } from '../../../utils/datetime';
import { SENSOR_FRESHNESS_WINDOW_MS } from '../../../utils/zoneSoil';

const apiMocks = vi.hoisted(() => ({
  getZoneRecommendations: vi.fn(),
  getSummary: vi.fn(),
}));

vi.mock('../../../services/api', () => ({
  dendroAnalyticsAPI: { getZoneRecommendations: apiMocks.getZoneRecommendations },
  environmentAPI: { getSummary: apiMocks.getSummary },
  irrigationZonesAPI: {
    delete: vi.fn().mockResolvedValue(undefined),
    removeDevice: vi.fn().mockResolvedValue(undefined),
    updateConfig: vi.fn().mockResolvedValue(undefined),
  },
}));

vi.mock('../ScheduleSection', () => ({
  ScheduleSection: () => <div data-testid="schedule-section" />,
  normalizeTriggerMetric: (value: string) => value,
}));
vi.mock('../environment/EnvironmentCard', () => ({ EnvironmentCard: () => <div /> }));
vi.mock('../dendrometer/DendrometerSection', () => ({ DendrometerSection: () => <div /> }));
vi.mock('../../../utils/isDesktopBrowser', () => ({ isDesktopBrowser: vi.fn(() => false) }));

const localeDevices = {
  'de-CH': deChDevices,
  en: enDevices,
  es: esDevices,
  fr: frDevices,
  it: itDevices,
  lg: lgDevices,
  pt: ptDevices,
};

function buildTestI18n(language: keyof typeof localeDevices = 'en') {
  const instance = i18next.createInstance();
  const resources = Object.fromEntries(Object.entries(localeDevices).map(([locale, devices]) => [
    locale,
    { devices, history: enHistory },
  ]));
  void instance.use(initReactI18next).init({
    lng: language,
    fallbackLng: 'en',
    defaultNS: 'devices',
    ns: ['devices', 'history'],
    resources,
    interpolation: { escapeValue: false },
    initImmediate: false,
  });
  return instance;
}

const NOW = Date.parse('2026-07-08T12:00:00.000Z');
const FRESH = new Date(NOW - 30 * 60 * 1000).toISOString();
const STALE = new Date(NOW - SENSOR_FRESHNESS_WINDOW_MS - 60 * 60 * 1000).toISOString();

const zone = {
  id: 12,
  name: 'Zone B',
  device_count: 2,
  created_at: '2026-01-01T00:00:00.000Z',
  updated_at: '2026-01-01T00:00:00.000Z',
  schedule: null,
} as IrrigationZone;

const summary = {
  zoneId: 12,
  zoneName: 'Zone B',
  generatedAt: '2026-07-08T10:00:00.000Z',
  location: { source: 'gateway', latitude: null, longitude: null, timezone: 'UTC' },
  water: {
    available: true,
    observedAt: '2026-07-08T09:55:00.000Z',
    areaM2: 100,
    irrigationEfficiencyPct: 80,
    rainTodayMm: 4.2,
    irrigationTodayLiters: 100,
    irrigationTodayNetMm: 0.8,
    irrigationTodayMeasuredLiters: 100,
    irrigationTodayEstimatedLiters: 120,
    waterNeededTodayMm: 3,
    balanceTodayMm: 1.2,
    next24hRainMm: 2.1,
    action: { code: 'monitor_today', source: 'water_balance', reasoning: 'Rain covered demand.', recommendationDate: null },
    daily: [],
    sensorHealth: { sensorCount: 0, freshSensorCount: 0, staleSensorCount: 0, rainGaugePresent: false, flowMeterPresent: false, warnings: [] },
  },
  local: {} as ZoneEnvironmentSummary['local'],
  online: { available: false, cacheStatus: 'miss' } as ZoneEnvironmentSummary['online'],
  agronomic: {} as ZoneEnvironmentSummary['agronomic'],
  forecast: { available: false } as ZoneEnvironmentSummary['forecast'],
  display: { mode: 'unlinked_local', schedulingMode: 'local', sourceLabel: 'Local only', sharedGeneratedAt: null, sharedObservedAt: null, lastReceivedAt: null, fallbackReason: null },
  drift: null,
} as ZoneEnvironmentSummary;

function sensor(overrides: Partial<Device>): Device {
  return {
    deveui: 'A84041A75D5E0001',
    name: 'Soil 1',
    type_id: 'KIWI_SENSOR',
    latest_data: {},
    ...overrides,
  } as Device;
}

async function openCard(devices: Device[], language: keyof typeof localeDevices = 'en') {
  render(
    <I18nextProvider i18n={buildTestI18n(language)}>
      <MemoryRouter>
        <IrrigationZoneCard zone={zone} devices={devices} unassignedDevices={[]} onUpdate={vi.fn()} />
      </MemoryRouter>
    </I18nextProvider>,
  );
  fireEvent.click(screen.getByRole('button', { expanded: false }));
  await waitFor(() => expect(apiMocks.getSummary).toHaveBeenCalled());
  await screen.findByTestId('water-today-card');
}

beforeEach(() => {
  vi.useFakeTimers({ shouldAdvanceTime: true, now: NOW });
  window.localStorage.clear();
  apiMocks.getZoneRecommendations.mockReset().mockResolvedValue([]);
  apiMocks.getSummary.mockReset().mockResolvedValue(summary);
});

afterEach(() => {
  vi.useRealTimers();
  cleanup();
  vi.clearAllMocks();
});

describe('water card sensor gating', () => {
  it.each([new Date(NOW + 24 * 60 * 60_000).toISOString(), null, 'not-a-date'])(
    'shows unavailable timing without blaming a valid measurement: %s', async (lastSeen) => {
      await openCard([sensor({ last_seen: lastSeen, latest_data: { swt_1: 90 } })]);
      const tile = screen.getByTestId('water-soil-tile');
      expect(tile).toHaveTextContent('No reading yet');
      expect(tile).not.toHaveTextContent('Invalid reading');
      expect(tile).not.toHaveTextContent('Last reading');
      expect(tile).not.toHaveTextContent('Last valid');
      expect(tile).not.toHaveTextContent('90.0 kPa');
      expect(tile.querySelector('[data-swt-status]')).toBeNull();
    },
  );

  it('shows the last healthy snapshot when a different device reports a current fault', async () => {
    await openCard([
      sensor({ deveui: 'FAULT', type_id: 'DRAGINO_LSN50', chameleon_enabled: 1,
        last_seen: FRESH, latest_data: { swt_1: 45, chameleon_timeout: 1 } }),
      sensor({ deveui: 'OLD', last_seen: STALE, latest_data: { swt_1: 30 } }),
    ]);
    const tile = screen.getByTestId('water-soil-tile');
    expect(tile).toHaveTextContent('Last reading 4 hours ago');
    expect(tile).toHaveTextContent('30.0 kPa');
    expect(tile).not.toHaveTextContent('Invalid reading');
    expect(tile.querySelector('[data-swt-status="moist"]')).not.toBeNull();
  });

  it('says on the soil tile when the value is an estimate', async () => {
    const chameleon = { type_id: 'DRAGINO_LSN50' as const, chameleon_enabled: 1, last_seen: FRESH, latest_data: { swt_1: 45 } };
    await openCard([sensor({ ...chameleon, calibration_status: 'default' })]);
    expect(screen.getByTestId('water-soil-tile')).toHaveTextContent('Estimated (default calibration)');
    cleanup();
    await openCard([sensor({ ...chameleon, calibration_status: 'calibrated' })]);
    expect(screen.getByTestId('water-soil-tile')).toHaveTextContent('45.0 kPa');
    expect(screen.getByTestId('water-soil-tile')).not.toHaveTextContent('Estimated');
  });

  it('hides the soil tile when the zone has no soil sensor', async () => {
    await openCard([sensor({ type_id: 'STREGA_VALVE', name: 'Valve 1' })]);

    expect(screen.queryByTestId('water-soil-tile')).not.toBeInTheDocument();
    expect(screen.queryByText('Soil now')).not.toBeInTheDocument();
  });

  it('shows the soil tile with a reading when a fresh soil sensor exists', async () => {
    await openCard([sensor({ last_seen: FRESH, latest_data: { swt_1: 45.2, swt_2: 44.8 } })]);

    const tile = screen.getByTestId('water-soil-tile');
    // The channel it came from, not the 45.0 kPa mean of two burial depths;
    // with no depth recorded, the figure names the probe it came from.
    expect(tile).toHaveTextContent('45.2 kPa');
    expect(tile).toHaveTextContent('Moist');
    expect(tile.textContent).toMatch(/45\.2 kPaMoist\(Soil 1\)/);
    expect(tile).not.toHaveTextContent('Soil now ·');
    expect(tile).not.toHaveTextContent('Last reading');
  });

  it('keeps the tile and names the gap when the sensor has gone quiet', async () => {
    await openCard([sensor({ last_seen: STALE, latest_data: { swt_1: 72 } })]);

    const tile = screen.getByTestId('water-soil-tile');
    // Owner ruling 2026-10-18 (#500): the latest stored reading keeps its value
    // and pill; the "Last reading" line carries its age, so a silent
    // sensor never reads as a fresh measurement.
    expect(tile).toHaveTextContent('72.0 kPa');
    expect(tile).toHaveTextContent('Dry');
    expect(tile.querySelector('[data-swt-status="dry"]')).not.toBeNull();
    expect(tile).toHaveTextContent('Last reading 4 hours ago');
    expect(tile).not.toHaveTextContent('Last valid');
  });

  it('shows no value and no pill for an invalid reading', async () => {
    await openCard([sensor({ last_seen: STALE, latest_data: { swt_1: 1_000_001 } })]);

    const tile = screen.getByTestId('water-soil-tile');
    expect(tile).toHaveTextContent('Invalid reading');
    expect(tile).not.toHaveTextContent('1000001');
    expect(tile.querySelector('[data-swt-status]')).toBeNull();
  });

  it('keeps the trigger comparison off a stale reading', async () => {
    render(
      <MemoryRouter>
        <IrrigationZoneCard
          zone={{ ...zone, schedule: { irrigation_zone_id: 12, trigger_metric: 'SWT_1', threshold_kpa: 30, enabled: true } } as IrrigationZone}
          devices={[sensor({ last_seen: STALE, latest_data: { swt_1: 72 } })]}
          unassignedDevices={[]}
          onUpdate={vi.fn()}
        />
      </MemoryRouter>,
    );
    fireEvent.click(screen.getByRole('button', { expanded: false }));
    await waitFor(() => expect(apiMocks.getSummary).toHaveBeenCalled());
    await screen.findByTestId('water-today-card');

    const tile = screen.getByTestId('water-soil-tile');
    expect(tile.querySelector('[data-swt-status="dry"]')).not.toBeNull();
    expect(tile).not.toHaveTextContent('At or past the trigger');
  });

  it('says so when a configured sensor has never reported', async () => {
    await openCard([sensor({ last_seen: null, latest_data: {} })]);

    const tile = screen.getByTestId('water-soil-tile');
    expect(tile).toHaveTextContent('No reading yet');
    expect(tile).not.toHaveTextContent('0.0 kPa');
  });

  it('calls an out-of-range reading invalid instead of charting it', async () => {
    await openCard([sensor({ last_seen: FRESH, latest_data: { swt_1: 1_000_001 } })]);

    const tile = screen.getByTestId('water-soil-tile');
    expect(tile).toHaveTextContent('Invalid reading');
    expect(tile).not.toHaveTextContent('1000001');
  });

  it('reports an SDI-12 probe as volumetric water content in percent', async () => {
    await openCard([sensor({ type_id: 'DRAGINO_SDI12', last_seen: FRESH, latest_data: { vwc_1: 28, vwc_2: 32 } })]);

    const tile = screen.getByTestId('water-soil-tile');
    expect(tile).toHaveTextContent('30.0 %');
    expect(tile).toHaveTextContent('Volumetric water content');
  });

  it('hides the flow-meter tile unless a device has the flow meter enabled', async () => {
    await openCard([sensor({ type_id: 'DRAGINO_LSN50', flow_meter_enabled: 0, last_seen: FRESH })]);

    expect(screen.queryByTestId('water-flow-meter-tile')).not.toBeInTheDocument();
    expect(screen.queryByText('Measured (flow meter)')).not.toBeInTheDocument();
    // The tiles that do not depend on a meter stay put.
    expect(screen.getByTestId('water-action-tile')).toBeInTheDocument();
  });

  it('shows the flow-meter tile once one is enabled in the zone', async () => {
    await openCard([sensor({ type_id: 'DRAGINO_LSN50', flow_meter_enabled: 1, last_seen: FRESH })]);

    const tile = screen.getByTestId('water-flow-meter-tile');
    expect(tile).toHaveTextContent('Measured (flow meter)');
    expect(tile).toHaveTextContent('100 L');
    expect(tile).toHaveTextContent('Estimated (valve time × calibration): 120 L');
  });
});

describe('water action tile', () => {
  it('renders the recommendation when the edge could compute one', async () => {
    await openCard([sensor({ last_seen: FRESH, latest_data: { swt_1: 45.2 } })]);

    const tile = screen.getByTestId('water-action-tile');
    expect(tile).toHaveTextContent('Monitor today');
    expect(tile).toHaveTextContent('Driven by water balance');
  });

  it('advises nothing when the balance could not be computed', async () => {
    // Every zone until someone fills in area and irrigation efficiency. The
    // edge used to read the missing balance as 0 and answer "Delay
    // irrigation" — the one recommendation that costs a crop when it is wrong.
    apiMocks.getSummary.mockResolvedValue({
      ...summary,
      water: {
        ...summary.water,
        areaM2: null,
        irrigationEfficiencyPct: null,
        balanceTodayMm: null,
        action: {
          code: null,
          source: 'insufficient_data',
          reasonCode: 'balance_unknown',
          recommendationDate: '2026-07-08',
        },
      },
    });
    await openCard([sensor({ last_seen: FRESH, latest_data: { swt_1: 45.2 } })]);

    const tile = screen.getByTestId('water-action-tile');
    expect(tile).toHaveTextContent('Not enough data to advise');
    expect(tile).toHaveTextContent('Set zone area and irrigation efficiency');
    expect(tile).not.toHaveTextContent('Delay irrigation');
    expect(tile).not.toHaveTextContent('Monitor water status');
    expect(tile).not.toHaveTextContent('Driven by water balance');
  });

  it('names a missing forecast as the reason it cannot advise', async () => {
    apiMocks.getSummary.mockResolvedValue({
      ...summary,
      water: {
        ...summary.water,
        balanceTodayMm: -3,
        next24hRainMm: null,
        action: {
          code: null,
          source: 'insufficient_data',
          reasonCode: 'forecast_unknown',
          recommendationDate: '2026-07-08',
        },
      },
    });
    await openCard([sensor({ last_seen: FRESH, latest_data: { swt_1: 45.2 } })]);

    expect(screen.getByTestId('water-action-tile')).toHaveTextContent('No rain forecast available');
  });

  it('falls back to a generic reason for a code it does not know', async () => {
    apiMocks.getSummary.mockResolvedValue({
      ...summary,
      water: {
        ...summary.water,
        action: { code: null, source: 'insufficient_data', reasonCode: 'cloud_only_code', recommendationDate: null },
      },
    });
    await openCard([sensor({ last_seen: FRESH, latest_data: { swt_1: 45.2 } })]);

    const tile = screen.getByTestId('water-action-tile');
    expect(tile).toHaveTextContent('Waiting for more data');
    expect(tile).not.toHaveTextContent('cloud_only_code');
  });
});

describe('water card source gating', () => {
  it('hides the rain tile when nothing in the zone measures rain', async () => {
    await openCard([sensor({ last_seen: FRESH, latest_data: { swt_1: 45.2 } })]);

    // The summary reports 4.2 mm for a zone with no gauge behind it: the
    // aggregation writes 0 for a day with no sample and the card used to
    // print it as a measurement.
    expect(screen.queryByTestId('water-rain-tile')).not.toBeInTheDocument();
    expect(screen.queryByText('Rain today')).not.toBeInTheDocument();
  });

  it('shows the rain tile for a weather station in the zone', async () => {
    await openCard([sensor({ type_id: 'SENSECAP_S2120', name: 'Station', last_seen: FRESH })]);

    expect(screen.getByTestId('water-rain-tile')).toHaveTextContent('4.2 mm');
  });

  it('shows the rain tile for a gauge the zone device list does not carry', async () => {
    // A shared S2120 reaches the zone through weather_station_zones, so the
    // edge knows about a rain source the card's own device list does not.
    apiMocks.getSummary.mockResolvedValue({
      ...summary,
      water: {
        ...summary.water,
        sensorHealth: { ...summary.water.sensorHealth, rainGaugePresent: true },
      },
    });
    await openCard([sensor({ last_seen: FRESH, latest_data: { swt_1: 45.2 } })]);

    expect(screen.getByTestId('water-rain-tile')).toHaveTextContent('4.2 mm');
  });

  it('hides the forecast tile when there is no forecast', async () => {
    apiMocks.getSummary.mockResolvedValue({
      ...summary,
      water: { ...summary.water, next24hRainMm: null },
    });
    await openCard([sensor({ last_seen: FRESH, latest_data: { swt_1: 45.2 } })]);

    expect(screen.queryByText('Next rain')).not.toBeInTheDocument();
  });

  it('renders no water card at all when the zone has never observed anything', async () => {
    // The empty-zone screen: no devices, no coordinates, no data, and a full
    // water card of zeros with a seven-day chart of zeros underneath it.
    apiMocks.getSummary.mockResolvedValue({
      ...summary,
      water: {
        ...summary.water,
        observedAt: null,
        rainTodayMm: 0,
        irrigationTodayMeasuredLiters: 0,
        balanceTodayMm: null,
        action: { code: null, source: 'insufficient_data', reasonCode: 'balance_unknown', recommendationDate: null },
      },
    });
    render(
      <MemoryRouter>
        <IrrigationZoneCard zone={zone} devices={[]} unassignedDevices={[]} onUpdate={vi.fn()} />
      </MemoryRouter>,
    );
    fireEvent.click(screen.getByRole('button', { expanded: false }));
    await waitFor(() => expect(apiMocks.getSummary).toHaveBeenCalled());

    expect(screen.queryByTestId('water-today-card')).not.toBeInTheDocument();
    expect(screen.queryByText('0.0 mm')).not.toBeInTheDocument();
  });
});

/**
 * A linked gateway can carry rain for a zone without a gauge: measured at the nearest
 * MeteoSwiss station, or the weather service's rain for the hours of today that have
 * passed. The tile shows it and says where it comes from behind a HelpTip; the zone's own
 * gauge always wins the label.
 */
describe('water card rain source', () => {
  const RAIN_HELP = { name: 'Where this rain value comes from' };
  const PROVIDER_PARTIAL = 'Provider amount — partial coverage';
  const payerne = { id: 'PAY', name: 'Payerne', distanceKm: 1.2, network: 'ogd-smn' };
  const partialProviderSources = [
    {
      rainSource: 'weather_service',
      rainStation: null,
      sourceHelp: 'From weather data (not measured)',
    },
    {
      rainSource: 'meteoswiss_station',
      rainStation: payerne,
      sourceHelp: 'Measured at MeteoSwiss Payerne (1.2 km away)',
    },
  ] as const;
  const soil = () => sensor({ last_seen: FRESH, latest_data: { swt_1: 45.2 } });

  it('shows station rain for a zone without a gauge and names the station behind a HelpTip', async () => {
    apiMocks.getSummary.mockResolvedValue({
      ...summary,
      water: { ...summary.water, rainSource: 'meteoswiss_station', rainStation: payerne },
    });
    await openCard([soil()]);

    const tile = screen.getByTestId('water-rain-tile');
    expect(tile).toHaveTextContent('4.2 mm');
    expect(tile).not.toHaveTextContent('Measured at MeteoSwiss');
    fireEvent.click(screen.getByRole('button', RAIN_HELP));
    expect(screen.getByText('Measured at MeteoSwiss Payerne (1.2 km away)')).toBeInTheDocument();
    expect(screen.getByTestId('water-action-tile')).toHaveTextContent('Driven by water balance · rain measured at MeteoSwiss Payerne');
  });

  it('shows weather-service rain as not measured', async () => {
    apiMocks.getSummary.mockResolvedValue({
      ...summary,
      water: { ...summary.water, rainSource: 'weather_service', rainStation: null },
    });
    await openCard([soil()]);

    expect(screen.getByTestId('water-rain-tile')).toHaveTextContent('4.2 mm');
    fireEvent.click(screen.getByRole('button', RAIN_HELP));
    expect(screen.getByText('From weather data (not measured)')).toBeInTheDocument();
    expect(screen.getByTestId('water-action-tile')).toHaveTextContent('Driven by water balance · rain from weather data');
  });

  it('lets the zone gauge win the label: no source HelpTip, no station named', async () => {
    apiMocks.getSummary.mockResolvedValue({
      ...summary,
      water: { ...summary.water, rainSource: 'gauge', rainStation: payerne },
    });
    await openCard([sensor({ type_id: 'SENSECAP_S2120', name: 'Station', last_seen: FRESH })]);

    expect(screen.getByTestId('water-rain-tile')).toHaveTextContent('4.2 mm');
    expect(screen.queryByRole('button', RAIN_HELP)).not.toBeInTheDocument();
    expect(screen.queryByText(/MeteoSwiss/)).not.toBeInTheDocument();
    const action = screen.getByTestId('water-action-tile');
    expect(action).toHaveTextContent('Driven by water balance');
    expect(action).not.toHaveTextContent('rain from weather data');
  });

  it('shows no rain for a weather-service source that has no value', async () => {
    apiMocks.getSummary.mockResolvedValue({
      ...summary,
      water: { ...summary.water, rainSource: 'weather_service', rainTodayMm: null },
    });
    await openCard([soil()]);

    expect(screen.queryByTestId('water-rain-tile')).not.toBeInTheDocument();
  });

  it.each(partialProviderSources.flatMap((sourceCase) => [false, true].map((hasLowerBound) => ({
    ...sourceCase,
    hasLowerBound,
  }))))(
    'shows actual partial $rainSource coverage despite a configured gauge, lower bound: $hasLowerBound',
    async ({ rainSource, rainStation, sourceHelp, hasLowerBound }) => {
      apiMocks.getSummary.mockResolvedValue({
        ...summary,
        water: {
          ...summary.water,
          rainTodayMm: 6,
          rainTodayCoverage: 'partial',
          rainTodayReceivedMm: hasLowerBound ? 3 : null,
          rainSource,
          rainStation,
          sensorHealth: { ...summary.water.sensorHealth, rainGaugePresent: true },
        },
      });
      await openCard([soil()]);

      const tile = screen.getByTestId('water-rain-tile');
      expect(tile).toHaveTextContent('6.0 mm');
      expect(tile).toHaveTextContent(PROVIDER_PARTIAL);
      if (hasLowerBound) {
        expect(tile).toHaveTextContent('3.0 mm received only (incomplete day)');
      } else {
        expect(tile).not.toHaveTextContent(/received only/);
      }
      fireEvent.click(screen.getByRole('button', RAIN_HELP));
      expect(screen.getByText(sourceHelp)).toBeInTheDocument();
      expect(screen.getByTestId('water-action-tile')).toHaveTextContent(
        rainSource === 'weather_service'
          ? 'Driven by water balance · rain from weather data'
          : 'Driven by water balance · rain measured at MeteoSwiss Payerne',
      );
    },
  );

  it.each(Object.keys(localeDevices) as Array<keyof typeof localeDevices>)(
    'interpolates the received lower bound once using shipped %s wording',
    async (language) => {
      const devices = localeDevices[language];
      const expectedReceived = devices.environment.water.rainReceivedOnly.replace('{{value}}', '3.0 mm');
      apiMocks.getSummary.mockResolvedValue({
        ...summary,
        water: {
          ...summary.water,
          rainTodayMm: 6,
          rainTodayCoverage: 'partial',
          rainTodayReceivedMm: 3,
          rainSource: 'weather_service',
          sensorHealth: { ...summary.water.sensorHealth, rainGaugePresent: true },
        },
      });
      await openCard([soil()], language);

      const tile = screen.getByTestId('water-rain-tile');
      expect(tile).toHaveTextContent(expectedReceived);
      expect(tile).not.toHaveTextContent('{{value}}');
      expect(tile.textContent?.match(/3\.0 mm/g)).toHaveLength(1);
    },
  );

  it('names no station when the source is not the station', async () => {
    apiMocks.getSummary.mockResolvedValue({
      ...summary,
      water: { ...summary.water, rainSource: 'weather_service', rainStation: payerne },
    });
    await openCard([soil()]);

    fireEvent.click(screen.getByRole('button', RAIN_HELP));
    expect(screen.queryByText(/Payerne/)).not.toBeInTheDocument();
  });
});

describe('water card reason line', () => {
  it('translates the edge reason code instead of printing its prose', async () => {
    apiMocks.getSummary.mockResolvedValue({
      ...summary,
      water: {
        ...summary.water,
        action: {
          code: 'delay_irrigation',
          source: 'heuristic',
          reasonCode: 'supply_covers_demand',
          recommendationDate: '2026-07-08',
        },
      },
    });
    await openCard([sensor({ last_seen: FRESH, latest_data: { swt_1: 45.2 } })]);

    const card = screen.getByTestId('water-today-card');
    expect(card).toHaveTextContent("Rain and irrigation cover today's demand");
    expect(card).not.toHaveTextContent('supply_covers_demand');
    expect(card).not.toHaveTextContent('Daily rain, irrigation, and crop demand summary');
  });

  it('shows a verdict flagged rain_unknown with its action, the reason, and no rain value', async () => {
    apiMocks.getSummary.mockResolvedValue({
      ...summary,
      water: {
        ...summary.water,
        rainTodayMm: null,
        rainTodayStatus: 'unknown',
        balanceTodayMm: null,
        action: {
          code: 'irrigate_today',
          source: 'heuristic',
          reasonCode: 'rain_unknown',
          recommendationDate: '2026-07-08',
        },
      },
    });
    await openCard([sensor({ type_id: 'AQUASCOPE_LORAIN', name: 'Rain', last_seen: FRESH })]);

    const card = screen.getByTestId('water-today-card');
    expect(card).toHaveTextContent('No rain measurement for today');
    expect(screen.getByTestId('water-action-tile')).toHaveTextContent('Irrigate today');
    expect(screen.getByTestId('water-rain-tile')).toHaveTextContent('—');
    expect(screen.getByTestId('water-rain-tile')).not.toHaveTextContent('0.0 mm');
  });

  it('keeps the stored dendrometer reasoning, which is data and not prose the edge wrote', async () => {
    apiMocks.getSummary.mockResolvedValue({
      ...summary,
      water: {
        ...summary.water,
        action: {
          code: 'increase_10',
          source: 'dendro',
          reasonCode: null,
          reasoning: 'Stress rose for three consecutive days.',
          recommendationDate: '2026-07-08',
        },
      },
    });
    await openCard([sensor({ last_seen: FRESH, latest_data: { swt_1: 45.2 } })]);

    expect(screen.getByTestId('water-today-card')).toHaveTextContent('Stress rose for three consecutive days.');
  });
});

describe('soil tile channel and verdict', () => {
  it('keeps future-dated samples out of the last-valid value and timestamp', async () => {
    await openCard([
      sensor({ deveui: 'OLD', last_seen: STALE, latest_data: { swt_1: 10 } }),
      sensor({ deveui: 'FUTURE', last_seen: '2027-07-08T12:00:00.000Z', latest_data: { swt_1: 90 } }),
    ]);
    const tile = screen.getByTestId('water-soil-tile');
    expect(tile).toHaveTextContent('10.0 kPa');
    expect(tile).toHaveTextContent('Last reading 4 hours ago');
    expect(tile).not.toHaveTextContent('50.0 kPa');
    expect(tile).not.toHaveTextContent('90.0 kPa');
    expect(tile).not.toHaveTextContent('2027');
    expect(tile.querySelectorAll('[data-swt-status]')).toHaveLength(1);
    expect(tile.querySelector('[data-swt-status="wet"]')).not.toBeNull();
  });

  const scheduledZone = {
    ...zone,
    schedule: { irrigation_zone_id: 12, trigger_metric: 'SWT_1', threshold_kpa: 30, enabled: true },
  } as IrrigationZone;

  async function openScheduled(devices: Device[]) {
    render(
      <MemoryRouter>
        <IrrigationZoneCard zone={scheduledZone} devices={devices} unassignedDevices={[]} onUpdate={vi.fn()} />
      </MemoryRouter>,
    );
    fireEvent.click(screen.getByRole('button', { expanded: false }));
    await waitFor(() => expect(apiMocks.getSummary).toHaveBeenCalled());
    await screen.findByTestId('water-today-card');
  }

  it('reports the channel the scheduler triggers on, with its depth', async () => {
    await openScheduled([sensor({
      last_seen: FRESH,
      soilMoistureProbeDepths: { swt_1: 20, swt_2: 60 },
      latest_data: { swt_1: 56.5, swt_2: 20 },
    })]);

    const tile = screen.getByTestId('water-soil-tile');
    // Owner decision 2026-10-21: value, pill, then the depth in brackets.
    expect(tile.textContent).toMatch(/^Soil now56\.5 kPaDry\(20 cm\)/);
    expect(tile).not.toHaveTextContent('Soil now ·');
  });

  it('lets a current probe win over a stale trigger probe and names the stale one separately', async () => {
    await openScheduled([
      sensor({ deveui: 'CURRENT', name: 'North probe', last_seen: FRESH, latest_data: { swt_2: 15 } }),
      sensor({ deveui: 'OLD', name: 'South probe', last_seen: STALE, latest_data: { swt_1: 70 } }),
    ]);

    const tile = screen.getByTestId('water-soil-tile');
    expect(tile.textContent).toMatch(/15\.0 kPaWet\(North probe\)/);
    expect(tile).toHaveTextContent('Trigger probe: last reading 4 hours ago');
    expect(tile).not.toHaveTextContent('70.0 kPa');
    // The figure is not on the trigger channel, so it makes no trigger claim.
    expect(tile).not.toHaveTextContent('trigger');
    expect(tile).not.toHaveTextContent('Last reading');
  });

  it('reports a current fault on the trigger channel instead of an older reading of it', async () => {
    await openScheduled([
      sensor({ deveui: 'CURRENT', name: 'North probe', last_seen: FRESH, latest_data: { swt_1: -5, swt_2: 15 } }),
      sensor({ deveui: 'OLD', name: 'South probe', last_seen: STALE, latest_data: { swt_1: 70 } }),
    ]);

    const tile = screen.getByTestId('water-soil-tile');
    expect(tile.textContent).toMatch(/15\.0 kPaWet\(North probe\)/);
    expect(tile).toHaveTextContent('Trigger probe: invalid reading');
    expect(tile).not.toHaveTextContent('Trigger probe: last reading');
  });

  // Cloud parity rule (2026-10-21): without a tension trigger channel the tile
  // leads with the shallowest current channel and its depth; only SWT_AVG
  // shows a mean.
  it.each([null, 'DENDRO', 'VWC'])('leads with the shallowest current channel for trigger metric %s', async (metric) => {
    render(
      <MemoryRouter>
        <IrrigationZoneCard
          zone={(metric === null ? zone : { ...zone, schedule: { irrigation_zone_id: 12, trigger_metric: metric, threshold_kpa: 3, enabled: true } }) as IrrigationZone}
          devices={[
            sensor({ deveui: 'CURRENT', last_seen: FRESH, soilMoistureProbeDepths: { swt_1: 60, swt_2: 20 }, latest_data: { swt_1: 60, swt_2: 15 } }),
            sensor({ deveui: 'OLD', last_seen: STALE, soilMoistureProbeDepths: { swt_1: 10 }, latest_data: { swt_1: 80 } }),
          ]}
          unassignedDevices={[]}
          onUpdate={vi.fn()}
        />
      </MemoryRouter>,
    );
    fireEvent.click(screen.getByRole('button', { expanded: false }));
    await waitFor(() => expect(apiMocks.getSummary).toHaveBeenCalled());
    await screen.findByTestId('water-today-card');

    const tile = screen.getByTestId('water-soil-tile');
    expect(tile.textContent).toMatch(/15\.0 kPaWet\(20 cm\)/);
    expect(tile).not.toHaveTextContent('37.5 kPa');
    expect(tile).not.toHaveTextContent('80.0 kPa');
    expect(tile).not.toHaveTextContent('Trigger probe');
  });

  it('names nothing after a pooled mean', async () => {
    render(
      <MemoryRouter>
        <IrrigationZoneCard
          zone={{ ...zone, schedule: { irrigation_zone_id: 12, trigger_metric: 'SWT_AVG', threshold_kpa: 30, enabled: true } } as IrrigationZone}
          devices={[sensor({ last_seen: FRESH, soilMoistureProbeDepths: { swt_1: 20, swt_2: 60 }, latest_data: { swt_1: 20, swt_2: 40 } })]}
          unassignedDevices={[]}
          onUpdate={vi.fn()}
        />
      </MemoryRouter>,
    );
    fireEvent.click(screen.getByRole('button', { expanded: false }));
    await waitFor(() => expect(apiMocks.getSummary).toHaveBeenCalled());
    await screen.findByTestId('water-today-card');

    const tile = screen.getByTestId('water-soil-tile');
    expect(tile).toHaveTextContent('30.0 kPa');
    expect(tile).not.toHaveTextContent('(');
  });

  it('shows fixed status alongside the zone trigger comparison', async () => {
    await openScheduled([sensor({ last_seen: FRESH, latest_data: { swt_1: 56.5 } })]);

    const tile = screen.getByTestId('water-soil-tile');
    expect(tile).toHaveTextContent('At or past the trigger');
    expect(tile).toHaveTextContent('Dry');
  });

  it('says a reading is approaching the trigger within 20 percent of it', async () => {
    await openScheduled([sensor({ last_seen: FRESH, latest_data: { swt_1: 26 } })]);

    expect(screen.getByTestId('water-soil-tile')).toHaveTextContent('Approaching the trigger');
  });

  it('says a reading is below the trigger', async () => {
    await openScheduled([sensor({ last_seen: FRESH, latest_data: { swt_1: 10 } })]);

    expect(screen.getByTestId('water-soil-tile')).toHaveTextContent('Below the trigger');
  });

  it('keeps the absolute buckets for a zone with no schedule', async () => {
    await openCard([sensor({ last_seen: FRESH, latest_data: { swt_1: 56.5 } })]);

    const tile = screen.getByTestId('water-soil-tile');
    expect(tile).toHaveTextContent('Dry');
    expect(tile).not.toHaveTextContent('trigger');
  });

  it('does not compare a dendrometer stress level against a kPa reading', async () => {
    // threshold_kpa carries an encoded 1-4 stress level when the metric is
    // DENDRO, so it is not a tension the soil reading can be judged against.
    const dendroZone = {
      ...zone,
      schedule: { irrigation_zone_id: 12, trigger_metric: 'DENDRO', threshold_kpa: 2, enabled: true },
    } as IrrigationZone;
    render(
      <MemoryRouter>
        <IrrigationZoneCard zone={dendroZone} devices={[sensor({ last_seen: FRESH, latest_data: { swt_1: 56.5 } })]} unassignedDevices={[]} onUpdate={vi.fn()} />
      </MemoryRouter>,
    );
    fireEvent.click(screen.getByRole('button', { expanded: false }));
    await screen.findByTestId('water-today-card');

    const tile = screen.getByTestId('water-soil-tile');
    expect(tile).toHaveTextContent('Dry');
    expect(tile).not.toHaveTextContent('trigger');
  });
  it('shows SDI-12 Tensiomark as moist tension', async () => {
    await openCard([sensor({
      type_id: 'DRAGINO_SDI12',
      sdi12_probe_profile: 'TENSIOMARK',
      last_seen: FRESH,
      latest_data: { swt_1: 30.2, soil_temp_1: 21.5 },
    })]);
    const tile = screen.getByTestId('water-soil-tile');
    expect(tile).toHaveTextContent('30.2 kPa');
    expect(tile).toHaveTextContent('Moist');
    expect(tile).not.toHaveTextContent('Volumetric water content');
  });

  it('does not apply an absent scheduled channel threshold to a fallback channel', async () => {
    await openScheduled([sensor({ last_seen: FRESH, latest_data: { swt_2: 56.5 } })]);
    const tile = screen.getByTestId('water-soil-tile');
    expect(tile).toHaveTextContent('Dry');
    expect(tile).not.toHaveTextContent('At or past the trigger');
    expect(tile).not.toHaveTextContent('Approaching the trigger');
    expect(tile).not.toHaveTextContent('Below the trigger');
  });

});

describe('daily check without soil readings', () => {
  const scheduled = (enabled: boolean) => ({
    ...zone,
    schedule: { irrigation_zone_id: 12, trigger_metric: 'SWT_1', threshold_kpa: 30, enabled },
  } as IrrigationZone);
  // What a gateway sends for a zone whose sensors never reported: no water card.
  const withCheck = (reason: string | null) => ({
    ...summary,
    water: { ...summary.water, observedAt: null },
    lastDailyCheck: reason && { action: 'SKIP', reason, checkedAt: '2026-07-08T04:00:00Z' },
  } as ZoneEnvironmentSummary);

  async function show(reply: ZoneEnvironmentSummary, enabled = true, language: keyof typeof localeDevices = 'en') {
    apiMocks.getSummary.mockResolvedValue(reply);
    render(
      <I18nextProvider i18n={buildTestI18n(language)}>
        <MemoryRouter>
          <IrrigationZoneCard zone={scheduled(enabled)} devices={[]} unassignedDevices={[]} onUpdate={vi.fn()} />
        </MemoryRouter>
      </I18nextProvider>,
    );
    await act(async () => { await vi.advanceTimersByTimeAsync(0); });
    expect(apiMocks.getSummary).toHaveBeenCalled();
    return screen.queryByTestId('soil-data-missing');
  }

  it.each(Object.keys(localeDevices) as Array<keyof typeof localeDevices>)(
    'says on the closed card that nothing was watered, and when: %s', async (language) => {
      const line = await show(withCheck('no_data_last_hour'), true, language);
      expect(screen.queryByTestId('water-today-card')).not.toBeInTheDocument();
      const time = createDateFormatter(language).dateTime('2026-07-08T04:00:00Z') as string;
      expect(line).toHaveTextContent(localeDevices[language].zone.soilDataMissing.replace('{{time}}', time));
    },
  );

  it('says nothing after a check with readings, without a check, or from an older gateway', async () => {
    expect(await show(withCheck('below_threshold'))).toBeNull();
    cleanup();
    expect(await show(withCheck(null))).toBeNull();
    cleanup();
    expect(await show(summary)).toBeNull();
  });

  it('says nothing while the schedule is off', async () => {
    expect(await show(withCheck('no_data_last_hour'), false)).toBeNull();
  });
});
