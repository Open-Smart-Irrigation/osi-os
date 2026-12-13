// @vitest-environment jsdom
import '@testing-library/jest-dom/vitest';
import { act, cleanup, fireEvent, render, screen } from '@testing-library/react';
import { MemoryRouter } from 'react-router-dom';
import { afterEach, expect, it, vi } from 'vitest';
import { AppHeader } from '../AppHeader';
import { DashboardHeader } from '../DashboardHeader';
import { HeaderMenu } from '../HeaderMenu';

vi.mock('react-i18next', () => ({ useTranslation: () => ({ t: (key: string) => key }) }));
vi.mock('../LanguageSwitcher', () => ({ LanguageSwitcher: () => <button>Language</button> }));
vi.mock('../../hooks/useGatewayModules', () => ({ useGatewayModules: () => ({ data: true, journal: true, network: true }) }));
vi.mock('../../utils/isDesktopBrowser', () => ({ isDesktopBrowser: () => true }));
afterEach(cleanup);

it.each(['dashboard', 'analysis', 'history'])('shares navigation and language controls on %s', (variant) => {
  const logout = vi.fn();
  render(<MemoryRouter initialEntries={[variant === 'dashboard' ? '/dashboard' : '/history']}>
    {variant === 'dashboard' ? <DashboardHeader username="user" onAddZone={vi.fn()} onAddDevice={vi.fn()} onLogout={logout} showAdmin />
      : variant === 'history' ? <AppHeader activeTab="data" username="user" onLogout={logout} showAdmin />
      : <AppHeader title="Analysis" username="user" onLogout={logout} showAdmin />}
  </MemoryRouter>);
  expect(screen.getByRole('navigation')).toBeInTheDocument();
  expect(screen.getByRole('link', { name: 'tabs.journal' })).toHaveAttribute('href', '/journal');
  expect(screen.getByRole('button', { name: 'Language' })).toBeInTheDocument();
  expect(screen.getByRole('button', { name: 'header.menu' })).toHaveAttribute('aria-expanded', 'false');
  expect(screen.queryByRole('button', { name: 'admin' })).not.toBeInTheDocument();
  fireEvent.click(screen.getByRole('button', { name: 'account' }));
  expect(screen.getByRole('menuitem', { name: 'adminMenu.users' })).toHaveAttribute('href', '/admin/users');
  expect(screen.getByRole('menuitem', { name: 'adminMenu.grants' })).toHaveAttribute('href', '/admin/grants');
  fireEvent.click(screen.getByRole('menuitem', { name: 'logout' }));
  expect(logout).toHaveBeenCalledOnce();
});

it('never offers administrator destinations without permission', () => {
  render(<MemoryRouter><AppHeader title="Analysis" username="user" onLogout={vi.fn()} /></MemoryRouter>);
  fireEvent.click(screen.getByRole('button', { name: 'account' }));
  expect(screen.queryByRole('menuitem', { name: 'adminMenu.users' })).not.toBeInTheDocument();
  expect(screen.queryByRole('menuitem', { name: 'adminMenu.grants' })).not.toBeInTheDocument();
});

it('uses a decorative SVG chevron that rotates with the menu state', () => {
  render(<HeaderMenu label="Account" triggerClassName="" items={[{ key: 'logout', label: 'Log out', onSelect: vi.fn() }]} />);
  const trigger = screen.getByRole('button', { name: 'Account' });
  const chevron = trigger.querySelector('svg');
  expect(chevron).toHaveAttribute('aria-hidden', 'true');
  expect(trigger).toHaveTextContent(/^Account$/);
  fireEvent.click(trigger);
  expect(chevron).toHaveClass('rotate-180');
});

it('keeps navigation available without write actions', () => {
  render(<MemoryRouter><DashboardHeader username="user" onAddZone={vi.fn()} onAddDevice={vi.fn()} onLogout={vi.fn()} canWrite={false} /></MemoryRouter>);
  expect(screen.queryByRole('button', { name: 'add' })).not.toBeInTheDocument();
  expect(screen.getByRole('link', { name: 'tabs.journal' })).toBeInTheDocument();
});

it('focuses the phone actions and dismisses them with Escape or outside click', () => {
  render(<MemoryRouter><AppHeader title="Analysis" username="user" onLogout={vi.fn()} /></MemoryRouter>);
  const toggle = screen.getByRole('button', { name: 'header.menu' });
  fireEvent.click(toggle);
  expect(toggle).toHaveAttribute('aria-expanded', 'true');
  expect(screen.getByRole('link', { name: 'settings:entryPoint' })).toHaveFocus();
  fireEvent.keyDown(document.activeElement!, { key: 'Escape' });
  expect(toggle).toHaveAttribute('aria-expanded', 'false');
  expect(toggle).toHaveFocus();
  fireEvent.click(toggle);
  fireEvent.mouseDown(document.body);
  expect(toggle).toHaveAttribute('aria-expanded', 'false');
});

