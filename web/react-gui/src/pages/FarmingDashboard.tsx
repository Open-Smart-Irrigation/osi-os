import React, { useState, useMemo } from 'react';
import useSWR from 'swr';
import { devicesAPI, irrigationOutcomesAPI, irrigationZonesAPI } from '../services/api';
import { useAuth } from '../contexts/AuthContext';
import { useScope } from '../contexts/ScopeContext';
import { useTranslation } from 'react-i18next';
import { DashboardHeader } from '../components/DashboardHeader';
import { ReadOnlyNotice } from '../components/ReadOnlyNotice';
import { KiwiSensorCard } from '../components/farming/KiwiSensorCard';
import { StregaValveCard } from '../components/farming/StregaValveCard';
import { DraginoTempCard } from '../components/farming/DraginoTempCard';
import { IrrigationZoneCard } from '../components/farming/IrrigationZoneCard';
import { AddDeviceModal } from '../components/farming/AddDeviceModal';
import { CreateZoneModal } from '../components/farming/CreateZoneModal';
import { SystemPanel } from '../components/farming/SystemPanel';
import { SenseCapWeatherCard } from '../components/farming/SenseCapWeatherCard';
import { LoRainGaugeCard } from '../components/farming/LoRainGaugeCard';
import { ValveControlPanel } from '../components/farming/valves/ValveControlPanel';
import { fetchValveReading } from '../services/valveReading';
import { IrrigationPolicyEditor } from '../components/farming/IrrigationPolicyEditor';
import { Sdi12SoilCard } from '../components/farming/Sdi12SoilCard';
import { Sdi12SettingsModal } from '../components/farming/Sdi12SettingsModal';
import { FieldTesterCard } from '../components/farming/FieldTesterCard';
import {
  IrrigationOutcomesPanel,
  type IrrigationOutcomeZoneContext,
} from '../components/farming/IrrigationOutcomesPanel';
import { useDisplayPreferences } from '../utils/displayPreferences';
import { useGatewayModules } from '../hooks/useGatewayModules';
import type { Device, IrrigationZone, ValveSchedule, ValveSummary } from '../types/farming';
import { Button, EmptyState } from '../ui-core';
import type { IrrigationActuationsResponse } from '../services/api';
import { isPublicSimulatorBuild } from '../utils/publicSimulatorDeviceDefaults';

const devicesFetcher = () => devicesAPI.getAll();
const zonesFetcher = () => irrigationZonesAPI.getAll();
const irrigationActuationsFetcher = () => irrigationOutcomesAPI.recentActuations();
const valvesFetcher = fetchValveReading;

