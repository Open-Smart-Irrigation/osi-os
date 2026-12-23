import { useId, useState } from 'react';
import type { ReactNode } from 'react';
import { useTranslation } from 'react-i18next';
import { Link } from 'react-router-dom';

import { AppHeader } from '../components/AppHeader';
import { sortWeekdaysForDisplay, weekdaysFromMask } from '../components/farming/valves/valveState';
import { useAuth } from '../contexts/AuthContext';
import { useScope } from '../contexts/ScopeContext';
import { useImportHold } from '../hooks/useImportHold';
import {
  importHoldAPI,
  type ImportHoldOpening,
  type ImportHoldQueuedItem,
  type ImportHoldSchedule,
  type ImportHoldStatus,
  type ImportHoldValveException,
} from '../services/importHoldService';
import { Button, Chip, Surface } from '../ui-core';
import { useDateFormat } from '../utils/datetime';

type HeldStatus = Extract<ImportHoldStatus, { held: true }>;

/** DESIGN.md §6.3 and §10.4, and `not_held` from the route when the hold is already gone. */
const REFUSAL_CODES = [
  'list_changed',
  'old_card_not_retired',
  'water_pending',
  'valve_uncertain',
  'exception_unapproved',
  'clock_untrusted',
  'import_held',
  'not_held',
  'internal_error',
] as const;
type RefusalCode = (typeof REFUSAL_CODES)[number];

function isRefusalCode(code: string): code is RefusalCode {
  return (REFUSAL_CODES as readonly string[]).includes(code);
}

type Problem = { kind: 'refused'; code: string } | { kind: 'forbidden' } | { kind: 'no_answer' } | { kind: 'failed' };

function ListSection<T>({ title, items, empty, renderItem }: {
  title: string;
  items: T[] | null;
  empty: string;
  renderItem: (item: T) => ReactNode;
}) {
  const { t } = useTranslation('settings');
  return (
    <section aria-label={title}>
      <h3 className="text-lg font-bold text-[var(--text)]">
        {title}{items !== null && items.length > 0 ? ` (${items.length})` : ''}
      </h3>
      {items === null && (
        <p className="mt-2 text-sm font-semibold text-[var(--error-text)]">{t('importHold.listUnavailable')}</p>
      )}
      {items?.length === 0 && <p className="mt-2 text-sm text-[var(--text-secondary)]">{empty}</p>}
      {items !== null && items.length > 0 && (
        <ul className="mt-2 divide-y divide-[var(--border)]">
          {/* The rows have no id of their own and are replaced as a whole. */}
          {items.map((item, index) => <li key={index} className="py-3">{renderItem(item)}</li>)}
        </ul>
      )}
    </section>
  );
}

function Entry({ title, chips, details }: {
  title: string | null;
  chips?: ReactNode;
  details: Array<string | null | undefined>;
}) {
  const { t } = useTranslation('settings');
  const shown = details.filter((detail): detail is string => Boolean(detail));
  return (
    <>
      <div className="flex flex-wrap items-center gap-2">
        <span className="min-w-0 break-words font-semibold text-[var(--text)]">{title ?? t('importHold.unnamed')}</span>
        {chips}
      </div>
      {shown.length > 0 && (
        <p className="mt-1 break-words text-sm text-[var(--text-secondary)]">{shown.join(' · ')}</p>
      )}
    </>
  );
}

function deviceText(item: { deviceEui: string | null; deviceName: string | null }): string | null {
  if (item.deviceName && item.deviceEui) return `${item.deviceName} (${item.deviceEui})`;
  return item.deviceName ?? item.deviceEui;
}

