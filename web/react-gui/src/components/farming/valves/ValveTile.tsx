import React, { useEffect, useId, useRef, useState } from 'react';
import { useTranslation } from 'react-i18next';
import type { IrrigationActuation } from '../../../services/api';
import type { ValveSummary } from '../../../types/farming';
import { deriveValveGlyphState } from './valveState';
import { ValveGlyph, valveGlyphLabel, type Translate } from './ValveGlyph';
import { DeviceCardFooter } from '../shared/DeviceCardFooter';
import { useDismissOnPointerDown } from '../../../hooks/useDismissOnPointerDown';
import { formatTime } from '../../../utils/datetime';
import { EditableName } from '../shared/EditableName';
import { ValveControlHelp } from '../shared/ValveControlHelp';
import { useValveOpenHeld } from '../../../services/valveCommandHold';

export interface ValveTileProps {
  valve: ValveSummary;
  /** The recent runs of all valves; the tile picks its own. */
  runs?: IrrigationActuation[];
  nowMs: number;
  onOpen: () => void;
  onSchedule: () => void;
  onCancel: () => void;
  onSkipToday: () => void;
  onPause: () => void;
  onResume: () => void;
  onResend: () => void;
  onSettings: () => void;
  // Low-prominence entry point to ValveServiceDialog (the six advanced STREGA commands).
  // Per the E1 ruling, this dialog has no independent entry point of its own -- it is
  // reachable only from here, inside the overflow menu, not as a primary button.
  onService: () => void;
  // Deliberately NOT placed next to the primary Open button -- see #171: the legacy
  // StregaValveCard put its remove control beside a one-tap water-moving action. This
  // lives inside the overflow menu instead, with its own confirmation step.
  onDelete: () => void;
  /** True when the caller's role may mutate; false hides the rename pencil. */
  canEdit: boolean;
  /** Renames the valve's device. Rejects so EditableName can show the reason. */
  onRename: (name: string) => Promise<void>;
  busy: boolean;
  // Battery for the shared footer, as on the cloud's ValveTile. `ValveSummary` (GET /api/valves)
  // carries no battery field -- only `Device.latest_data` does -- so the caller
  // (ValveControlPanel, fed by FarmingDashboard's `batteryByEui`) passes `bat_pct` and `bat_v` through. A
  // Gen1 valve reports a percentage; a Gen2 valve stores `bat_pct` null and only its voltage,
  // which the footer shows raw (the LSN50 curve does not fit a valve). Loose-typed
  // (`unknown`): a raw sensor value is never assumed clean.
  batteryPercent?: unknown;
  batteryVoltage?: unknown;
}

function formatRelativePast(iso: string, nowMs: number): string {
  const then = Date.parse(iso);
  if (!Number.isFinite(then)) return '—';
  const deltaSec = Math.max(0, (nowMs - then) / 1000);
  if (deltaSec < 60) return `${Math.round(deltaSec)}s`;
  if (deltaSec < 3600) return `${Math.round(deltaSec / 60)} min`;
  if (deltaSec < 86400) return `${Math.round(deltaSec / 3600)} h`;
  return `${Math.round(deltaSec / 86400)} d`;
}

const Spinner: React.FC = () => (
  <div className="h-4 w-4 shrink-0 animate-spin rounded-full border-2 border-current border-t-transparent" />
);