export const FarmingDashboard: React.FC = () => {
  const { username, logout } = useAuth();
  const { canWrite, isAdmin, loading: scopeLoading } = useScope();
  const { t } = useTranslation('dashboard');
  const { t: tc } = useTranslation('common');
  const { t: td } = useTranslation('devices');
  const { modules } = useDisplayPreferences();
  const publicSimulatorBuild = isPublicSimulatorBuild();
  // Gateway-level module switches (the hub card), separate from the per-browser
  // display preferences above.
  const gatewayModules = useGatewayModules();
  const [isAddDeviceModalOpen, setIsAddDeviceModalOpen] = useState(false);
  const [isCreateZoneModalOpen, setIsCreateZoneModalOpen] = useState(false);
  const [sdi12SettingsDevice, setSdi12SettingsDevice] = useState<Device | null>(null);
  const [policyEditorRequest, setPolicyEditorRequest] = useState<{ valve: ValveSummary; schedule?: ValveSchedule } | null>(null);

  // Fetch devices with SWR - polls every 10 seconds
  const { data: devices, error: devicesError, mutate: mutateDevices } = useSWR<Device[]>(
    '/api/devices',
    devicesFetcher,
    {
      refreshInterval: 10000,
      revalidateOnFocus: true,
    }
  );

  // Fetch irrigation zones
  const { data: zones, error: zonesError, mutate: mutateZones } = useSWR<IrrigationZone[]>(
    '/api/irrigation-zones',
    zonesFetcher,
    {
      refreshInterval: 10000,
      revalidateOnFocus: true,
    }
  );

  // A farm with no STREGA valves at all should not poll /api/valves — derive a stable
  // boolean from the already-loaded device list (false, not a flapping value, while
  // devices is still loading) and use it to gate the SWR key. `null` tells SWR "do not
  // fetch": no request is ever issued for a valve-less farm, on a Raspberry Pi 5 that
  // already polls three other endpoints every 10 s.
  //
  // When there IS at least one STREGA valve, this uses the exact same key
  // ValveControlPanel already fetches ('/api/valves', identical options), so SWR
  // dedupes and shares one cache entry/one poll while the panel is visible. That sharing
  // depends on SWR's default ~2 s dedupingInterval — it is not structural, so do not gate
  // this key on `modules.valveControl` (a per-browser display preference): the devices-tab
  // `StregaValveCard` placements (zone card + unassigned grid) still need the data whether
  // or not the panel itself is rendered, and hiding the panel does not reduce this poll —
  // it only stops being deduped against the panel's own timer.
  const hasStregaValve = useMemo(
    () => (devices ?? []).some((d) => d.type_id === 'STREGA_VALVE'),
    [devices],
  );
  const { data: valves, mutate: mutateValves } = useSWR<ValveSummary[]>(
    hasStregaValve ? '/api/valves' : null,
    valvesFetcher,
    {
      refreshInterval: 10000,
      revalidateOnFocus: true,
    }
  );

  const {
    data: irrigationActuationsResponse,
    error: irrigationActuationsError,
    mutate: mutateIrrigationActuations,
  } = useSWR<IrrigationActuationsResponse>(
    '/api/irrigation/recent-actuations',
    irrigationActuationsFetcher,
    {
      refreshInterval: 60_000,
      revalidateOnFocus: true,
    }
  );

  // Write-only scoping (W1): enabled accounts read every zone and device.
  // canWrite still gates mutation affordances below.
  const allZones = useMemo(() => zones ?? [], [zones]);

  // Card actions (open, cancel, settings) refresh the valve list too: the cards' valve rows
  // otherwise wait up to 10 s for the next poll (review B2 on #661).
  const handleUpdate = () => {
    mutateDevices();
    mutateZones();
    mutateIrrigationActuations();
    mutateValves();
  };

  const handleDeviceAdded = () => {
    mutateDevices();
  };

  const handleZoneCreated = async (zone: IrrigationZone) => {
    await mutateZones();
    requestAnimationFrame(() => {
      const card = document.getElementById(`irrigation-zone-${zone?.id}`);
      card?.scrollIntoView({ block: 'center' });
      card?.querySelector<HTMLButtonElement>('button[aria-expanded]')?.focus({ preventScroll: true });
    });
  };

  // Group devices by zone
  const { devicesByZone, unassignedDevices, unassignedFieldTesters } = useMemo(() => {
    if (!devices || !zones) {
      return { devicesByZone: new Map(), unassignedDevices: [], unassignedFieldTesters: [] };
    }

    const zoneIds = new Set(zones.map((zone) => zone.id));
    const byZone = new Map<number, Device[]>();
    const unassigned: Device[] = [];
    const unassignedTesters: Device[] = [];

    devices.forEach((device) => {
      // Write-only scoping (W1) removed the visible-zone term from this branch.
      // The weather-station term went with it: it existed only to sweep weather
      // stations out of zones the caller could not see. A zone-assigned weather
      // station belongs on its zone card, where IrrigationZoneCard renders its
      // own weather section; unassignedS2120/unassignedLoRain still cover the
      // genuinely unassigned ones.
      if (device.irrigation_zone_id && zoneIds.has(device.irrigation_zone_id)) {
        const zoneDevices = byZone.get(device.irrigation_zone_id) || [];
        zoneDevices.push(device);
        byZone.set(device.irrigation_zone_id, zoneDevices);
      } else if (device.type_id === 'RAK10701_FIELD_TESTER') {
        // N5: a field tester never belongs to an irrigation zone. Keep it out
        // of unassignedDevices entirely, so it never triggers -- or sits
        // inside -- the dashed "Unassigned Devices" box built for sensors
        // waiting to be assigned to one. It gets its own section below.
        unassignedTesters.push(device);
      } else {
        unassigned.push(device);
      }
    });

    return { devicesByZone: byZone, unassignedDevices: unassigned, unassignedFieldTesters: unassignedTesters };
  }, [devices, zones]);

  const unassignedSensors = unassignedDevices.filter((d) => d.type_id === 'KIWI_SENSOR' || d.type_id === 'TEKTELIC_CLOVER');
  const unassignedValves = unassignedDevices.filter((d) => d.type_id === 'STREGA_VALVE');
  const unassignedLSN50 = unassignedDevices.filter((d) => d.type_id === 'DRAGINO_LSN50');
  const unassignedS2120 = unassignedDevices.filter((d) => d.type_id === 'SENSECAP_S2120');
  const unassignedLoRain = unassignedDevices.filter((d) => d.type_id === 'AQUASCOPE_LORAIN');
  const unassignedSdi12 = unassignedDevices.filter((d) => d.type_id === 'DRAGINO_SDI12');
  const irrigationActuations = irrigationActuationsResponse?.actuations ?? [];
  const zoneTimezones = useMemo(
    () => new Map(allZones.map((zone) => [zone.id, zone.timezone])),
    [allZones],
  );
  // deviceEui is always uppercased by normaliseValveSummary; Device.deveui is always
  // uppercased by normaliseDevice — so a plain-string key match is safe.
  const valvesByEui = useMemo(
    () => new Map((valves ?? []).map((v) => [v.deviceEui, v])),
    [valves],
  );
  // I-1 (final fix wave review): ValveTile's battery footer (I6) needs
  // Device.latest_data, which ValveSummary doesn't carry -- build it once from the device
  // list this page already polls and hand it to the panel.
  const batteryByEui = useMemo(
    () => new Map((devices ?? [])
      .filter((d) => d.type_id === 'STREGA_VALVE')
      .map((d) => [d.deveui, { batPct: d.latest_data?.bat_pct, batV: d.latest_data?.bat_v }])),
    [devices],
  );
  const irrigationOutcomeZoneContexts = useMemo(
    () => new Map<number, IrrigationOutcomeZoneContext>(allZones.map((zone) => [
      zone.id,
      {
        timeZone: zone.timezone ?? null,
        areaM2: zone.areaM2 ?? zone.area_m2 ?? null,
        irrigationEfficiencyPct: zone.irrigationEfficiencyPct ?? zone.irrigation_efficiency_pct ?? null,
      },
    ])),
    [allZones],
  );

  const policyEditorZone = policyEditorRequest?.valve.zoneId == null
    ? null
    : allZones.find(zone => zone.id === policyEditorRequest.valve.zoneId) ?? null;
  const policyEditorDevices = policyEditorZone ? devicesByZone.get(policyEditorZone.id) ?? [] : [];

  const isLoading = !devices && !devicesError && !zones && !zonesError;
  const error = devicesError || zonesError;

  return (
    <div className="min-h-screen bg-[var(--bg)]">
      <DashboardHeader
        username={username}
        onAddZone={() => setIsCreateZoneModalOpen(true)}
        onAddDevice={() => setIsAddDeviceModalOpen(true)}
        onLogout={logout}
        canWrite={canWrite && !scopeLoading}
        showAdmin={isAdmin && !scopeLoading}
      />

      {/* Maintainer decision 3(c) (S6): one explanation per surface, not per
          hidden control. The header's Add-menu gating above, the 8 inline
          IrrigationZoneCard sites and its 10 readOnly disables all stay
          untouched — this is the single notice that explains all of them. */}
      {!scopeLoading && !canWrite && <ReadOnlyNotice scope="farm" />}

      {/* Main Content */}
      <main className="max-w-7xl mx-auto px-4 py-8">
        {/* Loading State */}
        {isLoading && (
          <div className="text-center py-12">
            <div className="inline-block animate-spin h-12 w-12 border-4 border-[var(--primary)] border-t-transparent rounded-full mb-4" />
            <p className="text-[var(--text)] text-xl">{t('loading')}</p>
          </div>
        )}

        {/* Error State */}
        {error && (
          <div className="bg-[var(--error-bg)] border-2 border-[var(--error-bg)] text-[var(--error-text)] px-6 py-4 rounded-lg text-center">
            <p className="text-xl font-bold mb-2">{t('failedToLoad')}</p>
            <p>{error.message}</p>
            <button
              onClick={handleUpdate}
              className="mt-4 bg-[var(--error-bg)] hover:bg-[var(--error-bg)] text-[var(--error-text)] font-bold px-6 py-2 rounded-lg"
            >
              {tc('retry')}
            </button>
          </div>
        )}

        {/* Dashboard Content */}
        {devices && zones && (
          <>
            {/* Empty State */}
            {devices.length === 0 && allZones.length === 0 && (
              <EmptyState title={t('emptyState.title')} subtitle={t('emptyState.subtitle')}>
                {canWrite && (
                  <>
                    <Button
                      onClick={() => setIsCreateZoneModalOpen(true)}
                      className="text-lg px-8 py-4 shadow-lg"
                    >
                      {t('emptyState.createZone')}
                    </Button>
                    <Button
                      onClick={() => setIsAddDeviceModalOpen(true)}
                      className="text-lg px-8 py-4 shadow-lg"
                    >
                      {t('emptyState.addDevice')}
                    </Button>
                  </>
                )}
              </EmptyState>
            )}

            {/* Irrigation Zones Section */}
            {allZones.length > 0 && (
              <div className="mb-8">
                <h2 className="text-2xl font-bold text-[var(--text)] mb-4 high-contrast-text">
                  {t('irrigationZones')}
                </h2>
                {allZones.map((zone) => (
                  <IrrigationZoneCard
                    key={zone.id}
                    zone={zone}
                    siblingZones={allZones}
                    devices={devicesByZone.get(zone.id) || []}
                    unassignedDevices={unassignedDevices}
                    onUpdate={handleUpdate}
                    allZones={allZones.map((z) => ({ id: z.id, name: z.name }))}
                    irrigationActuations={irrigationActuations}
                    valvesByEui={valvesByEui}
                    canWrite={canWrite}
                    initiallyExpanded={publicSimulatorBuild && zone.id === 1}
                  />
                ))}
              </div>
            )}

            {/* Valve control panel — also gated on hasStregaValve: ValveControlPanel
                runs its own unconditional useSWR('/api/valves', ...) on mount, so
                showing it for a farm with zero STREGA valves would poll every 10 s for
                a panel that can only ever say "no valves". modules.valveControl stays
                the user's display preference; hasStregaValve is the data-driven "is
                there anything to control at all" gate. */}
            {modules.valveControl && hasStregaValve && (
              <div className="mt-8">
                <ValveControlPanel
                  onUpdate={handleUpdate}
                  canWrite={canWrite}
                  batteryByEui={batteryByEui}
                  irrigationActuations={irrigationActuations}
                  onOpenPolicyEditor={(valve, schedule) => setPolicyEditorRequest({ valve, schedule })}
                />
              </div>
            )}

            {/* Unassigned Devices Section */}
            {unassignedDevices.length > 0 && (
              <div>
                <h2 className="text-2xl font-bold text-[var(--text)] mb-4 high-contrast-text">
                  {t('unassignedDevices')}
                </h2>
                <div className="bg-[var(--surface)] border-2 border-dashed border-[var(--border)] rounded-xl p-6">
                  <p className="text-[var(--text-tertiary)] mb-4">
                    {t('unassignedSubtitle')}
                  </p>

                  {/* Unassigned Sensors */}
                  {unassignedSensors.length > 0 && (
                    <div className="mb-6">
                      <h3 className="text-xs font-semibold uppercase tracking-wide text-[var(--text-tertiary)] mb-3">{t('soilSensors')}</h3>
                      <div className="grid grid-cols-1 md:grid-cols-2 lg:grid-cols-3 gap-4">
                        {unassignedSensors.map((device) => (
                          <KiwiSensorCard
                            key={device.deveui}
                            device={device}
                            onRemove={handleUpdate}
                            onUpdate={handleUpdate}
                            readOnly={!canWrite}
                            removeContext="farm"
                          />
                        ))}
                      </div>
                    </div>
                  )}

                  {/* Unassigned Valves */}
                  {unassignedValves.length > 0 && (
                    <div>
                      <h3 className="text-xs font-semibold uppercase tracking-wide text-[var(--text-tertiary)] mb-3">{t('smartValves')}</h3>
                      <div className="grid grid-cols-1 md:grid-cols-2 lg:grid-cols-3 gap-4">
                        {unassignedValves.map((device) => (
                          <StregaValveCard
                            key={device.deveui}
                            device={device}
                            onUpdate={handleUpdate}
                            onRemove={handleUpdate}
                            irrigationActuations={irrigationActuations}
                            timeZone={device.irrigation_zone_id ? zoneTimezones.get(device.irrigation_zone_id) : undefined}
                            valve={valvesByEui.get(device.deveui)}
                            readOnly={!canWrite}
                            removeContext="farm"
                          />
                        ))}
                      </div>
                    </div>
                  )}

                  {/* Unassigned LSN50 Nodes */}
                  {unassignedLSN50.length > 0 && (
                    <div className="mt-6">
                      <h3 className="text-xs font-semibold uppercase tracking-wide text-[var(--text-tertiary)] mb-3">Dragino LSN50 Nodes</h3>
                      <div className="grid grid-cols-1 md:grid-cols-2 lg:grid-cols-3 gap-4">
                        {unassignedLSN50.map((device) => (
                          <DraginoTempCard
                            key={device.deveui}
                            device={device}
                            onRemove={handleUpdate}
                            onUpdate={handleUpdate}
                            readOnly={!canWrite}
                            removeContext="farm"
                          />
                        ))}
                      </div>
                    </div>
                  )}

                  {/* Unassigned SDI-12 Soil Nodes */}
                  {unassignedSdi12.length > 0 && (
                    <div className="mt-6">
                      <h3 className="text-xs font-semibold uppercase tracking-wide text-[var(--text-tertiary)] mb-3">SDI-12 Soil Nodes</h3>
                      <div className="grid grid-cols-1 md:grid-cols-2 lg:grid-cols-3 gap-4">
                        {unassignedSdi12.map((device) => (
                          <Sdi12SoilCard
                            key={device.deveui}
                            device={device}
                            onOpenSettings={() => setSdi12SettingsDevice(device)}
                            onRemove={handleUpdate}
                            onUpdate={handleUpdate}
                            readOnly={!canWrite}
                            removeContext="farm"
                          />
                        ))}
                      </div>
                    </div>
                  )}

                  {/* Unassigned SenseCAP S2120 Weather Stations */}
                  {unassignedS2120.length > 0 && (
                    <div className="mt-6">
                      <h3 className="text-xs font-semibold uppercase tracking-wide text-[var(--text-tertiary)] mb-3">SenseCAP S2120 Weather Stations</h3>
                      <div className="grid grid-cols-1 md:grid-cols-2 lg:grid-cols-3 gap-4">
                        {unassignedS2120.map((device) => (
                          <SenseCapWeatherCard
                            key={device.deveui}
                            device={device}
                            allZones={allZones.map((z) => ({ id: z.id, name: z.name }))}
                            onRemove={handleUpdate}
                            onUpdate={handleUpdate}
                            readOnly={!canWrite}
                            removeContext="farm"
                          />
                        ))}
                      </div>
                    </div>
                  )}

                  {/* Unassigned Aqua-Scope LoRain Gauges */}
                  {unassignedLoRain.length > 0 && (
                    <div className="mt-6">
                      <h3 className="text-xs font-semibold uppercase tracking-wide text-[var(--text-tertiary)] mb-3">Aqua-Scope LoRain Gauges</h3>
                      <div className="grid grid-cols-1 md:grid-cols-2 lg:grid-cols-3 gap-4">
                        {unassignedLoRain.map((device) => (
                          <LoRainGaugeCard
                            key={device.deveui}
                            device={device}
                            onRemove={handleUpdate}
                            onUpdate={handleUpdate}
                            readOnly={!canWrite}
                            removeContext="farm"
                          />
                        ))}
                      </div>
                    </div>
                  )}

                </div>
              </div>
            )}

            {/* Field Testers -- outside the dashed "Unassigned Devices" box
                (N5): a field tester never belongs to an irrigation zone, so it
                is never "waiting to be assigned" the way an unassigned sensor
                is, and it must not make an otherwise-empty gateway show that
                box at all. Verified on real hardware ahead of the 2026-09-25
                demo: a registered field tester matched none of the type_id
                filters above, so it used to sit invisible inside that box. */}
            {unassignedFieldTesters.length > 0 && (
              <div className="mt-8">
                <h2 className="text-2xl font-bold text-[var(--text)] mb-4 high-contrast-text">
                  {td('fieldTester.sectionHeading')}
                </h2>
                <div className="grid grid-cols-1 md:grid-cols-2 lg:grid-cols-3 gap-4">
                  {unassignedFieldTesters.map((device) => (
                    <FieldTesterCard
                      key={device.deveui}
                      device={device}
                      onRemove={handleUpdate}
                      onUpdate={handleUpdate}
                      readOnly={!canWrite}
                      removeContext="farm"
                    />
                  ))}
                </div>
              </div>
            )}

            {/* Recent irrigation outcomes (osi-os#7) */}
            <div className="mt-8">
              <IrrigationOutcomesPanel
                response={irrigationActuationsResponse ?? null}
                loading={!irrigationActuationsResponse && !irrigationActuationsError}
                error={irrigationActuationsError instanceof Error ? irrigationActuationsError.message : irrigationActuationsError ? String(irrigationActuationsError) : null}
                zoneContexts={irrigationOutcomeZoneContexts}
              />
            </div>

            {/* Gateway hub ("Gateway" / "Passerelle") -- hidden when the
                gatewayHub module is switched off in Settings. Display-only:
                nothing about the gateway itself changes. */}
            {gatewayModules?.gatewayHub && (
              <div className="mt-8">
                <SystemPanel />
              </div>
            )}

            {/* Auto-refresh indicator */}
            <div className="mt-8 text-center text-[var(--text-tertiary)] text-sm">
              <p>{t('autoRefresh')}</p>
            </div>
          </>
        )}
      </main>

      {/* Modals */}
      <AddDeviceModal
        isOpen={canWrite && isAddDeviceModalOpen}
        onClose={() => setIsAddDeviceModalOpen(false)}
        onDeviceAdded={handleDeviceAdded}
      />

      <CreateZoneModal
        isOpen={canWrite && isCreateZoneModalOpen}
        onClose={() => setIsCreateZoneModalOpen(false)}
        onZoneCreated={handleZoneCreated}
      />

        {sdi12SettingsDevice && (
        <Sdi12SettingsModal
          device={sdi12SettingsDevice}
          onClose={() => setSdi12SettingsDevice(null)}
          onUpdate={handleUpdate}
        />
        )}

        {policyEditorRequest && policyEditorZone && (
          <IrrigationPolicyEditor
            zone={policyEditorZone}
            devices={policyEditorDevices}
            open
            initialDeviceEui={policyEditorRequest.valve.deviceEui}
            onClose={() => setPolicyEditorRequest(null)}
            onSaved={handleUpdate}
          />
        )}
    </div>
  );
};
