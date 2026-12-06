import React, { useEffect, useRef, useState } from 'react';
import { useModalFocus } from '../../../hooks/useModalFocus';
import { useTranslation } from 'react-i18next';
import type { ValveSummary } from '../../../types/farming';
import { estimateLiters } from './valveState';
import { formatTime } from '../../../utils/datetime';
import { isValveOpenHeld, useValveOpenHeld } from '../../../services/valveCommandHold';
import { useConfirmSettle } from './useConfirmSettle';

/** What the dialog shows and bounds. A device without a valve-list row has no known time zone. */
export type ValveOpenTarget =
  Pick<ValveSummary, 'deviceEui' | 'name' | 'defaultOpenMinutes' | 'flowRateLpm'> & { timezone: string | null };

/** Work that follows an accepted command. It runs after the dialog is released and closed. */
export type ValveOpenFollowUp = () => void;

export interface ValveOpenDialogProps {
  valve: ValveOpenTarget;
  open: boolean;
  onClose: () => void;
  /** Settles with the command itself; anything later belongs in the returned follow-up. */
  onSubmit: (minutes: number) => Promise<ValveOpenFollowUp | void>;
}

const MIN_MINUTES = 1;
const MAX_MINUTES = 255;
const QUICK_CHIPS = [15, 30, 60];

/**
 * The line an operator reads before committing to moving water. It used to
 * pass `undefined` to `Intl`, which is the operating system's locale, not the
 * app language.
 */
function formatClosesAt(minutes: number, timeZone: string | null, language: string | undefined): string {
  const at = new Date(Date.now() + minutes * 60_000);
  return formatTime(at, language, timeZone ? { timeZone } : undefined) ?? '—';
}

