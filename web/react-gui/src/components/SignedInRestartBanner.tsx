import { useSyncExternalStore } from 'react';
import { getAuthSession, subscribeAuthSession } from '../services/authSession';
import { GatewayRestartBanner } from './GatewayRestartBanner';

// The banner polls /api/system/stats, which needs a session: asking from the
// sign-in page only earns a 401.
export function SignedInRestartBanner() {
  const { token } = useSyncExternalStore(subscribeAuthSession, getAuthSession);
  return token ? <GatewayRestartBanner /> : null;
}
