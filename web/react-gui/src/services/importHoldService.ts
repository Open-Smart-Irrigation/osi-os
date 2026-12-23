import axios from 'axios';
import { api } from './api';

/**
 * The hold on a gateway whose data was moved to a new card (Item 14, DESIGN.md
 * §6.2–6.3 and §10.4). While it is held, the gateway starts no watering, uses no
 * radio and answers every write except sign-in and the confirmation with 409.
 */

export type ImportHoldScheduleKind = 'weekly' | 'once' | 'trigger' | 'conditional';
export type ImportHoldOpeningState = 'pending' | 'running' | 'uncertain';

export interface ImportHoldSchedule {
  /** null when the gateway sent a kind this GUI does not know. */
  kind: ImportHoldScheduleKind | null;
  /** null when the gateway did not say; never shown as "off". */
  enabled: boolean | null;
  deviceEui: string | null;
  deviceName: string | null;
  zoneName: string | null;
  label: string | null;
  weekdaysMask: number | null;
  startTime: string | null;
  fireAt: string | null;
  /** One-time entries only: `PENDING` still opens; `FIRED`, `SKIPPED` and `CANCELLED` are over. */
  onceState: string | null;
  durationMinutes: number | null;
  timezone: string | null;
}

export interface ImportHoldOpening {
  state: ImportHoldOpeningState;
  /** The gateway's own state word, e.g. `PENDING_OBSERVATION`. */
  rawState: string | null;
  conditional: boolean;
  deviceEui: string | null;
  deviceName: string | null;
  zoneName: string | null;
  at: string | null;
  durationMinutes: number | null;
}

export interface ImportHoldQueuedItem {
  deviceEui: string | null;
  deviceName: string | null;
  /** Why the frame was queued, e.g. `WEEKDAY_PLAN`; null for a plain downlink. */
  purpose: string | null;
  fPort: number | null;
  queuedAt: string | null;
}

export interface ImportHoldValveException {
  kind: string | null;
  deviceEui: string | null;
  deviceName: string | null;
  recordedBy: string | null;
  approvedBy: string | null;
  recordedAt: string | null;
}

/** A list the gateway did not send is null, so the page cannot show it as empty. */
export interface ImportHoldLists {
  digest: string | null;
  schedules: ImportHoldSchedule[] | null;
  pendingOpenings: ImportHoldOpening[] | null;
  queuedDownlinks: ImportHoldQueuedItem[] | null;
  queuedSchedulePushes: ImportHoldQueuedItem[] | null;
  valveExceptions: ImportHoldValveException[] | null;
  unsafeReasons: string[];
}

export interface ImportHoldConfirmation {
  confirmedAt: string | null;
  clock: string | null;
}

export type ImportHoldStatus =
  | { held: false }
  | ({
    held: true;
    neverLinked: boolean;
    /** Set in this browser after a successful confirmation, until the next answer of the gateway. */
    confirmation?: ImportHoldConfirmation;
  } & ImportHoldLists);

export type ImportConfirmResult =
  | { outcome: 'confirmed'; confirmation: ImportHoldConfirmation }
  /** `lists` is set when the refusal carried a new list with its digest. */
  | { outcome: 'refused'; code: string; lists: ImportHoldLists | null }
  | { outcome: 'forbidden' }
  /** No answer, or a proxy's 502–504 for it: the gateway may have confirmed and be restarting already. */
  | { outcome: 'no_answer' };

type Row = Record<string, unknown>;

function isRow(value: unknown): value is Row {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}

/** Reads a field in either spelling the edge uses. */
function field(row: Row, camel: string): unknown {
  return row[camel] ?? row[camel.replace(/[A-Z]/g, (letter) => `_${letter.toLowerCase()}`)];
}

function text(value: unknown): string | null {
  return typeof value === 'string' && value.trim() !== '' ? value.trim() : null;
}

function firstText(row: Row, ...names: string[]): string | null {
  for (const name of names) {
    const value = text(field(row, name));
    if (value !== null) return value;
  }
  return null;
}

function num(value: unknown): number | null {
  return typeof value === 'number' && Number.isFinite(value) ? value : null;
}

function flag(value: unknown): boolean | null {
  if (typeof value === 'boolean') return value;
  if (value === 1) return true;
  if (value === 0) return false;
  return null;
}

/** SQLite's `YYYY-MM-DD HH:MM:SS` is UTC, but browsers would read it as local time. */
function instant(value: string | null): string | null {
  return value !== null && /^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}(\.\d+)?$/.test(value)
    ? `${value.replace(' ', 'T')}Z`
    : value;
}

function device(row: Row): { deviceEui: string | null; deviceName: string | null } {
  return {
    deviceEui: firstText(row, 'deviceEui', 'deveui')?.toUpperCase() ?? null,
    deviceName: firstText(row, 'deviceName'),
  };
}

const SCHEDULE_KINDS: ReadonlySet<string> = new Set(['weekly', 'once', 'trigger', 'conditional']);