export const ValveOpenDialog: React.FC<ValveOpenDialogProps> = ({ valve, open, onClose, onSubmit }) => {
  const { t, i18n } = useTranslation('valves');
  const { t: tc } = useTranslation('common');
  const [minutesInput, setMinutesInput] = useState(String(valve.defaultOpenMinutes ?? 5));
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const dialogRef = useRef<HTMLDivElement>(null);
  // State would let a second activation in the same batch through before the re-render.
  const submitting = useRef(false);

  useEffect(() => {
    if (open) {
      setMinutesInput(String(valve.defaultOpenMinutes ?? 5));
      setError(null);
    }
    // Reset the form whenever the dialog is (re-)opened for a valve.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open, valve.deviceEui]);

  // A command in flight cannot be taken back here, so leaving must not look like a cancel.
  const requestClose = () => { if (!submitting.current) onClose(); };
  useModalFocus(dialogRef, open, requestClose, 'input[type="number"]');
  const settle = useConfirmSettle(open ? valve.deviceEui : null);
  // An earlier open of this valve got no answer (from any surface): confirming stays
  // unavailable, also in a dialog that was already open when that happened.
  const openHeld = useValveOpenHeld(valve.deviceEui);

  if (!open) return null;

  const minutes = Number(minutesInput);
  const isValid = Number.isInteger(minutes) && minutes >= MIN_MINUTES && minutes <= MAX_MINUTES;
  const liters = isValid ? estimateLiters(valve.flowRateLpm, minutes) : null;
  const closesAtLabel = isValid ? formatClosesAt(minutes, valve.timezone, i18n?.language) : null;
  const titleId = `valve-open-title-${valve.deviceEui}`;

  const handleSubmit = async () => {
    if (!isValid || submitting.current || isValveOpenHeld(valve.deviceEui)) return;
    submitting.current = true;
    setBusy(true);
    setError(null);
    let followUp: ValveOpenFollowUp | void = undefined;
    try {
      followUp = await onSubmit(minutes);
    } catch {
      setError(t('openDialog.error'));
      return;
    } finally {
      submitting.current = false;
      setBusy(false);
    }
    onClose();
    if (typeof followUp === 'function') followUp();
  };

  return (
    <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/50 p-4" onClick={requestClose}>
      <div
        ref={dialogRef}
        tabIndex={-1}
        role="dialog"
        aria-modal="true"
        aria-labelledby={titleId}
        className="w-full max-w-sm rounded-xl border border-[var(--border)] bg-[var(--surface)] p-5 shadow-2xl"
        onClick={(event) => event.stopPropagation()}
      >
        <div className="flex items-start justify-between gap-3">
          <h2 id={titleId} className="text-lg font-semibold text-[var(--text)]">
            {t('openDialog.title', { name: valve.name })}
          </h2>
          <button
            type="button"
            onClick={requestClose}
            disabled={busy}
            aria-label={tc('close')}
            className="-mr-1 -mt-1 flex h-11 w-11 shrink-0 items-center justify-center rounded-lg text-xl leading-none text-[var(--text-tertiary)] transition-colors hover:bg-[var(--secondary-bg)] hover:text-[var(--text)] disabled:cursor-not-allowed disabled:opacity-60"
          >
            &times;
          </button>
        </div>

        <div className="mt-4 flex gap-2">
          {QUICK_CHIPS.map((chip) => (
            <button
              key={chip}
              type="button"
              onClick={() => setMinutesInput(String(chip))}
              disabled={busy}
              className={`flex min-h-[44px] flex-1 items-center justify-center rounded-lg border px-3 py-2 text-sm font-semibold transition-colors disabled:cursor-not-allowed disabled:opacity-60 ${
                minutes === chip
                  ? 'border-[var(--primary)] bg-[var(--primary)] text-[var(--on-primary)]'
                  : 'border-[var(--border)] bg-[var(--card)] text-[var(--text)] hover:bg-[var(--secondary-bg)]'
              }`}
            >
              {chip}
            </button>
          ))}
        </div>

        <div className="mt-3">
          <label htmlFor={`valve-open-minutes-${valve.deviceEui}`} className="text-xs font-semibold uppercase tracking-wide text-[var(--text-tertiary)]">
            {t('openDialog.custom')}
          </label>
          <input
            id={`valve-open-minutes-${valve.deviceEui}`}
            type="number"
            min={MIN_MINUTES}
            max={MAX_MINUTES}
            step={1}
            inputMode="numeric"
            value={minutesInput}
            disabled={busy}
            onChange={(event) => setMinutesInput(event.target.value)}
            className="mt-1 min-h-[44px] w-full rounded-lg border border-[var(--border)] bg-[var(--card)] px-3 py-2 text-sm text-[var(--text)]"
            aria-label={t('openDialog.duration')}
          />
          {!isValid && (
            <p className="mt-1 text-xs text-[var(--warn-text)]">{t('openDialog.durationHint')}</p>
          )}
        </div>

        {isValid && (
          <div className="mt-3 flex flex-wrap gap-x-3 gap-y-1 rounded-lg bg-[var(--card)] px-3 py-2 text-sm text-[var(--text-secondary)]">
            <span>{t('openDialog.summary', { time: closesAtLabel })}</span>
            {liters !== null && <span>{t('openDialog.liters', { liters })}</span>}
          </div>
        )}

        {openHeld && <p role="status" className="mt-3 text-sm text-[var(--warn-text)]">{t('commandNoAnswer.open')}</p>}
        {error && <p className="mt-3 text-sm text-[var(--warn-text)]">{error}</p>}

        <div className="mt-5 flex justify-end gap-2">
          <button
            type="button"
            onClick={requestClose}
            disabled={busy}
            className="min-h-[44px] rounded-lg border border-[var(--border)] bg-[var(--card)] px-4 py-2 text-sm font-semibold text-[var(--text)] transition-colors hover:bg-[var(--secondary-bg)] disabled:cursor-not-allowed disabled:opacity-60"
          >
            {t('cancel')}
          </button>
          <button
            type="button"
            onClick={event => { if (!settle.ignores(event)) void handleSubmit(); }}
            style={settle.style}
            disabled={!isValid || busy || openHeld}
            className="flex min-h-[44px] items-center gap-2 rounded-lg bg-[var(--primary)] px-4 py-2 text-sm font-semibold text-[var(--on-primary)] transition-colors hover:bg-[var(--primary-hover)] disabled:cursor-not-allowed disabled:opacity-60"
          >
            {busy && <div className="h-4 w-4 animate-spin rounded-full border-2 border-current border-t-transparent" />}
            {t('openDialog.confirm', { minutes: isValid ? minutes : minutesInput })}
          </button>
        </div>
      </div>
    </div>
  );
};

export default ValveOpenDialog;
