// @vitest-environment jsdom
import '@testing-library/jest-dom/vitest';
import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { lsn50API } from '../../../services/api';
import type { Device } from '../../../types/farming';
import { DraginoChameleonSwtSection } from '../DraginoChameleonSwtSection';

vi.mock('../../../services/api', () => ({
  lsn50API: { setChameleonDepth: vi.fn(), refreshChameleonCalibration: vi.fn() },
}));

const device = (latest: Device['latest_data']): Device => ({
  deveui: 'A840410000000102',
  name: 'Chameleon',
  type_id: 'DRAGINO_LSN50',
  chameleon_enabled: 1,
  latest_data: latest,
});

beforeEach(() => window.localStorage.clear());
afterEach(cleanup);

describe('DraginoChameleonSwtSection measured zero tension', () => {
  it('keeps a measured 0 kPa live item in pF mode as 0.0 kPa', () => {
    window.localStorage.setItem('osi.display.swtUnit', 'pF');
    render(<DraginoChameleonSwtSection device={device({ swt_1: 0, swt_2: 30, swt_3: null })} onUpdate={vi.fn()} />);
    expect(screen.getByText('0.0 kPa')).toBeInTheDocument();
    expect(screen.getByText('2.48 pF')).toBeInTheDocument();
    expect(screen.getAllByText('SWT')).toHaveLength(2);
  });
});

describe('DraginoChameleonSwtSection default calibration', () => {
  const estimated = { ...device({ swt_1: 40, chameleon_array_id: 'AABBCCDDEEFF0011' }), calibration_status: 'default' as const };
  const refresh = async (status: 'calibrated' | 'unknown', info: string) => {
    vi.mocked(lsn50API.refreshChameleonCalibration).mockResolvedValue({ status });
    const onUpdate = vi.fn();
    render(<DraginoChameleonSwtSection device={estimated} onUpdate={onUpdate} />);
    expect(screen.getByText('Estimated (default calibration)')).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Refresh calibration' }));
    expect(await screen.findByText(info)).toBeInTheDocument();
    // The stored values are new only after a calibration was found.
    expect(onUpdate).toHaveBeenCalledTimes(status === 'calibrated' ? 1 : 0);
  };

  it('keeps the estimate when the server has no calibration', async () => {
    await refresh('unknown', 'Calibration not found.');
    expect(screen.getByText('Estimated (default calibration)')).toBeInTheDocument();
  });

  it('shows the calibration once the server has it', async () => {
    await refresh('calibrated', 'Calibration refreshed.');
    expect(screen.getByText('Calibrated')).toBeInTheDocument();
    expect(screen.queryByText('Estimated (default calibration)')).not.toBeInTheDocument();
  });
});
