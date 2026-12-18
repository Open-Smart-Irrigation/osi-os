// @vitest-environment jsdom
import '@testing-library/jest-dom/vitest';
import { act, cleanup, render, screen } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';

// Stands in for the banner: what matters is whether it mounts, and so starts polling.
vi.mock('../GatewayRestartBanner', () => ({ GatewayRestartBanner: () => <div>POLLING</div> }));

import { beginAuthSession, endAuthSession } from '../../services/authSession';
import { SignedInRestartBanner } from '../SignedInRestartBanner';

afterEach(() => {
  cleanup();
  endAuthSession();
});

describe('SignedInRestartBanner', () => {
  it('asks for gateway stats only while a session is open', () => {
    endAuthSession();
    render(<SignedInRestartBanner />);
    expect(screen.queryByText('POLLING')).not.toBeInTheDocument();

    act(() => { beginAuthSession('synthetic-token', 'farmer'); });
    expect(screen.getByText('POLLING')).toBeInTheDocument();

    act(() => { endAuthSession(); });
    expect(screen.queryByText('POLLING')).not.toBeInTheDocument();
  });
});
