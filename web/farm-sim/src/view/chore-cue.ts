import type {LogEvent} from '../core/log';
import type {TileRef, ViewModel} from '../core/types';
import {isClose, tileAt} from '../input/mapping';

type Chore = Exclude<ViewModel['player']['activity'], 'idle' | 'walk'> | 'tap';
export type ChoreCue = {kind: Chore; target: TileRef; player: TileRef; started: number};
export const CUE_MS = 500;

/** A fast pour may finish between two renders. Match the command to its result
 * in the log or world delta before showing the corresponding stroke. */
export function completedChore(before: ViewModel, after: ViewModel, events: readonly LogEvent[],
  tapChanged: boolean, started: number): ChoreCue | undefined {
  for (const event of events) {
    let kind: Chore | undefined;
    if (event.type === 'harvest') {
      return {kind: 'harvest', target: event.payload.tile, player: after.player.at, started};
    }
    if (event.type !== 'command') continue;
    const {cmd} = event.payload;
    if (cmd.kind !== 'useTool' && cmd.kind !== 'interact') continue;
    const tile = tileAt(after.map, cmd.tile);
    if (!tile || !isClose(after.player.at, cmd.tile)) continue;
    if (cmd.kind === 'interact') {
      if ((tile.feature === 'pump' || tile.feature === 'well') && after.today.pumpStrokes > before.today.pumpStrokes) kind = 'pump';
      if (tile.feature === 'tank' && tapChanged) kind = 'tap';
    } else if (cmd.tool === 'can' && tile.bed && after.hud.canLiters < before.hud.canLiters) kind = 'pour';
    else if (cmd.tool === 'hoe' && tile.terrain === 'tilled' && tileAt(before.map, cmd.tile)?.terrain !== 'tilled') kind = 'hoe';
    else if (tile.feature === 'shared-well' && after.today.carryTrips > before.today.carryTrips) kind = 'carry';
    if (kind) return {kind, target: cmd.tile, player: after.player.at, started};
  }
}
