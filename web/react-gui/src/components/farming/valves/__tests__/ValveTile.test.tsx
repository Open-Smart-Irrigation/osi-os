import '@testing-library/jest-dom/vitest';
import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { describe, expect, it, vi } from 'vitest';
import type { ComponentProps, ReactNode } from 'react';

import { ValveTile } from '../ValveTile';
import type { IrrigationActuation } from '../../../../services/api';
import type { ValveSummary } from '../../../../types/farming';

const { translateForTest } = vi.hoisted(() => {
  const table: Record<string, string> = {
    open: 'Open',
    schedule: 'Schedule',
    cancel: 'Cancel',
    cancelQueuedOpen: 'Cancel queued open',
    cancelHelp: 'Cancel deletes the pending command. It does not close a valve that is already open.',
    cancelHelpLabel: 'About cancel',
    more: 'More',
    skipToday: 'Skip today',
    pauseSchedules: 'Pause schedules',
    resumeSchedules: 'Resume schedules',
    resendPlan: 'Resend plan',
    settings: 'Settings',
    service: 'Service',
    unassignedZone: 'Unassigned',
    noSchedule: 'No schedule',
    schedulerPaused: 'Schedules paused',
    skippedToday: 'Skipped today',
    'state.closed': 'Closed',
    'state.pending': 'Pending',
    'state.open': 'Open',
    'state.closing': 'Closing',
    'state.failed': 'Failed',
    planIncomplete: 'Not yet confirmed on the valve for {{count}} day(s) — resend the plan',
    planLost: 'Device may not hold this plan',
    schedulerStatusLost: 'Device may not hold the latest pause, skip or resume',
    enclosure: 'Valve enclosure',
    'format.temperature': '{{value}} °C',
    'format.humidity': '{{value}} % RH',
    pendingHint: "Waiting for the valve's next contact",
    closesAt: 'closes ≈ {{time}}',
    lastContact: 'Last contact {{when}} ago',
    neverSeen: 'Never seen',
    deleteMenuItem: 'Delete valve',
    deleteConfirmTitle: 'Delete this valve?',
    deleteConfirmBody: 'This removes it from the dashboard. Schedules are not sent again.',
    deleteConfirmButton: 'Yes, delete',
    battery: 'Battery: {{percent}} %',
    // Deliberately distinct from `neverSeen` above (the big state-label override) so a
    // test asserting on this top-right label can never accidentally match that one --
    // both really do render "Never seen" in production copy (see valveCardHelpers.ts's
    // own doc comment on the ported-from-cloud duplication), but the test fixture text
    // only needs to be unambiguous, not production-accurate.
    'lastSeen.never': 'Last seen: never',
    'lastSeen.justNow': 'Last seen: just now',
    'lastSeen.minutesAgo_one': 'Last seen: {{count}} minute ago',
    'lastSeen.minutesAgo_other': 'Last seen: {{count}} minutes ago',
    'lastSeen.hoursAgo_one': 'Last seen: {{count}} hour ago',
    'lastSeen.hoursAgo_other': 'Last seen: {{count}} hours ago',
    'lastSeen.daysAgo_one': 'Last seen: {{count}} day ago',
    'lastSeen.daysAgo_other': 'Last seen: {{count}} days ago',
  };
  return {
    translateForTest: (key: string, options?: Record<string, unknown>): string => {
      const template = table[key] ?? key;
      return template.replace(/\{\{(\w+)\}\}/g, (_match, name) => String(options?.[name] ?? ''));
    },
  };
});

vi.mock('react-i18next', () => ({
  useTranslation: () => ({ t: translateForTest, i18n: { language: 'en' } }),
}));

function makeValve(overrides: Partial<ValveSummary> = {}): ValveSummary {
  return {
    deviceEui: '0016C001F1000001',
    name: 'North Valve',
    zoneId: 1,
    zoneName: 'North Block',
    zoneUuid: 'uuid-1',
    timezone: 'Europe/Zurich',
    currentState: 'CLOSED',
    targetState: null,
    stregaGeneration: 'GEN1',
    flowRateLpm: null,
    flowRateSource: null,
    defaultOpenMinutes: null,
    schedulerStatus: 'ACTIVE',
    skipTodayDate: null,
    lastUplinkAt: null,
    activeActuation: null,
    recentStaleState: null,
    nextRun: null,
    scheduleCount: 0,
    pushState: { queued: 0, acked: 0, failed: 0, lastPlanQueuedAt: null, lastPlanAckedAt: null },
    lastClockSyncAckedAt: null,
    enclosureTemperatureC: null,
    enclosureHumidityPct: null,
    enclosureMeasuredAt: null,
    ...overrides,
  };
}

