import '@testing-library/jest-dom/vitest';
import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { ZoneDeviceModal } from '../ZoneDeviceModal';
import { devicesAPI, irrigationZonesAPI } from '../../../services/api';

vi.mock('../../../services/api', () => ({
  devicesAPI: { add: vi.fn(), getCatalog: vi.fn() },
  irrigationZonesAPI: { assignDevice: vi.fn() },
}));

vi.mock('react-i18next', () => ({
  useTranslation: () => ({
    t: (key: string, options?: Record<string, unknown>) =>
      options && options.zoneName ? `${key}:${options.zoneName}` : key,
  }),
}));

const NEW_EUI = 'BBBB000000000002';
const NEW_APPKEY = 'AABBCCDDEEFF00112233445566778899';

const devices = [
  {
    deveui: 'AAAA000000000001',
    name: 'Spare sensor',
    type_id: 'DRAGINO_LSN50',
    irrigation_zone_id: null,
  },
] as never[];

describe('ZoneDeviceModal', () => {
  beforeEach(() => {
    vi.clearAllMocks();
    // Two entries, deliberately: with a single-item catalog `catalog[0].id` and
    // the selected option are the same string, so the assertion below cannot
    // tell "sent the selection" from "sent the first catalog row".
    vi.mocked(devicesAPI.getCatalog).mockResolvedValue([
      { id: 'DRAGINO_LSN50', name: 'Dragino LSN50' },
      { id: 'STREGA_VALVE', name: 'Strega valve' },
    ] as never);
    // Scoped access: the gateway stores the requested zone and echoes it.
    vi.mocked(devicesAPI.add).mockImplementation(async (request) =>
      ({ deveui: request.deveui, irrigation_zone_id: request.zone_id }) as never);
    vi.mocked(irrigationZonesAPI.assignDevice).mockResolvedValue(undefined);
  });

  const renderModal = () => {
    const onChanged = vi.fn();
    const onClose = vi.fn();
    render(
      <ZoneDeviceModal
        isOpen
        onClose={onClose}
        onChanged={onChanged}
        zoneId={7}
        zoneName="North Block"
        availableDevices={devices}
      />,
    );
    return { onChanged, onClose };
  };

  it('assigns an existing device from the first tab', async () => {
    const { onChanged } = renderModal();

    fireEvent.change(screen.getByLabelText('assignModal.selectDevice'), {
      target: { value: 'AAAA000000000001' },
    });
    fireEvent.click(screen.getByRole('button', { name: 'assignModal.submit' }));

    await waitFor(() =>
      expect(irrigationZonesAPI.assignDevice).toHaveBeenCalledWith(7, 'AAAA000000000001'),
    );
    expect(onChanged).toHaveBeenCalled();
  });

  it('names the current zone when the assign conflicts and refreshes the list', async () => {
    const { onChanged } = renderModal();
    vi.mocked(irrigationZonesAPI.assignDevice).mockRejectedValueOnce({
      response: {
        status: 409,
        data: {
          message: 'Device is already assigned to a zone',
          current_zone_id: 3,
          current_zone_name: 'South Block',
        },
      },
    });

    fireEvent.change(screen.getByLabelText('assignModal.selectDevice'), {
      target: { value: 'AAAA000000000001' },
    });
    fireEvent.click(screen.getByRole('button', { name: 'assignModal.submit' }));

    await screen.findByText('zoneDeviceModal.assignConflict:South Block');
    expect(onChanged).toHaveBeenCalled();
  });

  it('does not render an empty zone name when the conflict zone was deleted', async () => {
    renderModal();
    vi.mocked(irrigationZonesAPI.assignDevice).mockRejectedValueOnce({
      response: {
        status: 409,
        data: {
          message: 'Device is already assigned to a zone',
          current_zone_id: 3,
          current_zone_name: null,
          current_zone_deleted: true,
        },
      },
    });

    fireEvent.change(screen.getByLabelText('assignModal.selectDevice'), {
      target: { value: 'AAAA000000000001' },
    });
    fireEvent.click(screen.getByRole('button', { name: 'assignModal.submit' }));

    await screen.findByText('zoneDeviceModal.assignConflictDeleted');
    expect(screen.queryByText('zoneDeviceModal.assignConflict:')).not.toBeInTheDocument();
  });

  it('registers a new device into the fixed zone from the second tab', async () => {
    const { onChanged } = renderModal();

    fireEvent.click(screen.getByRole('tab', { name: 'zoneDeviceModal.tabRegister' }));
    await waitFor(() =>
      expect(screen.getByRole('option', { name: 'Dragino LSN50' })).toBeInTheDocument(),
    );
    fireEvent.change(screen.getByLabelText('addModal.deviceName'), {
      target: { value: 'New tree' },
    });
    fireEvent.change(screen.getByLabelText('addModal.deveui'), {
      target: { value: 'BBBB000000000002' },
    });
    fireEvent.change(screen.getByLabelText('addModal.appkey'), {
      target: { value: 'AABBCCDDEEFF00112233445566778899' },
    });
    fireEvent.click(screen.getByRole('button', { name: 'zoneDeviceModal.registerSubmit' }));

    await waitFor(() =>
      expect(devicesAPI.add).toHaveBeenCalledWith({
        deveui: 'BBBB000000000002',
        name: 'New tree',
        type_id: 'DRAGINO_LSN50',
        appkey: 'AABBCCDDEEFF00112233445566778899',
        zone_id: 7,
      }),
    );
    expect(onChanged).toHaveBeenCalled();
  });

  it('exposes tab panels and moves focusable selection with arrow keys', () => {
    renderModal();

    const assignTab = screen.getByRole('tab', { name: 'zoneDeviceModal.tabAssign' });
    const registerTab = screen.getByRole('tab', { name: 'zoneDeviceModal.tabRegister' });
    expect(assignTab).toHaveAttribute('aria-controls', 'zone-device-panel-assign');
    expect(screen.getByRole('tabpanel')).toHaveAttribute('aria-labelledby', 'zone-device-tab-assign');

    fireEvent.keyDown(assignTab, { key: 'ArrowRight' });

    expect(registerTab).toHaveAttribute('aria-selected', 'true');
    expect(registerTab).toHaveAttribute('tabindex', '0');
    expect(screen.getByRole('tabpanel')).toHaveAttribute('aria-labelledby', 'zone-device-tab-register');
  });

  it('blocks registration while the catalog is still loading', () => {
    vi.mocked(devicesAPI.getCatalog).mockReturnValueOnce(new Promise(() => {}));
    renderModal();

    fireEvent.click(screen.getByRole('tab', { name: 'zoneDeviceModal.tabRegister' }));
    fireEvent.change(screen.getByLabelText('addModal.deviceName'), {
      target: { value: 'Early submit' },
    });
    fireEvent.change(screen.getByLabelText('addModal.deveui'), {
      target: { value: 'BBBB000000000004' },
    });
    const submit = screen.getByRole('button', { name: 'zoneDeviceModal.registerSubmit' });
    expect(submit).toBeDisabled();
    fireEvent.click(submit);

    expect(devicesAPI.add).not.toHaveBeenCalled();
  });

  it('registers the device type the operator selected, not the first catalog row', async () => {
    renderModal();

    fireEvent.click(screen.getByRole('tab', { name: 'zoneDeviceModal.tabRegister' }));
    await waitFor(() =>
      expect(screen.getByRole('option', { name: 'Strega valve' })).toBeInTheDocument(),
    );
    fireEvent.change(screen.getByLabelText('addModal.deviceType'), {
      target: { value: 'STREGA_VALVE' },
    });
    fireEvent.change(screen.getByLabelText('addModal.deviceName'), {
      target: { value: 'North valve' },
    });
    fireEvent.change(screen.getByLabelText('addModal.deveui'), {
      target: { value: 'BBBB000000000003' },
    });
    fireEvent.click(screen.getByRole('button', { name: 'zoneDeviceModal.registerSubmit' }));

    await waitFor(() =>
      expect(devicesAPI.add).toHaveBeenCalledWith(
        expect.objectContaining({ type_id: 'STREGA_VALVE' }),
      ),
    );
  });

  it('surfaces a bounded ChirpStack error inside the modal', async () => {
    renderModal();
    vi.mocked(devicesAPI.add).mockRejectedValueOnce({
      response: { status: 503, data: { message: 'ChirpStack unreachable' } },
    });

    fireEvent.click(screen.getByRole('tab', { name: 'zoneDeviceModal.tabRegister' }));
    await waitFor(() =>
      expect(screen.getByRole('option', { name: 'Dragino LSN50' })).toBeInTheDocument(),
    );
    fireEvent.change(screen.getByLabelText('addModal.deviceName'), {
      target: { value: 'New tree' },
    });
    fireEvent.change(screen.getByLabelText('addModal.deveui'), {
      target: { value: 'BBBB000000000002' },
    });
    fireEvent.change(screen.getByLabelText('addModal.appkey'), {
      target: { value: 'AABBCCDDEEFF00112233445566778899' },
    });
    fireEvent.click(screen.getByRole('button', { name: 'zoneDeviceModal.registerSubmit' }));

    await screen.findByText('ChirpStack unreachable');
  });

  it('sends a trimmed device name from the zone modal', async () => {
    renderModal();
    fireEvent.click(screen.getByRole('tab', { name: 'zoneDeviceModal.tabRegister' }));
    await screen.findByLabelText('addModal.deviceName');

    fireEvent.change(screen.getByLabelText('addModal.deveui'), { target: { value: '70B3D5E75E004202' } });
    fireEvent.change(screen.getByLabelText('addModal.deviceName'), { target: { value: '  Row 4  ' } });
    fireEvent.click(screen.getByRole('button', { name: 'zoneDeviceModal.registerSubmit' }));

    await waitFor(() =>
      expect(devicesAPI.add).toHaveBeenCalledWith(expect.objectContaining({ name: 'Row 4' })));
  });

  it('removes pasted whitespace before validation and submits the selected type and zone', async () => {
    renderModal();
    fireEvent.click(screen.getByRole('tab', { name: 'zoneDeviceModal.tabRegister' }));
    await screen.findByLabelText('addModal.deviceName');

    const deveui = screen.getByLabelText('addModal.deveui') as HTMLInputElement;
    const appkey = screen.getByLabelText('addModal.appkey') as HTMLInputElement;

    fireEvent.change(screen.getByLabelText('addModal.deviceType'), { target: { value: 'STREGA_VALVE' } });
    fireEvent.change(screen.getByLabelText('addModal.deviceName'), { target: { value: 'North Valve' } });
    fireEvent.change(deveui, {
      target: { value: ` \t${Array(8).fill('00').join(' \t\n\u00a0 ')}\n ` },
    });
    fireEvent.change(appkey, {
      target: { value: ` \t${Array(16).fill('ab').join(' \t\n\u00a0 ')}\n ` },
    });

    expect(deveui).toHaveValue('0000000000000000');
    expect(appkey).toHaveValue('AB'.repeat(16));
    fireEvent.click(screen.getByRole('button', { name: 'zoneDeviceModal.registerSubmit' }));

    await waitFor(() => expect(devicesAPI.add).toHaveBeenCalledWith({
      deveui: '0000000000000000',
      name: 'North Valve',
      type_id: 'STREGA_VALVE',
      appkey: 'AB'.repeat(16),
      zone_id: 7,
    }));
  });

  it('keeps malformed or overlong normalized credentials visible and rejects them', async () => {
    renderModal();
    fireEvent.click(screen.getByRole('tab', { name: 'zoneDeviceModal.tabRegister' }));
    await screen.findByLabelText('addModal.deviceName');

    const deveui = screen.getByLabelText('addModal.deveui');
    const appkey = screen.getByLabelText('addModal.appkey');
    fireEvent.change(screen.getByLabelText('addModal.deviceName'), { target: { value: 'North Valve' } });

    for (const value of ['0'.repeat(17), '000000000000000G']) {
      fireEvent.change(deveui, { target: { value } });
      expect(deveui).toHaveValue(value);
      fireEvent.click(screen.getByRole('button', { name: 'zoneDeviceModal.registerSubmit' }));
      expect(devicesAPI.add).not.toHaveBeenCalled();
    }

    fireEvent.change(deveui, { target: { value: '0000000000000000' } });
    for (const value of ['A'.repeat(33), `${'A'.repeat(31)}G`]) {
      fireEvent.change(appkey, { target: { value } });
      expect(appkey).toHaveValue(value);
      fireEvent.click(screen.getByRole('button', { name: 'zoneDeviceModal.registerSubmit' }));
      expect(devicesAPI.add).not.toHaveBeenCalled();
    }
  });

  it('keeps a blank AppKey optional for the selected device type and zone', async () => {
    renderModal();
    fireEvent.click(screen.getByRole('tab', { name: 'zoneDeviceModal.tabRegister' }));
    await screen.findByLabelText('addModal.deviceName');
    fireEvent.change(screen.getByLabelText('addModal.deviceType'), { target: { value: 'STREGA_VALVE' } });
    fireEvent.change(screen.getByLabelText('addModal.deviceName'), { target: { value: 'North Valve' } });
    fireEvent.change(screen.getByLabelText('addModal.deveui'), { target: { value: '0011223344556677' } });

    fireEvent.click(screen.getByRole('button', { name: 'zoneDeviceModal.registerSubmit' }));

    await waitFor(() => expect(devicesAPI.add).toHaveBeenCalledWith({
      deveui: '0011223344556677',
      name: 'North Valve',
      type_id: 'STREGA_VALVE',
      appkey: undefined,
      zone_id: 7,
    }));
  });

  it('does not cap credential fields with native maxLength', async () => {
    renderModal();
    fireEvent.click(screen.getByRole('tab', { name: 'zoneDeviceModal.tabRegister' }));
    await screen.findByLabelText('addModal.deviceName');

    expect(screen.getByLabelText('addModal.deveui')).not.toHaveAttribute('maxLength');
    expect(screen.getByLabelText('addModal.appkey')).not.toHaveAttribute('maxLength');
  });

  const registeredResponse = (irrigationZoneId: number | null, deveui = NEW_EUI) =>
    ({ deveui, irrigation_zone_id: irrigationZoneId }) as never;

  const submitRegistration = async (option = 'Dragino LSN50') => {
    fireEvent.click(screen.getByRole('tab', { name: 'zoneDeviceModal.tabRegister' }));
    await screen.findByRole('option', { name: option });
    fireEvent.change(screen.getByLabelText('addModal.deviceName'), { target: { value: 'New tree' } });
    fireEvent.change(screen.getByLabelText('addModal.deveui'), { target: { value: NEW_EUI } });
    fireEvent.change(screen.getByLabelText('addModal.appkey'), { target: { value: NEW_APPKEY } });
    fireEvent.click(screen.getByRole('button', { name: 'zoneDeviceModal.registerSubmit' }));
  };

  const expectRegistrationFormCleared = () => {
    fireEvent.click(screen.getByRole('tab', { name: 'zoneDeviceModal.tabRegister' }));
    expect(screen.getByLabelText('addModal.deviceName')).toHaveValue('');
    expect(screen.getByLabelText('addModal.deveui')).toHaveValue('');
    expect(screen.getByLabelText('addModal.appkey')).toHaveValue('');
  };

  it('assigns the zone with a second call when the gateway registers the device unassigned', async () => {
    let finishAssignment = () => {};
    vi.mocked(irrigationZonesAPI.assignDevice).mockReturnValueOnce(
      new Promise<void>((resolve) => { finishAssignment = resolve; }),
    );
    vi.mocked(devicesAPI.add).mockResolvedValueOnce(registeredResponse(null));
    const { onChanged, onClose } = renderModal();

    await submitRegistration();

    await waitFor(() => expect(irrigationZonesAPI.assignDevice).toHaveBeenCalledWith(7, NEW_EUI));
    // Not successful until the assignment answers.
    expect(onClose).not.toHaveBeenCalled();
    finishAssignment();
    await waitFor(() => expect(onClose).toHaveBeenCalledTimes(1));
    expect(onChanged).toHaveBeenCalledTimes(1);
    expect(irrigationZonesAPI.assignDevice).toHaveBeenCalledTimes(1);
    expect(devicesAPI.add).toHaveBeenCalledTimes(1);
  });

  it('does not assign again when the gateway already assigned the zone', async () => {
    const { onClose } = renderModal();

    await submitRegistration();

    await waitFor(() => expect(onClose).toHaveBeenCalledTimes(1));
    expect(irrigationZonesAPI.assignDevice).not.toHaveBeenCalled();
  });

  it.each([
    ['is stored in a different zone', registeredResponse(3)],
    ['answers for a different device', registeredResponse(null, 'CCCC000000000009')],
  ])('neither moves the device nor claims success when the gateway %s', async (_case, registered) => {
    vi.mocked(devicesAPI.add).mockResolvedValueOnce(registered);
    const { onChanged, onClose } = renderModal();

    await submitRegistration();

    await screen.findByText('zoneDeviceModal.registerUnconfirmed:North Block');
    expect(irrigationZonesAPI.assignDevice).not.toHaveBeenCalled();
    expect(onClose).not.toHaveBeenCalled();
    expect(onChanged).toHaveBeenCalled();
    expectRegistrationFormCleared();
  });

  it('keeps a failed assignment visible and retries it from Assign existing without registering again', async () => {
    vi.mocked(devicesAPI.add).mockResolvedValueOnce(registeredResponse(null));
    vi.mocked(irrigationZonesAPI.assignDevice).mockRejectedValueOnce({
      response: { status: 503, data: { message: 'conditional lifecycle service unavailable' } },
    });
    const onClose = vi.fn();
    const onChanged = vi.fn();
    const props = { isOpen: true, onClose, onChanged, zoneId: 7, zoneName: 'North Block' };
    const { rerender } = render(<ZoneDeviceModal {...props} availableDevices={[]} />);

    await submitRegistration();

    await screen.findByText('zoneDeviceModal.registeredNotAssigned:North Block');
    expect(onClose).not.toHaveBeenCalled();
    expect(onChanged).toHaveBeenCalledTimes(1);
    expect(screen.getByRole('tab', { name: 'zoneDeviceModal.tabAssign' })).toHaveAttribute('aria-selected', 'true');

    // The caller's refresh now lists the registered, unassigned device.
    rerender(
      <ZoneDeviceModal
        {...props}
        availableDevices={[...devices, { deveui: NEW_EUI, name: 'New tree', type_id: 'DRAGINO_LSN50' } as never]}
      />,
    );
    expect(screen.getByLabelText('assignModal.selectDevice')).toHaveValue(NEW_EUI);
    fireEvent.click(screen.getByRole('button', { name: 'assignModal.submit' }));

    await waitFor(() => expect(onClose).toHaveBeenCalledTimes(1));
    expect(irrigationZonesAPI.assignDevice).toHaveBeenLastCalledWith(7, NEW_EUI);
    expect(irrigationZonesAPI.assignDevice).toHaveBeenCalledTimes(2);
    expect(devicesAPI.add).toHaveBeenCalledTimes(1);
    expectRegistrationFormCleared();
  });

  it('does not send field testers to a retry picker that excludes them', async () => {
    vi.mocked(devicesAPI.getCatalog).mockResolvedValueOnce([
      { id: 'RAK10701_FIELD_TESTER', name: 'Field tester' },
    ]);
    vi.mocked(devicesAPI.add).mockResolvedValueOnce(registeredResponse(null));
    vi.mocked(irrigationZonesAPI.assignDevice).mockRejectedValueOnce(new Error('offline'));
    const { onChanged, onClose } = renderModal();

    await submitRegistration('Field tester');

    await screen.findByText('zoneDeviceModal.registerUnconfirmed:North Block');
    expect(onChanged).toHaveBeenCalledOnce();
    expect(onClose).not.toHaveBeenCalled();
    expect(devicesAPI.add).toHaveBeenCalledOnce();
  });

  it('names the other zone when the follow-up assignment conflicts', async () => {
    vi.mocked(devicesAPI.add).mockResolvedValueOnce(registeredResponse(null));
    vi.mocked(irrigationZonesAPI.assignDevice).mockRejectedValueOnce({
      response: { status: 409, data: { current_zone_id: 3, current_zone_name: 'South Block' } },
    });
    const { onChanged, onClose } = renderModal();

    await submitRegistration();

    await screen.findByText('zoneDeviceModal.assignConflict:South Block');
    expect(onClose).not.toHaveBeenCalled();
    expect(onChanged).toHaveBeenCalled();
    expectRegistrationFormCleared();
  });
});
