import { useSyncExternalStore } from 'react';
import { useTranslation } from 'react-i18next';
import { Link, useLocation } from 'react-router-dom';
import { useImportHold } from '../hooks/useImportHold';
import { getAuthSession, subscribeAuthSession } from '../services/authSession';
import { Banner } from '../ui-core';

export const IMPORT_HOLD_PATH = '/import-hold';

function HeldBanner() {
  const { t } = useTranslation('settings');
  const { pathname } = useLocation();
  const { data } = useImportHold();

  // The confirmation page says the same thing itself.
  if (!data?.held || pathname === IMPORT_HOLD_PATH) return null;

  if (data.confirmation) {
    return <Banner tone="success">{t('importHold.confirmed')}</Banner>;
  }

  return (
    <Banner tone="error" className="flex flex-wrap items-center justify-center gap-3">
      <span>{t('importHold.banner')}</span>
      <Link
        to={IMPORT_HOLD_PATH}
        className="inline-flex min-h-11 items-center rounded border border-current px-3 py-1 underline hover:bg-black/5"
      >
        {t('importHold.bannerLink')}
      </Link>
    </Banner>
  );
}

/** The route needs a session, so nothing is asked from the sign-in page. */
export function ImportHoldBanner() {
  const { token } = useSyncExternalStore(subscribeAuthSession, getAuthSession);
  return token ? <HeldBanner /> : null;
}
