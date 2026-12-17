import type {TileRef, ViewModel} from '../core/types';

/** A sweep follows the squares the basket crossed, in hand order, even on sparse touch events. */
export function traceRipe(trail: TileRef[], from: TileRef, to: TileRef, plants: ViewModel['plants']) {
  const dx = to.x - from.x, dy = to.y - from.y;
  const steps = Math.max(1, Math.abs(dx), Math.abs(dy));
  for (let n = 0; n <= steps; n++) {
    const x = Math.round(from.x + dx * n / steps), y = Math.round(from.y + dy * n / steps);
    const plant = plants.find(p => p.at.x === x && p.at.y === y);
    if (plant && plant.ripeKg > 0 && !trail.some(at => at.x === x && at.y === y)) trail.push(plant.at);
  }
}
