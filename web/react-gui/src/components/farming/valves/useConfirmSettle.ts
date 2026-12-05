import { useEffect, useState, type CSSProperties, type MouseEvent } from 'react';

export const CONFIRM_SETTLE_MS = 500;
const UNSETTLED: CSSProperties = { pointerEvents: 'none' };

/**
 * The second half of a double tap can land on a confirmation that appeared under the finger.
 * For the first 500 ms after `shown` names a confirmation (the usual double-click interval),
 * pointer activations of it are ignored. Keyboard and assistive activation (click detail 0) is
 * never delayed: initial focus is not on the sending control, so a held key cannot reach it.
 */
export function useConfirmSettle(shown: string | null): {
  style: CSSProperties | undefined;
  ignores: (event: MouseEvent) => boolean;
} {
  const [settled, setSettled] = useState<string | null>(null);
  useEffect(() => {
    if (shown === null) return;
    const timer = setTimeout(() => setSettled(shown), CONFIRM_SETTLE_MS);
    return () => {
      clearTimeout(timer);
      setSettled(null);
    };
  }, [shown]);
  const ready = shown !== null && settled === shown;
  return { style: ready ? undefined : UNSETTLED, ignores: event => !ready && event.detail > 0 };
}
