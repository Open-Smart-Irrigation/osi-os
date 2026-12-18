import { describe, it, expect, vi, beforeEach } from 'vitest';
import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import '@testing-library/jest-dom';
import React from 'react';

import { ZoneConfigModal } from '../ZoneConfigModal';
import { irrigationZonesAPI, zoneRainSourceAPI } from '../../../services/api';
import type { IrrigationZone } from '../../../types/farming';
import { getDeviceLocationSupport, requestDeviceLocation } from '../../../services/deviceLocation';

vi.mock('../../../services/deviceLocation', () => ({
  getDeviceLocationErrorMessage: vi.fn(() => 'Location unavailable'),
  getDeviceLocationSupport: vi.fn().mockResolvedValue({
    available: false,
    reason: 'unsupported',
    message: 'Device GPS unavailable in tests',
    permissionState: 'unknown',
    canOpenSettings: false,
  }),
  openNativeLocationSettings: vi.fn(() => false),
  requestDeviceLocation: vi.fn(),
}));

vi.mock('../../../services/api', () => ({
  irrigationZonesAPI: {
    updateConfig: vi.fn().mockResolvedValue({}),
    updateCalibration: vi.fn().mockResolvedValue(undefined),
    setZoneLocation: vi.fn().mockResolvedValue(undefined),
  },
  zoneRainSourceAPI: {
    get: vi.fn().mockResolvedValue({ state: 'none', selectedDeveui: null, basis: null, candidates: [], suggestedDeveui: null }),
    set: vi.fn(),
  },
  zoneExportAPI: {
    download: vi.fn().mockResolvedValue(undefined),
  },
}));

vi.mock('react-i18next', () => ({
  useTranslation: () => ({
    i18n: { language: 'en' },
    t: (key: string, options?: unknown) => {
      if (key === 'zone.export.title') return 'Data export';
      if (typeof options === 'string') return options;
      const values = (options ?? {}) as Record<string, unknown>;
      if (key === 'zone.export.rangeSummary') return `${values.from ?? ''} to ${values.to ?? ''}`;
      const template = typeof values.defaultValue === 'string' ? values.defaultValue : key;
      return template.replace(/\{\{(\w+)\}\}/g, (_match, name: string) => String(values[name] ?? ''));
    },
  }),
}));

function makeZone(id: number, name: string, overrides: Partial<IrrigationZone> = {}): IrrigationZone {
  return {
    id,
    name,
    device_count: 0,
    created_at: '2026-01-01T00:00:00Z',
    updated_at: '2026-01-01T00:00:00Z',
    schedule: null,
    measuredFlowRateLpm: null,
    measurementMethod: null,
    ...overrides,
  };
}

// The zone being configured: already carries zone-unique values the copy must leave alone.
const target = makeZone(1, 'Target Block', {
  areaM2: 250,
  notes: 'target notes',
  measuredFlowRateLpm: 3,
  measurementMethod: 'estimate',
});

const source = makeZone(2, 'Source Block', {
  cropType: 'tomato',
  variety: 'Roma',
  soilType: 'silt_loam',
  irrigationMethod: 'drip',
  irrigationEfficiencyPct: 85,
  calibrationKey: 'apple',
  phenologicalStage: 'mid_season',
  stageStartedOn: '2026-05-01',
  timezone: 'Europe/Zurich',
  weatherSource: 'meteoswiss',
  latitude: 46.5,
  longitude: 7.25,
  areaM2: 900,
  notes: 'source notes',
  measuredFlowRateLpm: 12,
  measurementMethod: 'bucket_test',
});

type ModalProps = React.ComponentProps<typeof ZoneConfigModal>;

function renderModal(props: Partial<ModalProps> = {}) {
  const onSaved = vi.fn();
  const onClose = vi.fn();
  const utils = render(React.createElement(ZoneConfigModal, {
    isOpen: true, zone: target, onClose, onSaved, siblingZones: [target, source], ...props,
  }));
  const rerenderModal = (next: Partial<ModalProps>) => utils.rerender(React.createElement(ZoneConfigModal, {
    isOpen: true, zone: target, onClose, onSaved, siblingZones: [target, source], ...next,
  }));
  return { onSaved, onClose, rerenderModal };
}