it('keeps language selection outside the collapsed phone utility panel', () => {
  render(<MemoryRouter><AppHeader title="Analysis" username="user" onLogout={vi.fn()} /></MemoryRouter>);
  const toggle = screen.getByRole('button', { name: 'header.menu' });
  const panel = document.getElementById(toggle.getAttribute('aria-controls')!);
  expect(toggle).toHaveAttribute('aria-expanded', 'false');
  expect(panel).toHaveClass('hidden');
  // JSDOM cannot apply the responsive CSS; the unmodified browser spec checks visibility.
  expect(panel).not.toContainElement(screen.getByRole('button', { name: 'Language' }));
});

it('keeps desktop Data on History in the public simulator', () => {
  vi.stubEnv('VITE_PUBLIC_SIMULATOR', 'true');
  vi.stubGlobal('matchMedia', undefined);
  vi.stubGlobal('innerWidth', 1440);
  try {
    render(<MemoryRouter initialEntries={['/history']}><AppHeader activeTab="data" username={null} onLogout={vi.fn()} /></MemoryRouter>);
    expect(screen.getByRole('link', { name: 'tabs.data' })).toHaveAttribute('href', '/history');
  } finally {
    vi.unstubAllEnvs();
    vi.unstubAllGlobals();
  }
});

it('routes Data through History when a desktop browser narrows below 1024 px', () => {
  vi.stubGlobal('matchMedia', undefined);
  vi.stubGlobal('innerWidth', 1440);
  try {
    render(<MemoryRouter><DashboardHeader username="user" onAddZone={vi.fn()} onAddDevice={vi.fn()} onLogout={vi.fn()} /></MemoryRouter>);
    const dataTab = screen.getByRole('link', { name: 'tabs.data' });
    expect(dataTab).toHaveAttribute('href', '/analysis');

    vi.stubGlobal('innerWidth', 768);
    act(() => window.dispatchEvent(new Event('resize')));
    expect(dataTab).toHaveAttribute('href', '/history');
  } finally {
    cleanup();
    vi.unstubAllGlobals();
  }
});

it.each(['dashboard', 'analysis', 'history'])('shows one brand title on %s', (variant) => {
  render(<MemoryRouter initialEntries={[variant === 'dashboard' ? '/dashboard' : '/history']}>
    {variant === 'dashboard' ? <DashboardHeader username="user" onAddZone={vi.fn()} onAddDevice={vi.fn()} onLogout={vi.fn()} />
      : variant === 'history' ? <AppHeader activeTab="data" username={null} onLogout={vi.fn()} />
      : <AppHeader username="user" onLogout={vi.fn()} />}
  </MemoryRouter>);
  expect(screen.getAllByRole('heading', { level: 1 })).toHaveLength(1);
  expect(screen.getByRole('heading', { level: 1 })).toHaveTextContent('dashboard:title');
});

it('keeps the welcome line on the same line as the title', () => {
  render(<MemoryRouter><AppHeader username="user" onLogout={vi.fn()} /></MemoryRouter>);
  const title = screen.getByRole('heading', { level: 1 });
  expect(title.parentElement).toContainElement(screen.getByText('welcome'));
  expect(title.parentElement).toHaveClass('items-baseline');
});

it('puts the title, tabs and actions in one wrapping toolbar', () => {
  render(<MemoryRouter><AppHeader username="user" onLogout={vi.fn()} /></MemoryRouter>);
  const nav = screen.getByRole('navigation');
  const toolbar = nav.parentElement!;
  expect(toolbar).toHaveClass('flex', 'flex-wrap');
  expect(toolbar).toContainElement(screen.getByRole('heading', { level: 1 }));
  expect(toolbar).toContainElement(screen.getByRole('button', { name: 'Language' }));
  expect(toolbar).toContainElement(screen.getByRole('button', { name: 'account' }));
  expect(nav).not.toHaveClass('basis-full');
});

it('marks Settings as the current page only on /settings', () => {
  const { unmount } = render(<MemoryRouter initialEntries={['/settings']}><AppHeader username="user" onLogout={vi.fn()} /></MemoryRouter>);
  expect(screen.getByRole('link', { name: 'settings:entryPoint' })).toHaveAttribute('aria-current', 'page');
  expect(screen.getByRole('link', { name: 'tabs.zones' })).not.toHaveAttribute('aria-current');
  unmount();
  render(<MemoryRouter initialEntries={['/dashboard']}><AppHeader username="user" onLogout={vi.fn()} /></MemoryRouter>);
  expect(screen.getByRole('link', { name: 'settings:entryPoint' })).not.toHaveAttribute('aria-current');
});