function renderTile(overrides: Partial<ValveSummary> = {}, callbackOverrides: Partial<ComponentProps<typeof ValveTile>> = {}, after?: ReactNode) {
  return render(
    <>
    <ValveTile
      valve={makeValve(overrides)}
      nowMs={Date.now()}
      onOpen={vi.fn()}
      onSchedule={vi.fn()}
      onCancel={vi.fn()}
      onSkipToday={vi.fn()}
      onPause={vi.fn()}
      onResume={vi.fn()}
      onResend={vi.fn()}
      onSettings={vi.fn()}
      onService={vi.fn()}
      onDelete={vi.fn()}
      canEdit
      onRename={vi.fn()}
      busy={false}
      {...callbackOverrides}
    />
    {after}
    </>
  );
}

function makeActionSpies() {
  return {
    onOpen: vi.fn(),
    onSchedule: vi.fn(),
    onCancel: vi.fn(),
    onSkipToday: vi.fn(),
    onPause: vi.fn(),
    onResume: vi.fn(),
    onResend: vi.fn(),
    onSettings: vi.fn(),
    onService: vi.fn(),
    onDelete: vi.fn(),
    onRename: vi.fn(),
  };
}

function expectNoValveActions(actions: ReturnType<typeof makeActionSpies>) {
  for (const callback of Object.values(actions)) {
    expect(callback).not.toHaveBeenCalled();
  }
}

describe('ValveTile touch targets', () => {
  it('gives the primary action (Open/Cancel) button a >=44px effective touch target', () => {
    renderTile();
    expect(screen.getByRole('button', { name: 'Open' })).toHaveClass('min-h-[44px]');
  });

  it('gives the Schedule button a >=44px effective touch target', () => {
    renderTile();
    expect(screen.getByRole('button', { name: 'Schedule' })).toHaveClass('min-h-[44px]');
  });

  it('gives the "more" menu button a >=44px square effective touch target', () => {
    renderTile();
    const moreButton = screen.getByRole('button', { name: 'More' });
    expect(moreButton).toHaveClass('min-h-[44px]');
    expect(moreButton).toHaveClass('min-w-[44px]');
  });

  it('gives every item in the overflow menu a >=44px effective touch target', () => {
    renderTile();
    fireEvent.click(screen.getByRole('button', { name: 'More' }));
    for (const item of screen.getAllByRole('menuitem')) {
      expect(item).toHaveClass('min-h-[44px]');
    }
  });
});

describe('ValveTile overflow menu pointer behavior (#162)', () => {
  it('closes the second More activation after pointerdown plus click without firing an action', () => {
    const actions = makeActionSpies();
    renderTile({}, actions);
    const trigger = screen.getByRole('button', { name: 'More' });

    fireEvent.pointerDown(trigger);
    fireEvent.click(trigger);
    expect(screen.getByRole('menu')).toBeInTheDocument();

    fireEvent.pointerDown(trigger);
    fireEvent.click(trigger);
    expect(screen.queryByRole('menu')).not.toBeInTheDocument();
    expectNoValveActions(actions);
  });
});

