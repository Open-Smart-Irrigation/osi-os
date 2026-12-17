import {FARM_SITES} from '../core/map';
import type {TileRef, ViewModel} from '../core/types';

// The weighing table sits on the verge below bed A, clear of its supply hose.
export const WEIGH_TABLE = {x: FARM_SITES.firstBed.x + 1, y: FARM_SITES.firstBed.y + 1};
export const atWeighTable = (tile: TileRef) => tile.x === WEIGH_TABLE.x && tile.y === WEIGH_TABLE.y;
export const FIRST_BASKET_GRAMS = 100;

export function basketTarget(vm: Pick<ViewModel, 'daily'>): number {
  const best = vm.daily.reduce((grams, day) => Math.max(grams, Math.round(day.pickedKg * 1000)), 0);
  return Math.max(FIRST_BASKET_GRAMS, best + 1);
}
