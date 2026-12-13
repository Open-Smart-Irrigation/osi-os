import React, { useEffect, useId, useRef, useState } from 'react';
import { Link, useLocation } from 'react-router-dom';
import { useTranslation } from 'react-i18next';
import { HeaderMenu } from './HeaderMenu';
import { LanguageSwitcher } from './LanguageSwitcher';
import { isPublicSimulatorBuild } from '../utils/publicSimulatorDeviceDefaults';
import { isDesktopBrowser } from '../utils/isDesktopBrowser';
import { useGatewayModules } from '../hooks/useGatewayModules';
import { useDesktopData } from '../history/useDesktopData';

type TabKey = 'zones' | 'data' | 'journal' | 'network';

interface AppHeaderProps {
  /** Overrides the header H1. Defaults to the app brand on every page. */
  title?: string;
  /** Which primary tab is active on this page, if any. */
  activeTab?: TabKey;
  username: string | null;
  onLogout: () => void;
  /**
   * Page-specific primary actions, rendered left of the always-present
   * Settings and Account controls.
   */
  actions?: React.ReactNode;
  /** Adds Users / Access grants to Account when the caller is a scoped admin. */
  showAdmin?: boolean;
}

// 44 px on touch widths, 40 px once a pointer is likely (sm and up).
const HEADER_BUTTON =
  'inline-flex min-h-11 items-center justify-center rounded-lg bg-[var(--secondary-bg)] px-3 py-2 text-center text-sm font-bold text-[var(--text)] transition-colors hover:bg-[var(--border)] sm:min-h-10 sm:py-1.5';
const HEADER_BUTTON_ACTIVE =
  'inline-flex min-h-11 items-center justify-center rounded-lg bg-[var(--primary)] px-3 py-2 text-center text-sm font-bold text-[var(--on-primary)] shadow transition-colors hover:bg-[var(--primary-hover)] sm:min-h-10 sm:py-1.5';

/**
 * Top-level chrome for Zones, Data, Settings and the other tabbed pages: one
 * wrapping toolbar holding the brand title with its welcome line, the tab
 * navigation and the action buttons. On a wide screen it is a single row;
 * as space runs out the tabs and actions drop together under the title.
 * Data uses Analysis on desktop and History on narrow screens and mobile
 * browsers. The public simulator only supports History.
 *
 * The title is the app brand on every page. A page that needs its own heading
 * renders an h2 inside its main content instead of replacing the brand.
 *
 * DashboardHeader composes this same navigation.
 */
export const AppHeader: React.FC<AppHeaderProps> = ({
  title,
  activeTab,
  username,
  onLogout,
  actions,
  showAdmin = false,
}) => {
  const { t } = useTranslation(['dashboard', 'settings']);
  const { pathname } = useLocation();
  const headerTitle = title ?? t('dashboard:title');
  // Module visibility (2026-09-17): gateway-level settings, so every user of a
  // gateway sees the same tabs. A tab disappearing here does not unregister its
  // route -- /analysis, /history and /journal stay reachable by URL, and a page
  // rendered under a hidden tab still renders.
  //
  // null until the gateway has answered: the gated tabs render nothing until
  // then, rather than appearing and being taken away (or the reverse) once the
  // answer arrives.
  const modules = useGatewayModules();

  const dataTarget = useDesktopData() && !isPublicSimulatorBuild() ? '/analysis' : '/history';
  const dataActive =
    activeTab === 'data' ||
    pathname.startsWith('/history') ||
    pathname.startsWith('/analysis');

  const tabs: Array<{ key: TabKey; label: string; to: string; active: boolean }> = [
    {
      key: 'zones',
      label: t('tabs.zones'),
      to: '/dashboard',
      active: activeTab === 'zones' || pathname === '/dashboard',
    },
    ...(modules?.data
      ? [{ key: 'data' as const, label: t('tabs.data'), to: dataTarget, active: dataActive }]
      : []),
    ...(modules?.journal
      ? [{
        key: 'journal' as const,
        label: t('tabs.journal'),
        to: '/journal',
        active: activeTab === 'journal' || pathname.startsWith('/journal'),
      }]
      : []),
    // Same gate as DashboardHeader's own Network link (2026-09-17 module
    // visibility): a desktop browser with the module switched on for this
    // gateway. Without this tab the Network page was the only page with no
    // "way back" and no "where am I" -- a lone Zones pill next to it.
    ...(isDesktopBrowser() && modules?.network === true
      ? [{
        key: 'network' as const,
        label: t('network', { defaultValue: 'Network' }),
        to: '/network',
        active: activeTab === 'network' || pathname.startsWith('/network'),
      }]
      : []),
  ];

  return (
    <header className="bg-[var(--header-bg)] shadow-xl">
      <div className="max-w-7xl mx-auto flex flex-wrap items-center gap-x-4 gap-y-2 px-4 py-2">
        <div className="flex min-w-0 max-xl:basis-full flex-wrap items-baseline gap-x-3 gap-y-0.5">
          <h1 className="text-lg sm:text-xl font-bold leading-tight text-[var(--header-text)] high-contrast-text break-words">
            {headerTitle}
          </h1>
          {username && <p className="min-w-0 max-w-full truncate text-sm text-[var(--header-subtext)]">
            {t('welcome', { username })}
          </p>}
        </div>

        <nav aria-label={t('header.primaryNavigation')}>
          <div className="inline-flex max-w-full flex-wrap gap-1 rounded-lg bg-[var(--secondary-bg)] p-0.5">
            {tabs.map((tab) => (
              <Link
                key={tab.key}
                to={tab.to}
                aria-current={tab.active ? 'page' : undefined}
                className={`inline-flex min-h-11 max-w-full items-center break-words rounded-md px-4 py-1.5 text-[15px] font-semibold transition-colors sm:min-h-10 sm:px-5 ${
                  tab.active
                    ? 'bg-[var(--primary)] text-[var(--on-primary)] shadow'
                    : 'text-[var(--text-tertiary)] hover:text-[var(--text)]'
                }`}
              >
                {tab.label}
              </Link>
            ))}
          </div>
        </nav>

        <HeaderActions onLogout={onLogout} showAdmin={showAdmin} actions={actions} />
      </div>
    </header>
  );
};

