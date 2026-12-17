import type {TileRef, ToolId} from './types';
import type {StoryMarketCommand} from './story-market';
import type {StoryBeat, StoryPlace} from './story-scenes';

export type Command =
  | {kind: 'move'; dx: number; dy: number}
  | {kind: 'interact'; tile: TileRef}
  | {kind: 'useTool'; tool: ToolId; tile: TileRef}
  | {kind: 'sleep'}
  | {kind: 'phoneOpen'}
  | {kind: 'phoneClose'}
  | {kind: 'storyRead'; place: StoryPlace; beat: StoryBeat}
  | StoryMarketCommand
  // The dispatcher sets simNow and seq.
  | {kind: 'phoneRequest'; method: string; path: string; body: unknown; simNow: number; seq: number};
