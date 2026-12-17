import type {MorningDecision} from './water-notes';
import type {LogEvent} from '../core/log';
import {BED_A_ZONE} from '../core/map';
import {DAY_MS, HOUR_MS, localDate, localDayStart, localHour} from '../core/time';
import {tileFoot, type ViewSize} from '../view/camera';
import type {TileRef, ViewModel} from '../core/types';

export function clockLabel(hour: number): string {
  const minutes = Math.floor(hour * 60 + 1e-8);
  return String(Math.floor(minutes / 60)).padStart(2, '0') + ':' + String(minutes % 60).padStart(2, '0');
}

export const sampleTime = (at: number) => clockLabel(localHour(at));

export type LeafChecks = {rolledAt: string; openedAt?: string};

export function observeLeaves(vm: ViewModel, tile: TileRef, frame: {originX: number; originY: number; view: ViewSize},
  seen?: LeafChecks): LeafChecks | undefined {
  const foot = tileFoot(tile);
  if (foot.x < frame.originX || foot.x >= frame.originX + frame.view.width
    || foot.y < frame.originY || foot.y >= frame.originY + frame.view.height) return seen;
  const plant = vm.plants.find(p => p.at.x === tile.x && p.at.y === tile.y);
  if (!seen && plant?.stress === 'rolling') return {rolledAt: clockLabel(vm.sky.hour)};
  if (seen && !seen.openedAt && plant?.stress === 'turgid') return {...seen, openedAt: clockLabel(vm.sky.hour)};
  return seen;
}

type ValveRun = {id: string; at: number; openedAt?: number; trigger: string; outcome?: string; sawFlow?: boolean;
  deliveredLiters?: number; dryTank?: boolean};

function delivery(run: ValveRun, vm?: ViewModel) {
  if (run.outcome) return run.outcome;
  if (!run.openedAt) return 'Command pending · awaiting valve observation';
  if (vm?.valve === 'closing') return 'Close requested · awaiting close observation';
  if (vm?.dripLine.some(segment => segment.wet)) return 'Flow confirmed at bed A';
  return 'Valve opened · awaiting water at bed A';
}

/** Match observations by expectation. A manual run can follow the morning evaluation on the same day. */
export class ValveNotes {
  private current?: ValveRun;
  private trigger?: ValveRun;
  deepRunAt?: number;

  receive(events: readonly LogEvent[], deepSampleAt?: number) {
    for (const event of events) {
      if (event.type !== 'irrigation' && event.type !== 'cutoff') continue;
      const p = event.payload;
      if (p.zoneId !== BED_A_ZONE) continue;
      if (p.kind === 'commanded') {
        this.current = {id: p.expectationId, at: p.at, trigger: p.trigger};
        if (p.trigger === 'trigger_based') this.trigger = this.current;
        continue;
      }
      const run = [this.current, this.trigger].find(row => row?.id === p.expectationId);
      if (!run) continue;
      if (p.kind === 'opened') {
        run.openedAt = p.at;
        if (run.trigger === 'trigger_based' && deepSampleAt !== undefined && run.at > deepSampleAt) this.deepRunAt ??= p.at;
      } else if (p.kind === 'closed') {
        run.deliveredLiters = p.deliveredLiters ?? run.deliveredLiters;
        const status = p.status === 'COMPLETED' ? 'Run complete' : 'Run cancelled';
        run.outcome = status + (run.sawFlow ? ' · flow observed' : run.openedAt ? ' · valve opened' : '');
        if (p.deliveredLiters !== undefined) run.outcome += ' · ' + p.deliveredLiters + ' L delivered';
        else if (p.grossLiters !== null) run.outcome += ' · estimated flow ' + p.grossLiters + ' L';
      } else {
        run.deliveredLiters = p.liters.delivered;
        run.dryTank = p.winner === 'cutoff';
        const reason = p.winner === 'cutoff' ? 'Dry-tank cutoff' : p.winner === 'operator' ? 'Operator close' : 'Run complete';
        run.outcome = reason + ' · ' + p.liters.delivered + ' L delivered';
      }
    }
  }

  currentNote(vm: ViewModel) {
    const run = this.current;
    if (!run) return;
    if (!run.outcome && run.openedAt && vm.dripLine.some(segment => segment.wet)) run.sawFlow = true;
    return localDate(run.at) + ' ' + sampleTime(run.at) + ' · ' + delivery(run, vm);
  }

  notes(vm: ViewModel, decision?: MorningDecision) {
    const valve = this.currentNote(vm);
    const run = this.trigger;
    if (!run || decision?.status !== 'started' || decision.at !== run.at) return {valve, morning: decision};
    const outcome = delivery(run, run === this.current ? vm : undefined);
    let summary: string;
    if (run.deliveredLiters === 0) {
      summary = run.dryTank ? 'The tank ran dry. No water reached the bed.' : 'No water reached the bed.';
    } else if (run.deliveredLiters !== undefined) {
      summary = `${run.deliveredLiters} L reached the bed${run.dryTank ? ' before the tank ran dry' : ''}.`;
    } else if (run.sawFlow) {
      summary = 'Water reached the bed. The amount hasn’t been confirmed.';
    } else {
      summary = run.outcome ? 'The run ended without a confirmed delivery.' : 'The phone requested water. Delivery hasn’t been confirmed yet.';
    }
    return {valve: run === this.current ? undefined : valve, morning: {...decision, summary, detail: decision.detail + ' · ' + outcome}};
  }
}

export type RainChoice = {at: number; forecast: number | null; rain: number | null; demand: number | null};
const reading = (value: unknown) => typeof value === 'number' && Number.isFinite(value) ? value : null;

export function rainChoice(data: unknown, date: string): RainChoice | undefined {
  const water = (data as {water?: Record<string, unknown>} | null)?.water;
  if (water?.todayDate !== date || typeof water.observedAt !== 'string') return;
  const at = Date.parse(water.observedAt);
  if (!Number.isFinite(at) || localDate(at) !== date) return;
  return {at, forecast: reading(water.next24hRainMm), rain: reading(water.rainTodayMm), demand: reading(water.waterNeededTodayMm)};
}

type Sample = {at: number; kpa: number};

/** Pick actual phone samples on opposite sides of the run. The after sample belongs to the following morning. */
export function deepComparison(data: unknown, openedAt: number) {
  if (!Array.isArray(data)) return;
  const morning = localDayStart(openedAt) + DAY_MS;
  let before: Sample | undefined, after: Sample | undefined;
  for (const row of data) {
    const kpa = reading(row?.value);
    const at = typeof row?.t === 'string' ? Date.parse(row.t) : NaN;
    if (kpa === null || !Number.isFinite(at)) continue;
    if (at <= openedAt && (!before || at > before.at)) before = {at, kpa};
    if (at >= morning + 5 * HOUR_MS && at < morning + 12 * HOUR_MS && (!after || at > after.at)) after = {at, kpa};
  }
  if (before && after) return [before, after].map(s => localDate(s.at) + ' ' + sampleTime(s.at) + ' · ' + s.kpa + ' kPa').join(' → ');
}