describe('ValveTile enclosure climate reading', () => {
  it('shows the enclosure reading when a Gen1 valve has reported one', () => {
    renderTile({ stregaGeneration: 'GEN1', enclosureTemperatureC: 21.5, enclosureHumidityPct: 48.2 });
    expect(screen.getByText(/21[.,]5/)).toBeInTheDocument();
    expect(screen.getByText(/48/)).toBeInTheDocument();
  });

  it('renders a measured zero rather than treating it as missing', () => {
    renderTile({ stregaGeneration: 'GEN1', enclosureTemperatureC: 0, enclosureHumidityPct: 0 });
    // The pair is prefixed with what it measures — the valve's own housing,
    // not the field — so the match is on the reading inside that line.
    expect(screen.getByText(/0 °C · 0 % RH/)).toBeInTheDocument();
  });

  it('shows nothing at all when a Gen1 valve has not reported a reading', () => {
    const { container } = renderTile({ stregaGeneration: 'GEN1', enclosureTemperatureC: null, enclosureHumidityPct: null });
    expect(container.textContent).not.toMatch(/°C|% RH/);
  });

  it('shows nothing at all for a Gen2 valve, even if a value somehow exists', () => {
    const { container } = renderTile({ stregaGeneration: 'GEN2', enclosureTemperatureC: 21.5, enclosureHumidityPct: 48 });
    expect(container.textContent).not.toMatch(/21\.5|48/);
  });

  it('keeps the pair unbreakable so humidity never orphans onto its own line', () => {
    renderTile({ stregaGeneration: 'GEN1', enclosureTemperatureC: 21.5, enclosureHumidityPct: 48 });
    const pair = screen.getByText(/21[.,]5 °C · 48 % RH/);
    expect(pair.className).toMatch(/whitespace-nowrap/);
    expect(pair.className).toMatch(/inline-block/);
  });
});

describe("ValveTile plan line", () => {
  it("shows no plan-delivery progress line while downlinks are still queued", () => {
    const { container } = renderTile({
      pushState: { queued: 3, acked: 4, failed: 0, lastPlanQueuedAt: null, lastPlanAckedAt: null },
    });
    expect(container.textContent).not.toMatch(/planDelivery|acknowledged/);
  });

  it("still surfaces the incomplete-plan line when some downlinks are also queued", () => {
    renderTile({
      pushState: { queued: 2, acked: 1, failed: 2, lastPlanQueuedAt: null, lastPlanAckedAt: null },
    });
    expect(screen.getByText("Not yet confirmed on the valve for 2 day(s) — resend the plan")).toBeInTheDocument();
  });

  it("surfaces the incomplete-plan line when nothing is queued", () => {
    renderTile({
      pushState: { queued: 0, acked: 1, failed: 1, lastPlanQueuedAt: null, lastPlanAckedAt: null },
    });
    expect(screen.getByText("Not yet confirmed on the valve for 1 day(s) — resend the plan")).toBeInTheDocument();
  });

  // CMD-04 PR0 (owner decision Q02 c): a plan the valve did not confirm within 24 h is LOST, not re-sent,
  // and the tile says so instead of the generic not-yet-confirmed line.
  it("says the device may not hold this plan when plan slots are LOST", () => {
    renderTile({
      pushState: { queued: 1, acked: 0, failed: 6, lost: 6, schedulerStatusLost: false, lastPlanQueuedAt: null, lastPlanAckedAt: null },
    });
    expect(screen.getByText("Device may not hold this plan")).toBeInTheDocument();
    expect(screen.queryByText(/Not yet confirmed/)).not.toBeInTheDocument();
  });

  // A LOST scheduler-status push is not a lost plan: the tile names the pause, skip or resume
  // the valve may not hold, under the status line it qualifies.
  it("says the device may not hold the latest pause, skip or resume when only that push is LOST", () => {
    renderTile({
      schedulerStatus: 'DEACTIVATED',
      pushState: { queued: 0, acked: 7, failed: 0, lost: 0, schedulerStatusLost: true, lastPlanQueuedAt: null, lastPlanAckedAt: null },
    });
    expect(screen.getByText("Device may not hold the latest pause, skip or resume")).toBeInTheDocument();
    expect(screen.queryByText("Device may not hold this plan")).not.toBeInTheDocument();
  });

  // The warning lands in a polite live region that is mounted before it appears, so a screen
  // reader announces it when a poll turns the push LOST.
  it("announces a newly lost scheduler-status push through a mounted status region", () => {
    const view = renderTile({
      pushState: { queued: 0, acked: 7, failed: 0, lost: 0, schedulerStatusLost: false, lastPlanQueuedAt: null, lastPlanAckedAt: null },
    });
    const region = view.getByTestId('valve-scheduler-status-lost');
    expect(region).toHaveAttribute('role', 'status');
    expect(region).toBeEmptyDOMElement();
    view.rerender(
      <ValveTile
        valve={makeValve({ pushState: { queued: 0, acked: 7, failed: 0, lost: 0, schedulerStatusLost: true, lastPlanQueuedAt: null, lastPlanAckedAt: null } })}
        nowMs={Date.now()}
        onOpen={vi.fn()} onSchedule={vi.fn()} onCancel={vi.fn()} onSkipToday={vi.fn()} onPause={vi.fn()}
        onResume={vi.fn()} onResend={vi.fn()} onSettings={vi.fn()} onService={vi.fn()} onDelete={vi.fn()}
        canEdit onRename={vi.fn()} busy={false}
      />,
    );
    expect(view.getByTestId('valve-scheduler-status-lost')).toBe(region);
    expect(region).toHaveTextContent('Device may not hold the latest pause, skip or resume');
  });

  it("keeps both warnings when plan slots and the scheduler status are LOST", () => {
    renderTile({
      pushState: { queued: 0, acked: 1, failed: 6, lost: 6, schedulerStatusLost: true, lastPlanQueuedAt: null, lastPlanAckedAt: null },
    });
    expect(screen.getByText("Device may not hold this plan")).toBeInTheDocument();
    expect(screen.getByText("Device may not hold the latest pause, skip or resume")).toBeInTheDocument();
  });

  it("shows no plan line at all when every downlink is acknowledged", () => {
    const { container } = renderTile({
      pushState: { queued: 0, acked: 7, failed: 0, lastPlanQueuedAt: null, lastPlanAckedAt: null },
    });
    expect(container.textContent).not.toMatch(/downlink|acknowledged/);
  });
});

