import React, { useEffect, useMemo, useRef, useState } from 'react';
import useSWR, { useSWRConfig, type Cache } from 'swr';
import { useTranslation } from 'react-i18next';
import { devicesAPI, valvesAPI, type IrrigationActuation } from '../../../services/api';
import { useSessionFence } from '../../../contexts/AuthSessionDataBoundary';
import type { ValveSchedule, ValveSummary } from '../../../types/farming';
import { deriveValveGlyphState } from './valveState';
import { ValveTile } from './ValveTile';
import { ValveOpenDialog, type ValveOpenFollowUp } from './ValveOpenDialog';
import { ValveScheduleDialog } from './ValveScheduleDialog';
import { ValveScheduleOverview } from './ValveScheduleOverview';
import { ValveSettingsDialog } from './ValveSettingsDialog';
import { ValveServiceDialog } from './ValveServiceDialog';
import { ValveControlHelp } from '../shared/ValveControlHelp';
import { ValveCancelOutcome } from './ValveCancelOutcome';
import { valveCancelRefusalMessage, valveCancelResultFromError, type ValveCancelResult } from '../../../services/valveCancel';
import { cancelIrrigationWithAmbiguityRetry } from '../../../services/valveCancelRetry';
import { holdValveOpen, isNoAnswerTimeout, isUnknownValveOutcome, isValveOpenHeld } from '../../../services/valveCommandHold';
import { fetchValveReading } from '../../../services/valveReading';

// The heading's information button. Hover and keyboard focus show the tip; a tap
// pins it (focus fires before click on touch, so the first tap opens and a second
// tap closes). Escape, blur and a pointer-down outside dismiss it. The tooltip is
// plain text: nothing in it can be focused, and it is no live region.

export interface ValveControlPanelProps {
  onUpdate: () => void;
  // T13-M5 (controller ruling, overrides the brief): required, no default. A permission
  // signal that fails open when a caller forgets to pass it is worse than a caller that
  // must supply it -- the one non-test caller (FarmingDashboard) already does.
  /** False for a role that cannot mutate; hides the tiles' rename pencils. */
  canWrite: boolean;
  // I-1 (final fix wave review): ValveSummary (GET /api/valves) carries no battery
  // field -- only Device.latest_data does -- so the caller must build this from the device
  // list it already polls and key it by deviceEui (uppercased, matching normaliseValveSummary/
  // normaliseDevice). Undefined/missing entries render the tile with no battery line, same
  // as before this prop existed.
  batteryByEui?: Map<string, { batPct?: unknown; batV?: unknown }>;
  /** The recent runs, as the dashboard already loads them (GET /api/irrigation/recent-actuations). */
  irrigationActuations?: IrrigationActuation[];
  /** Opens the single conditional-policy editor for a selected policy row. */
  onOpenPolicyEditor?: (valve: ValveSummary, schedule?: ValveSchedule) => void;
}

type DialogKind = 'open' | 'schedule' | 'settings' | 'service';

const valvesFetcher = fetchValveReading;
// The session's SWR cache outlives a panel remount and is replaced on a session change.
const openFollowUps = new WeakMap<Cache, Map<string, Promise<void>>>();

// A refused Resume on a conditional valve whose clear is not confirmed gets its own explanation;
// every other failure keeps the generic actionFailed.
function actionErrorKey(error: unknown): 'resumeRefusedClearPending' | 'actionFailed' {
  const code = error && typeof error === 'object' ? (error as { code?: unknown }).code : undefined;
  return code === 'conditional_readiness_pending' ? 'resumeRefusedClearPending' : 'actionFailed';
}

