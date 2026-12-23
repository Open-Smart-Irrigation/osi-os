// @vitest-environment jsdom
import '@testing-library/jest-dom/vitest';
import { act, cleanup, fireEvent, render, screen } from '@testing-library/react';
import type { ReactNode } from 'react';
import { HashRouter } from 'react-router-dom';
import { SWRConfig } from 'swr';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { beginAuthSession, endAuthSession } from '../../services/authSession';
import { importHoldAPI, type ImportHoldStatus } from '../../services/importHoldService';

vi.mock('react-i18next', async (importOriginal) => ({
  ...await importOriginal<typeof import('react-i18next')>(),
  useTranslation: () => ({ t: (key: string) => key }),
}));
vi.mock('../../AppProviders', () => ({
  AppProviders: ({ children }: { children: ReactNode }) => (
    <HashRouter><SWRConfig value={{ provider: () => new Map() }}>{children}</SWRConfig></HashRouter>
  ),
}));
vi.mock('../PrivateRoute', () => ({ PrivateRoute: ({ children }: { children: ReactNode }) => <>{children}</> }));
vi.mock('../GatewayRestartBanner', () => ({ GatewayRestartBanner: () => null }));
vi.mock('../../pages/Login', () => ({ Login: () => <div>LOGIN</div> }));
vi.mock('../../pages/FarmingDashboard', () => ({ FarmingDashboard: () => <div>DASHBOARD_PAGE</div> }));
vi.mock('../../pages/ImportHoldPage', () => ({ ImportHoldPage: () => <div>IMPORT_HOLD_PAGE</div> }));

import App from '../../App';

const HELD: ImportHoldStatus = {
  held: true, neverLinked: false, digest: 'd1', schedules: [], pendingOpenings: [], queuedDownlinks: [],
  queuedSchedulePushes: [], valveExceptions: [], unsafeReasons: [],
};
const get = vi.spyOn(importHoldAPI, 'get');

async function open(hash: string) {
  window.location.hash = hash;
  render(<App />);
  await act(async () => { for (let i = 0; i < 10; i += 1) await Promise.resolve(); });
}

beforeEach(() => {
  get.mockReset();
  get.mockResolvedValue(HELD);
  beginAuthSession('token', 'admin');
});
afterEach(() => {
  cleanup();
  endAuthSession();
  window.location.hash = '';
});

describe('import hold in the app shell', () => {
  it('shows the notice above the readable dashboard and links to the confirmation page', async () => {
    await open('#/dashboard');
    expect(screen.getByText('DASHBOARD_PAGE')).toBeInTheDocument();
    expect(screen.getByRole('alert')).toHaveTextContent('importHold.banner');
    fireEvent.click(screen.getByRole('link', { name: 'importHold.bannerLink' }));
    expect(await screen.findByText('IMPORT_HOLD_PAGE')).toBeInTheDocument();
    expect(window.location.hash).toBe('#/import-hold');
    expect(screen.queryByText('importHold.banner')).not.toBeInTheDocument();
  });

  it('shows nothing when the gateway is not held or the request failed', async () => {
    get.mockResolvedValue({ held: false });
    await open('#/dashboard');
    expect(screen.queryByRole('alert')).not.toBeInTheDocument();
    cleanup();
    get.mockRejectedValue(new Error('offline'));
    await open('#/dashboard');
    expect(get).toHaveBeenCalledTimes(2);
    expect(screen.queryByRole('alert')).not.toBeInTheDocument();
    expect(screen.getByText('DASHBOARD_PAGE')).toBeInTheDocument();
  });

  it('asks nothing from the sign-in page', async () => {
    endAuthSession();
    await open('#/login');
    expect(screen.getByText('LOGIN')).toBeInTheDocument();
    expect(get).not.toHaveBeenCalled();
  });
});