// The five items from osi-os#171's original acceptance criteria, brought onto the daily
// surface (ValveTile/ValveControlPanel) per the 2026-08-24 consolidation plan Task 2.
describe('ValveTile #171 disclosures', () => {
  it('1. does NOT show the device EUI', () => {
    // Reversed by operator decision 2026-08-24: #171 listed the EUI as something the
    // surviving surface had to carry, but a 16-hex identifier is engineering detail a
    // farmer never acts on, and it crowds the line that shows valve state. It stays
    // available on the device card. Asserted rather than merely deleted so it does not
    // drift back in on the strength of the old checklist.
    renderTile({ deviceEui: '0016C001F1000042' });
    expect(screen.queryByText('0016C001F1000042')).not.toBeInTheDocument();
  });

  it('2. discloses a valve that has never reported instead of rendering it as closed and fine', () => {
    renderTile({ currentState: 'CLOSED', lastUplinkAt: null, activeActuation: null });
    expect(screen.getByText('Never seen')).toBeInTheDocument();
    expect(screen.queryByText('Closed')).not.toBeInTheDocument();
  });

  it('2b. does not show the never-seen disclosure once a valve has reported', () => {
    renderTile({ currentState: 'CLOSED', lastUplinkAt: '2026-08-20T10:00:00.000Z' });
    expect(screen.queryByText('Never seen')).not.toBeInTheDocument();
    expect(screen.getByText('Closed')).toBeInTheDocument();
  });

  it('2c. a never-uplinked valve with a pending open still shows the honest pending state, not "never seen"', () => {
    renderTile({
      lastUplinkAt: null,
      activeActuation: {
        expectationId: 'exp-1',
        reconciliationState: 'PENDING_OBSERVATION',
        commandedAt: new Date().toISOString(),
        expectedCloseAt: new Date(Date.now() + 300_000).toISOString(),
        durationSeconds: 300,
        trigger: 'manual',
      },
    });
    expect(screen.getByText('Pending')).toBeInTheDocument();
    expect(screen.queryByText('Never seen')).not.toBeInTheDocument();
  });

  it('3. says a commanded-but-unconfirmed open is pending, matching the honesty the legacy card already has', () => {
    renderTile({
      activeActuation: {
        expectationId: 'exp-1',
        reconciliationState: 'PENDING_OBSERVATION',
        commandedAt: new Date().toISOString(),
        expectedCloseAt: new Date(Date.now() + 300_000).toISOString(),
        durationSeconds: 300,
        trigger: 'manual',
      },
    });
    expect(screen.getByText('Pending')).toBeInTheDocument();
    expect(screen.getByText(/Waiting for the valve's next contact/)).toBeInTheDocument();
  });

  it('4. tapping Open only invokes the onOpen callback -- it never calls an API directly (one tap must not move water)', () => {
    const onOpen = vi.fn();
    renderTile({}, { onOpen });
    fireEvent.click(screen.getByRole('button', { name: 'Open' }));
    expect(onOpen).toHaveBeenCalledTimes(1);
  });

  it('5. delete is reachable from the overflow menu (not adjacent to the primary Open button)', () => {
    renderTile();
    // Open is a top-level button, never inside the "more" menu.
    expect(screen.getByRole('button', { name: 'Open' }).closest('[role="menu"]')).toBeNull();

    fireEvent.click(screen.getByRole('button', { name: 'More' }));
    const deleteItem = screen.getByRole('menuitem', { name: 'Delete valve' });
    expect(deleteItem.closest('[role="menu"]')).not.toBeNull();
  });

  it('5b. delete requires confirmation before calling onDelete -- one tap must not remove the valve', () => {
    const onDelete = vi.fn();
    renderTile({}, { onDelete });

    fireEvent.click(screen.getByRole('button', { name: 'More' }));
    fireEvent.click(screen.getByRole('menuitem', { name: 'Delete valve' }));

    expect(onDelete).not.toHaveBeenCalled();
    expect(screen.getByRole('button', { name: 'Yes, delete' })).toBeInTheDocument();

    fireEvent.click(screen.getByRole('button', { name: 'Yes, delete' }));
    expect(onDelete).toHaveBeenCalledTimes(1);
  });

  it('adds a low-prominence Service entry point in the overflow menu, not a primary button', () => {
    const onService = vi.fn();
    renderTile({}, { onService });

    expect(screen.queryByRole('button', { name: 'Service' })).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'More' }));
    fireEvent.click(screen.getByRole('menuitem', { name: 'Service' }));
    expect(onService).toHaveBeenCalledTimes(1);
  });
});

