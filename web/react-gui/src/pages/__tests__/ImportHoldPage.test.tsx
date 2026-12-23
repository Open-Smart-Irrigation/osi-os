// @vitest-environment jsdom
import '@testing-library/jest-dom/vitest';
import { act, cleanup, fireEvent, render, screen, within } from '@testing-library/react';
import { AxiosError } from 'axios';
import { createInstance } from 'i18next';
import { I18nextProvider, initReactI18next } from 'react-i18next';
import { MemoryRouter } from 'react-router-dom';
import { SWRConfig } from 'swr';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import accountLink from '../../../public/locales/en/accountLink.json';
import settings from '../../../public/locales/en/settings.json';
import valves from '../../../public/locales/en/valves.json';
import { api } from '../../services/api';

const scope = vi.hoisted(() => ({ isAdmin: true, resolved: true }));
vi.mock('../../contexts/ScopeContext', () => ({ useScope: () => scope }));
vi.mock('../../contexts/AuthContext', () => ({ useAuth: () => ({ username: 'admin', logout: vi.fn() }) }));
vi.mock('../../components/AppHeader', () => ({ AppHeader: () => null }));

import { ImportHoldPage } from '../ImportHoldPage';

const text = settings.importHold;
// The quoted labels are what the OSI Server page shows when nothing is left to fetch.
const BEFORE_SCHEDULES = 'Before you turn a schedule on, wait until the gateway has fetched its waiting changes from the cloud. After the restart, open OSI Server in the menu and press “Force sync now”. The fetch is done when it shows “Manual sync completed” and “Pending commands fetched: 0, queued for local apply: 0” twice, ten minutes apart. A change that is still being applied is not counted, so one check is not enough. With any other result, wait a few minutes and try again. Then check the valve, the sensors and the settings of each zone.';
const EUI = 'A840410000000001';
const EMPTY = {
  held: true, digest: 'digest-1', schedules: [], pendingOpenings: [], queuedDownlinks: [],
  queuedSchedulePushes: [], valveExceptions: [], unsafeReasons: [], neverLinked: false,
};
const FULL = {
  ...EMPTY,
  schedules: [
    { kind: 'weekly', label: 'Morning', deviceEui: EUI, enabled: false, weekdaysMask: 2, startTime: '06:00', durationMinutes: 15 },
    { kind: 'once', label: 'Extra', deviceEui: EUI, enabled: true, fireAt: '2026-12-24T05:00:00Z', durationMinutes: 5 },
    { kind: 'trigger', zoneName: 'North field', enabled: false },
    { kind: 'conditional', zoneName: 'South field' },
  ],
  pendingOpenings: [{ state: 'ATTEMPTED', conditional: true, deviceEui: EUI, at: '2026-12-23T05:00:00Z' }],
  queuedDownlinks: [{ deviceEui: EUI, fPort: 10 }],
  queuedSchedulePushes: [{ deviceEui: EUI, purpose: 'WEEKDAY_PLAN' }],
  valveExceptions: [{ kind: 'water_shut', deviceEui: EUI, recordedBy: 'Person A', approvedBy: 'Person B', recordedAt: '2026-12-22T10:00:00Z' }],
};

type Answer = { status: number; data: unknown };
let current: Answer;
let confirmAnswers: Array<Answer | 'timeout'>;
let gets: number;
let posts: unknown[];
const originalAdapter = api.defaults.adapter;

async function flush() {
  await act(async () => { for (let i = 0; i < 20; i += 1) await Promise.resolve(); });
}

async function renderPage() {
  const i18n = createInstance();
  await i18n.use(initReactI18next).init({
    lng: 'en', fallbackLng: 'en', resources: { en: { settings, valves, accountLink } }, interpolation: { escapeValue: false },
  });
  render(
    <I18nextProvider i18n={i18n}>
      <SWRConfig value={{ provider: () => new Map() }}>
        <MemoryRouter><ImportHoldPage /></MemoryRouter>
      </SWRConfig>
    </I18nextProvider>,
  );
  await flush();
}

