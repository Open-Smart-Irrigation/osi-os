import { useEffect, useMemo, useRef, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { useAnalysisCatalog } from '../analysis/useAnalysisCatalog';
import { useAnalysisSeries } from '../analysis/useAnalysisSeries';
import { useAnalysisViews } from '../analysis/useAnalysisViews';
import { axisQuantityLabel, channelMetaFromCatalog, presentRainfallName } from '../analysis/channelLabels';
import { applyLabelOverrides } from '../analysis/labelOverrides';
import { loadWorkspace, migrateWorkspaceSeriesIds, saveWorkspace } from '../analysis/analysisWorkspaceStorage';
import {
  addSeries,
  availableSelection,
  basicTimeline,
  clearLabelOverride,
  clearSelection,
  clearAxisLabelOverride,
  createDefaultWorkspace,
  fromViewJson,
  MAX_SELECTED_SERIES,
  removeSeries,
  setAxisLabelOverride,
  setLabelOverride,
  setLayout,
  setMode,
  setRange,
  setToggle,
  toViewJson,
  type AnalysisWorkspaceState,
} from '../analysis/workspaceModel';
import type { AnalysisRange, AnalysisSeries, AnalysisSeriesRequest } from '../analysis/types';
import { canonicalize } from '../channels/registry';
import { exportGranularity, exportRangeFor } from '../analysis/exportRange';
import { AnalysisSeriesTray } from '../components/analysis/AnalysisSeriesTray';
import { AnalysisControls } from '../components/analysis/AnalysisControls';
import { AnalysisChartPanel } from '../components/analysis/AnalysisChartPanel';
import { AnalysisExportMenu } from '../components/analysis/AnalysisExportMenu';
import { AnalysisViewsMenu } from '../components/analysis/AnalysisViewsMenu';
import { AnalysisChartLegend } from '../components/analysis/AnalysisChartLegend';
import { MetricAcrossZonesPicker } from '../components/analysis/MetricAcrossZonesPicker';
import type { EChartHandle } from '../components/analysis/EChart';
import { AppHeader } from '../components/AppHeader';
import { HelpTip } from '../components/farming/shared/HelpTip';
import { useAuth } from '../contexts/AuthContext';
import { useScope } from '../contexts/ScopeContext';
import { useGatewayModules } from '../hooks/useGatewayModules';
import { useDisplayPreferences } from '../utils/displayPreferences';
import { presentSwtCatalog, presentSwtSeries } from '../analysis/swtPresentation';
import { enclosureAxisLabel, presentEnclosureCatalog } from '../analysis/enclosurePresentation';
import { nameEntry, useQuantityNamer } from '../analysis/quantityNames';

function toRequest(ws: AnalysisWorkspaceState): AnalysisSeriesRequest | null {
  if (ws.selectors.length === 0) return null;
  return { selectors: ws.selectors.slice(0, MAX_SELECTED_SERIES), range: ws.range, aggregation: 'auto' };
}

export function CrossZoneAnalysisPage({ expandedViewsEnabled = true }: { expandedViewsEnabled?: boolean }) {
  const { t } = useTranslation();
  const { t: tValves } = useTranslation('valves');
  const enclosureName = tValves('enclosure');
  const { username, logout } = useAuth();
  const { isAdmin, loading: scopeLoading } = useScope();
  const gatewayModules = useGatewayModules();
  const { swtUnit, analysisChartMode } = useDisplayPreferences();
  // Saved Views stay with `expandedViewsEnabled` (off in 1.0). The Settings
  // preference only unlocks the chart controls: layout, correlation, normalize.
  const advancedControls = expandedViewsEnabled || analysisChartMode === 'advanced';
  const [workspace, setWorkspace] = useState<AnalysisWorkspaceState>(() => loadWorkspace(expandedViewsEnabled) ?? createDefaultWorkspace());
  const [viewSaveError, setViewSaveError] = useState<unknown>(null);
  const chartRef = useRef<EChartHandle>(null);
  const { catalog, isLoading: catalogLoading, error: catalogError } = useAnalysisCatalog();
  const { views, saveView, deleteView, error: viewsError } = useAnalysisViews(expandedViewsEnabled);

  const channelsById = useMemo(
    () => new Map(catalog?.channels.map((channel) => [channel.seriesId, channel])),
    [catalog],
  );
  const migratedWorkspace = useMemo(
    () => (catalog ? migrateWorkspaceSeriesIds(workspace, catalog.channels) : workspace),
    [catalog, workspace],
  );
  const activeWorkspace = useMemo(() => {
    if (expandedViewsEnabled) return migratedWorkspace;
    return advancedControls
      ? availableSelection(migratedWorkspace, channelsById)
      : basicTimeline(migratedWorkspace, channelsById);
  }, [advancedControls, channelsById, expandedViewsEnabled, migratedWorkspace]);
  // Simple mode shows a forced timeline; the stored mode, layout and normalize
  // survive so switching back to Advanced restores them.
  const storedWorkspace = useMemo(
    () => (advancedControls ? activeWorkspace : { ...migratedWorkspace, selectors: activeWorkspace.selectors }),
    [activeWorkspace, advancedControls, migratedWorkspace],
  );

  useEffect(() => {
    if (catalog || expandedViewsEnabled) saveWorkspace(storedWorkspace, expandedViewsEnabled);
  }, [catalog, expandedViewsEnabled, storedWorkspace]);

  const request = useMemo(
    () => (catalog ? toRequest(activeWorkspace) : null),
    [activeWorkspace, catalog],
  );
  const { data, isLoading: seriesLoading, error: seriesError } = useAnalysisSeries(request);
  const displayedCatalog = useMemo(
    () => presentEnclosureCatalog(presentSwtCatalog(catalog?.channels ?? [], swtUnit), catalog?.sources, enclosureName),
    [catalog, enclosureName, swtUnit],
  );
  // German quantity names are for the screen. `displayedCatalog` keeps the
  // gateway's names, which the CSV export writes.
  const namer = useQuantityNamer();
  const namedCatalog = useMemo(() => displayedCatalog.map((entry) => nameEntry(entry, namer)), [displayedCatalog, namer]);
  const channelMeta = useMemo(() => channelMetaFromCatalog(displayedCatalog), [displayedCatalog]);
  const catalogById = useMemo(
    () => new Map(displayedCatalog.map((c) => [c.seriesId, c])),
    [displayedCatalog],
  );
  const zoneNameById = useMemo(
    () => new Map(
      displayedCatalog
        .filter((c): c is typeof c & { zoneId: number; zoneName: string } => c.zoneId !== null && c.zoneName !== null)
        .map((c) => [c.zoneId, c.zoneName]),
    ),
    [displayedCatalog],
  );
  const appliedAggregation = data?.aggregation.applied;
  // A rain amount is named for the applied aggregation ("this interval" raw,
  // "amount" summed); a user's rename still wins.
  const presentedSeries = useMemo(
    () => presentSwtSeries(data?.series ?? [], swtUnit).map((item) => {
      const entry = catalogById.get(item.seriesId);
      if (!entry) return item;
      const label = nameEntry({ ...entry, displayName: presentRainfallName(entry, appliedAggregation) }, namer).displayName;
      if (label === item.label && !entry.enclosureName) return item;
      return { ...item, label, enclosureName: entry.enclosureName };
    }),
    [appliedAggregation, catalogById, data, namer, swtUnit],
  );
  // With series from more than one zone, a label leads with its zone so two
  // devices of the same kind read apart. A user's rename still wins.
  const zonePrefixedSeries = useMemo(() => {
    const zoneKeys = new Set(presentedSeries.map((item) => {
      const entry = catalogById.get(item.seriesId);
      return entry?.zoneId == null ? null : `${entry.hubEui ?? ''}|${entry.zoneId}`;
    }).filter((key) => key !== null));
    if (zoneKeys.size < 2) return presentedSeries;
    return presentedSeries.map((item) => {
      const zoneName = catalogById.get(item.seriesId)?.zoneName?.trim();
      if (!zoneName || item.label.startsWith(`${zoneName} · `)) return item;
      return { ...item, label: `${zoneName} · ${item.label}` };
    });
  }, [catalogById, presentedSeries]);
  const displayedSeries = useMemo(
    () => applyLabelOverrides(zonePrefixedSeries, activeWorkspace.labelOverrides),
    [activeWorkspace.labelOverrides, zonePrefixedSeries],
  );
  const resolvedExportRange = useMemo(
    () => exportRangeFor(data?.range),
    [data?.range],
  );
  const updateWorkspace = (mutate: (workspace: AnalysisWorkspaceState) => AnalysisWorkspaceState) => {
    setWorkspace((current) => {
      const migrated = catalog ? migrateWorkspaceSeriesIds(current, catalog.channels) : current;
      return mutate(expandedViewsEnabled ? migrated : availableSelection(migrated, channelsById));
    });
  };
  const saveCurrentView = async (name: string) => {
    setViewSaveError(null);
    try {
      await saveView({ name, viewJson: toViewJson(activeWorkspace), isDefault: false });
    } catch (error) {
      setViewSaveError(error);
    }
  };
  const loadView = (view: (typeof views)[number]) => {
    setViewSaveError(null);
    setWorkspace(
      catalog
        ? migrateWorkspaceSeriesIds(fromViewJson(view.viewJson), catalog.channels)
        : fromViewJson(view.viewJson),
    );
  };

  const selectedIds = activeWorkspace.selectors.map((s) => s.seriesId);
  const renameSeries = (seriesId: string, label: string | null) =>
    updateWorkspace((currentWorkspace) => (
      label === null
        ? clearLabelOverride(currentWorkspace, seriesId)
        : setLabelOverride(currentWorkspace, seriesId, label)
    ));
  const resolveAxisLabel = (channelKey: string, unit: string | null, axisSeries: AnalysisSeries[] = []) =>
    activeWorkspace.axisLabelOverrides[canonicalize(channelKey)]
    ?? enclosureAxisLabel(axisSeries, unit, namer)
    ?? axisQuantityLabel(channelKey, unit, appliedAggregation, namer);
  const renameAxis = (channelKey: string, label: string | null) =>
    updateWorkspace((currentWorkspace) => (
      label === null
        ? clearAxisLabelOverride(currentWorkspace, channelKey)
        : setAxisLabelOverride(currentWorkspace, channelKey, label)
    ));
  const applyMetricPreset = (channelKey: string, enclosure: boolean) => {
    const canonicalChannelKey = canonicalize(channelKey);
    const selectors = displayedCatalog
      .filter((channel) => (
        channel.sourceKind === 'device'
        && Boolean(channel.enclosureName) === enclosure
        && channel.availability === 'available'
        && channel.zoneId !== null
        && canonicalize(channel.channelKey) === canonicalChannelKey
      ))
      .map((channel) => ({ seriesId: channel.seriesId }));
    updateWorkspace((currentWorkspace) => ({ ...currentWorkspace, selectors: selectors.slice(0, MAX_SELECTED_SERIES) }));
  };
  const aggregationLabel = (applied: string) => {
    switch (applied) {
      case 'raw':
        return t('analysis.aggregation.raw');
      case '15m':
        return t('analysis.aggregation.fifteenMinute');
      case 'hourly':
        return t('analysis.aggregation.hourly');
      case 'daily':
        return t('analysis.aggregation.daily');
      case 'weekly':
        return t('analysis.aggregation.weekly');
      default:
        return applied;
    }
  };

  return (
    <div className="analysis-page flex min-h-screen flex-col lg:h-screen bg-[var(--bg)] text-[var(--text)]">
      {/* Desktop keeps the header above its workspace; narrow screens scroll as one page. */}
      <div className="shrink-0">
        <AppHeader
          activeTab="data"
          username={username}
          onLogout={logout}
          showAdmin={isAdmin && !scopeLoading}
        />
      </div>

      {(catalogError || seriesError || viewsError || viewSaveError) && (
        <div className="border-b border-[var(--warn-border)] bg-[var(--warn-bg)] px-4 py-3 text-sm text-[var(--warn-text)]">
          {t('analysis.loadError')}
        </div>
      )}

      <div className="analysis-layout mx-auto flex min-h-0 w-full max-w-7xl flex-col gap-4 px-4 py-4 lg:flex-1 lg:flex-row lg:overflow-hidden">
        <aside className="analysis-sidebar min-w-0 lg:overflow-y-auto rounded-lg border border-[var(--border)] bg-[var(--surface)] p-4 shadow-sm lg:w-[320px] lg:shrink-0">
          <AnalysisSeriesTray
            channels={namedCatalog}
            sources={catalog?.sources}
            gatewayModules={gatewayModules}
            selectedIds={selectedIds}
            onAdd={(id) => updateWorkspace((currentWorkspace) => addSeries(currentWorkspace, id))}
            onRemove={(id) => updateWorkspace((currentWorkspace) => removeSeries(currentWorkspace, id))}
            onClear={() => updateWorkspace(clearSelection)}
            maxSelected={MAX_SELECTED_SERIES}
          />
          {catalogLoading && <p className="mt-3 text-sm text-[var(--text-tertiary)]">{t('analysis.catalog.loading')}</p>}
          {expandedViewsEnabled && (
            <div className="mt-4 border-t border-[var(--border)] pt-4">
              <AnalysisViewsMenu
                views={views}
                onSave={(name) => {
                  void saveCurrentView(name);
                }}
                onLoad={loadView}
                onDelete={(id) => {
                  const name = views.find((view) => view.id === id)?.name ?? '';
                  if (!window.confirm(t('analysis.views.confirmDelete', { name }))) return;
                  setViewSaveError(null);
                  void deleteView(id).catch(setViewSaveError);
                }}
              />
            </div>
          )}
        </aside>
        <main className="analysis-main flex min-h-0 min-w-0 flex-col lg:flex-1 lg:overflow-y-auto rounded-lg border border-[var(--border)] bg-[var(--surface)] p-4 shadow-sm">
          <h2 className="sr-only">{t('analysis.title')}</h2>
          <div className="flex flex-col gap-3 xl:flex-row xl:items-start xl:justify-between">
            <div className="min-w-0 flex-1 flex flex-col gap-2">
              <AnalysisControls
                advancedEnabled={advancedControls}
                rangeLabel={activeWorkspace.range.label}
                range={activeWorkspace.range}
                mode={activeWorkspace.mode}
                layout={activeWorkspace.layout}
                toggles={activeWorkspace.toggles}
                onRangeChange={(range) => updateWorkspace((currentWorkspace) => setRange(
                  currentWorkspace,
                  typeof range === 'string'
                    ? { mode: 'relative', label: range, from: null, to: null } satisfies AnalysisRange
                    : range,
                ))}
                onModeChange={(mode) => updateWorkspace((currentWorkspace) => setMode(currentWorkspace, mode))}
                onLayoutChange={(layout) => updateWorkspace((currentWorkspace) => setLayout(currentWorkspace, layout))}
                onToggle={(key, value) => updateWorkspace((currentWorkspace) => setToggle(currentWorkspace, key, value))}
              />
              {data?.aggregation.applied ? (
                <div className="flex max-w-xl flex-wrap items-center gap-1.5">
                  <div className="inline-flex w-fit items-center gap-1.5 rounded border border-[var(--border)] bg-[var(--card)] px-2 py-1 text-xs text-[var(--text-secondary)]">
                    <span className="font-medium">{t('analysis.aggregation.label')}</span>
                    <span>
                      {aggregationLabel(data.aggregation.applied)}
                    </span>
                  </div>
                  <HelpTip label={t('analysis.aggregation.helpLabel')}>
                    {t('analysis.aggregation.help')}
                  </HelpTip>
                </div>
              ) : null}
              {advancedControls && activeWorkspace.mode === 'timeline' && activeWorkspace.layout === 'overlaid' ? (
                <MetricAcrossZonesPicker
                  channels={namedCatalog}
                  onApply={applyMetricPreset}
                />
              ) : null}
            </div>
            <AnalysisExportMenu
              series={displayedSeries}
              catalogById={catalogById}
              chartRef={chartRef}
              username={username}
              exportRange={resolvedExportRange}
              exportGranularity={exportGranularity(data?.aggregation.applied)}
              aggregation={appliedAggregation}
              rangeEnd={data?.range?.to}
            />
          </div>
          {seriesLoading && <p className="mt-4 text-sm text-[var(--text-tertiary)]">{t('analysis.series.loading')}</p>}
          {data?.dropped && data.dropped.length > 0 && (
            <div className="mt-2 rounded border border-[var(--warn-border)] bg-[var(--warn-bg)] px-3 py-1.5 text-xs text-[var(--warn-text)]" role="alert">
              {t('analysis.droppedNotice', { count: data.dropped.length, defaultValue: '{{count}} series could not be loaded' })}
            </div>
          )}
          <div data-testid="analysis-chart-shell" className="mt-4 min-h-[320px] shrink-0 lg:grow rounded-lg border border-[var(--border)] bg-[var(--card)] p-3">
            <AnalysisChartPanel
              series={displayedSeries}
              mode={activeWorkspace.mode}
              layout={activeWorkspace.layout}
              toggles={activeWorkspace.toggles}
              channelMeta={channelMeta}
              zoneNameById={zoneNameById}
              chartRef={chartRef}
              resolveAxisLabel={resolveAxisLabel}
              onAxisRename={renameAxis}
            />
          </div>
          {activeWorkspace.mode !== 'correlation' && (
            <AnalysisChartLegend
              series={displayedSeries.map((s) => ({ seriesId: s.seriesId, label: s.label }))}
              onRename={renameSeries}
            />
          )}
        </main>
      </div>
    </div>
  );
}