// I6 (final fix wave): last-seen top-right label + battery footer, ported from the
// OSI Server cloud's ValveTile.tsx placement. Tier logic itself (describeLastSeen) is unit
// tested directly in valveCardHelpers.test.ts; these assert the tile actually renders what
// that helper produces, and that the battery line is honestly omitted rather than "—".
// The tile ends in the footer every device card shares (owner decision 2026-10-21); the
// footer's own tiers and thresholds are covered by DeviceCardFooter.test.tsx.
describe('ValveTile shared device card footer', () => {
  const lastSeen = () => screen.getByTestId('device-card-last-seen');
  const battery = () => screen.getByTestId('device-card-battery');

  it('shows "never" when the valve has no lastUplinkAt', () => {
    renderTile({ lastUplinkAt: null });
    expect(lastSeen()).toHaveTextContent('deviceCard.footer.neverSeen');
  });

  it('shows a relative age under six hours and the date from six hours on', () => {
    renderTile({ lastUplinkAt: new Date(Date.now() - 3 * 3_600_000).toISOString() });
    expect(lastSeen()).toHaveTextContent('deviceCard.footer.lastSeenHours');
    cleanup();
    renderTile({ lastUplinkAt: new Date(Date.now() - 2 * 86_400_000).toISOString() });
    expect(lastSeen()).toHaveTextContent('deviceCard.footer.lastSeenAt');
  });

  it('has no last-seen line at the top of the tile any more', () => {
    renderTile({ lastUplinkAt: new Date(Date.now() - 60_000).toISOString() });
    expect(screen.queryByTestId('valve-last-seen')).not.toBeInTheDocument();
    expect(screen.getAllByTestId('device-card-footer')).toHaveLength(1);
  });

  it('keeps an empty battery slot when no battery data is available', () => {
    renderTile();
    expect(battery()).toBeEmptyDOMElement();
  });

  it('shows the battery percent when bat_pct is present', () => {
    renderTile({}, { batteryPercent: 72 });
    expect(battery()).toHaveTextContent('72%');
  });

});