const checkbox = () => screen.getByRole('checkbox', { name: text.oldCardRetired });
const button = () => screen.getByRole('button', { name: text.confirmButton });
async function tickAndConfirm() {
  fireEvent.click(checkbox());
  fireEvent.click(button());
  await flush();
}

beforeEach(() => {
  scope.isAdmin = true;
  scope.resolved = true;
  current = { status: 200, data: EMPTY };
  confirmAnswers = [];
  gets = 0;
  posts = [];
  api.defaults.adapter = async (config) => {
    let answer: Answer | 'timeout';
    if (config.method === 'post') {
      posts.push(JSON.parse(config.data));
      answer = confirmAnswers.shift() ?? { status: 500, data: {} };
    } else {
      gets += 1;
      answer = current;
    }
    if (answer === 'timeout') throw new AxiosError('timeout', 'ECONNABORTED', config);
    const response = { ...answer, statusText: '', headers: {}, config };
    if (answer.status >= 400) throw new AxiosError('refused', 'ERR_BAD_REQUEST', config, undefined, response);
    return response;
  };
});

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.restoreAllMocks();
  api.defaults.adapter = originalAdapter;
});

describe('ImportHoldPage lists', () => {
  it('shows the exact required text and an explicit empty state for every list', async () => {
    await renderPage();
    // DESIGN.md §6.3 with ERRATA.md item 7, word for word.
    expect(screen.getByText('This list shows what is stored on this card. It does not show work that is still waiting on the cloud. Watering commands and schedule changes made on the cloud before you confirm will be refused. Make them again afterwards if you still want them. Other waiting changes are applied after you confirm. These include names, calibration, device removals and a waiting reboot. They can also change zone settings and which valve and sensors belong to a zone, and so when and how long a trigger waters.')).toBeInTheDocument();
    expect(screen.getByText('After you confirm, the gateway restarts. Wait until it is back before you change anything on the cloud.')).toBeInTheDocument();
    expect(screen.getByText(BEFORE_SCHEDULES)).toBeInTheDocument();
    expect(screen.getByText('No sensor data is received while this gateway waits for your confirmation.')).toBeInTheDocument();
    for (const empty of [text.schedulesEmpty, text.openingsEmpty, text.downlinksEmpty, text.pushesEmpty, text.exceptionsEmpty]) {
      expect(screen.getByText(empty)).toBeInTheDocument();
    }
  });

  it('asks for no cloud fetch on a gateway that was never linked', async () => {
    current = { status: 200, data: { ...EMPTY, neverLinked: true } };
    await renderPage();
    expect(screen.getByText(text.neverLinked)).toBeInTheDocument();
    expect(screen.queryByText(BEFORE_SCHEDULES)).not.toBeInTheDocument();
  });

  it('shows schedules with their state, openings, queued work and exceptions', async () => {
    current = { status: 200, data: FULL };
    await renderPage();
    const section = (name: string) => within(screen.getByRole('region', { name }));
    const [weekly, once, trigger, conditional] = section(text.schedulesTitle).getAllByRole('listitem');
    expect(weekly).toHaveTextContent(/Morning.*Weekly.*Disabled.*Mon · 06:00 · 15 min/);
    expect(once).toHaveTextContent(/Extra.*One-time.*Enabled/);
    expect(trigger).toHaveTextContent(/North field.*Trigger-based.*Disabled/);
    // An entry without a state is not shown as disabled.
    expect(conditional).toHaveTextContent(/South field.*Conditional.*Not known if enabled/);
    expect(section(text.openingsTitle).getByRole('listitem')).toHaveTextContent(/A840410000000001.*Uncertain.*Conditional/);
    expect(section(text.downlinksTitle).getByRole('listitem')).toHaveTextContent(/A840410000000001.*FPort 10/);
    expect(section(text.pushesTitle).getByRole('listitem')).toHaveTextContent('WEEKDAY_PLAN');
    expect(section(text.exceptionsTitle).getByRole('listitem'))
      .toHaveTextContent(/A840410000000001.*Water supply shut off by hand.*recorded by Person A.*approved by Person B.*recorded .*2026/);
  });

  it('leads a trigger entry with its zone, marks a finished one-time opening and rounds minutes', async () => {
    current = { status: 200, data: {
      ...EMPTY,
      schedules: [
        { kind: 'trigger', label: 'SWT_AVG', zoneName: 'North field', enabled: true },
        { kind: 'once', label: 'Extra', deviceEui: EUI, enabled: true, onceState: 'FIRED', fireAt: '2026-12-20T05:00:00.000Z' },
      ],
      pendingOpenings: [{ source: 'expectation', state: 'OBSERVED_RUNNING', conditional: false, deviceEui: EUI, durationMinutes: 100 / 60 }],
    } };
    await renderPage();
    const [trigger, once, opening] = screen.getAllByRole('listitem');
    expect(trigger).toHaveTextContent(/^North field.*Trigger-based.*SWT_AVG/);
    expect(once).toHaveTextContent('FIRED');
    expect(opening).toHaveTextContent('1.7 min');
  });

  it('does not show a list the gateway left out as empty', async () => {
    const { pendingOpenings: _left, ...rest } = EMPTY;
    // The gateway sends null when it cannot read the ChirpStack queue.
    current = { status: 200, data: { ...rest, queuedDownlinks: null } };
    await renderPage();
    expect(screen.getAllByText(text.listUnavailable)).toHaveLength(2);
    expect(screen.queryByText(text.downlinksEmpty)).not.toBeInTheDocument();
    expect(screen.queryByText(text.openingsEmpty)).not.toBeInTheDocument();
  });

  it('registers no interval and asks nothing again during 24 hours', async () => {
    vi.useFakeTimers();
    const setIntervalSpy = vi.spyOn(window, 'setInterval');
    await renderPage();
    await act(async () => { await vi.advanceTimersByTimeAsync(24 * 60 * 60 * 1000); });
    expect(setIntervalSpy).not.toHaveBeenCalled();
    expect(gets).toBe(1);
    expect(screen.queryByRole('timer')).not.toBeInTheDocument();
    expect(screen.queryByRole('alert')).not.toBeInTheDocument();
  });

  it('says when nothing is held, also on a gateway without the route', async () => {
    current = { status: 404, data: 'Cannot GET' };
    await renderPage();
    expect(screen.getByText(new RegExp(text.notHeld))).toBeInTheDocument();
    expect(screen.queryByRole('checkbox')).not.toBeInTheDocument();
  });

  it('reports a failed request and loads the list on demand', async () => {
    current = { status: 500, data: {} };
    await renderPage();
    expect(screen.getByRole('alert')).toHaveTextContent(text.loadError);
    current = { status: 200, data: EMPTY };
    fireEvent.click(screen.getByRole('button', { name: text.reload }));
    await flush();
    expect(checkbox()).toBeInTheDocument();
  });
});

