// @vitest-environment jsdom
// Issue #772: the status read started by a link or re-authentication can answer
// after a successful unlink. That answer must not bring the linked view back.
import '@testing-library/jest-dom/vitest';
import { act, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { MemoryRouter } from 'react-router-dom';
import { beforeEach, describe, expect, it, vi } from 'vitest';

import { AccountLink } from '../AccountLink';
import type { AccountLinkStatus } from '../../services/api';

const mocks = vi.hoisted(() => ({
  getStatus: vi.fn(),
  getSyncState: vi.fn(),
  link: vi.fn(),
  unlink: vi.fn(),
  forceSync: vi.fn(),
}));

vi.mock('../../services/api', async (importOriginal) => ({
  ...(await importOriginal<typeof import('../../services/api')>()),
  accountLinkAPI: mocks,
}));

vi.mock('react-i18next', () => ({ useTranslation: () => ({ t: (key: string) => key }) }));

const LINKED: AccountLinkStatus = {
  linked: true,
  serverUsername: 'farmer',
  linkedAt: '2026-07-01T00:00:00.000Z',
  serverUrl: 'https://cloud.example',
  gatewayLinked: true,
  canUnlink: true,
};
const UNLINKED: AccountLinkStatus = {
  linked: false,
  serverUsername: null,
  linkedAt: null,
  gatewayLinked: false,
  canUnlink: true,
};
// Only the refreshed status carries this name, so the page shows when it applied.
const REFRESHED: AccountLinkStatus = { ...LINKED, serverUrl: 'https://refreshed.example' };

function deferred<T>() {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>((done) => { resolve = done; });
  return { promise, resolve };
}

async function click(name: string) {
  const button = await screen.findByRole('button', { name });
  await act(async () => { fireEvent.click(button); });
}

async function unlink() {
  await click('unlink.button'); // opens the confirmation
  await click('unlink.button'); // confirms
}

// Each starts the page, completes the link call and leaves the status read that
// follows it pending.
const flows = {
  link: async () => {
    mocks.getStatus.mockResolvedValueOnce(UNLINKED);
    const { container } = render(<MemoryRouter><AccountLink /></MemoryRouter>);
    await screen.findByText('status.notLinked');
    await act(async () => { fireEvent.submit(container.querySelector('form') as HTMLFormElement); });
    await click('warning.proceed');
  },
  're-authentication': async () => {
    mocks.getStatus.mockResolvedValueOnce(LINKED);
    mocks.getSyncState.mockResolvedValue({
      rejectedOutboxCount: 0,
      lastError: { source: 'sync-token-refresh', statusCode: 401 },
    });
    const { container } = render(<MemoryRouter><AccountLink /></MemoryRouter>);
    await click('reauth.button');
    await act(async () => {
      fireEvent.change(container.querySelector('input[type="password"]') as HTMLInputElement, {
        target: { value: 'secret' },
      });
    });
    await act(async () => { fireEvent.submit(container.querySelector('form') as HTMLFormElement); });
  },
};

beforeEach(() => {
  vi.resetAllMocks();
  mocks.getSyncState.mockResolvedValue(null);
  mocks.link.mockResolvedValue({ success: true, serverUsername: 'farmer', claimedDevices: [], skippedDevices: [] });
  mocks.unlink.mockResolvedValue({});
});

describe.each(Object.keys(flows) as (keyof typeof flows)[])('AccountLink status read after %s', (flow) => {
  async function startWithPendingRead() {
    const read = deferred<AccountLinkStatus>();
    // The queued "once" value set by the flow answers the page load; this default
    // answers the read after linking.
    mocks.getStatus.mockReturnValue(read.promise);
    await flows[flow]();
    await waitFor(() => expect(mocks.getStatus).toHaveBeenCalledTimes(2));
    return { answer: () => act(async () => { read.resolve(REFRESHED); }) };
  }

  it('applies an answer that arrives before the unlink, and stays unlinked after it', async () => {
    const { answer } = await startWithPendingRead();
    await answer();
    expect(screen.getByText('https://refreshed.example')).toBeInTheDocument();
    await unlink();
    expect(screen.getByText('status.notLinked')).toBeInTheDocument();
  });

  it('ignores an answer that arrives after the unlink', async () => {
    const { answer } = await startWithPendingRead();
    await unlink();
    await answer();
    expect(screen.getByText('status.notLinked')).toBeInTheDocument();
    expect(screen.queryByText('status.linked')).not.toBeInTheDocument();
    expect(screen.getByRole('status')).toHaveTextContent('unlink.stoppedReporting');
  });

  it('still applies the answer when the unlink failed', async () => {
    mocks.unlink.mockRejectedValue(new Error('offline'));
    const { answer } = await startWithPendingRead();
    await unlink();
    await answer();
    expect(screen.getByText('errors.generic')).toBeInTheDocument();
    expect(screen.getByText('https://refreshed.example')).toBeInTheDocument();
  });
});