// M-2 (final fix wave review): the pending-state primary action used to share the
// generic `cancel` key with every dismiss/close-dialog button in this file family, which read
// as a bare "Cancel" out of context. It now has its own key.
describe('ValveTile pending-cancel label (M-2)', () => {
  it('labels the primary action "Cancel queued open" (not the generic dismiss "Cancel") while a command is pending', () => {
    const onCancel = vi.fn();
    renderTile(
      {
        activeActuation: {
          expectationId: 'exp-1',
          reconciliationState: 'PENDING_OBSERVATION',
          commandedAt: new Date().toISOString(),
          expectedCloseAt: new Date(Date.now() + 300_000).toISOString(),
          durationSeconds: 300,
          trigger: 'manual',
        },
      },
      { onCancel },
    );
    expect(screen.queryByRole('button', { name: 'Open' })).not.toBeInTheDocument();
    const primary = screen.getByRole('button', { name: 'Cancel queued open' });
    fireEvent.click(primary);
    expect(onCancel).toHaveBeenCalledTimes(1);
  });

  // Council on #648. On a gateway without a time signal a run keeps a pending record for about an
  // hour after it ended, and a CLOSE keeps one for good; the target state stays OPEN meanwhile.
  // The gateway no longer reports such a record as the active actuation (osi-valve-control
  // store.js, the cancel's own filter), so the tile must offer Open, not a cancel that answers 404.
  it('offers Open, not "Cancel queued open", when the gateway reports no active actuation although the target state is still OPEN', () => {
    const onOpen = vi.fn();
    const onCancel = vi.fn();
    renderTile({ activeActuation: null, currentState: 'CLOSED', targetState: 'OPEN' }, { onOpen, onCancel });
    expect(screen.queryByRole('button', { name: 'Cancel queued open' })).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Open' }));
    expect(onOpen).toHaveBeenCalledTimes(1);
    expect(onCancel).not.toHaveBeenCalled();
  });
});

// D04 (owner decision 2026-10-18): the cancel control carries the verbatim help text, reachable
// on touch (tap the help button), keyboard (focus) and assistive technology (the button's
// accessible description).
describe('ValveTile without internet time', () => {
  it('shows Open and no cancel button once the valve has reported open', () => {
    renderTile({
      currentState: 'OPEN', lastUplinkAt: '2026-08-19T10:00:39Z',
      activeActuation: { expectationId: 'e', reconciliationState: 'PENDING_OBSERVATION', commandedAt: '2026-08-19T10:00:00Z', expectedCloseAt: '2026-08-19T10:01:00Z', durationSeconds: 60, trigger: 'manual' },
    }, { runs: [{ expectationId: 'e', deviceEui: '0016C001F1000001', commandedAt: '2026-08-19T10:00:00Z', observedOpenAt: null, reconciliationState: 'PENDING_OBSERVATION', untimedReport: 'OPEN' } as unknown as IrrigationActuation] });
    expect(screen.queryByRole('button', { name: 'Cancel queued open' })).toBeNull();
    expect(screen.getByRole('button', { name: 'Open' })).toBeInTheDocument();
    expect(screen.getByText(/irrigationOutcomes\.timeNotConfirmed/)).toBeInTheDocument();
  });
});

describe('ValveTile cancel help (D04)', () => {
  const pending = {
    activeActuation: {
      expectationId: 'exp-1',
      reconciliationState: 'PENDING_OBSERVATION',
      commandedAt: new Date().toISOString(),
      expectedCloseAt: new Date(Date.now() + 300_000).toISOString(),
      durationSeconds: 300,
      trigger: 'manual',
    },
  };
  const D04 = 'Cancel deletes the pending command. It does not close a valve that is already open.';

  it('describes the cancel button with the verbatim D04 text for assistive technology', () => {
    renderTile(pending);
    expect(screen.getByRole('button', { name: 'Cancel queued open' })).toHaveAccessibleDescription(D04);
  });

  it('offers a help button that shows the D04 text on tap and on keyboard focus', () => {
    renderTile(pending);
    const help = screen.getByRole('button', { name: 'About cancel' });
    const panel = document.getElementById(help.getAttribute('aria-controls')!);
    expect(panel).toHaveTextContent(D04);
    expect(panel).not.toBeVisible();
    fireEvent.click(help);
    expect(panel).toBeVisible();
    fireEvent.click(help);
    fireEvent.focus(help);
    expect(panel).toBeVisible();
  });

  it('shows no cancel help while nothing is pending', () => {
    renderTile();
    expect(screen.queryByRole('button', { name: 'About cancel' })).not.toBeInTheDocument();
  });
});

