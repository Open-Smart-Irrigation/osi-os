export type StoryBeat = 'tank' | 'seedling' | 'crate' | 'route' | 'scale' | 'other-row' | 'well' | 'repair';
export type StoryPlace = 'farm' | 'mara' | 'counter';

export interface StoryOpening {
  filled: boolean;
  watered: boolean;
  picked: boolean;
  visitedCounter: boolean;
  tendedSecondRow: boolean;
}