function HeldLists({ status }: { status: HeldStatus }) {
  const { t } = useTranslation(['settings', 'valves']);
  const dates = useDateFormat();
  // A time that cannot be parsed is shown as the gateway sent it.
  const when = (value: string | null) => value === null ? null : dates.dateTime(value) ?? value;
  const minutes = (value: number | null) => value === null ? null : t('importHold.minutes', { minutes: Number(value.toFixed(1)) });

  const weekdays = (mask: number | null) => mask === null ? null : sortWeekdaysForDisplay(weekdaysFromMask(mask))
    .map((day) => t(`valves:weekdays.${day as 0 | 1 | 2 | 3 | 4 | 5 | 6}`))
    .join(' ');

  const renderSchedule = (schedule: ImportHoldSchedule) => {
    const target = deviceText(schedule) ?? schedule.zoneName;
    // A trigger-based entry belongs to a zone; its label is only the metric, e.g. `SWT_AVG`.
    const title = (schedule.kind === 'trigger' ? target : null) ?? schedule.label ?? target;
    const finished = schedule.kind === 'once' && schedule.onceState !== null && schedule.onceState !== 'PENDING';
    return (
      <Entry
        title={title}
        chips={<>
          <Chip>{t(`importHold.scheduleKind.${schedule.kind ?? 'unknown'}`)}</Chip>
          {schedule.enabled === null
            ? <Chip tone="warn">{t('importHold.enabledUnknown')}</Chip>
            : <Chip tone={schedule.enabled && !finished ? 'warn' : 'neutral'}>
              {t(schedule.enabled ? 'importHold.enabled' : 'importHold.disabled')}
            </Chip>}
        </>}
        details={[
          schedule.label === title ? null : schedule.label,
          target === title ? null : target,
          schedule.zoneName === title || schedule.zoneName === target ? null : schedule.zoneName,
          weekdays(schedule.weekdaysMask),
          schedule.startTime,
          when(schedule.fireAt),
          schedule.onceState,
          minutes(schedule.durationMinutes),
          schedule.timezone,
        ]}
      />
    );
  };

  const renderOpening = (opening: ImportHoldOpening) => (
    <Entry
      title={deviceText(opening) ?? opening.zoneName}
      chips={<>
        <Chip tone="error">{t(`importHold.openingState.${opening.state}`)}</Chip>
        {opening.conditional && <Chip>{t('importHold.scheduleKind.conditional')}</Chip>}
      </>}
      details={[
        deviceText(opening) ? opening.zoneName : null,
        when(opening.at),
        minutes(opening.durationMinutes),
        opening.rawState,
      ]}
    />
  );

  const renderQueued = (item: ImportHoldQueuedItem) => (
    <Entry
      title={deviceText(item)}
      details={[
        item.purpose,
        item.fPort === null ? null : `FPort ${item.fPort}`,
        item.queuedAt && t('importHold.queuedAt', { time: when(item.queuedAt) }),
      ]}
    />
  );

  const renderException = (exception: ImportHoldValveException) => (
    <Entry
      title={deviceText(exception)}
      chips={<Chip tone="warn">
        {exception.kind === 'water_shut' ? t('importHold.waterShut') : exception.kind ?? t('importHold.scheduleKind.unknown')}
      </Chip>}
      details={[
        t('importHold.recordedBy', { name: exception.recordedBy ?? '—' }),
        exception.approvedBy ? t('importHold.approvedBy', { name: exception.approvedBy }) : t('importHold.notApproved'),
        t('importHold.recordedAt', { time: when(exception.recordedAt) ?? '—' }),
      ]}
    />
  );

  return (
    <Surface className="mt-6 space-y-6 p-5">
      <ListSection title={t('importHold.schedulesTitle')} empty={t('importHold.schedulesEmpty')}
        items={status.schedules} renderItem={renderSchedule} />
      <ListSection title={t('importHold.openingsTitle')} empty={t('importHold.openingsEmpty')}
        items={status.pendingOpenings} renderItem={renderOpening} />
      <ListSection title={t('importHold.downlinksTitle')} empty={t('importHold.downlinksEmpty')}
        items={status.queuedDownlinks} renderItem={renderQueued} />
      <ListSection title={t('importHold.pushesTitle')} empty={t('importHold.pushesEmpty')}
        items={status.queuedSchedulePushes} renderItem={renderQueued} />
      <ListSection title={t('importHold.exceptionsTitle')} empty={t('importHold.exceptionsEmpty')}
        items={status.valveExceptions} renderItem={renderException} />
    </Surface>
  );
}