function toSchedule(row: Row): ImportHoldSchedule {
  const kind = firstText(row, 'kind')?.toLowerCase() ?? '';
  return {
    ...device(row),
    kind: SCHEDULE_KINDS.has(kind) ? kind as ImportHoldScheduleKind : null,
    enabled: flag(field(row, 'enabled')),
    zoneName: firstText(row, 'zoneName'),
    label: firstText(row, 'label'),
    weekdaysMask: num(field(row, 'weekdaysMask')),
    startTime: firstText(row, 'startTime'),
    fireAt: instant(firstText(row, 'fireAt')),
    onceState: firstText(row, 'onceState'),
    durationMinutes: num(field(row, 'durationMinutes')),
    timezone: firstText(row, 'timezone'),
  };
}

// Anything not listed counts as uncertain: an unknown state is not a harmless one.
const OPENING_STATES: Readonly<Partial<Record<string, ImportHoldOpeningState>>> = {
  PENDING: 'pending',
  CLAIMED: 'pending',
  RESERVED: 'pending',
  PENDING_OBSERVATION: 'pending',
  RUNNING: 'running',
  OBSERVED_RUNNING: 'running',
};

function toOpening(row: Row): ImportHoldOpening {
  const rawState = firstText(row, 'state', 'reconciliationState');
  const kind = firstText(row, 'kind', 'source')?.toLowerCase();
  return {
    ...device(row),
    state: OPENING_STATES[rawState?.toUpperCase() ?? ''] ?? 'uncertain',
    rawState,
    conditional: flag(field(row, 'conditional')) === true || kind === 'conditional',
    zoneName: firstText(row, 'zoneName'),
    at: instant(firstText(row, 'at', 'dueAt', 'commandedAt', 'fireAt')),
    durationMinutes: num(field(row, 'durationMinutes')),
  };
}

function toQueuedItem(row: Row): ImportHoldQueuedItem {
  return {
    ...device(row),
    purpose: firstText(row, 'purpose'),
    fPort: num(row.fPort ?? row.fport ?? row.f_port),
    queuedAt: instant(firstText(row, 'queuedAt', 'createdAt')),
  };
}

function toException(row: Row): ImportHoldValveException {
  return {
    ...device(row),
    kind: firstText(row, 'kind'),
    recordedBy: firstText(row, 'recordedBy'),
    approvedBy: firstText(row, 'approvedBy'),
    recordedAt: instant(firstText(row, 'recordedAt')),
  };
}

/** An entry of an unexpected type stays in the list as an empty row instead of disappearing. */
function list<T>(value: unknown, convert: (row: Row) => T): T[] | null {
  return Array.isArray(value) ? value.map((entry) => convert(isRow(entry) ? entry : {})) : null;
}

function toLists(body: Row): ImportHoldLists {
  const reasons = field(body, 'unsafeReasons');
  return {
    digest: firstText(body, 'digest'),
    schedules: list(field(body, 'schedules'), toSchedule),
    pendingOpenings: list(field(body, 'pendingOpenings'), toOpening),
    queuedDownlinks: list(field(body, 'queuedDownlinks'), toQueuedItem),
    queuedSchedulePushes: list(field(body, 'queuedSchedulePushes'), toQueuedItem),
    valveExceptions: list(field(body, 'valveExceptions'), toException),
    unsafeReasons: Array.isArray(reasons)
      ? reasons.filter((reason): reason is string => typeof reason === 'string' && reason !== '')
      : [],
  };
}

export const importHoldAPI = {
  /** A gateway without this route (0.9) has no hold, so its 404 means "not held". */
  get: async (): Promise<ImportHoldStatus> => {
    try {
      const { data } = await api.get<unknown>('/api/system/import');
      if (!isRow(data) || data.held !== true) return { held: false };
      return { held: true, neverLinked: flag(field(data, 'neverLinked')) === true, ...toLists(data) };
    } catch (error) {
      if (axios.isAxiosError(error) && error.response?.status === 404) return { held: false };
      throw error;
    }
  },

  /** Every expected answer is a value; only a session that ended (401) is thrown. */
  confirm: async (digest: string, oldCardRetired: boolean): Promise<ImportConfirmResult> => {
    try {
      const { data } = await api.post<unknown>('/api/system/import/confirm', {
        old_card_retired: oldCardRetired,
        digest,
      });
      const body = isRow(data) ? data : {};
      return {
        outcome: 'confirmed',
        confirmation: { confirmedAt: firstText(body, 'confirmedAt'), clock: firstText(body, 'clock') },
      };
    } catch (error) {
      if (!axios.isAxiosError<unknown>(error)) throw error;
      if (!error.response) {
        // The session ended while the request was under way; the sign-in page takes over.
        if (axios.isCancel(error)) throw error;
        return { outcome: 'no_answer' };
      }
      const { status, data } = error.response;
      if (status === 401) throw error;
      if (status === 403) return { outcome: 'forbidden' };
      if (status === 502 || status === 503 || status === 504) return { outcome: 'no_answer' };
      const body = isRow(data) ? data : {};
      const lists = toLists(body);
      return {
        outcome: 'refused',
        code: status === 409 ? firstText(body, 'reason', 'error', 'code') ?? 'internal_error' : 'internal_error',
        lists: lists.digest !== null ? lists : null,
      };
    }
  },
};
