import React from 'react';
import { AppHeader } from '../../AppHeader';

interface HistoryMobileHeaderProps {
  username?: string | null;
  onLogout: () => void;
  showAdmin?: boolean;
}

export const HistoryMobileHeader: React.FC<HistoryMobileHeaderProps> = ({
  username = null,
  onLogout,
  showAdmin = false,
}) => (
  <AppHeader activeTab="data" username={username} onLogout={onLogout} showAdmin={showAdmin} />
);