function ConfirmSection({ status, onStatus, onReload }: {
  status: HeldStatus;
  onStatus: (next: HeldStatus) => void;
  onReload: () => Promise<unknown>;
}) {
  const { t } = useTranslation('settings');
  const { isAdmin, resolved } = useScope();
  const checkboxId = useId();
  // The tick counts only for the list it was set on, so any new digest clears it.
  const [tickedDigest, setTickedDigest] = useState<string | null>(null);
  const oldCardRetired = status.digest !== null && tickedDigest === status.digest;
  const [busy, setBusy] = useState(false);
  const [problem, setProblem] = useState<Problem | null>(null);

  const refusalText = (code: string) => isRefusalCode(code)
    ? t(`importHold.refusal.${code}`)
    : t('importHold.refusal.unknown', { code });

  const confirm = async () => {
    // The gate of the write itself, not only of the button.
    if (!isAdmin || !oldCardRetired || status.digest === null || busy) return;
    setBusy(true);
    setProblem(null);
    try {
      const result = await importHoldAPI.confirm(status.digest, oldCardRetired);
      if (result.outcome === 'confirmed') {
        onStatus({ ...status, confirmation: result.confirmation });
        return;
      }
      if (result.outcome === 'refused') {
        if (result.lists) onStatus({ ...status, ...result.lists });
        if (result.code === 'list_changed') {
          setTickedDigest(null);
          if (!result.lists) await onReload();
        }
        setProblem({ kind: 'refused', code: result.code });
        return;
      }
      setProblem({ kind: result.outcome });
    } catch {
      setProblem({ kind: 'failed' });
    } finally {
      setBusy(false);
    }
  };

  // Until the role is known nothing is claimed; ScopeStatusBanner reports a failed role request.
  if (!resolved) return null;

  const problemText = problem === null ? null
    : problem.kind === 'refused' ? refusalText(problem.code)
      : problem.kind === 'forbidden' ? t('importHold.adminOnly')
        : problem.kind === 'no_answer' ? t('importHold.noAnswer')
          : t('importHold.refusal.internal_error');

  return (
    <Surface className="mt-6 p-5">
      <h3 className="text-lg font-bold text-[var(--text)]">{t('importHold.confirmTitle')}</h3>
      {status.unsafeReasons.length > 0 && (
        <div className="mt-3 rounded-lg border border-[var(--warn-border)] bg-[var(--warn-bg)] px-4 py-3 text-sm text-[var(--warn-text)]">
          <p className="font-semibold">{t('importHold.unsafeTitle')}</p>
          <ul className="mt-2 list-disc space-y-1 pl-5">
            {status.unsafeReasons.map((code) => <li key={code}>{refusalText(code)}</li>)}
          </ul>
        </div>
      )}
      {status.neverLinked && (
        <p className="mt-3 text-sm text-[var(--text-secondary)]">{t('importHold.neverLinked')}</p>
      )}
      {!isAdmin ? (
        <p role="note" className="mt-3 rounded-lg border border-[var(--info-border)] bg-[var(--info-bg)] px-4 py-3 text-sm text-[var(--info-text)]">
          {t('importHold.adminOnly')}
        </p>
      ) : (
        <>
          <label htmlFor={checkboxId} className="mt-4 flex min-h-11 items-start gap-3 text-[var(--text)]">
            <input
              id={checkboxId}
              type="checkbox"
              className="mt-1 h-5 w-5 shrink-0"
              checked={oldCardRetired}
              disabled={busy || status.digest === null}
              onChange={(event) => setTickedDigest(event.target.checked ? status.digest : null)}
            />
            <span>{t('importHold.oldCardRetired')}</span>
          </label>
          {status.digest === null && (
            <p role="alert" className="mt-3 text-sm font-semibold text-[var(--error-text)]">{t('importHold.digestMissing')}</p>
          )}
          <Button
            className="mt-4 min-h-11 px-4 py-2"
            disabled={!oldCardRetired || status.digest === null || busy}
            onClick={() => void confirm()}
          >
            {busy ? t('importHold.confirming') : t('importHold.confirmButton')}
          </Button>
        </>
      )}
      {problemText && (
        // A missing answer is not a refusal: the gateway may be restarting as intended.
        <p
          role={problem?.kind === 'no_answer' ? 'status' : 'alert'}
          className={`mt-4 rounded-lg px-4 py-3 text-sm font-semibold ${problem?.kind === 'no_answer'
            ? 'bg-[var(--warn-bg)] text-[var(--warn-text)]'
            : 'bg-[var(--error-bg)] text-[var(--error-text)]'}`}
        >
          {problemText}
        </p>
      )}
    </Surface>
  );
}