export const ValveControlPanel: React.FC<ValveControlPanelProps> = ({ onUpdate, canWrite, batteryByEui, irrigationActuations, onOpenPolicyEditor }) => {
  const { t } = useTranslation('valves');
  const sessionFence = useSessionFence();
  const { cache } = useSWRConfig();
  const { t: tc } = useTranslation('common');

  const { data: valves, error, mutate } = useSWR<ValveSummary[]>('/api/valves', valvesFetcher, {
    refreshInterval: 10_000,
    revalidateOnFocus: true,
  });

  const [, refreshClock] = useState(0);
  const nowMs = Date.now();
  // Each opening is a new object, so a late completion can tell its own dialog from a newer one.
  const [dialog, setDialog] = useState<{ eui: string; kind: DialogKind } | null>(null);
  const openInFlight = useRef(new Set<string>());
  const [actionBusyEui, setActionBusyEui] = useState<string | null>(null);
  const [actionError, setActionError] = useState<string | null>(null);
  const [cancelNotice, setCancelNotice] = useState<{ name: string; result: ValveCancelResult } | null>(null);

  const hasLiveValve = useMemo(
    () => (valves ?? []).some((v) => {
      const state = deriveValveGlyphState(v, nowMs, irrigationActuations).state;
      return state === 'open' || state === 'pending';
    }),
    [valves, nowMs, irrigationActuations],
  );

  useEffect(() => {
    if (!hasLiveValve) return;
    const id = setInterval(() => refreshClock(tick => tick + 1), 1_000);
    return () => clearInterval(id);
  }, [hasLiveValve]);

  const selectedValve = useMemo(
    () => (valves ?? []).find((v) => v.deviceEui === dialog?.eui) ?? null,
    [valves, dialog],
  );

  // Opening what is already open keeps its object, so its own completion still closes it.
  const openDialog = (eui: string, kind: DialogKind) => setDialog((current) => (
    current?.eui === eui && current.kind === kind ? current : { eui, kind }
  ));

  const closeDialog = () => setDialog((current) => (current === dialog ? null : current));

  const refresh = async () => {
    await mutate();
    onUpdate();
  };

  // Deliberately not routed through runAction: that helper swallows the error
  // into the panel's own banner, and EditableName needs the rejection so it can
  // show the route's reason under the input.
  const handleRename = async (eui: string, nextName: string) => {
    await devicesAPI.rename(eui, nextName);
    // Not awaited, the way the eight cards call onUpdate?.(): the rename has
    // already committed by now, and EditableName renders a rejection as an
    // error line under the input. Awaiting here would tell the operator the
    // name could not be saved because the list could not be reloaded.
    refresh().catch((err) => console.warn('Failed to refresh the valve list after a rename', err));
  };

  // No answer is not "not sent": an open may have reached the valve. Say so, keep opening
  // held on this valve until the next reading (requested now) or one minute, and close the
  // dialog so a second press cannot send a second open unseen.
  const reportUnknownOpen = () => {
    setCancelNotice(null);
    setActionError(t('commandNoAnswer.open'));
    mutate().catch((refreshErr) => console.warn('Failed to refresh the valve list after an unanswered open', refreshErr));
  };

  // Settles with the command alone, so the dialog is locked no longer than the request.
  const handleOpenSubmit = async (minutes: number): Promise<ValveOpenFollowUp | void> => {
    if (!selectedValve) return;
    const { deviceEui } = selectedValve;
    // A dialog that was already open when another surface's open timed out must not send.
    if (isValveOpenHeld(deviceEui)) { reportUnknownOpen(); return; }
    // One open per valve at a time, whichever dialog instance asks.
    if (openInFlight.current.has(deviceEui)) throw new Error('An open command for this valve is still in flight');
    openInFlight.current.add(deviceEui);
    try {
      await devicesAPI.controlValve(deviceEui, { action: 'OPEN_FOR_DURATION', duration_seconds: minutes * 60 });
    } catch (err) {
      if (!isUnknownValveOutcome(err)) throw err;
      // The API starts the hold on a timeout; doing it here as well keeps the panel right
      // when the API layer is replaced (tests) and costs nothing when it is not.
      if (isNoAnswerTimeout(err)) holdValveOpen(deviceEui);
      reportUnknownOpen();
      return;
    } finally {
      openInFlight.current.delete(deviceEui);
    }
    return () => queueOpenFollowUp(deviceEui, minutes);
  };

  // The open command already succeeded at this point. Neither a failed save of the "remember
  // this duration" preference nor a failed reload is an open failure, and neither touches a
  // dialog. One valve's follow-ups run in order, so an older duration cannot be saved last.
  const queueOpenFollowUp = (deviceEui: string, minutes: number) => {
    const followUps = openFollowUps.get(cache) ?? new Map<string, Promise<void>>();
    openFollowUps.set(cache, followUps);
    const previous = followUps.get(deviceEui) ?? Promise.resolve();
    const next = previous.then(async () => {
      try {
        // #378: a second write after an await; skip it if the session ended.
        sessionFence();
        await valvesAPI.updateSettings(deviceEui, { defaultOpenMinutes: minutes });
      } catch (err) {
        console.warn('Failed to save the default open-minutes preference', err);
      }
      try {
        await refresh();
      } catch (err) {
        console.warn('Failed to refresh the valve list after an open', err);
      }
    }).finally(() => {
      if (followUps.get(deviceEui) === next) followUps.delete(deviceEui);
    });
    followUps.set(deviceEui, next);
  };

  // A cancel reports its outcome and flush collateral (D19/Q01 = (a)); a handed-off or
  // uncertain outcome arrives as a 409/503 whose body says so, and is shown as that outcome,
  // not as a generic failure. The cancel goes out unnamed, and is retried once naming a freshly
  // read run only after a 409 ambiguous_actuation (V9); a refusal without an outcome shows the
  // gateway's message.
  const handleCancel = async (valve: ValveSummary) => {
    setActionBusyEui(valve.deviceEui);
    setActionError(null);
    setCancelNotice(null);
    try {
      const result = await cancelIrrigationWithAmbiguityRetry(valve.deviceEui);
      if (result) setCancelNotice({ name: valve.name, result });
      await refresh();
    } catch (err) {
      const result = valveCancelResultFromError(err);
      if (result) {
        setCancelNotice({ name: valve.name, result });
        refresh().catch((refreshErr) => console.warn('Failed to refresh the valve list after a cancel', refreshErr));
      } else {
        setActionError(valveCancelRefusalMessage(err) ?? t('actionFailed'));
      }
    } finally {
      setActionBusyEui(null);
    }
  };

  const runAction = async (eui: string, action: () => Promise<unknown>) => {
    setActionBusyEui(eui);
    setActionError(null);
    setCancelNotice(null);
    try {
      await action();
      await refresh();
    } catch (error) {
      setActionError(t(actionErrorKey(error)));
    } finally {
      setActionBusyEui(null);
    }
  };

  const dialogs = selectedValve && (
    <>
      <ValveOpenDialog
        key={`open-${selectedValve.deviceEui}`}
        valve={selectedValve}
        open={dialog?.kind === 'open'}
        onClose={closeDialog}
        onSubmit={handleOpenSubmit}
      />
      <ValveScheduleDialog
        key={`schedule-${selectedValve.deviceEui}`}
        valve={selectedValve}
        open={dialog?.kind === 'schedule'}
        onClose={closeDialog}
        onChanged={refresh}
        onOpenPolicyEditor={schedule => {
          if (selectedValve) onOpenPolicyEditor?.(selectedValve, schedule);
          closeDialog();
        }}
      />
      <ValveSettingsDialog
        key={`settings-${selectedValve.deviceEui}`}
        valve={selectedValve}
        open={dialog?.kind === 'settings'}
        onClose={closeDialog}
        onChanged={refresh}
      />
      {/* E1: subordinate to the panel, no independent entry point -- reached only via
          ValveTile's overflow menu (see onService below). */}
      <ValveServiceDialog
        key={`service-${selectedValve.deviceEui}`}
        valve={selectedValve}
        open={dialog?.kind === 'service'}
        onClose={closeDialog}
        onChanged={refresh}
      />
    </>
  );

  return (
    <section className="rounded-xl border border-[var(--border)] bg-[var(--surface)] p-4">
      <div className="flex items-center justify-between gap-3">
        <h2 className="text-base font-semibold text-[var(--text)]">{t('title')}</h2>
        <ValveControlHelp label={t('scheduleHelpLabel')}>{t('scheduleHelp')}</ValveControlHelp>
      </div>

      {cancelNotice && <ValveCancelOutcome valveName={cancelNotice.name} result={cancelNotice.result} />}

      {actionError && (
        <p className="mt-3 rounded-lg border border-[var(--warn-border)] bg-[var(--warn-bg)] px-3 py-2 text-xs text-[var(--warn-text)]">
          {actionError}
        </p>
      )}

      {!valves && !error && (
        <p className="mt-4 text-sm text-[var(--text-tertiary)]">{tc('loading')}</p>
      )}

      {error && (
        <div className="mt-4 flex items-center gap-3 text-sm text-[var(--warn-text)]">
          <span>{t('loadFailed')}</span>
          <button
            type="button"
            onClick={() => mutate()}
            className="rounded-lg border border-[var(--border)] bg-[var(--card)] px-3 py-1.5 text-xs font-semibold text-[var(--text)] transition-colors hover:bg-[var(--secondary-bg)]"
          >
            {tc('retry')}
          </button>
        </div>
      )}

      {valves && valves.length === 0 && (
        <p className="mt-4 text-sm text-[var(--text-tertiary)]">{t('empty')}</p>
      )}

      {valves && valves.length > 0 && (
        <div className="mt-4 grid grid-cols-1 gap-4 md:grid-cols-2 lg:grid-cols-3">
          {valves.map((valve) => (
            <ValveTile
              key={valve.deviceEui}
              valve={valve}
              runs={irrigationActuations}
              nowMs={nowMs}
              busy={actionBusyEui === valve.deviceEui}
              onOpen={() => openDialog(valve.deviceEui, 'open')}
              onSchedule={() => openDialog(valve.deviceEui, 'schedule')}
              onSettings={() => openDialog(valve.deviceEui, 'settings')}
              onService={() => openDialog(valve.deviceEui, 'service')}
              onCancel={() => handleCancel(valve)}
              onSkipToday={() => runAction(valve.deviceEui, () => valvesAPI.setSchedulerStatus(valve.deviceEui, 'SKIP_TODAY'))}
              onPause={() => runAction(valve.deviceEui, () => valvesAPI.setSchedulerStatus(valve.deviceEui, 'DEACTIVATED'))}
              onResume={() => runAction(valve.deviceEui, () => valvesAPI.setSchedulerStatus(valve.deviceEui, 'ACTIVE'))}
              onResend={() => runAction(valve.deviceEui, () => valvesAPI.resendPlan(valve.deviceEui))}
              onDelete={() => runAction(valve.deviceEui, () => devicesAPI.remove(valve.deviceEui))}
              canEdit={canWrite}
              onRename={(nextName: string) => handleRename(valve.deviceEui, nextName)}
              batteryPercent={batteryByEui?.get(valve.deviceEui)?.batPct}
              batteryVoltage={batteryByEui?.get(valve.deviceEui)?.batV}
            />
          ))}
        </div>
      )}

      {/* Saved schedules are a plan for the whole holding, not a per-valve detail: the farmer
          should see every valve's programme at once rather than opening each tile in turn.
          Rows deep-link into the per-valve dialog for editing. */}
      {valves && valves.length > 0 && (
        <ValveScheduleOverview
          valves={valves}
          onOpenValve={(valve) => openDialog(valve.deviceEui, 'schedule')}
          onOpenPolicyEditor={(valve, schedule) => onOpenPolicyEditor?.(valve, schedule)}
        />
      )}

      {dialogs}
    </section>
  );
};

export default ValveControlPanel;
