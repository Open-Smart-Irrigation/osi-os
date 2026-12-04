export type StoryBeat = 'tank' | 'seedling' | 'crate' | 'route' | 'scale' | 'other-row' | 'well' | 'repair'
  | 'soil-phone' | 'soil-follow-up' | 'morning-started' | 'morning-skipped' | 'morning-hand';
export type StoryPlace = 'farm' | 'mara' | 'counter';

export interface StoryOpening {
  filled: boolean;
  watered: boolean;
  picked: boolean;
  visitedCounter: boolean;
  tendedSecondRow: boolean;
}