/**
 * The review and confirmation after a card change (Item 14, DESIGN.md §6.3).
 * On purpose it has no timer, no countdown and no repeated alert.
 */
export function ImportHoldPage() {
  const { t } = useTranslation(['settings', 'accountLink']);
  const { username, logout } = useAuth();
  const { data, error, isValidating, mutate } = useImportHold();

  // Needed after the restart, so it stays on the page once confirmed. It quotes
  // the labels of the OSI Server page as that page shows them. A gateway that
  // was never linked has no waiting changes and no such button.
  const beforeSchedules = t('importHold.notice.beforeSchedules', {
    button: t('accountLink:sync.button'),
    done: t('accountLink:sync.successTitle'),
    counts: t('accountLink:sync.pending', { fetched: 0, queued: 0 }),
  });

  const reloadButton = (
    <Button variant="secondary" className="min-h-11 px-4 py-2" disabled={isValidating} onClick={() => void mutate()}>
      {t('importHold.reload')}
    </Button>
  );

  return (
    <div className="min-h-screen bg-[var(--bg)]">
      <AppHeader username={username} onLogout={logout} />
      <main className="mx-auto max-w-4xl px-4 py-6">
        <h2 className="text-2xl font-bold text-[var(--text)]">{t('importHold.title')}</h2>

        {data?.held && data.confirmation ? (
          <>
            <div role="status" className="mt-4 rounded-lg border border-[var(--success-border)] bg-[var(--success-bg)] px-4 py-4 font-semibold text-[var(--success-text)]">
              {t('importHold.confirmed')}
            </div>
            {!data.neverLinked && <p className="mt-4 text-[var(--text)]">{beforeSchedules}</p>}
          </>
        ) : (
          <>
            {Boolean(error) && (
              <div role="alert" className="mt-4 flex flex-wrap items-center gap-3 rounded-lg bg-[var(--error-bg)] px-4 py-3 text-[var(--error-text)]">
                <span>{t('importHold.loadError')}</span>
                {!data && reloadButton}
              </div>
            )}
            {!data && !error && <p className="mt-4 text-[var(--text-secondary)]">{t('importHold.loading')}</p>}
            {data && !data.held && (
              <p className="mt-4 text-[var(--text)]">
                {t('importHold.notHeld')}{' '}
                <Link to="/dashboard" className="underline">{t('backToDashboard')}</Link>
              </p>
            )}
            {data?.held && (
              <>
                <div className="mt-4 space-y-3 rounded-lg border border-[var(--warn-border)] bg-[var(--warn-bg)] px-4 py-4 text-[var(--warn-text)]">
                  <p>{t('importHold.notice.stored')}</p>
                  <p>{t('importHold.notice.restart')}</p>
                  {!data.neverLinked && <p>{beforeSchedules}</p>}
                  <p>{t('importHold.notice.noData')}</p>
                </div>
                <HeldLists status={data} />
                <div className="mt-4">{reloadButton}</div>
                <ConfirmSection
                  status={data}
                  onStatus={(next) => void mutate(next, { revalidate: false })}
                  onReload={() => mutate()}
                />
              </>
            )}
          </>
        )}
      </main>
    </div>
  );
}
