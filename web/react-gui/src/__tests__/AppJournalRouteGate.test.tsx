// @vitest-environment jsdom
import '@testing-library/jest-dom/vitest';
import { cleanup, render, screen } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { ReactNode } from 'react';
import { HashRouter } from 'react-router-dom';

// EB17: the /journal route mounts the page only when the gateway reports its release gate open.
// What the hook reports: null while the settings request is unanswered, otherwise the module flags.
const gateway = vi.hoisted(() => ({
  flags: null as null | { data: boolean; network: boolean; gatewayHub: boolean; journal: boolean },
  journalMounts: 0,
}));

vi.mock('../hooks/useGatewayModules', () => ({ useGatewayModules: () => gateway.flags }));

vi.mock('../AppProviders', () => ({
  AppProviders: ({ children }: { children: ReactNode }) => <HashRouter>{children}</HashRouter>,
}));
vi.mock('../components/PrivateRoute', () => ({ PrivateRoute: ({ children }: { children: ReactNode }) => <>{children}</> }));
vi.mock('../components/ScopeStatusBanner', () => ({ ScopeStatusBanner: () => null }));
vi.mock('../components/GatewayRestartBanner', () => ({ GatewayRestartBanner: () => null }));
vi.mock('../components/AdminOnly', () => ({ AdminOnly: ({ children }: { children: ReactNode }) => <>{children}</> }));
vi.mock('../pages/Login', () => ({ Login: () => <div>LOGIN</div> }));
vi.mock('../pages/Register', () => ({ Register: () => <div>REGISTER</div> }));
vi.mock('../pages/FarmingDashboard', () => ({ FarmingDashboard: () => <div>DASHBOARD_PAGE</div> }));
vi.mock('../pages/JournalPage', () => ({
  JournalPage: () => {
    gateway.journalMounts += 1;
    return <div>JOURNAL_PAGE</div>;
  },
}));
vi.mock('../pages/HistoryDashboard', () => ({ HistoryDashboard: () => <div>HISTORY_PAGE</div> }));
vi.mock('../pages/HistoryCardDetailPage', () => ({ HistoryCardDetailPage: () => <div>DETAIL_PAGE</div> }));
vi.mock('../pages/AccountLink', () => ({ AccountLink: () => <div>ACCOUNT_LINK</div> }));
vi.mock('../pages/SettingsPage', () => ({ SettingsPage: () => <div>SETTINGS_PAGE</div> }));
vi.mock('../pages/admin/UsersPage', () => ({ UsersPage: () => <div>USERS</div> }));
vi.mock('../pages/admin/GrantsPage', () => ({ GrantsPage: () => <div>GRANTS</div> }));
vi.mock('../pages/NetworkPage', () => ({ NetworkPage: () => <div>NETWORK</div> }));
vi.mock('../pages/AnalysisRoute', () => ({ AnalysisRoute: () => <div>ANALYSIS</div> }));

import App from '../App';

const CLOSED = { data: true, network: true, gatewayHub: true, journal: false };
const OPEN = { ...CLOSED, journal: true };

beforeEach(() => {
  gateway.flags = null;
  gateway.journalMounts = 0;
});

afterEach(() => {
  cleanup();
  window.location.hash = '';
});

describe('Journal route release gate', () => {
  it.each([
    ['the plain route', '#/journal'],
    ['the capture deep link', '#/journal?capture=1'],
    ['the zone capture deep link', '#/journal?capture=1&zone_uuid=44444444-4444-4444-8444-444444444444'],
  ])('sends %s to the dashboard and never mounts the journal page while the gate is closed', async (_label, hash) => {
    gateway.flags = CLOSED;
    window.location.hash = hash;
    render(<App />);

    expect(await screen.findByText('DASHBOARD_PAGE')).toBeInTheDocument();
    expect(screen.queryByText('JOURNAL_PAGE')).not.toBeInTheDocument();
    expect(gateway.journalMounts).toBe(0);
    expect(window.location.hash).toBe('#/dashboard');
  });

  it('mounts nothing, and does not redirect, while the gateway has not answered', async () => {
    gateway.flags = null;
    window.location.hash = '#/journal?capture=1';
    render(<App />);
    await new Promise((resolve) => setTimeout(resolve, 0));

    expect(screen.queryByText('JOURNAL_PAGE')).not.toBeInTheDocument();
    expect(screen.queryByText('DASHBOARD_PAGE')).not.toBeInTheDocument();
    expect(gateway.journalMounts).toBe(0);
    expect(window.location.hash).toBe('#/journal?capture=1');
  });

  it('mounts the journal page when the gateway reports the gate open (a branch that ships it)', async () => {
    gateway.flags = OPEN;
    window.location.hash = '#/journal';
    render(<App />);

    expect(await screen.findByText('JOURNAL_PAGE')).toBeInTheDocument();
    expect(gateway.journalMounts).toBeGreaterThan(0);
  });
});
