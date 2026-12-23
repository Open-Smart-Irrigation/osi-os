import useSWR from 'swr';
import { importHoldAPI, type ImportHoldStatus } from '../services/importHoldService';
import { isPublicSimulatorBuild } from '../utils/publicSimulatorDeviceDefaults';

export const IMPORT_HOLD_KEY = '/api/system/import';

/**
 * Whether this gateway waits for a confirmation after a card change.
 *
 * Asked once per session and when a page that uses it opens. It never polls and
 * never refetches on focus: the list must not change while a person reviews it.
 */
export function useImportHold() {
  return useSWR<ImportHoldStatus>(
    isPublicSimulatorBuild() ? null : IMPORT_HOLD_KEY,
    () => importHoldAPI.get(),
    {
      refreshInterval: 0,
      revalidateOnFocus: false,
      revalidateOnReconnect: false,
      shouldRetryOnError: false,
    },
  );
}
