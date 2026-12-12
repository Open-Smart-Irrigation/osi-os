import React, { useEffect, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { devicesAPI, irrigationZonesAPI } from '../../services/api';
import type { Device, DeviceCatalogItem, DeviceType } from '../../types/farming';
import { Button, FormField, INPUT_CLASS, Modal } from '../../ui-core';
import { normalizeEntityName } from '../../utils/entityName';
import { createPublicSimulatorDevEui, isPublicSimulatorBuild } from '../../utils/publicSimulatorDeviceDefaults';

interface ZoneDeviceModalProps {
  isOpen: boolean;
  onClose: () => void;
  onChanged: () => void;
  zoneId: number;
  zoneName: string;
  availableDevices: Device[];
}

type DeviceTab = 'assign' | 'register';

export const ZoneDeviceModal: React.FC<ZoneDeviceModalProps> = ({
  isOpen,
  onClose,
  onChanged,
  zoneId,
  zoneName,
  availableDevices,
}) => {
  const { t } = useTranslation('devices');
  const { t: tc } = useTranslation('common');
  const [tab, setTab] = useState<DeviceTab>('assign');
  const [selectedDeveui, setSelectedDeveui] = useState('');
  const [catalog, setCatalog] = useState<DeviceCatalogItem[]>([]);
  const [selectedType, setSelectedType] = useState<DeviceType | ''>('');
  const [name, setName] = useState('');
  const [deveui, setDeveui] = useState('');
  const [appkey, setAppkey] = useState('');
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState('');

  useEffect(() => {
    if (!isOpen) return;
    setError('');
    setCatalog([]);
    setSelectedType('');
    if (isPublicSimulatorBuild()) setDeveui(createPublicSimulatorDevEui());
    devicesAPI.getCatalog()
      .then((data) => {
        setCatalog(data);
        if (data.length > 0) setSelectedType(data[0].id);
      })
      .catch((err) => console.error('Failed to load catalog:', err));
  }, [isOpen]);

  const changeTab = (nextTab: DeviceTab) => {
    setTab(nextTab);
    setError('');
  };

  const handleTabKeyDown = (event: React.KeyboardEvent<HTMLButtonElement>, currentTab: DeviceTab) => {
    const tabOrder: DeviceTab[] = ['assign', 'register'];
    const currentIndex = tabOrder.indexOf(currentTab);
    let nextIndex = currentIndex;
    if (event.key === 'ArrowRight' || event.key === 'ArrowDown') {
      nextIndex = (currentIndex + 1) % tabOrder.length;
    } else if (event.key === 'ArrowLeft' || event.key === 'ArrowUp') {
      nextIndex = (currentIndex - 1 + tabOrder.length) % tabOrder.length;
    } else if (event.key !== 'Home' && event.key !== 'End') {
      return;
    }
    event.preventDefault();
    if (event.key === 'Home') nextIndex = 0;
    if (event.key === 'End') nextIndex = tabOrder.length - 1;
    const nextTab = tabOrder[nextIndex];
    changeTab(nextTab);
    window.requestAnimationFrame(() => {
      document.getElementById(`zone-device-tab-${nextTab}`)?.focus();
    });
  };

  const conflictMessage = (conflict: { current_zone_name?: string | null; current_zone_deleted?: boolean }) =>
    conflict.current_zone_deleted || !conflict.current_zone_name
      ? t('zoneDeviceModal.assignConflictDeleted')
      : t('zoneDeviceModal.assignConflict', { zoneName: conflict.current_zone_name });

  // The gateway has the device once the POST answers, so nothing here may repeat it.
  // Without scoped access the gateway ignores zone_id and registers the device unassigned.
  const placeRegisteredDevice = async (registered: Device, requestedEui: string) => {
    const isRequestedDevice = registered.deveui === requestedEui;
    if (isRequestedDevice && registered.irrigation_zone_id === null) {
      try {
        await irrigationZonesAPI.assignDevice(zoneId, requestedEui);
      } catch (err: any) {
        const conflict = err?.response?.status === 409 ? err.response.data : null;
        if (conflict?.current_zone_id != null) {
          setError(conflictMessage(conflict));
        } else if (selectedType === 'RAK10701_FIELD_TESTER') {
          // Unassigned field testers have their own dashboard section, outside this picker.
          setError(t('zoneDeviceModal.registerUnconfirmed', { zoneName }));
        } else {
          setSelectedDeveui(requestedEui);
          setTab('assign');
          setError(t('zoneDeviceModal.registeredNotAssigned', { zoneName }));
        }
        onChanged();
        return;
      }
    } else if (!isRequestedDevice || registered.irrigation_zone_id !== zoneId) {
      // Never move a device here: without scoped access the assignment route would take it
      // out of its current zone.
      setError(t('zoneDeviceModal.registerUnconfirmed', { zoneName }));
      onChanged();
      return;
    }
    onChanged();
    onClose();
  };

  const handleAssign = async (e: React.FormEvent) => {
    e.preventDefault();
    setError('');
    if (!selectedDeveui) {
      setError(t('assignModal.pleaseSelect'));
      return;
    }

    setLoading(true);
    try {
      await irrigationZonesAPI.assignDevice(zoneId, selectedDeveui);
      setSelectedDeveui('');
      onChanged();
      onClose();
    } catch (err: any) {
      if (err?.response?.status === 409) {
        setError(conflictMessage(err.response.data || {}));
        // The device moved under us; refresh the caller's lists so the picker
        // stops offering it.
        onChanged();
      } else {
        setError(err?.response?.data?.message || t('assignModal.failed'));
      }
    } finally {
      setLoading(false);
    }
  };

  const handleRegister = async (e: React.FormEvent) => {
    e.preventDefault();
    setError('');
    if (!/^[0-9A-Fa-f]{16}$/.test(deveui)) {
      setError(t('addModal.deveuiInvalid'));
      return;
    }
    if (appkey && !/^[0-9A-Fa-f]{32}$/.test(appkey)) {
      setError(t('addModal.appkeyInvalid', 'AppKey must be exactly 32 hex characters'));
      return;
    }

    const normalized = normalizeEntityName(name);
    if (!normalized.ok) {
      setError(t(`rename.reason.${normalized.reason}`));
      return;
    }

    if (catalog.length === 0 || !selectedType) {
      setError(t('addModal.deviceTypeRequired', 'Select a device type'));
      return;
    }

    setLoading(true);
    try {
      // The dropdown is the source of truth. The catalog effect already seeds
      // selectedType with data[0].id when the modal opens, so there is nothing
      // to re-fetch here -- and re-deriving from catalog[0] discarded the pick.
      const typeId = selectedType;
      const registered = await devicesAPI.add({
        deveui,
        name: normalized.name,
        type_id: typeId,
        appkey: appkey || undefined,
        zone_id: zoneId,
      });
      setName('');
      setDeveui('');
      setAppkey('');
      await placeRegisteredDevice(registered, deveui);
    } catch (err: any) {
      setError(err?.response?.data?.message || t('addModal.failed'));
    } finally {
      setLoading(false);
    }
  };

  return (
    <Modal
      isOpen={isOpen}
      title={t('zoneDeviceModal.title', { zoneName })}
      onClose={onClose}
    >
      <div role="tablist" aria-label={t('zoneDeviceModal.title', { zoneName })} className="mb-6 grid grid-cols-2 gap-2">
        {(['assign', 'register'] as const).map((value) => {
          const isActive = tab === value;
          return (
            <Button
              key={value}
              role="tab"
              id={`zone-device-tab-${value}`}
              aria-controls={`zone-device-panel-${value}`}
              aria-selected={isActive}
              tabIndex={isActive ? 0 : -1}
              variant={isActive ? 'primary' : 'secondary'}
              onClick={() => changeTab(value)}
              onKeyDown={(event) => handleTabKeyDown(event, value)}
            >
              {t(value === 'assign' ? 'zoneDeviceModal.tabAssign' : 'zoneDeviceModal.tabRegister')}
            </Button>
          );
        })}
      </div>

      {error && (
        <div className="mb-4 bg-[var(--error-bg)] border border-[var(--error-text)] text-[var(--error-text)] px-3 py-2 rounded-lg text-sm">
          {error}
        </div>
      )}

      <div
        id={`zone-device-panel-${tab}`}
        role="tabpanel"
        aria-labelledby={`zone-device-tab-${tab}`}
        tabIndex={0}
      >
      {tab === 'assign' ? (
        availableDevices.length === 0 ? (
          <div className="bg-[var(--warn-bg)] border border-[var(--warn-border)] text-[var(--warn-text)] px-4 py-3 rounded-lg">
            <p className="font-bold mb-1">{t('assignModal.noDevicesTitle')}</p>
            <p className="text-sm">{t('assignModal.noDevicesSubtitle')}</p>
          </div>
        ) : (
          <form onSubmit={handleAssign} className="space-y-6">
            <FormField id="device" label={t('assignModal.selectDevice')}>
              <select
                id="device"
                value={selectedDeveui}
                onChange={(e) => setSelectedDeveui(e.target.value)}
                required
                className={INPUT_CLASS}
              >
                <option value="">{t('assignModal.selectPlaceholder')}</option>
                {availableDevices.map((device) => (
                  <option key={device.deveui} value={device.deveui}>
                    {device.name} ({device.type_id})
                  </option>
                ))}
              </select>
            </FormField>
            <div className="flex flex-wrap gap-4 pt-4">
              <Button variant="secondary" onClick={onClose} className="flex-1 basis-40 text-lg px-4 py-3">
                {tc('cancel')}
              </Button>
              <Button type="submit" disabled={loading} className="flex-1 basis-40 text-lg px-4 py-3 shadow-lg">
                {loading ? t('assignModal.assigning') : t('assignModal.submit')}
              </Button>
            </div>
          </form>
        )
      ) : (
        <form onSubmit={handleRegister} className="space-y-6">
          <p className="rounded-lg bg-[var(--surface)] px-4 py-3 text-sm text-[var(--text-secondary)]">
            {t('zoneDeviceModal.registerZoneNotice', { zoneName })}
          </p>
          <FormField id="zone-device-type" label={t('addModal.deviceType')}>
            <select
              id="zone-device-type"
              value={selectedType}
              onChange={(e) => setSelectedType(e.target.value as DeviceType)}
              className={INPUT_CLASS}
            >
              {catalog.map((item) => (
                <option key={item.id} value={item.id}>{item.name}</option>
              ))}
            </select>
          </FormField>
          <FormField id="zone-device-name" label={t('addModal.deviceName')}>
            <input
              id="zone-device-name"
              type="text"
              value={name}
              onChange={(e) => setName(e.target.value)}
              required
              placeholder={t('addModal.deviceNamePlaceholder')}
              className={INPUT_CLASS}
            />
          </FormField>
          <FormField id="zone-device-deveui" label={t('addModal.deveui')} hint={t('addModal.deveuiHint')}>
            <input
              id="zone-device-deveui"
              type="text"
              value={deveui}
              onChange={(e) => setDeveui(e.target.value.replace(/\s/g, '').toUpperCase())}
              required
              placeholder={t('addModal.deveuiPlaceholder')}
              className={`${INPUT_CLASS} font-mono`}
            />
          </FormField>
          <FormField
            id="zone-device-appkey"
            label={t('addModal.appkey', 'AppKey')}
            hint={t('addModal.appkeyHint', '32 hex characters printed on the device label')}
          >
            <input
              id="zone-device-appkey"
              type="text"
              value={appkey}
              onChange={(e) => setAppkey(e.target.value.replace(/\s/g, '').toUpperCase())}
              placeholder={t('addModal.appkeyPlaceholder', 'AABBCCDDEEFF00112233445566778899')}
              className={`${INPUT_CLASS} font-mono`}
            />
          </FormField>
          <div className="flex flex-wrap gap-4 pt-4">
            <Button variant="secondary" onClick={onClose} className="flex-1 basis-40 text-lg px-4 py-3">
              {tc('cancel')}
            </Button>
            <Button
              type="submit"
              disabled={loading || catalog.length === 0 || !selectedType}
              className="flex-1 basis-40 text-lg px-4 py-3 shadow-lg"
            >
              {loading ? t('zoneDeviceModal.registering') : t('zoneDeviceModal.registerSubmit')}
            </Button>
          </div>
        </form>
      )}
      </div>
    </Modal>
  );
};
