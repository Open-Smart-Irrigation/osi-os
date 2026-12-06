import { renderHook } from '@testing-library/react';
import { describe, expect, it, vi } from 'vitest';

// useSWR is stubbed rather than driven through a real fetcher: what is under
// test here is the decision this hook makes from the three states SWR reports
// (nothing yet / a response / a failed request), and driving a rejected fetcher
// through real SWR leaves an unattached rejection inside SWR's own bookkeeping
// that the runner reports as a test error. The states below are SWR's
// documented contract, including that `data` keeps the last successful response
// when a later revalidation fails.
const { swrState } = vi.hoisted(() => ({
  swrState: { current: { data: undefined as unknown, error: undefined as unknown } },
}));

vi.mock('swr', () => ({ default: () => swrState.current }));
vi.mock('../../services/api', () => ({ systemSettingsAPI: { get: vi.fn() } }));

import { useGatewayModules } from '../useGatewayModules';

const ALL_DEFAULTS_ON = {
  dataModuleEnabled: true,
  networkModuleEnabled: true,
  gatewayHubModuleEnabled: true,
  journalModuleEnabled: true,
};

function modulesFor(state: { data?: unknown; error?: unknown }) {
  swrState.current = { data: state.data, error: state.error };
  return renderHook(() => useGatewayModules()).result.current;
}

describe('useGatewayModules', () => {
  // The point of the null state: a gateway that ships a module hidden and one
  // that ships it visible are indistinguishable until the response arrives, so
  // rendering either answer first guarantees a visible flash of the wrong one on
  // one of them. Consumers render nothing while this is null.
  it('reports unknown while the settings request is still in flight', () => {
    expect(modulesFor({})).toBeNull();
  });

  it('follows the effective values once the response arrives', () => {
    expect(modulesFor({
      data: {
        gatewayTimezone: 'UTC',
        dataModuleEnabled: false,
        networkModuleEnabled: true,
        gatewayHubModuleEnabled: true,
        journalModuleEnabled: false,
        moduleDefaults: ALL_DEFAULTS_ON,
      },
    })).toEqual({ data: false, network: true, gatewayHub: true, journal: false });
  });

  // No compiled-in copy of the defaults in the browser: a module whose switch
  // has never been written comes back absent, and the gateway says in the same
  // response what absent means for it.
  it('takes an absent value from the defaults the gateway declared', () => {
    expect(modulesFor({
      data: {
        gatewayTimezone: 'UTC',
        moduleDefaults: {
          dataModuleEnabled: false,
          networkModuleEnabled: false,
          gatewayHubModuleEnabled: false,
          journalModuleEnabled: true,
        },
      },
      // Journal follows the release gate (journalUserSurface), not a declared preference default.
    })).toEqual({ data: false, network: false, gatewayHub: false, journal: false });
  });

  it('prefers a stored value over the declared default', () => {
    expect(modulesFor({
      data: {
        gatewayTimezone: 'UTC',
        journalModuleEnabled: true,
        moduleDefaults: {
          dataModuleEnabled: false,
          networkModuleEnabled: false,
          gatewayHubModuleEnabled: false,
          journalModuleEnabled: false,
        },
      },
      // A stored Journal opt-in no longer shows the Journal: the release gate decides.
    })).toEqual({ data: false, network: false, gatewayHub: false, journal: false });
  });

  // A gateway older than this contract answers with neither the value nor the
  // defaults. It has no hidden modules, so everything is visible -- except the Journal,
  // which only a gateway that reports its release gate open can show.
  it('falls back to visible for a gateway that declares no defaults, except the Journal', () => {
    expect(modulesFor({ data: { gatewayTimezone: 'UTC' } }))
      .toEqual({ data: true, network: true, gatewayHub: true, journal: false });
  });

  // An unreachable gateway is not evidence that a module was switched off, and a
  // dashboard with no way back to Data or Journal is worse than one showing an
  // entry point that turns out to be hidden. So: visible, but only once the
  // request has actually failed -- never before.
  it('falls back to visible when the request failed and nothing was ever loaded, except the Journal', () => {
    expect(modulesFor({ error: new Error('network down') }))
      .toEqual({ data: true, network: true, gatewayHub: true, journal: false });
  });

  // SWR keeps the last successful response alongside the error, so a gateway
  // that goes unreachable mid-session keeps the surface it last reported instead
  // of springing hidden modules back into view.
  it('keeps the last known response when a later request fails', () => {
    expect(modulesFor({
      data: {
        gatewayTimezone: 'UTC',
        dataModuleEnabled: false,
        networkModuleEnabled: false,
        gatewayHubModuleEnabled: false,
        journalModuleEnabled: false,
        moduleDefaults: ALL_DEFAULTS_ON,
      },
      error: new Error('network down'),
    })).toEqual({ data: false, network: false, gatewayHub: false, journal: false });
  });
});

// EB17 release gate: the Journal entry points follow the surface field the
// gateway reports, never the stored preference (plan: EB17-4DEC-INTERFACE.md,
// section 4). A stored true is hidden; a branch that ships the surface says so
// explicitly; an unanswered or failed request hides Journal.
describe('useGatewayModules journal release gate', () => {
  const ALL_VISIBLE = { data: true, network: true, gatewayHub: true, journal: false };

  it('hides Journal for a stored opt-in when the gateway reports a hidden surface', () => {
    expect(modulesFor({
      data: { gatewayTimezone: 'UTC', ...ALL_DEFAULTS_ON, journalUserSurface: false, moduleDefaults: ALL_DEFAULTS_ON },
    })).toEqual(ALL_VISIBLE);
  });

  it('hides Journal for a stored opt-in when the gateway reports no surface field at all', () => {
    expect(modulesFor({
      data: { gatewayTimezone: 'UTC', ...ALL_DEFAULTS_ON, moduleDefaults: ALL_DEFAULTS_ON },
    })).toEqual(ALL_VISIBLE);
  });

  it('shows Journal only when the gateway reports the surface as available', () => {
    expect(modulesFor({
      data: { gatewayTimezone: 'UTC', ...ALL_DEFAULTS_ON, journalModuleEnabled: false, journalUserSurface: true },
    })).toEqual({ ...ALL_VISIBLE, journal: true });
  });

  it('hides Journal when the settings request failed, and leaves the other modules visible', () => {
    expect(modulesFor({ error: new Error('network down') })).toEqual(ALL_VISIBLE);
  });

  // SWR keeps the last successful response next to a later error. The three other modules keep what the
  // gateway last reported, but a cached open Journal gate must not survive the failed request.
  it('hides Journal when a cached open answer sits next to a failed revalidation, and keeps the other three cached values', () => {
    expect(modulesFor({
      data: {
        gatewayTimezone: 'UTC',
        dataModuleEnabled: false,
        networkModuleEnabled: true,
        gatewayHubModuleEnabled: false,
        journalModuleEnabled: true,
        journalUserSurface: true,
        moduleDefaults: ALL_DEFAULTS_ON,
      },
      error: new Error('network down'),
    })).toEqual({ data: false, network: true, gatewayHub: false, journal: false });
  });

  it('shows Journal for the same cached open answer when no request has failed', () => {
    expect(modulesFor({
      data: {
        gatewayTimezone: 'UTC',
        dataModuleEnabled: false,
        networkModuleEnabled: true,
        gatewayHubModuleEnabled: false,
        journalUserSurface: true,
        moduleDefaults: ALL_DEFAULTS_ON,
      },
    })).toEqual({ data: false, network: true, gatewayHub: false, journal: true });
  });
});
