import {LABOUR} from '../core/labour';
import type {LogEvent} from '../core/log';
import {BED_A_ZONE} from '../core/map';
import {localDate, localHour} from '../core/time';
import type {ViewModel} from '../core/types';
import {round2} from '../core/units';
import {drawCanPour, fillContainer, pourIntoTank, type Container, WATER} from '../core/water';

export function tankDemandNote(liters: number | undefined): string | undefined {
  if (liters !== undefined) return `The next 06:00 soil check may ask for ${round2(liters)} L from the tank.`;
}

export function pumpNote(vm: ViewModel) {
  const {tankCapacityLiters, tankLiters, wellLiters} = vm.water;
  const room = round2(tankCapacityLiters - tankLiters);
  const stock = `Well ${wellLiters} L · Tank space ${room} L.`;
  if (['pour', 'pump', 'carry'].includes(vm.player.activity)) return stock + ' Finish the current chore first.';
  if (room <= 0) return stock + ' The tank is full.';
  if (wellLiters <= 0) return stock + ' The hand well is empty. Bring a jerrycan from the shared well to the east.';
  if (vm.player.energy < LABOUR.pumpEnergy) return stock + ` A stroke needs ${LABOUR.pumpEnergy} energy.`;
  return stock + ` Next stroke up to ${Math.min(WATER.pumpActionL, room, wellLiters)} L.`;
}

export function waterTransfer(vm: ViewModel, site: 'tank' | 'shared-well' | 'bed', tool: Container) {
  const state = {...vm.water, canLiters: vm.hud.canLiters, jerrycanLiters: vm.hud.jerrycanLiters};
  const carried = tool === 'can' ? state.canLiters : state.jerrycanLiters;
  const name = tool === 'can' ? 'Can' : 'Jerrycan';
  const stock = name + ' ' + carried + ' L';
  const room = round2(state.tankCapacityLiters - state.tankLiters);
  const unload = site === 'tank' && tool === 'jerrycan' && carried > 0 && room > 0;
  const label = unload ? 'Empty jerrycan' : site === 'bed' ? 'Water' : 'Fill ' + tool;
  const available = site === 'tank' ? stock + ' · Tank ' + state.tankLiters + ' L · Space ' + room + ' L' : stock;
  let reason: string | undefined;
  if (['carry', 'pump', 'pour'].includes(vm.player.activity)) reason = 'Finish the current chore';
  else if (site === 'bed' && !carried) reason = 'Can empty';
  else if (site === 'bed' && vm.player.energy < LABOUR.canPourEnergy) reason = 'Low energy';
  else if (site === 'shared-well' && vm.player.energy < LABOUR.carryEnergy) reason = 'Low energy';
  const liters = unload ? pourIntoTank(state, tool).liters : site === 'bed' ? drawCanPour(state).liters
    : fillContainer(state, tool, site).liters;
  if (!reason && !liters) reason = site === 'tank' && !state.tankLiters ? 'Tank empty' : name + ' full';
  const route = unload ? 'Jerrycan → tank' : site === 'bed' ? 'Can → square'
    : (site === 'tank' ? 'Tank' : 'Shared well') + ' → ' + tool;
  return {label, reason, stock: available, note: available + ' · ' + (reason ?? (route + ' ' + liters + ' L'))};
}

export type MorningDecision = {at: number; status: 'started' | 'skipped'; heading: string; detail: string; summary?: string};

/** The replay log carries OSI's evaluation row verbatim. A disabled schedule produces no row. */
export function morningDecision(events: readonly LogEvent[]): MorningDecision | undefined {
  for (let i = events.length - 1; i >= 0; i--) {
    const event = events[i];
    if (event.type !== 'trigger_evaluation') continue;
    const row = event.payload as Record<string, unknown>;
    if (row.zoneId !== BED_A_ZONE || (row.status !== 'started' && row.status !== 'skipped')) continue;
    const at = typeof row.evaluatedAt === 'string' ? Date.parse(row.evaluatedAt) : NaN;
    if (Math.floor(localHour(at) * 60) !== 360) continue;
    const heading = `${localDate(at)} 06:00 · OSI trigger ${row.status}`;
    const details: string[] = [];
    if (typeof row.metric === 'string') details.push(row.metric === 'SWT_1' ? 'SWT_1 · 20 cm' : row.metric === 'SWT_2' ? 'SWT_2 · 40 cm' : row.metric);
    if (typeof row.metric === 'string' && row.metric.startsWith('SWT_')) {
      details.push(typeof row.value === 'number' ? `Mean ${row.value.toFixed(1)} kPa` : 'Mean unavailable');
      if (typeof row.threshold === 'number') details.push(`threshold ${row.threshold} kPa`);
    }
    if (row.status === 'started' && typeof row.durationMinutes === 'number') details.push(`${row.durationMinutes} min`);
    if (typeof row.reason === 'string') details.push(row.reason.replace(/_/g, ' '));
    return {at, status: row.status, heading, detail: details.join(' · ')};
  }
}