describe('ValveTile overflow menu keyboard and focus (#162)', () => {
  it('dismisses with Escape after focus returns to the More trigger', async () => {
    const user = userEvent.setup();
    const actions = makeActionSpies();
    renderTile({}, actions);
    const trigger = screen.getByRole('button', { name: 'More' });
    await user.click(trigger);
    expect(screen.getByRole('menu', { name: 'More' })).toBeInTheDocument();
    await user.tab({ shift: true });
    expect(trigger).toHaveFocus();
    expect(trigger).toHaveAttribute('aria-expanded', 'true');
    await user.keyboard('{Escape}');
    expect(screen.queryByRole('menu')).not.toBeInTheDocument();
    expect(trigger).toHaveAttribute('aria-expanded', 'false');
    expect(trigger).toHaveFocus();
    expectNoValveActions(actions);
  });

  it('names the menu and wraps through enabled items, skipping native disabled Skip today', () => {
    const actions = makeActionSpies();
    renderTile({ schedulerStatus: 'SKIP_TODAY' }, actions);
    const trigger = screen.getByRole('button', { name: 'More' });
    expect(trigger).toHaveAttribute('aria-expanded', 'false');
    expect(trigger).toHaveAttribute('aria-haspopup', 'menu');
    expect(trigger.getAttribute('aria-controls')).toBeTruthy();

    fireEvent.keyDown(trigger, { key: 'ArrowDown' });
    const menu = screen.getByRole('menu', { name: 'More' });
    expect(trigger).toHaveAttribute('aria-expanded', 'true');
    expect(menu).toHaveAttribute('id', trigger.getAttribute('aria-controls'));
    expect(menu).toHaveAttribute('aria-labelledby', trigger.id);
    const skip = screen.getByRole('menuitem', { name: 'Skip today' });
    const pause = screen.getByRole('menuitem', { name: 'Pause schedules' });
    const remove = screen.getByRole('menuitem', { name: 'Delete valve' });
    expect(skip).toBeDisabled();
    expect(pause).toHaveFocus();

    fireEvent.keyDown(pause, { key: 'Escape' });
    expect(screen.queryByRole('menu')).not.toBeInTheDocument();
    expect(menu).not.toBeInTheDocument();
    expect(pause).not.toBeInTheDocument();
    expect(remove).not.toBeInTheDocument();
    expect(trigger).toHaveFocus();
    fireEvent.keyDown(trigger, { key: 'ArrowUp' });
    const reopenedMenu = screen.getByRole('menu', { name: 'More' });
    const reopenedPause = screen.getByRole('menuitem', { name: 'Pause schedules' });
    const reopenedRemove = screen.getByRole('menuitem', { name: 'Delete valve' });
    expect(reopenedMenu).not.toBe(menu);
    expect(reopenedRemove).toHaveFocus();
    fireEvent.keyDown(reopenedRemove, { key: 'ArrowDown' });
    expect(reopenedPause).toHaveFocus();
    fireEvent.keyDown(reopenedPause, { key: 'ArrowUp' });
    expect(reopenedRemove).toHaveFocus();
    expectNoValveActions(actions);
  });

  it('dismisses on disabled Skip today and activates enabled items after reopening', async () => {
    const user = userEvent.setup();
    const actions = makeActionSpies();
    renderTile({ schedulerStatus: 'SKIP_TODAY' }, actions);
    const trigger = screen.getByRole('button', { name: 'More' });

    await user.click(trigger);
    const pause = screen.getByRole('menuitem', { name: 'Pause schedules' });
    const skip = screen.getByRole('menuitem', { name: 'Skip today' });
    expect(pause).toHaveFocus();
    expect(skip).toBeDisabled();
    await user.click(skip);
    expect(screen.queryByRole('menu')).not.toBeInTheDocument();
    expect(trigger).toHaveAttribute('aria-expanded', 'false');
    expect(pause).not.toHaveFocus();
    expectNoValveActions(actions);

    await user.click(trigger);
    expect(screen.getByRole('menuitem', { name: 'Pause schedules' })).toHaveFocus();
    await user.keyboard('{Enter}');
    expect(actions.onPause).toHaveBeenCalledTimes(1);
    expect(actions.onSkipToday).not.toHaveBeenCalled();

    await user.click(trigger);
    expect(screen.getByRole('menuitem', { name: 'Pause schedules' })).toHaveFocus();
    await user.keyboard('{ArrowDown}');
    expect(screen.getByRole('menuitem', { name: 'Resend plan' })).toHaveFocus();
    await user.keyboard(' ');
    expect(actions.onResend).toHaveBeenCalledTimes(1);
    expect(actions.onPause).toHaveBeenCalledTimes(1);
    expect(actions.onSkipToday).not.toHaveBeenCalled();
    for (const [name, callback] of Object.entries(actions)) {
      if (name !== 'onPause' && name !== 'onResend') {
        expect(callback).not.toHaveBeenCalled();
      }
    }
  });

  it('closes on Escape, returns focus to the trigger and runs no action', async () => {
    const user = userEvent.setup();
    const actions = makeActionSpies();
    renderTile({}, actions);
    const trigger = screen.getByRole('button', { name: 'More' });
    await user.click(trigger);
    await user.keyboard('{Escape}');

    expect(screen.queryByRole('menu')).not.toBeInTheDocument();
    expect(trigger).toHaveFocus();
    expectNoValveActions(actions);
  });

  it('lets Shift+Tab and Tab leave normally, closing only after focus leaves the wrapper', async () => {
    const user = userEvent.setup();
    const actions = makeActionSpies();
    renderTile({}, actions, <button type="button">After valve tile</button>);
    const trigger = screen.getByRole('button', { name: 'More' });
    const schedule = screen.getByRole('button', { name: 'Schedule' });

    await user.click(trigger);
    await user.tab({ shift: true });
    expect(trigger).toHaveFocus();
    expect(screen.getByRole('menu')).toBeInTheDocument();
    await user.tab({ shift: true });
    expect(schedule).toHaveFocus();
    expect(screen.queryByRole('menu')).not.toBeInTheDocument();

    await user.click(trigger);
    await user.tab();
    expect(screen.getByRole('button', { name: 'After valve tile' })).toHaveFocus();
    expect(screen.queryByRole('menu')).not.toBeInTheDocument();
    expectNoValveActions(actions);
  });

  it('closes on outside Schedule pointerdown without stealing focus or cancelling its one activation', async () => {
    const user = userEvent.setup();
    const actions = makeActionSpies();
    renderTile({}, actions);
    const trigger = screen.getByRole('button', { name: 'More' });
    const schedule = screen.getByRole('button', { name: 'Schedule' });
    await user.click(trigger);
    await user.click(schedule);

    expect(screen.queryByRole('menu')).not.toBeInTheDocument();
    expect(trigger).toHaveAttribute('aria-expanded', 'false');
    expect(schedule).toHaveFocus();
    expect(actions.onSchedule).toHaveBeenCalledTimes(1);
    for (const [name, callback] of Object.entries(actions)) {
      if (name !== 'onSchedule') expect(callback).not.toHaveBeenCalled();
    }
  });

  it('focuses the connected More trigger before invoking Settings', async () => {
    const user = userEvent.setup();
    let trigger: HTMLButtonElement | null = null;
    let connectedAtCall = false;
    let focusedAtCall = false;
    const onSettings = vi.fn(() => {
      connectedAtCall = Boolean(trigger?.isConnected);
      focusedAtCall = document.activeElement === trigger;
    });
    const actions = { ...makeActionSpies(), onSettings };
    renderTile({}, actions);
    trigger = screen.getByRole<HTMLButtonElement>('button', { name: 'More' });
    await user.click(trigger);
    await user.click(screen.getByRole('menuitem', { name: 'Settings' }));

    expect(actions.onSettings).toHaveBeenCalledTimes(1);
    expect(connectedAtCall).toBe(true);
    expect(focusedAtCall).toBe(true);
    for (const [name, callback] of Object.entries(actions)) {
      if (name !== 'onSettings') expect(callback).not.toHaveBeenCalled();
    }
  });
});
