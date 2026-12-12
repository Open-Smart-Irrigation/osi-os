import {MINUTE_MS} from './time';

export const STORY_KITS = Object.freeze([
  {id: 'soil', price: 6000, tier: 1},
  {id: 'weather', price: 11000, tier: 2},
  {id: 'valve', price: 22000, tier: 4},
] as const);

export type StoryKit = typeof STORY_KITS[number]['id'];
export type StoryInstallation =
  | Readonly<{kit: StoryKit; status: 'scheduled'; at: number}>
  | Readonly<{kit: StoryKit; status: 'failed'; at: number}>;
export type FailedInstallation = Readonly<{kit: StoryKit; at: number; reason: string}>;

export function nextInstallAt(at: number): number {
  const halfHour = 30 * MINUTE_MS;
  return (Math.floor(at / halfHour) + 1) * halfHour;
}