describe('ImportHoldPage confirmation', () => {
  it('needs the old-card tick, sends the digest and shows the restart notice', async () => {
    confirmAnswers = [{ status: 200, data: { confirmedAt: '2026-12-23T11:00:00.000Z', clock: 'trusted' } }];
    await renderPage();
    expect(button()).toBeDisabled();
    fireEvent.click(button());
    expect(posts).toEqual([]);
    await tickAndConfirm();
    expect(posts).toEqual([{ old_card_retired: true, digest: 'digest-1' }]);
    expect(screen.getByRole('status')).toHaveTextContent('Confirmed — gateway is restarting. Wait until it is back before making changes on the cloud.');
    // Its steps come after the restart, so they stay readable.
    expect(screen.getByText(BEFORE_SCHEDULES)).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: text.confirmButton })).not.toBeInTheDocument();
  });

  it('replaces the list and digest after list_changed and needs a new review', async () => {
    confirmAnswers = [
      { status: 409, data: { ...FULL, error: 'list_changed', digest: 'digest-2' } },
      { status: 200, data: { confirmedAt: '2026-12-23T11:00:00.000Z', clock: 'trusted' } },
    ];
    await renderPage();
    await tickAndConfirm();
    expect(screen.getByRole('alert')).toHaveTextContent(text.refusal.list_changed);
    expect(screen.getByText('Morning')).toBeInTheDocument();
    expect(checkbox()).not.toBeChecked();
    expect(button()).toBeDisabled();
    await tickAndConfirm();
    expect(posts).toEqual([
      { old_card_retired: true, digest: 'digest-1' },
      { old_card_retired: true, digest: 'digest-2' },
    ]);
    expect(gets).toBe(1);
  });

  it('clears the tick when a manual reload brings another list, and keeps it for the same one', async () => {
    await renderPage();
    fireEvent.click(checkbox());
    fireEvent.click(screen.getByRole('button', { name: text.reload }));
    await flush();
    expect(gets).toBe(2);
    expect(checkbox()).toBeChecked();
    current = { status: 200, data: { ...FULL, digest: 'digest-2' } };
    fireEvent.click(screen.getByRole('button', { name: text.reload }));
    await flush();
    expect(gets).toBe(3);
    expect(checkbox()).not.toBeChecked();
    expect(button()).toBeDisabled();
  });

  it('asks for the list again when list_changed carries none', async () => {
    confirmAnswers = [{ status: 409, data: { error: 'list_changed' } }];
    await renderPage();
    current = { status: 200, data: { ...FULL, digest: 'digest-3' } };
    await tickAndConfirm();
    expect(gets).toBe(2);
    expect(screen.getByText('Morning')).toBeInTheDocument();
  });

  it.each([
    'old_card_not_retired', 'water_pending', 'valve_uncertain', 'exception_unapproved',
    'clock_untrusted', 'import_held', 'not_held', 'internal_error',
  ] as const)('explains the refusal %s and keeps the page', async (code) => {
    confirmAnswers = [{ status: 409, data: { error: code } }];
    await renderPage();
    await tickAndConfirm();
    expect(screen.getByRole('alert')).toHaveTextContent(text.refusal[code]);
    expect(button()).toBeInTheDocument();
  });

  it('has a different message for every refusal and names the clock recovery', () => {
    const messages = Object.values(text.refusal);
    expect(new Set(messages).size).toBe(messages.length);
    expect(text.refusal.clock_untrusted).toMatch(/NTP.*restart the gateway.*on hold.*confirm again/s);
  });

  it('shows an unknown refusal with its code', async () => {
    confirmAnswers = [{ status: 409, data: { error: 'new_reason' } }];
    await renderPage();
    await tickAndConfirm();
    expect(screen.getByRole('alert')).toHaveTextContent('new_reason');
  });

  it('does not call a lost answer a refusal', async () => {
    confirmAnswers = ['timeout'];
    await renderPage();
    await tickAndConfirm();
    expect(screen.getByRole('status')).toHaveTextContent(text.noAnswer);
    expect(screen.queryByRole('alert')).not.toBeInTheDocument();
  });

  it('lists the reasons the gateway already reports, before any attempt', async () => {
    current = { status: 200, data: { ...EMPTY, unsafeReasons: ['water_pending'] } };
    await renderPage();
    expect(screen.getByText(text.unsafeTitle)).toBeInTheDocument();
    expect(screen.getByText(text.refusal.water_pending)).toBeInTheDocument();
  });

  it('cannot confirm without a digest', async () => {
    const { digest: _left, ...rest } = EMPTY;
    current = { status: 200, data: rest };
    await renderPage();
    expect(checkbox()).toBeDisabled();
    expect(button()).toBeDisabled();
    expect(screen.getByRole('alert')).toHaveTextContent(text.digestMissing);
  });

  it('gives a non-admin the list and a read-only note, without any control', async () => {
    scope.isAdmin = false;
    current = { status: 200, data: FULL };
    await renderPage();
    expect(screen.getByText('Morning')).toBeInTheDocument();
    expect(screen.getByRole('note')).toHaveTextContent(text.adminOnly);
    expect(screen.queryByRole('checkbox')).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: text.confirmButton })).not.toBeInTheDocument();
    expect(posts).toEqual([]);
  });

  it('offers no confirmation while the role is unknown', async () => {
    scope.isAdmin = false;
    scope.resolved = false;
    await renderPage();
    expect(screen.queryByRole('checkbox')).not.toBeInTheDocument();
    expect(screen.queryByRole('note')).not.toBeInTheDocument();
  });
});