export const ValveTile: React.FC<ValveTileProps> = ({
  valve,
  runs,
  nowMs,
  onOpen,
  onSchedule,
  onCancel,
  onSkipToday,
  onPause,
  onResume,
  onResend,
  onSettings,
  onService,
  onDelete,
  canEdit,
  onRename,
  busy,
  batteryPercent,
  batteryVoltage,
}) => {
  const { t, i18n } = useTranslation('valves');
  const { t: tDevices } = useTranslation('devices');
  // `utils/datetime` resolves the locale from the app language and already
  // handles the unsupported-tag fallback for `lg`; the local helper this
  // replaces passed `undefined`, which is the operating system's locale.
  const clock = (iso: string) => formatTime(iso, i18n?.language, { timeZone: valve.timezone }) ?? '—';
  const [menuOpen, setMenuOpen] = useState(false);
  const [confirmDelete, setConfirmDelete] = useState(false);
  const menuContainerRef = useRef<HTMLDivElement>(null);
  const menuTriggerRef = useRef<HTMLButtonElement>(null);
  const focusLastMenuItem = useRef(false);
  const menuId = useId();
  const menuTriggerId = useId();
  useDismissOnPointerDown(menuContainerRef, () => setMenuOpen(false));


  const glyph = deriveValveGlyphState(valve, nowMs, runs);
  const menuItems = () =>
    Array.from(
      menuContainerRef.current?.querySelectorAll<HTMLButtonElement>(
        'button[role="menuitem"]:not(:disabled)',
      ) ?? [],
    );

  useEffect(() => {
    if (!menuOpen) return;
    const items = menuItems();
    const target = focusLastMenuItem.current ? items[items.length - 1] : items[0];
    target?.focus();
    focusLastMenuItem.current = false;
  }, [menuOpen]);

  const focusMenuTrigger = () => {
    if (menuTriggerRef.current?.isConnected) menuTriggerRef.current.focus();
  };

  const closeMenu = (restoreFocus = false) => {
    setMenuOpen(false);
    if (restoreFocus) focusMenuTrigger();
  };

  const onMenuClickCapture = (event: React.MouseEvent<HTMLDivElement>) => {
    if ((event.target as HTMLElement).closest('[role="menuitem"]')) focusMenuTrigger();
  };

  const onMenuKeyDown = (event: React.KeyboardEvent<HTMLDivElement>) => {
    if (event.key === 'Escape') {
      event.preventDefault();
      closeMenu(true);
      return;
    }
    if (event.key !== 'ArrowDown' && event.key !== 'ArrowUp') return;
    event.preventDefault();
    const items = menuItems();
    if (items.length === 0) return;
    const currentIndex = items.indexOf(document.activeElement as HTMLButtonElement);
    const direction = event.key === 'ArrowDown' ? 1 : -1;
    const nextIndex = (currentIndex + direction + items.length) % items.length;
    items[nextIndex]?.focus();
  };

  const onMenuTriggerKeyDown = (event: React.KeyboardEvent<HTMLButtonElement>) => {
    if (event.key === 'Escape' && menuOpen) {
      event.preventDefault();
      closeMenu();
      return;
    }
    if (event.key !== 'ArrowDown' && event.key !== 'ArrowUp') return;
    event.preventDefault();
    const focusLast = event.key === 'ArrowUp';
    if (menuOpen) {
      const items = menuItems();
      items[focusLast ? items.length - 1 : 0]?.focus();
      return;
    }
    focusLastMenuItem.current = focusLast;
    setMenuOpen(true);
  };

  const onMenuBlur = (event: React.FocusEvent<HTMLDivElement>) => {
    const nextTarget = event.relatedTarget as Node | null;
    if (menuContainerRef.current && nextTarget && menuContainerRef.current.contains(nextTarget)) return;
    setMenuOpen(false);
  };
  const isPendingCommand = glyph.state === 'pending';
  // #171 item 2: a valve that has never reported must not render as "closed and fine".
  // Only overrides the label when the glyph would otherwise resolve to a plain "closed" --
  // an active/pending actuation already carries its own honest label regardless of uplink history.
  const neverSeen = valve.lastUplinkAt === null && glyph.state === 'closed';
  const stateLabel = neverSeen ? t('neverSeen') : valveGlyphLabel(glyph.state, t as Translate);

  const statusDetails: string[] = [];
  if (glyph.state === 'open' && glyph.remainingSeconds !== null) {
    statusDetails.push(t('remaining', { minutes: Math.max(0, Math.ceil(glyph.remainingSeconds / 60)) }));
    if (glyph.closesAt) statusDetails.push(t('closesAt', { time: clock(glyph.closesAt) }));
  }
  if (glyph.timeUnconfirmed) statusDetails.push(tDevices('irrigationOutcomes.timeNotConfirmed'));
  if (glyph.state === 'pending') {
    // #171 item 3: a commanded-but-unconfirmed open says so, matching the honesty
    // StregaValveCard's actuationFeedback badge already has.
    statusDetails.push(t('pendingHint'));
    if (glyph.closesAt) statusDetails.push(t('closesAt', { time: clock(glyph.closesAt) }));
    if (valve.lastUplinkAt) {
      statusDetails.push(t('lastContact', { when: formatRelativePast(valve.lastUplinkAt, nowMs) }));
    }
  }

  let nextRunLine: string;
  if (valve.schedulerStatus === 'DEACTIVATED') {
    nextRunLine = t('schedulerPaused');
  } else if (valve.schedulerStatus === 'SKIP_TODAY') {
    nextRunLine = t('skippedToday');
  } else if (!valve.nextRun) {
    nextRunLine = t('noSchedule');
  } else {
    const when = clock(valve.nextRun.at);
    nextRunLine = valve.nextRun.kind === 'ONCE'
      ? t('nextRunOnce', { when, minutes: valve.nextRun.minutes })
      : t('nextRun', { when, minutes: valve.nextRun.minutes });
  }

  // `box_temp`/`box_hum` from inside the buried STREGA housing, which land in
  // the same `device_data.ambient_temperature` column the weather station
  // writes. Unlabelled on the tile — and the tile is where it is read — it
  // passes for zone air temperature; rising humidity in that box is water
  // ingress, a maintenance signal, not a growing condition.
  const climatePair =
    valve.stregaGeneration === 'GEN2' ? null
    : valve.enclosureTemperatureC == null && valve.enclosureHumidityPct == null ? null
    : [
        t('enclosure', { defaultValue: 'Valve enclosure' }),
        [
          valve.enclosureTemperatureC != null ? t('format.temperature', { value: valve.enclosureTemperatureC }) : null,
          valve.enclosureHumidityPct != null ? t('format.humidity', { value: valve.enclosureHumidityPct }) : null,
        ].filter(Boolean).join(' · '),
      ].join(' ');

  // Shown only when part of the plan genuinely did not reach the valve, and phrased as the
  // consequence the farmer can act on rather than as transport bookkeeping. Deliberately not
  // an alarm: see deriveValveGlyphState.
  // CMD-04 PR0 (owner decision Q02 c): a plan or scheduler-status push that is LOST (refused
  // by the transport, flushed, or not confirmed within 24 hours) is not re-sent automatically.
  // Say plainly that the valve may not hold it; this outranks the generic not-yet-confirmed
  // line, whose count already includes the lost slots. A lost scheduler-status push has its
  // own line, so a pause, skip or resume shown above is not read as confirmed.
  const planLine: string | null =
    (valve.pushState.lost ?? 0) > 0 ? t('planLost')
    : valve.pushState.failed > 0 ? t('planIncomplete', { count: valve.pushState.failed }) : null;
  const schedulerStatusLine: string | null = valve.pushState.schedulerStatusLost ? t('schedulerStatusLost') : null;

  const isPaused = valve.schedulerStatus === 'DEACTIVATED';
  const alreadySkipped = valve.schedulerStatus === 'SKIP_TODAY';

  // M-2 (final fix wave review): a queued-but-unconfirmed open is cancelled by this
  // button, but `cancel` is also the generic dismiss/close-dialog label used all over this
  // file family -- sharing it here read as "Cancel" out of context. Own key, ported from the
  // cloud's `tile.cancelQueuedOpen` wording (itself ported from the legacy
  // `ValveCancelButton.tsx`'s `stregaValve.cancelQueuedOpen`).
  const primaryAction = isPendingCommand
    ? { label: t('cancelQueuedOpen'), onClick: onCancel }
    : { label: t('open'), onClick: onOpen };
  // An open that got no answer may have reached the valve: Open stays unavailable until the
  // next valve reading or one minute (services/valveCommandHold.ts). Cancel is never held.
  const openHeld = useValveOpenHeld(valve.deviceEui);
  const primaryDisabled = busy || (!isPendingCommand && openHeld);
  // D04 (owner decision 2026-10-18): the cancel control carries the verbatim help text. It is
  // the button's accessible description and also sits in a help button beside it, which a tap
  // pins open and keyboard focus or hover shows.
  const cancelHelpId = useId();

  return (
    <div className="flex h-full flex-col gap-3 rounded-xl border border-[var(--border)] bg-[var(--surface)] p-4">
      <div className="flex items-start gap-3">
        <ValveGlyph state={glyph.state} size={48} />
        <div className="min-w-0 flex-1">
          <div className="flex flex-wrap items-center gap-2">
            {/* This row (unlike the six device cards, which pin the badge flush right with
                justify-between) has no justify-between -- the zone badge sits directly beside
                the name. EditableName's edit-mode wrapper carries flex-1, and this row is a
                flex container, so without this block-level div breaking that inheritance the
                input would grow to fill the row and shove the badge to the far edge (or wrap
                it under flex-wrap) the moment the pencil is pressed. The div keeps EditableName
                sized to its own content in both modes, so the badge never moves. */}
            <div className="min-w-0">
              <EditableName
                name={valve.name}
                canEdit={canEdit}
                onSave={onRename}
                renameLabel={tDevices('rename.device')}
                inputLabel={tDevices('rename.deviceInputLabel')}
                headingClassName="truncate text-sm font-semibold text-[var(--text)]"
              />
            </div>
            <span className="shrink-0 rounded-full bg-[var(--card)] px-2 py-0.5 text-xs text-[var(--text-secondary)]">
              {valve.zoneName ?? t('unassignedZone')}
            </span>
          </div>
          <p className={`mt-1 text-sm ${neverSeen ? 'font-semibold text-[var(--warn-text)]' : 'text-[var(--text-secondary)]'}`}>
            {stateLabel}
            {statusDetails.length > 0 && <span className="text-[var(--text-tertiary)]"> · {statusDetails.join(' · ')}</span>}
            {climatePair && (
              <span className="text-[var(--text-tertiary)]">
                {' · '}
                <span className="inline-block whitespace-nowrap">{climatePair}</span>
              </span>
            )}
          </p>
          <p className="mt-0.5 text-xs text-[var(--text-tertiary)]">{nextRunLine}</p>
          {/* Mounted before its text appears, so a poll that turns the push LOST is announced. */}
          <p
            role="status"
            data-testid="valve-scheduler-status-lost"
            className={schedulerStatusLine ? 'mt-0.5 text-xs text-[var(--text-tertiary)]' : undefined}
          >
            {schedulerStatusLine}
          </p>
          {planLine && (
            <p className="mt-0.5 text-xs text-[var(--text-tertiary)]">
              {planLine}
            </p>
          )}
        </div>
      </div>

      <div data-testid="valve-actions" className="flex flex-wrap gap-2">
        <div className="flex flex-1 basis-[100px] items-center gap-1">
          <button
            type="button"
            onClick={primaryAction.onClick}
            disabled={primaryDisabled}
            aria-describedby={isPendingCommand ? cancelHelpId : undefined}
            className="flex min-w-0 flex-1 min-h-[44px] items-center justify-center gap-2 rounded-lg bg-[var(--primary)] px-3 py-2 text-sm font-semibold text-[var(--on-primary)] transition-colors hover:bg-[var(--primary-hover)] disabled:cursor-not-allowed disabled:opacity-60"
          >
            {busy && <Spinner />}
            {primaryAction.label}
          </button>
          {isPendingCommand && (
            <>
              <span id={cancelHelpId} className="sr-only">{t('cancelHelp')}</span>
              <ValveControlHelp label={t('cancelHelpLabel')}>{t('cancelHelp')}</ValveControlHelp>
            </>
          )}
        </div>
        <div className="flex flex-1 basis-[180px] items-center gap-2">
          <button
            type="button"
            onClick={onSchedule}
            disabled={busy}
            className="flex min-h-[44px] min-w-0 flex-1 items-center justify-center rounded-lg border border-[var(--border)] bg-[var(--card)] px-3 py-2 text-sm font-semibold text-[var(--text)] transition-colors hover:bg-[var(--secondary-bg)] disabled:cursor-not-allowed disabled:opacity-60"
          >
            {t('schedule')}
          </button>
          <div ref={menuContainerRef} onBlur={onMenuBlur} onClickCapture={onMenuClickCapture} className="relative shrink-0">
            <button
              ref={menuTriggerRef}
              type="button"
              onClick={() => setMenuOpen((v) => !v)}
              disabled={busy}
              id={menuTriggerId}
              aria-label={t('more')}
              aria-haspopup="menu"
              aria-expanded={menuOpen}
              aria-controls={menuId}
              onKeyDown={onMenuTriggerKeyDown}
              title={t('more')}
              className={`flex min-h-[44px] min-w-[44px] items-center justify-center rounded-lg border border-[var(--border)] px-2.5 py-2 text-sm font-semibold transition-colors disabled:cursor-not-allowed disabled:opacity-60 ${
                menuOpen ? 'bg-[var(--primary)] text-[var(--on-primary)]' : 'bg-[var(--card)] text-[var(--text)] hover:bg-[var(--secondary-bg)]'
              }`}
            >
              ⋯
            </button>
            {menuOpen && (
              <div
                id={menuId}
                role="menu"
                aria-labelledby={menuTriggerId}
                onKeyDown={onMenuKeyDown}
                className="absolute right-0 top-full z-20 mt-1 w-52 rounded-lg border border-[var(--border)] bg-[var(--surface)] p-1 shadow-xl"
              >
                <MenuItem
                  label={t('skipToday')}
                  disabled={alreadySkipped}
                  onClick={() => { setMenuOpen(false); onSkipToday(); }}
                />
                <MenuItem
                  label={isPaused ? t('resumeSchedules') : t('pauseSchedules')}
                  onClick={() => { setMenuOpen(false); isPaused ? onResume() : onPause(); }}
                />
                <MenuItem
                  label={t('resendPlan')}
                  onClick={() => { setMenuOpen(false); onResend(); }}
                />
                <MenuItem
                  label={t('settings')}
                  onClick={() => { setMenuOpen(false); onSettings(); }}
                />
                {/* Low-prominence entry point to the service dialog (E1: no independent
                    entry point of its own) -- an overflow item, not a primary button. */}
                <MenuItem
                  label={t('service')}
                  onClick={() => { setMenuOpen(false); onService(); }}
                />
                {/* #171 item 5: reachable, but deliberately not adjacent to the primary
                    Open button -- unlike the legacy card, which puts its remove ✕ beside
                    a one-tap water-moving control. */}
                <MenuItem
                  label={t('deleteMenuItem')}
                  onClick={() => { setMenuOpen(false); setConfirmDelete(true); }}
                />
              </div>
            )}
          </div>
        </div>
      </div>

      {confirmDelete && (
        <div className="rounded-lg border border-[var(--warn-border)] bg-[var(--warn-bg)] px-3 py-2">
          <p className="text-sm font-semibold text-[var(--warn-text)]">{t('deleteConfirmTitle')}</p>
          <p className="mt-0.5 text-xs text-[var(--warn-text)]">{t('deleteConfirmBody')}</p>
          <div className="mt-2 flex flex-wrap gap-2">
            <button
              type="button"
              onClick={() => { setConfirmDelete(false); onDelete(); }}
              disabled={busy}
              className="flex min-h-[44px] items-center gap-2 rounded-lg bg-[var(--warn-border)] px-4 py-2 text-sm font-semibold text-[var(--on-warn)] transition-colors disabled:cursor-not-allowed disabled:opacity-60"
            >
              {busy && <Spinner />}
              {t('deleteConfirmButton')}
            </button>
            <button
              type="button"
              onClick={() => setConfirmDelete(false)}
              disabled={busy}
              className="min-h-[44px] rounded-lg border border-[var(--border)] bg-[var(--card)] px-4 py-2 text-sm font-semibold text-[var(--text)] transition-colors hover:bg-[var(--secondary-bg)] disabled:cursor-not-allowed disabled:opacity-60"
            >
              {t('cancel')}
            </button>
          </div>
        </div>
      )}

      {/* The footer every device card shares: battery (never fabricated) and last uplink. */}
      <DeviceCardFooter lastSeen={valve.lastUplinkAt} batteryPercent={batteryPercent} rawBatteryVoltage={batteryVoltage} nowMs={nowMs} />
    </div>
  );
};

const MenuItem: React.FC<{ label: string; onClick: () => void; disabled?: boolean }> = ({ label, onClick, disabled }) => (
  <button
    type="button"
    role="menuitem"
    tabIndex={-1}
    onClick={onClick}
    disabled={disabled}
    className="flex min-h-[44px] w-full items-center rounded-md px-3 py-2 text-left text-sm text-[var(--text)] transition-colors hover:bg-[var(--card)] disabled:cursor-not-allowed disabled:opacity-50"
  >
    {label}
  </button>
);

export default ValveTile;