const copySelect = () => screen.getByLabelText('Copy settings from another zone') as HTMLSelectElement;
const copyButton = () => screen.getByRole('button', { name: 'Copy into form' });
const copyFrom = (sourceId: number) => {
  fireEvent.change(copySelect(), { target: { value: String(sourceId) } });
  fireEvent.click(copyButton());
};
const field = (label: string) => screen.getByLabelText(label) as HTMLInputElement | HTMLSelectElement;
const save = () => fireEvent.click(screen.getByRole('button', { name: 'Save' }));
const noWrites = () => {
  expect(irrigationZonesAPI.updateConfig).not.toHaveBeenCalled();
  expect(irrigationZonesAPI.updateCalibration).not.toHaveBeenCalled();
  expect(irrigationZonesAPI.setZoneLocation).not.toHaveBeenCalled();
  expect(zoneRainSourceAPI.set).not.toHaveBeenCalled();
};

describe('ZoneConfigModal copy settings from another zone', () => {
  beforeEach(() => {
    vi.clearAllMocks();
  });

  it('shows copied legacy soil, irrigation and calibration values before Save', () => {
    renderModal({ siblingZones: [{ ...source, soilType: 'peat', irrigationMethod: 'legacy_method', calibrationKey: 'legacy_calibration' }] });
    copyFrom(source.id);
    for (const value of ['peat', 'legacy_method', 'legacy_calibration']) {
      expect(screen.getByRole('option', { name: value })).toHaveProperty('selected', true);
    }
    noWrites();
  });

  it('clears GPS capture metadata only when copied coordinates replace the location', async () => {
    vi.mocked(getDeviceLocationSupport).mockResolvedValueOnce({ available: true, reason: 'available', message: 'GPS ready', permissionState: 'granted', isNativeApp: false, canOpenSettings: false });
    vi.mocked(requestDeviceLocation).mockResolvedValueOnce({ latitude: 10, longitude: 20, accuracyM: 3, capturedAt: '2026-01-01T12:00:00Z', source: 'browser' });
    renderModal();
    const locate = screen.getByRole('button', { name: 'Use device location' });
    await waitFor(() => expect(locate).toBeEnabled());
    fireEvent.click(locate);
    await screen.findByText(/accuracy ~3.0 m/);
    copyFrom(source.id);
    expect(screen.getByText(/accuracy ~3.0 m/)).toBeInTheDocument();
    fireEvent.click(screen.getByRole('checkbox', { name: /Also copy location/ }));
    fireEvent.click(copyButton());
    expect(screen.queryByText(/accuracy ~3.0 m/)).not.toBeInTheDocument();
    expect(field('Latitude')).toHaveValue(source.latitude);
    noWrites();
  });

  describe('which zones are offered', () => {
    it('shows nothing without siblings, or with only the zone itself', () => {
      renderModal({ siblingZones: undefined });
      expect(screen.queryByLabelText('Copy settings from another zone')).not.toBeInTheDocument();
    });

    it('shows nothing when the only other zone is the configured zone itself', () => {
      renderModal({ siblingZones: [{ ...target, cropType: 'tomato' }] });
      expect(screen.queryByLabelText('Copy settings from another zone')).not.toBeInTheDocument();
    });

    it('shows nothing when no sibling has a transferable setting', () => {
      const unconfigured = makeZone(3, 'Empty Block', {
        calibrationKey: 'default',
        weatherSource: 'auto',
        timezone: 'UTC',
        areaM2: 500,
        notes: 'only zone-unique data',
        measuredFlowRateLpm: 9,
        measurementMethod: 'bucket_test',
        latitude: 46.5,
        longitude: 7.25,
      });
      const cloudOnly = makeZone(4, 'Cloud Block', { weatherSource: 'cloud_only_provider' });
      renderModal({ siblingZones: [target, unconfigured, cloudOnly] });
      expect(screen.queryByLabelText('Copy settings from another zone')).not.toBeInTheDocument();
    });

    it('lists only configured siblings, never the zone itself, even when it is configured', () => {
      const unconfigured = makeZone(3, 'Empty Block');
      renderModal({ zone: { ...target, cropType: 'maize' }, siblingZones: [{ ...target, cropType: 'maize' }, unconfigured, source] });
      const names = [...copySelect().options].map((option) => option.textContent);
      expect(names).toEqual(['Choose a zone', 'Source Block']);
    });

    it('keeps the copy button disabled until a zone is chosen', () => {
      renderModal();
      expect(copyButton()).toBeDisabled();
      fireEvent.change(copySelect(), { target: { value: '2' } });
      expect(copyButton()).toBeEnabled();
    });
  });

  describe('what is copied', () => {
    it('fills the agronomic and environment fields, shows the review confirmation, and sends nothing', async () => {
      renderModal();
      expect(screen.queryByRole('status')).not.toBeInTheDocument();
      copyFrom(2);

      expect(field('Crop').value).toBe('tomato');
      expect(field('Variety').value).toBe('Roma');
      expect(field('Soil type').value).toBe('silt_loam');
      expect(field('Irrigation method').value).toBe('drip');
      expect(field('Irrigation efficiency (%)').value).toBe('85');
      expect(field('Dendro calibration').value).toBe('apple');
      expect(field('Phenological stage').value).toBe('mid_season');
      expect(field('Stage started on').value).toBe('2026-05-01');
      expect(field('Timezone').value).toBe('Europe/Zurich');
      expect(field('Weather provider').value).toBe('meteoswiss');
      expect(screen.getByRole('status')).toHaveTextContent('Copied settings from Source Block. Review them and click Save to apply.');

      // Nothing leaves the form before Save: the modal's only reads happen on open.
      noWrites();
      await waitFor(() => expect(zoneRainSourceAPI.get).toHaveBeenCalledTimes(1));
    });

    it('never copies area, notes, flow rate, measurement method or the rain gauge', () => {
      renderModal();
      copyFrom(2);
      expect(field('Area (m²)').value).toBe('250');
      expect(screen.getByPlaceholderText('Any additional info about this zone…')).toHaveValue('target notes');
      expect(field('Flow rate (L/min)').value).toBe('3');
      expect(field('Measurement method').value).toBe('estimate');
      noWrites();
    });

    it('does not blank a target field when the source has no value for it', () => {
      const sparse = makeZone(3, 'Sparse Block', { cropType: 'maize' });
      renderModal({
        zone: { ...target, variety: 'Own variety', soilType: 'loam', timezone: 'Africa/Kampala', weatherSource: 'local', calibrationKey: 'olive' },
        siblingZones: [target, sparse],
      });
      copyFrom(3);
      expect(field('Crop').value).toBe('maize');
      expect(field('Variety').value).toBe('Own variety');
      expect(field('Soil type').value).toBe('loam');
      expect(field('Timezone').value).toBe('Africa/Kampala');
      expect(field('Weather provider').value).toBe('local');
      expect(field('Dendro calibration').value).toBe('olive');
    });

    it('does not overwrite the target with the fallback values a source shows when nothing is configured', () => {
      const fallbacks = makeZone(3, 'Fallback Block', { cropType: 'maize', calibrationKey: 'default', weatherSource: 'auto', timezone: 'UTC' });
      renderModal({
        zone: { ...target, timezone: 'Europe/Zurich', weatherSource: 'meteoswiss', calibrationKey: 'grapevine' },
        siblingZones: [target, fallbacks],
      });
      copyFrom(3);
      expect(field('Timezone').value).toBe('Europe/Zurich');
      expect(field('Weather provider').value).toBe('meteoswiss');
      expect(field('Dendro calibration').value).toBe('grapevine');
    });
  });

  describe('weather provider validation', () => {
    it('copies every provider the edge implements', () => {
      for (const provider of ['open_meteo', 'meteoswiss', 'local']) {
        const { unmount } = render(React.createElement(ZoneConfigModal, {
          isOpen: true, zone: target, onClose: vi.fn(), onSaved: vi.fn(),
          siblingZones: [target, makeZone(3, 'Provider Block', { weatherSource: provider })],
        }));
        copyFrom(3);
        expect(field('Weather provider').value).toBe(provider);
        unmount();
      }
    });

    it('never copies a provider only the cloud implements, and keeps the target selection', () => {
      const cloudProvider = makeZone(3, 'Cloud Block', { cropType: 'maize', weatherSource: 'cloud_only_provider' });
      renderModal({ zone: { ...target, weatherSource: 'local' }, siblingZones: [target, cloudProvider] });
      copyFrom(3);
      expect(field('Weather provider').value).toBe('local');
      expect([...field('Weather provider').querySelectorAll('option')].map((o) => o.value)).not.toContain('cloud_only_provider');
    });
  });

  describe('growth stage and start date', () => {
    it('copies the stage and its date together', async () => {
      renderModal({ zone: { ...target, cropType: 'maize', phenologicalStage: 'initial', stageStartedOn: '2026-03-01' } });
      copyFrom(2);
      expect(field('Phenological stage').value).toBe('mid_season');
      expect(field('Stage started on').value).toBe('2026-05-01');
    });

    it('normalises a legacy source stage and carries its date', () => {
      const legacy = makeZone(3, 'Legacy Block', { cropType: 'grapevine', phenologicalStage: 'veraison', stageStartedOn: '2026-07-10' });
      renderModal({ siblingZones: [target, legacy] });
      copyFrom(3);
      expect(field('Phenological stage').value).toBe('mid_season');
      expect(field('Stage started on').value).toBe('2026-07-10');
    });

    it('leaves the target stage and date alone when the source has no valid stage, even with a stray date', () => {
      const noStage = makeZone(3, 'No Stage Block', { cropType: 'maize', phenologicalStage: 'bogus', stageStartedOn: '2026-07-10' });
      renderModal({
        zone: { ...target, cropType: 'maize', phenologicalStage: 'late_season', stageStartedOn: '2026-06-01' },
        siblingZones: [target, noStage],
      });
      copyFrom(3);
      expect(field('Phenological stage').value).toBe('late_season');
      expect(field('Stage started on').value).toBe('2026-06-01');
    });

    it('replaces the target date with an empty one when the source stage has no date, so the pair stays consistent', () => {
      const undated = makeZone(3, 'Undated Block', { cropType: 'maize', phenologicalStage: 'development', stageStartedOn: null });
      renderModal({
        zone: { ...target, cropType: 'maize', phenologicalStage: 'late_season', stageStartedOn: '2026-06-01' },
        siblingZones: [target, undated],
      });
      copyFrom(3);
      expect(field('Phenological stage').value).toBe('development');
      expect(field('Stage started on').value).toBe('');
    });
  });

  describe('coordinates are opt-in', () => {
    it('does not copy coordinates by default, and Save sends no location request', async () => {
      const { onSaved } = renderModal();
      expect(screen.getByLabelText('Also copy location (latitude and longitude)')).not.toBeChecked();
      copyFrom(2);
      expect(field('Latitude').value).toBe('');
      expect(field('Longitude').value).toBe('');
      save();
      await waitFor(() => expect(onSaved).toHaveBeenCalled());
      expect(irrigationZonesAPI.setZoneLocation).not.toHaveBeenCalled();
    });

    it('copies both coordinates when checked and saves them through the existing location call', async () => {
      const { onSaved } = renderModal();
      fireEvent.click(screen.getByLabelText('Also copy location (latitude and longitude)'));
      copyFrom(2);
      expect(field('Latitude').value).toBe('46.5');
      expect(field('Longitude').value).toBe('7.25');
      noWrites();
      save();
      await waitFor(() => expect(irrigationZonesAPI.setZoneLocation).toHaveBeenCalledWith(1, { latitude: 46.5, longitude: 7.25 }));
      expect(onSaved).toHaveBeenCalled();
    });

    it('copies no coordinate at all when the source has only one of them', () => {
      const half = makeZone(3, 'Half Block', { cropType: 'maize', latitude: 46.5, longitude: null });
      renderModal({ zone: { ...target, latitude: 10, longitude: 20 }, siblingZones: [target, half] });
      fireEvent.click(screen.getByLabelText('Also copy location (latitude and longitude)'));
      copyFrom(3);
      expect(field('Latitude').value).toBe('10');
      expect(field('Longitude').value).toBe('20');
    });
  });

  describe('Save', () => {
    it('sends exactly the changed copied fields through the existing config call and nothing else', async () => {
      const { onSaved, onClose } = renderModal();
      copyFrom(2);
      noWrites();
      save();
      await waitFor(() => expect(irrigationZonesAPI.updateConfig).toHaveBeenCalledTimes(1));
      expect(irrigationZonesAPI.updateConfig).toHaveBeenCalledWith(1, {
        cropType: 'tomato',
        variety: 'Roma',
        soilType: 'silt_loam',
        irrigationMethod: 'drip',
        irrigationEfficiencyPct: 85,
        timezone: 'Europe/Zurich',
        phenologicalStage: 'mid_season',
        stageStartedOn: '2026-05-01',
        calibrationKey: 'apple',
        weatherSource: 'meteoswiss',
      });
      expect(irrigationZonesAPI.updateCalibration).not.toHaveBeenCalled();
      expect(irrigationZonesAPI.setZoneLocation).not.toHaveBeenCalled();
      expect(zoneRainSourceAPI.set).not.toHaveBeenCalled();
      expect(onSaved).toHaveBeenCalled();
      expect(onClose).toHaveBeenCalled();
    });

    it('sends nothing when the copy is closed without saving', () => {
      const { onClose } = renderModal();
      copyFrom(2);
      fireEvent.click(screen.getByRole('button', { name: 'close' }));
      expect(onClose).toHaveBeenCalled();
      noWrites();
    });

    it('lets the operator edit a copied value before saving', async () => {
      renderModal();
      copyFrom(2);
      fireEvent.change(field('Variety'), { target: { value: 'San Marzano' } });
      save();
      await waitFor(() => expect(irrigationZonesAPI.updateConfig).toHaveBeenCalledWith(1, expect.objectContaining({ variety: 'San Marzano' })));
    });
  });

  describe('modal sessions', () => {
    it('starts every open with an empty source, location unchecked and no confirmation', () => {
      const { rerenderModal } = renderModal();
      fireEvent.click(screen.getByLabelText('Also copy location (latitude and longitude)'));
      copyFrom(2);
      expect(copySelect().value).toBe('2');
      expect(screen.getByRole('status')).toBeInTheDocument();

      rerenderModal({ isOpen: false });
      expect(screen.queryByLabelText('Copy settings from another zone')).not.toBeInTheDocument();
      rerenderModal({ isOpen: true });

      expect(copySelect().value).toBe('');
      expect(copyButton()).toBeDisabled();
      expect(screen.getByLabelText('Also copy location (latitude and longitude)')).not.toBeChecked();
      expect(screen.queryByRole('status')).not.toBeInTheDocument();
    });

    it('does not carry a copy over to another zone', () => {
      const other = makeZone(5, 'Other Target');
      const { rerenderModal } = renderModal();
      copyFrom(2);
      rerenderModal({ zone: other, siblingZones: [other, source] });
      expect(copySelect().value).toBe('');
      expect(screen.queryByRole('status')).not.toBeInTheDocument();
      expect(field('Variety').value).toBe('');
    });
  });
});
