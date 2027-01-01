import type {Save} from './core/types';

export type ReplaySource = 'file' | {savedPlace: string};

interface ReplayFileTarget {
  build: string;
  session(): number;
  load(save: Save, source: ReplaySource, isLatest: () => boolean): void | Promise<void>;
  fail(message: string): void;
}

export function createReplayFileLoader(target: ReplayFileTarget) {
  let latestSelection = 0;
  return async (file: Pick<File, 'text'>, source: ReplaySource = 'file') => {
    const selection = ++latestSelection;
    const session = target.session();
    const isLatest = () => selection === latestSelection;
    const isCurrent = () => isLatest() && session === target.session();
    try {
      const text = await file.text();
      if (!isCurrent()) return;
      const save = JSON.parse(text) as Save;
      if (save.header.build !== target.build) throw new Error('This replay was made with a different game build.');
      await target.load(save, source, isLatest);
    } catch (error) {
      if (!isCurrent()) return;
      target.fail(error instanceof Error ? error.message : 'The replay could not be loaded.');
    }
  };
}
