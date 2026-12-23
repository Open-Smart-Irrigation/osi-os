import { lazy, Suspense } from 'react';
import { Routes, Route, Navigate } from 'react-router-dom';
import { AppProviders } from './AppProviders';
import { PrivateRoute } from './components/PrivateRoute';
import { Login } from './pages/Login';
import { Register } from './pages/Register';
import { FarmingDashboard } from './pages/FarmingDashboard';
import { JournalPage } from './pages/JournalPage';
import { HistoryDashboard } from './pages/HistoryDashboard';
import { HistoryCardDetailPage } from './pages/HistoryCardDetailPage';
import { AccountLink } from './pages/AccountLink';
import { SettingsPage } from './pages/SettingsPage';
import { SignedInRestartBanner } from './components/SignedInRestartBanner';
import { ImportHoldBanner, IMPORT_HOLD_PATH } from './components/ImportHoldBanner';
import { ImportHoldPage } from './pages/ImportHoldPage';
import { AdminOnly } from './components/AdminOnly';
import { UsersPage } from './pages/admin/UsersPage';
import { GrantsPage } from './pages/admin/GrantsPage';
import { ScopeStatusBanner } from './components/ScopeStatusBanner';
import { NetworkPage } from './pages/NetworkPage';
import { AnalysisRoute } from './pages/AnalysisRoute';
import { isPublicSimulatorBuild } from './utils/publicSimulatorDeviceDefaults';
import { useGatewayModules } from './hooks/useGatewayModules';

import { MOBILE_HISTORY_INTERNAL_ENABLED } from './history/mobileHistoryInternalGate';

const MobileTensionHistoryRoute = MOBILE_HISTORY_INTERNAL_ENABLED
  ? lazy(() => import('./pages/MobileTensionHistoryRoute').then((module) => ({ default: module.MobileTensionHistoryRoute })))
  : null;

// The Field Journal is hidden in 0.9 (EB17): the route mounts the page only when the
// gateway reports its release gate open. While the gateway has not answered, nothing is
// mounted and no /api/journal request is made; a hidden or failed answer goes to the dashboard.
function JournalRoute() {
  const modules = useGatewayModules();
  if (modules === null) return null;
  if (!modules.journal) return <Navigate to="/dashboard" replace />;
  return <JournalPage />;
}

function App() {
  const publicSimulatorBuild = isPublicSimulatorBuild();
  return (
    <AppProviders>
        <ScopeStatusBanner />
        <SignedInRestartBanner />
        <ImportHoldBanner />
          <Routes>
          {/* Public Routes */}
          <Route path="/login" element={<Login />} />
          <Route path="/register" element={<Register />} />

          {/* Protected Routes */}
          <Route
            path="/dashboard"
            element={
              <PrivateRoute>
                <FarmingDashboard />
              </PrivateRoute>
            }
          />

          <Route
            path="/account-link"
            element={
              <PrivateRoute>
                <AccountLink />
              </PrivateRoute>
            }
          />

          <Route
            path="/support-requests"
            element={
              <PrivateRoute>
                <Navigate to="/settings" replace />
              </PrivateRoute>
            }
          />

          <Route
            path="/settings"
            element={
              <PrivateRoute>
                <SettingsPage />
              </PrivateRoute>
            }
          />

          {/* Open to every signed-in user: the page itself is read-only for non-admins. */}
          <Route
            path={IMPORT_HOLD_PATH}
            element={
              <PrivateRoute>
                <ImportHoldPage />
              </PrivateRoute>
            }
          />

          <Route path="/admin/users" element={<PrivateRoute><AdminOnly><UsersPage /></AdminOnly></PrivateRoute>} />
          <Route path="/admin/grants" element={<PrivateRoute><AdminOnly><GrantsPage /></AdminOnly></PrivateRoute>} />

          <Route
            path="/history"
            element={
              <PrivateRoute>
                <HistoryDashboard />
              </PrivateRoute>
            }
          />

          <Route
            path="/analysis"
            element={
              publicSimulatorBuild ? <Navigate to="/dashboard" replace /> : <PrivateRoute>
                <AnalysisRoute />
              </PrivateRoute>
            }
          />

          <Route
            path="/internal/mobile-history/zones/:zoneId"
            element={
              <PrivateRoute>
                {MobileTensionHistoryRoute ? (
                  <Suspense fallback={null}><MobileTensionHistoryRoute /></Suspense>
                ) : (
                  <Navigate to="/history" replace />
                )}
              </PrivateRoute>
            }
          />

          <Route path="/network" element={publicSimulatorBuild ? <Navigate to="/dashboard" replace /> : <PrivateRoute><NetworkPage /></PrivateRoute>} />

          <Route
            path="/history/zones/:zoneId"
            element={
              <PrivateRoute>
                <HistoryCardDetailPage />
              </PrivateRoute>
            }
          />

          <Route
            path="/history/zones/:zoneId/cards/:cardId"
            element={
              <PrivateRoute>
                <HistoryCardDetailPage />
              </PrivateRoute>
            }
          />

          <Route
            path="/history/gateways/:gatewayEui/cards/:cardId"
            element={
              publicSimulatorBuild ? <Navigate to="/dashboard" replace /> : <PrivateRoute>
                <HistoryCardDetailPage />
              </PrivateRoute>
            }
          />

          {/* Default redirect */}
          <Route path="/" element={<Navigate to="/dashboard" replace />} />
          <Route
            path="/journal"
            element={
              publicSimulatorBuild ? <Navigate to="/dashboard" replace /> : <PrivateRoute>
                <JournalRoute />
              </PrivateRoute>
            }
          />

          {/* Unknown routes fall back to the dashboard instead of a blank screen */}
          <Route path="*" element={<Navigate to="/dashboard" replace />} />
          </Routes>
    </AppProviders>
  );
}

export default App;