function HeaderActions({ onLogout, showAdmin, actions }: Pick<AppHeaderProps, 'onLogout' | 'showAdmin' | 'actions'>) {
  const { t } = useTranslation(['dashboard', 'settings']);
  const [open, setOpen] = useState(false);
  const container = useRef<HTMLDivElement>(null);
  const trigger = useRef<HTMLButtonElement>(null);
  const panel = useRef<HTMLDivElement>(null);
  const panelId = useId();
  const { pathname } = useLocation();

  useEffect(() => setOpen(false), [pathname]);
  useEffect(() => {
    if (!open) return;
    panel.current?.querySelector<HTMLElement>('button, a')?.focus();
    const dismiss = (event: MouseEvent) => {
      if (!container.current?.contains(event.target as Node)) setOpen(false);
    };
    document.addEventListener('mousedown', dismiss);
    return () => document.removeEventListener('mousedown', dismiss);
  }, [open]);

  return <div ref={container} className="relative ml-auto flex shrink-0 items-center gap-2" onBlur={(event) => {
    if (!event.currentTarget.contains(event.relatedTarget as Node | null)) setOpen(false);
  }} onKeyDown={(event) => {
    if (event.key === 'Escape' && !event.defaultPrevented && open) {
      event.preventDefault();
      setOpen(false);
      trigger.current?.focus();
    }
  }}>
    <div className="sm:order-2">
      <LanguageSwitcher triggerClassName="min-h-11 px-3 py-2 text-sm sm:min-h-10 sm:py-1.5" />
    </div>
    <button ref={trigger} type="button" className={`${HEADER_BUTTON} sm:hidden gap-2`}
      aria-expanded={open} aria-controls={panelId} onClick={() => setOpen(value => !value)}>
      <svg aria-hidden="true" width="20" height="20" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2">
        <path d="M4 6h16M4 12h16M4 18h16" />
      </svg>
      {/* Icon-only on the narrowest phones so tabs, language and menu share one row; the name stays for assistive tech. */}
      <span className="max-[419px]:sr-only">{t('header.menu')}</span>
    </button>
    <div ref={panel} id={panelId} className={`${open ? 'flex' : 'hidden'} absolute right-0 top-full z-40 mt-2 w-64 max-w-[calc(100vw-2rem)] flex-col gap-2 rounded-xl border border-[var(--border)] bg-[var(--header-bg)] p-3 shadow-xl sm:static sm:mt-0 sm:contents sm:w-auto sm:max-w-none sm:flex-row sm:items-center sm:border-0 sm:bg-transparent sm:p-0 sm:shadow-none`}>
      <div className="flex flex-col gap-2 sm:order-1 sm:flex-row sm:items-center">
        {actions}
        <Link
          to="/settings"
          aria-current={pathname.startsWith('/settings') ? 'page' : undefined}
          className={pathname.startsWith('/settings') ? HEADER_BUTTON_ACTIVE : HEADER_BUTTON}
        >
          {t('settings:entryPoint')}
        </Link>
      </div>
      <div className="sm:order-3">
        <HeaderMenu label={t('account')} triggerClassName={HEADER_BUTTON} items={[
          ...(showAdmin ? [
            { key: 'admin-users', label: t('adminMenu.users'), to: '/admin/users' },
            { key: 'admin-grants', label: t('adminMenu.grants'), to: '/admin/grants' },
          ] : []),
          { key: 'osi-server', label: t('accountMenu.osiServer'), to: '/account-link' },
          { key: 'logout', label: t('logout'), onSelect: onLogout },
        ]} />
      </div>
    </div>
  </div>;
}

export { HEADER_BUTTON };
