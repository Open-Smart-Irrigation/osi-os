import React, { lazy, Suspense, useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { Link, useNavigate, useParams } from 'react-router-dom';
import { useTranslation } from 'react-i18next';
import useSWR from 'swr';
import { HistoryCardVisualization } from '../components/history/HistoryCardVisualization';
import { HistoryDetailHeader } from '../components/history/mobile/HistoryDetailHeader';
import {
  HistoryInspectorSheet,
  type HistoryInspectorSelection,
} from '../components/history/mobile/HistoryInspectorSheet';
import { HistoryExportSheet } from '../components/history/mobile/HistoryExportSheet';
import { HistoryVisualizationSurface } from '../components/history/mobile/HistoryVisualizationSurface';
import type { VisibleInterval } from '../components/history/mobile/MobileSoilUplotHistory';
import { MOBILE_HISTORY_INTERNAL_ENABLED } from '../history/mobileHistoryInternalGate';

import { cardChannels, cardChannelsForSource, type ChannelSourceContext } from '../channels/registry';
import { HistoryDesktopDetail } from '../components/history/desktop/HistoryDesktopDetail';
import { formatWindowCaption } from '../components/history/visualizations/chartAxis';
import { calendarMonthForRange, calendarMonthRange, clampCalendarMonthOffset, formatHistoryCalendarMonthLabel } from '../history/calendarMonth';
import { historyCardDefinitionsByType } from '../history/cardDefinitions';
import { coarserRecoveryAggregation, filterHistoryDataSources, historyRecoveryCapabilities, historySourceChoiceLabel } from '../history/sourceSelection';
import { useFeatureFlags } from '../history/useFeatureFlags';
import { useHistoryCardAdvancedData } from '../history/useHistoryCardAdvancedData';
import { useHistoryCardData } from '../history/useHistoryCardData';
import { orderHistoryCards, useHistoryCards } from '../history/useHistoryCards';
import { useDesktopData } from '../history/useDesktopData';
import { EXPANDED_DATA_VIEWS_ENABLED } from '../history/expandedDataViews';
import { isMobileSoilUplotEnabled } from '../history/mobileSoilUplot';
import { useOrientation } from '../history/useOrientation';
import {
  setTimeViewportRange,
  useTimeViewport,
  visualWindowFromTimeViewport,
  type HistoryTimeViewport,
  type HistoryVisualWindow,
} from '../history/useTimeViewport';
import { historyAPI, irrigationZonesAPI } from '../services/api';
import type { HistoryCardDataScope } from '../history/useHistoryCardData';
import type { RangeValue } from '../components/farming/rangeCalendarModel';
import type {
  HistoryAggregationLevel,
  HistoryCardSummary,
  HistoryCardSummaryResponse,
  HistoryRangeLabel,
  HistoryViewMode,
} from '../history/types';
import type { IrrigationZone } from '../types/farming';

const MobileSoilUplotHistory = MOBILE_HISTORY_INTERNAL_ENABLED
  ? lazy(() => import('../components/history/mobile/MobileSoilUplotHistory').then((module) => ({ default: module.MobileSoilUplotHistory })))
  : null;
const zonesFetcher = () => irrigationZonesAPI.getAll();
const DETAIL_PULL_REFRESH_THRESHOLD_PX = 96;
const DETAIL_PULL_REFRESH_MAX_HORIZONTAL_PX = 48;
const DETAIL_PULL_REFRESH_SCROLL_TOP_TOLERANCE_PX = 2;
const GATEWAY_ROUTE_CARD_ID = 'gateway-hub';
const HISTORY_VISUALIZATION_SURFACE_SELECTOR = '[data-history-visualization-surface="true"]';

type HistoryTranslate = (key: string, options?: Record<string, unknown>) => string;
type PullRefreshStart = {
  pointerId: number;
  x: number;
  y: number;
  refreshed: boolean;
};

function decodeRouteCardId(rawCardId: string | undefined): string | null {
  if (!rawCardId) return null;
  try {
    return decodeURIComponent(rawCardId);
  } catch {
    return null;
  }
}

function gatewayEuiForCard(card: HistoryCardSummary): string | null {
  const gatewayEui = card.metadata.gatewayDeviceEui ?? card.metadata.gateway_device_eui ?? card.metadata.gatewayEui;
  return typeof gatewayEui === 'string' && gatewayEui.trim() ? gatewayEui : null;
}

function containsRawGatewayIdentifier(value: string | null | undefined, gatewayEui: string): boolean {
  if (!value) return false;
  const normalizedValue = value.toUpperCase();
  return normalizedValue.includes(gatewayEui.toUpperCase()) || /\b[A-F0-9]{16}\b/i.test(value);
}

function safeGatewayText(value: string | null | undefined, gatewayEui: string): string | null {
  if (!value || containsRawGatewayIdentifier(value, gatewayEui)) return null;
  return value;
}

function sanitizeGatewayRouteCard(
  t: HistoryTranslate,
  card: HistoryCardSummary,
  gatewayEui: string,
): HistoryCardSummary {
  return {
    ...card,
    title: safeGatewayText(card.title, gatewayEui) ?? t('history.cardType.gateway'),
    subtitle: safeGatewayText(card.subtitle, gatewayEui) ?? '',
    sourceLabel: safeGatewayText(card.sourceLabel, gatewayEui),
    sourceLabels: card.sourceLabels?.filter((label) => !containsRawGatewayIdentifier(label, gatewayEui)),
    sourceDevices: card.sourceDevices?.map((device) => ({
      ...device,
      name: safeGatewayText(device.name, gatewayEui),
    })),
  };
}

type DetailRouteScope =
  | { type: 'zone'; zoneId: number }
  | { type: 'gateway'; gatewayEui: string };

function selectableViewsForCard(card: HistoryCardSummary | null): HistoryViewMode[] {
  if (!card) return [];
  const definition = historyCardDefinitionsByType[card.cardType];
  const views = definition.views.filter((view) => EXPANDED_DATA_VIEWS_ENABLED || view !== 'advanced');
  const allowedViews = new Set<HistoryViewMode>(views);
  const filtered = card.views.filter((view) => allowedViews.has(view));
  return filtered.length > 0 ? filtered : views;
}

function primaryViewModes(views: readonly HistoryViewMode[]): HistoryViewMode[] {
  return views.filter((view) => view !== 'advanced');
}

function defaultPrimaryViewForCard(card: HistoryCardSummary | null): HistoryViewMode {
  if (!card) return 'line-chart';
  const selectableViews = selectableViewsForCard(card);
  if (card.defaultView !== 'advanced' && selectableViews.includes(card.defaultView)) return card.defaultView;
  return primaryViewModes(selectableViews)[0] ?? 'line-chart';
}

function formatRangeLabel(t: HistoryTranslate, range: HistoryRangeLabel): string {
  if (range === 'custom') return t('history.rangeShort.custom', { defaultValue: 'Custom' });
  return t(`history.rangeShort.${range}`);
}

function formatAggregationLabel(t: HistoryTranslate, aggregation: string): string {
  return t(`history.metadata.aggregation.${aggregation}`);
}

function isPullRefreshPointerType(pointerType: string): boolean {
  return pointerType === 'touch' || pointerType === 'pen';
}

function getPullRefreshScrollTop(scrollRoot: HTMLElement): number {
  return Math.max(
    scrollRoot.scrollTop,
    window.scrollY,
    document.documentElement.scrollTop,
    document.body.scrollTop,
  );
}

function calendarDateFromTarget(target: EventTarget | null): string | null {
  if (!target || typeof (target as Element).closest !== 'function') return null;
  const dateCell = (target as Element).closest('[data-history-calendar-date]');
  return dateCell?.getAttribute('data-history-calendar-date') ?? null;
}

function scopeForCard(card: HistoryCardSummary, routeScope: DetailRouteScope): HistoryCardDataScope | null {
  if (routeScope.type === 'gateway') {
    return { type: 'gateway', gatewayEui: routeScope.gatewayEui };
  }

  if (card.scope === 'gateway') {
    const gatewayEui = gatewayEuiForCard(card);
    return gatewayEui ? { type: 'gateway', gatewayEui } : null;
  }
  return { type: 'zone', zoneId: routeScope.zoneId };
}

function isRouteMatchForCard(routeCardId: string | null, card: HistoryCardSummary): boolean {
  if (card.cardId === routeCardId) return true;
  return card.scope === 'gateway' && routeCardId === GATEWAY_ROUTE_CARD_ID;
}

function routeCardIdForCard(card: HistoryCardSummary): string {
  return card.scope === 'gateway' ? GATEWAY_ROUTE_CARD_ID : card.cardId;
}

function sourceOptionsForCard(card: HistoryCardSummary | null): Array<{ key: string; name: string }> {
  if (!card || (card.sourceDeviceCount ?? card.sourceDevices?.length ?? 0) <= 1) return [];
  const seen = new Set<string>();
  const devices = card.sourceDevices ?? [];
  return devices.reduce<Array<{ key: string; name: string }>>((options, device) => {
    const key = typeof device.sourceKey === 'string' ? device.sourceKey.trim() : '';
    const duplicate = devices.filter((candidate) => candidate.name?.trim() === device.name?.trim()).length > 1;
    const name = historySourceChoiceLabel(device.name, key, duplicate);
    if (!key || seen.has(key)) return options;
    seen.add(key);
    options.push({ key, name });
    return options;
  }, []);
}

function metadataBoolean(card: HistoryCardSummary, key: string): boolean | null {
  const value = card.metadata[key];
  return typeof value === 'boolean' ? value : null;
}

export function exportSourceContextForCard(
  card: HistoryCardSummary,
  selectedSourceKey: string | null,
): ChannelSourceContext | undefined {
  const sourceDevices = card.sourceDevices ?? [];
  const source = selectedSourceKey
    ? sourceDevices.find((device) => device.sourceKey === selectedSourceKey)
    : sourceDevices.length === 1 ? sourceDevices[0] : null;
  if (!source?.typeId) return undefined;

  if (card.cardType === 'soil') {
    if (source.typeId === 'DRAGINO_SDI12') return { deviceType: source.typeId };
    const chameleonEnabled = source.chameleonEnabled
      ?? metadataBoolean(card, 'chameleonEnabled')
      ?? metadataBoolean(card, 'chameleon_enabled');
    if (source.typeId === 'DRAGINO_LSN50') {
      return { deviceType: source.typeId, chameleonEnabled: chameleonEnabled === true };
    }
    return chameleonEnabled === true ? { deviceType: source.typeId, chameleonEnabled } : undefined;
  }

  if (card.cardType === 'environment') {
    if (source.typeId === 'KIWI_SENSOR') return { deviceType: source.typeId };
    if (source.typeId === 'DRAGINO_LSN50') {
      const tempEnabled = metadataBoolean(card, 'tempEnabled') ?? metadataBoolean(card, 'temp_enabled');
      return typeof tempEnabled === 'boolean' ? { deviceType: source.typeId, tempEnabled } : undefined;
    }
  }

  return undefined;
}

function isoDate(value: string | null | undefined): string | null {
  const parsed = Date.parse(value ?? '');
  if (!Number.isFinite(parsed)) return null;
  return new Date(parsed).toISOString().slice(0, 10);
}

function todayIsoDate(): string {
  return new Date().toISOString().slice(0, 10);
}

function exportRangeFromViewport(range: HistoryTimeViewport['range'], todayIso: string): RangeValue {
  const from = isoDate(range.from) ?? todayIso;
  const to = isoDate(range.to) ?? from;
  return { from, to };
}

/**
 * Export dates when the export sheet opens. With the mobile uPlot chart active
 * the export starts on the interval the chart shows (its end is exclusive);
 * otherwise, or when no valid interval can be read, it keeps the page range.
 * Dates use the same UTC calendar day as exportRangeFromViewport.
 */
export function exportRangeForOpen({
  uplotActive,
  readVisibleInterval,
  legacyRange,
}: {
  uplotActive: boolean;
  readVisibleInterval: (() => VisibleInterval) | null;
  legacyRange: RangeValue;
}): RangeValue {
  if (!uplotActive || !readVisibleInterval) return legacyRange;
  const { from, to } = readVisibleInterval();
  if (!Number.isFinite(from) || !Number.isFinite(to) || to <= from) return legacyRange;
  return {
    from: new Date(from).toISOString().slice(0, 10),
    to: new Date(to - 1).toISOString().slice(0, 10),
  };
}

function formatViewLabel(t: HistoryTranslate, view: HistoryViewMode): string {
  return t(`history.viewMode.${view}`);
}

function detailViewModeLabel(
  t: HistoryTranslate,
  selectedView: HistoryViewMode,
  visibleRangeLabel: string,
  calendarMonthLabel: string | null,
): string {
  const viewLabel = formatViewLabel(t, selectedView);
  if (selectedView === 'calendar') return calendarMonthLabel ? `${viewLabel} - ${calendarMonthLabel}` : viewLabel;
  return `${viewLabel} - ${visibleRangeLabel}`;
}

const HistoryDetailError: React.FC<{
  title: string;
  body: string;
  backLabel: string;
}> = ({ title, body, backLabel }) => (
  <div className="flex min-h-screen items-center justify-center bg-[var(--bg)] px-4">
    <section className="w-full max-w-md rounded-lg border border-[var(--border)] bg-[var(--surface)] p-6 text-center">
      <h1 className="text-2xl font-bold text-[var(--text)]">{title}</h1>
      <p className="mt-2 text-sm text-[var(--text-tertiary)]">{body}</p>
      <Link
        to="/history"
        className="mt-5 inline-flex rounded-md bg-[var(--primary)] px-4 py-2 text-sm font-bold text-[var(--on-primary)]"
      >
        {backLabel}
      </Link>
    </section>
  </div>
);

export const HistoryCardDetailPage: React.FC = () => {
  const { zoneId: rawZoneId, gatewayEui: rawGatewayEui, cardId: rawCardId } = useParams();
  const navigate = useNavigate();
  const { t: translate, i18n } = useTranslation('history');
  const t = translate as HistoryTranslate;
  const pullStartRef = useRef<PullRefreshStart | null>(null);
  const featureFlags = useFeatureFlags();
  const orientation = useOrientation();
  const isLandscape = orientation === 'landscape';
  const isDesktop = useDesktopData();
  const zoneId = Number(rawZoneId);
  const gatewayEui = typeof rawGatewayEui === 'string' && rawGatewayEui.trim() ? rawGatewayEui : null;
  const cardId = decodeRouteCardId(rawCardId);
  const validZoneRoute = Number.isInteger(zoneId) && zoneId > 0;
  const validGatewayRoute = Boolean(gatewayEui && cardId);
  const validRoute = validZoneRoute || validGatewayRoute;
  const routeScope = useMemo<DetailRouteScope | null>(() => {
    if (validGatewayRoute && gatewayEui) return { type: 'gateway', gatewayEui };
    if (validZoneRoute) return { type: 'zone', zoneId };
    return null;
  }, [gatewayEui, validGatewayRoute, validZoneRoute, zoneId]);

  const {
    data: zones,
    error: zonesError,
    isLoading: zonesLoading,
  } = useSWR<IrrigationZone[]>(
    featureFlags.historyEnabled && routeScope?.type === 'zone' ? '/api/irrigation-zones' : null,
    zonesFetcher,
    { revalidateOnFocus: true },
  );

  const {
    cards,
    error: cardsError,
    isLoading: cardsLoading,
  } = useHistoryCards(routeScope?.type === 'zone' ? routeScope.zoneId : null, featureFlags.historyEnabled);
  const {
    data: gatewayCardsResponse,
    error: gatewayCardsError,
    isLoading: gatewayCardsLoading,
  } = useSWR<HistoryCardSummaryResponse>(
    featureFlags.historyEnabled && routeScope?.type === 'gateway'
      ? `/api/history/gateways/${routeScope.gatewayEui}/cards`
      : null,
    () => {
      if (routeScope?.type !== 'gateway') throw new Error('Gateway route unavailable');
      return historyAPI.getGatewayCards(routeScope.gatewayEui);
    },
    { revalidateOnFocus: true },
  );
  const routeCards = routeScope?.type === 'gateway' ? gatewayCardsResponse?.cards ?? [] : cards;
  const orderedRouteCards = useMemo(
    () => (routeScope?.type === 'zone' ? orderHistoryCards(routeCards) : routeCards),
    [routeCards, routeScope?.type],
  );

  const resolvedZone = useMemo(
    () => (routeScope?.type === 'zone' ? (zones ?? []).find((zone) => zone.id === routeScope.zoneId) ?? null : null),
    [routeScope, zones],
  );
  const resolvedCard = useMemo(
    () => routeCards.find((card) => isRouteMatchForCard(cardId, card))
      ?? (!cardId ? orderedRouteCards[0] ?? null : null),
    [cardId, orderedRouteCards, routeCards],
  );
  const resolvedScope = resolvedCard && routeScope ? scopeForCard(resolvedCard, routeScope) : null;
  const displayCard = useMemo(
    () => (
      resolvedCard && routeScope?.type === 'gateway'
        ? sanitizeGatewayRouteCard(t, resolvedCard, routeScope.gatewayEui)
        : resolvedCard
    ),
    [resolvedCard, routeScope, t],
  );
  const desktopCards = useMemo(
    () => (
      routeScope?.type === 'gateway'
        ? orderedRouteCards.map((card) => sanitizeGatewayRouteCard(t, card, routeScope.gatewayEui))
        : orderedRouteCards
    ),
    [orderedRouteCards, routeScope, t],
  );
  const [desktopSelectedCardId, setDesktopSelectedCardId] = useState<string | null>(null);
  const desktopSelectedCard = useMemo(
    () => (desktopSelectedCardId ? (desktopCards.find((c) => c.cardId === desktopSelectedCardId) ?? displayCard) : displayCard),
    [desktopSelectedCardId, desktopCards, displayCard],
  );
  const desktopScope = desktopSelectedCard && routeScope ? scopeForCard(desktopSelectedCard, routeScope) : null;
  const [userSelectedView, setUserSelectedView] = useState<{ cardId: string; view: HistoryViewMode } | null>(null);
  const [enabledSources, setEnabledSources] = useState<{ cardId: string; keys: string[] } | null>(null);
  const [calendarMonthOffset, setCalendarMonthOffset] = useState(0);
  const [visualWindow, setVisualWindow] = useState<HistoryVisualWindow | null>(null);
  const [settingsOpen, setSettingsOpen] = useState(false);
  useEffect(() => { setSettingsOpen(false); }, [displayCard?.cardId]);
  const [exportOpen, setExportOpen] = useState(false);
  const [exportRangeAtOpen, setExportRangeAtOpen] = useState<RangeValue | null>(null);
  const mobileVisibleIntervalRef = useRef<(() => VisibleInterval) | null>(null);
  const defaultRange = displayCard?.defaultRange ?? '24h';
  const timeViewport = useTimeViewport(
    defaultRange,
    displayCard ? `${displayCard.cardId}:${defaultRange}` : defaultRange,
  );
  const canUseMobileSoilChart = isMobileSoilUplotEnabled({
    buildEnabled: MOBILE_HISTORY_INTERNAL_ENABLED,
    historyUxReady: featureFlags.isReady,
    historyUxEnabled: featureFlags.historyEnabled,
    isMobile: !isDesktop,
    cardType: displayCard?.cardType,
  });
  const selectedView = useMemo(() => {
    const selectableViews = selectableViewsForCard(displayCard);
    if (
      displayCard
      && userSelectedView?.cardId === displayCard.cardId
      && selectableViews.includes(userSelectedView.view)
    ) {
      return userSelectedView.view;
    }
    return canUseMobileSoilChart ? 'line-chart' : defaultPrimaryViewForCard(displayCard);
  }, [canUseMobileSoilChart, displayCard, userSelectedView]);
  const shouldRenderAdvanced = selectedView === 'advanced';
  const sourceOptions = useMemo(() => sourceOptionsForCard(displayCard), [displayCard]);
  const allSourceKeys = useMemo(() => sourceOptions.map((source) => source.key), [sourceOptions]);
  const enabledSourceKeys = useMemo(() => {
    if (!displayCard || sourceOptions.length <= 1) return allSourceKeys;
    if (enabledSources?.cardId !== displayCard.cardId) return allSourceKeys;
    const valid = enabledSources.keys.filter((key) => allSourceKeys.includes(key));
    return valid.length > 0 ? valid : allSourceKeys;
  }, [allSourceKeys, displayCard, enabledSources, sourceOptions.length]);
  const selectedSourceKey = sourceOptions.length > 1 && enabledSourceKeys.length === 1
    ? enabledSourceKeys[0]
    : null;
  const mobileSourceKey = selectedSourceKey ?? (sourceOptions.length === 0 && displayCard?.sourceDevices?.length === 1
    ? (typeof displayCard.sourceDevices[0]?.sourceKey === 'string' && displayCard.sourceDevices[0].sourceKey.trim() ? displayCard.sourceDevices[0].sourceKey.trim() : null)
    : null);
  const useMobileSoilUplot = canUseMobileSoilChart && selectedView === 'line-chart' && displayCard?.availability.available === true;
  const requiresCalendarSource = (selectedView === 'calendar' || selectedView === 'soil-profile') && sourceOptions.length > 1 && selectedSourceKey === null;
  const exportDefaultChannels = useMemo(() => {
    if (!displayCard) return [];
    const sourceContext = exportSourceContextForCard(displayCard, selectedSourceKey);
    return sourceContext
      ? cardChannelsForSource(displayCard.cardType, sourceContext)
      : cardChannels(displayCard.cardType);
  }, [displayCard, selectedSourceKey]);
  const canExport = resolvedScope?.type === 'zone' && exportDefaultChannels.length > 0;
  const todayIso = useMemo(todayIsoDate, []);
  const exportInitialRange = useMemo(
    () => exportRangeFromViewport(timeViewport.viewport.range, todayIso),
    [timeViewport.viewport.range, todayIso],
  );
  const handleOpenExport = useCallback(() => {
    setExportRangeAtOpen(exportRangeForOpen({
      uplotActive: useMobileSoilUplot,
      readVisibleInterval: mobileVisibleIntervalRef.current,
      legacyRange: exportInitialRange,
    }));
    setExportOpen(true);
  }, [exportInitialRange, useMobileSoilUplot]);
  const requestAggregation: HistoryAggregationLevel = selectedView === 'daily-min-max'
    ? 'daily'
    : timeViewport.viewport.aggregation;
  const committedWindow = useMemo(
    () => visualWindowFromTimeViewport(timeViewport.viewport),
    [timeViewport.viewport],
  );
  const chartWindow = visualWindow ?? committedWindow ?? undefined;
  const visibleRangeLabel = useMemo(() => {
    const fallback = formatRangeLabel(t, timeViewport.viewport.range.label);
    if (timeViewport.viewport.range.label !== 'custom' || !chartWindow) return fallback;
    const caption = formatWindowCaption(chartWindow.fromMs, chartWindow.toMs);
    return caption === '-' ? fallback : caption;
  }, [chartWindow, t, timeViewport.viewport.range.label]);
  const calendarTimezone = resolvedZone?.timezone || timeViewport.viewport.range.timezone;
  const requestedCalendarMonth = useMemo(
    () => calendarMonthForRange({ ...timeViewport.viewport.range, timezone: calendarTimezone }, calendarMonthOffset),
    [calendarMonthOffset, calendarTimezone, timeViewport.viewport.range],
  );
  const requestRange = useMemo(
    () => (selectedView === 'calendar'
      ? calendarMonthRange(requestedCalendarMonth, calendarTimezone)
      : timeViewport.viewport.range),
    [requestedCalendarMonth, calendarTimezone, selectedView, timeViewport.viewport.range],
  );
  const singleDeviceName = useMemo(() => {
    if (!displayCard) return null;
    const count = displayCard.sourceDeviceCount ?? displayCard.sourceDevices?.length ?? 0;
    if (count !== 1) return null;
    // Prefer display-safe sources; never surface a raw DevEUI-like identifier.
    const candidates = [
      displayCard.sourceDevices?.[0]?.name,
      displayCard.sourceLabels?.[0],
      displayCard.sourceLabel,
    ];
    for (const candidate of candidates) {
      if (typeof candidate !== 'string') continue;
      const value = candidate.trim();
      if (value && !/^[A-Fa-f0-9]{16}$/.test(value)) return value;
    }
    return null;
  }, [displayCard]);
  const cardData = useHistoryCardData({
    scope: resolvedScope,
    cardId: displayCard?.cardId ?? null,
    view: selectedView,
    range: requestRange,
    aggregation: requestAggregation,
    overlays: [],
    sourceKey: selectedSourceKey,
    enabled: Boolean(displayCard?.availability.available && resolvedScope && !shouldRenderAdvanced && !isDesktop && !useMobileSoilUplot && !requiresCalendarSource),
  });
  const advancedData = useHistoryCardAdvancedData({
    scope: resolvedScope,
    cardId: displayCard?.cardId ?? null,
    view: selectedView,
    range: timeViewport.viewport.range,
    aggregation: timeViewport.viewport.aggregation,
    overlays: [],
    sourceKey: selectedSourceKey,
    enabled: Boolean(displayCard?.availability.available && resolvedScope && shouldRenderAdvanced),
  });
  const visibleCardData = useMemo(
    () => selectedSourceKey || enabledSourceKeys.length === 0 || enabledSourceKeys.length === allSourceKeys.length
      ? cardData.data
      : filterHistoryDataSources(cardData.data, enabledSourceKeys),
    [allSourceKeys.length, cardData.data, enabledSourceKeys, selectedSourceKey],
  );
  const recovery = historyRecoveryCapabilities(visibleCardData?.availability?.reasons);
  const recoveryAggregation = recovery.canCoarsenAggregation
    ? coarserRecoveryAggregation(timeViewport.viewport.aggregation, visibleCardData?.aggregation?.level)
    : null;
  const recoveryActive = Boolean(!requiresCalendarSource && visibleCardData?.availability?.available === false && recovery.kind);
  const [inspectorSelection, setInspectorSelection] = useState<HistoryInspectorSelection | null>(null);
  const calendarDaysByDate = useMemo(() => {
    const days = cardData.data?.calendar?.days;
    return new Map((Array.isArray(days) ? days : []).map((day) => [day.date, day]));
  }, [cardData.data?.calendar?.days]);
  const calendarMonthLabel = useMemo(
    () => formatHistoryCalendarMonthLabel(cardData.data?.calendar, requestedCalendarMonth, i18n?.resolvedLanguage || i18n?.language),
    [cardData.data?.calendar, requestedCalendarMonth, i18n?.resolvedLanguage, i18n?.language],
  );
  const sourceChoiceText = t('history.sourceFilter.chooseOne', { defaultValue: 'Choose one source' });
  const viewModeLabel = detailViewModeLabel(t, selectedView, visibleRangeLabel, calendarMonthLabel);

  const handleInspectTimestamp = useCallback((selection: { timestamp: string }) => {
    setInspectorSelection({ kind: 'timestamp', timestamp: selection.timestamp });
  }, []);

  const handleInspectDate = useCallback((selection: HistoryInspectorSelection & { kind: 'date' }) => {
    setInspectorSelection({ kind: 'date', date: selection.date, day: selection.day });
  }, []);

  const handleScrollRootClick = useCallback((event: React.MouseEvent<HTMLElement>) => {
    const date = calendarDateFromTarget(event.target);
    if (date) setInspectorSelection({ kind: 'date', date, day: calendarDaysByDate.get(date) ?? null });
  }, [calendarDaysByDate]);

  const handleScrollRootCalendarPointer = useCallback((event: React.PointerEvent<HTMLElement>) => {
    const date = calendarDateFromTarget(event.target);
    if (date) setInspectorSelection({ kind: 'date', date, day: calendarDaysByDate.get(date) ?? null });
  }, [calendarDaysByDate]);

  const handleScrollRootCalendarMouse = useCallback((event: React.MouseEvent<HTMLElement>) => {
    const date = calendarDateFromTarget(event.target);
    if (date) setInspectorSelection({ kind: 'date', date, day: calendarDaysByDate.get(date) ?? null });
  }, [calendarDaysByDate]);

  const handleResetRange = useCallback(() => {
    if (!displayCard) return;
    setSettingsOpen(false);
    setVisualWindow(null);
    timeViewport.setViewport(
      setTimeViewportRange(displayCard.defaultRange, new Date(), timeViewport.viewport.range.timezone),
    );
  }, [displayCard, timeViewport]);

  const handleViewportChange = useCallback((nextViewport: HistoryTimeViewport) => {
    setVisualWindow(null);
    timeViewport.setViewport(nextViewport);
  }, [timeViewport]);

  const handleAdvancedView = useCallback(() => {
    if (!displayCard || !selectableViewsForCard(displayCard).includes('advanced')) return;
    setSettingsOpen(false);
    setUserSelectedView({ cardId: displayCard.cardId, view: 'advanced' });
  }, [displayCard]);

  const handleRefresh = useCallback(() => {
    setSettingsOpen(false);
    if (shouldRenderAdvanced) {
      void advancedData.refresh();
      return;
    }
    void cardData.refresh();
  }, [advancedData, cardData, shouldRenderAdvanced]);

  const handleCloseInspector = useCallback(() => {
    setInspectorSelection(null);
    window.setTimeout(() => {
      const surface = document.querySelector<HTMLElement>('[data-testid="history-visualization-surface"]');
      surface?.focus();
    }, 0);
  }, []);

  const handleSourceKeysChange = useCallback((keys: string[]) => {
    if (!displayCard) return;
    const valid = keys.filter((key) => allSourceKeys.includes(key));
    setEnabledSources({ cardId: displayCard.cardId, keys: valid.length > 0 ? valid : allSourceKeys });
  }, [allSourceKeys, displayCard]);

  const handleCardSwipe = useCallback((delta: -1 | 1) => {
    if (!displayCard || routeScope?.type !== 'zone' || orderedRouteCards.length <= 1) return;
    const currentIndex = orderedRouteCards.findIndex((card) => card.cardId === displayCard.cardId);
    if (currentIndex < 0) return;

    const nextIndex = delta < 0
      ? (currentIndex + 1) % orderedRouteCards.length
      : (currentIndex - 1 + orderedRouteCards.length) % orderedRouteCards.length;
    const nextCard = orderedRouteCards[nextIndex];
    navigate(`/history/zones/${routeScope.zoneId}/cards/${encodeURIComponent(routeCardIdForCard(nextCard))}`);
  }, [displayCard, navigate, orderedRouteCards, routeScope]);

  const handleViewSwipe = useCallback((delta: -1 | 1) => {
    if (!displayCard) return;
    const views = primaryViewModes(selectableViewsForCard(displayCard));
    if (views.length <= 1) return;
    const currentIndex = Math.max(0, views.indexOf(selectedView));
    const nextIndex = delta < 0
      ? (currentIndex + 1) % views.length
      : (currentIndex - 1 + views.length) % views.length;
    setUserSelectedView({ cardId: displayCard.cardId, view: views[nextIndex] });
  }, [displayCard, selectedView]);

  const handleMonthSwipe = useCallback((delta: -1 | 1) => {
    const baseIso = timeViewport.viewport.range.to ?? timeViewport.viewport.range.from;
    setCalendarMonthOffset((offset) => clampCalendarMonthOffset(baseIso, offset, delta, Date.now(), calendarTimezone));
  }, [timeViewport.viewport.range.to, timeViewport.viewport.range.from, calendarTimezone]);

  const isVisualizationEvent = useCallback((target: EventTarget | null): boolean => {
    return target instanceof Element && Boolean(target.closest(HISTORY_VISUALIZATION_SURFACE_SELECTOR));
  }, []);

  const handleScrollRootPointerDown = useCallback((event: React.PointerEvent<HTMLElement>) => {
    const isAtScrollTop = getPullRefreshScrollTop(event.currentTarget) <= DETAIL_PULL_REFRESH_SCROLL_TOP_TOLERANCE_PX;
    if (
      !isPullRefreshPointerType(event.pointerType)
      || !isAtScrollTop
      || isVisualizationEvent(event.target)
    ) {
      pullStartRef.current = null;
      return;
    }
    pullStartRef.current = {
      pointerId: event.pointerId,
      x: event.clientX,
      y: event.clientY,
      refreshed: false,
    };
  }, [isVisualizationEvent]);

  const handleScrollRootPointerUp = useCallback((event: React.PointerEvent<HTMLElement>) => {
    const selectedDate = calendarDateFromTarget(event.target);
    if (selectedDate) {
      setInspectorSelection({
        kind: 'date',
        date: selectedDate,
        day: calendarDaysByDate.get(selectedDate) ?? null,
      });
      pullStartRef.current = null;
      return;
    }

    const start = pullStartRef.current;
    if (
      !start
      || start.pointerId !== event.pointerId
      || start.refreshed
      || !isPullRefreshPointerType(event.pointerType)
      || isVisualizationEvent(event.target)
    ) {
      pullStartRef.current = null;
      return;
    }

    const deltaY = event.clientY - start.y;
    const deltaX = Math.abs(event.clientX - start.x);
    if (deltaY >= DETAIL_PULL_REFRESH_THRESHOLD_PX && deltaX <= DETAIL_PULL_REFRESH_MAX_HORIZONTAL_PX) {
      start.refreshed = true;
      handleRefresh();
    }
    pullStartRef.current = null;
  }, [calendarDaysByDate, handleRefresh, isVisualizationEvent]);

  useEffect(() => {
    if (!featureFlags.historyEnabled || routeScope?.type !== 'zone' || !resolvedCard) return;
    historyAPI.markZoneCardOpened(routeScope.zoneId, resolvedCard.cardId).catch(() => undefined);
  }, [featureFlags.historyEnabled, resolvedCard, routeScope]);

  useEffect(() => {
    if (!displayCard || enabledSources?.cardId !== displayCard.cardId) return;
    const valid = enabledSources.keys.filter((key) => allSourceKeys.includes(key));
    if (valid.length !== enabledSources.keys.length || valid.length === 0) {
      setEnabledSources(valid.length > 0 ? { cardId: displayCard.cardId, keys: valid } : null);
    }
  }, [allSourceKeys, displayCard, enabledSources]);

  useEffect(() => {
    setCalendarMonthOffset(0);
  }, [
    displayCard?.cardId,
    selectedSourceKey,
    selectedView,
    timeViewport.viewport.range.label,
  ]);

  useEffect(() => {
    setVisualWindow(null);
    setExportOpen(false);
  }, [
    displayCard?.cardId,
    selectedSourceKey,
    selectedView,
    timeViewport.viewport.range.label,
    timeViewport.viewport.range.from,
    timeViewport.viewport.range.to,
  ]);

  if (!validRoute) {
    return (
      <HistoryDetailError
        title={t('history.detail.invalidRouteTitle')}
        body={t('history.detail.invalidRouteBody')}
        backLabel={t('history.detail.backToHistory')}
      />
    );
  }

  if (featureFlags.isLoading || zonesLoading || cardsLoading || gatewayCardsLoading) {
    return (
      <div className="flex min-h-screen items-center justify-center bg-[var(--bg)] px-4">
        <p className="text-sm font-semibold text-[var(--text-tertiary)]">
          {t('history.detail.loading')}
        </p>
      </div>
    );
  }

  if (
    !featureFlags.historyEnabled
    || zonesError
    || cardsError
    || gatewayCardsError
    || (routeScope?.type === 'zone' && !resolvedZone)
    || !displayCard
    || !resolvedScope
  ) {
    return (
      <HistoryDetailError
        title={t('history.detail.notFoundTitle')}
        body={t('history.detail.notFoundBody')}
        backLabel={t('history.detail.backToHistory')}
      />
    );
  }

  if (isDesktop && desktopSelectedCard && desktopScope) {
    return (
      <div className="flex h-screen flex-col overflow-hidden bg-[var(--bg)]">
        <HistoryDesktopDetail
          expandedViewsEnabled={EXPANDED_DATA_VIEWS_ENABLED}
          cards={desktopCards}
          selectedCard={desktopSelectedCard}
          zoneName={resolvedZone?.name ?? null}
          scope={desktopScope}
          onCardSelect={(card) => setDesktopSelectedCardId(card.cardId)}
        />
      </div>
    );
  }

  const legacySoilLine = displayCard.cardType === 'soil' && selectedView === 'line-chart' && !useMobileSoilUplot;

  return (
    <div className={`flex min-h-screen flex-col bg-[var(--bg)] ${isLandscape ? 'h-[100dvh] overflow-hidden' : ''}`}>
      <HistoryDetailHeader
        zoneName={resolvedZone?.name ?? null}
        card={displayCard}
        compact={isLandscape}
        settingsOpen={settingsOpen}
        canExport={canExport}
        canOpenAdvanced={selectableViewsForCard(displayCard).includes('advanced')}
        onSettingsToggle={() => setSettingsOpen((open) => !open)}
        onExport={handleOpenExport}
        onAdvancedView={handleAdvancedView}
        onResetRange={useMobileSoilUplot ? undefined : handleResetRange}
        onRefresh={useMobileSoilUplot ? undefined : handleRefresh}
        sources={sourceOptions}
        enabledSourceKeys={enabledSourceKeys}
        onSourceKeysChange={handleSourceKeysChange}
      />
      <main
        data-testid="history-detail-scroll-root"
        className={`flex min-h-0 flex-1 flex-col ${isLandscape ? 'overflow-hidden' : ''}`}
        onPointerDown={handleScrollRootPointerDown}
        onPointerDownCapture={handleScrollRootCalendarPointer}
        onMouseDownCapture={handleScrollRootCalendarMouse}
        onPointerUpCapture={handleScrollRootPointerUp}
        onClickCapture={handleScrollRootClick}
        onPointerCancel={() => {
          pullStartRef.current = null;
        }}
      >
        {!displayCard.availability.available && (
          <div className="mx-4 mt-4 rounded-lg border border-[var(--warning-bg)] bg-[var(--warning-bg)] px-4 py-3 text-sm text-[var(--warning-text)]">
            {t('history.cardFrame.unavailable')}
          </div>
        )}
        <HistoryVisualizationSurface
          viewport={timeViewport.viewport}
          defaultRange={displayCard.defaultRange}
          activeView={selectedView}
          isZoomed={timeViewport.viewport.range.label === 'custom'}
          onViewportChange={handleViewportChange}
          onInspect={handleInspectTimestamp}
          onVisualWindow={setVisualWindow}
          onCardSwipe={handleCardSwipe}
          onViewSwipe={handleViewSwipe}
          onMonthSwipe={handleMonthSwipe}
          rangeLabel={visibleRangeLabel}
          aggregationLabel={formatAggregationLabel(t, timeViewport.viewport.aggregation)}
          disableGestures={useMobileSoilUplot}
          hideLegacyChrome={useMobileSoilUplot}
          // Keep floating labels clear of the first row of legend chips.
          className={displayCard.cardType === 'environment' || legacySoilLine ? 'pt-7' : ''}
        >
          {!useMobileSoilUplot && <div
            data-testid="view-mode-label"
            className="pointer-events-none absolute left-1 top-1 z-10 rounded px-1.5 py-0.5 text-[10px] font-semibold text-[var(--text-tertiary)]"
            style={{ backgroundColor: 'color-mix(in srgb, var(--bg) 82%, transparent)' }}
          >
            {viewModeLabel}
          </div>}
          {singleDeviceName && (
            <div
              data-testid="single-device-label"
              className="pointer-events-none absolute right-1 top-1 z-10 rounded px-1.5 py-0.5 text-[10px] font-medium text-[var(--text-secondary)]"
              style={{ backgroundColor: 'color-mix(in srgb, var(--bg) 82%, transparent)' }}
            >
              {singleDeviceName}
            </div>
          )}
          {MobileSoilUplotHistory && useMobileSoilUplot && resolvedScope && displayCard ? (
            <Suspense fallback={<div className="min-h-[420px]" role="status" aria-label={t('mobileUplot.loading')} />}>
              <MobileSoilUplotHistory scope={resolvedScope} cardId={displayCard.cardId} sourceKey={mobileSourceKey} visibleIntervalReaderRef={mobileVisibleIntervalRef} />
            </Suspense>
          ) : requiresCalendarSource ? (
            <div data-testid="history-source-choice-required" className="flex min-h-[240px] items-center justify-center rounded-lg border border-dashed border-[var(--border)] bg-[var(--surface)] p-6 text-center">
              <p className="text-sm font-semibold text-[var(--text)]">{sourceChoiceText === 'history.sourceFilter.chooseOne' ? 'Choose one source' : sourceChoiceText}</p>
            </div>
          ) : recoveryActive ? (
            <div data-testid="history-recovery-state" className="flex min-h-[240px] items-center justify-center rounded-lg border border-dashed border-[var(--warning-bg)] bg-[var(--warning-bg)] p-6 text-center">
              <div className="max-w-md space-y-3 text-sm text-[var(--warning-text)]">
                <p className="font-semibold">{t('history.sourceFilter.limitsTitle')}</p>
                <p>{t(recovery.kind === 'raw' ? 'history.sourceFilter.recoveryRaw' : 'history.sourceFilter.recoveryPoint', { defaultValue: recovery.kind === 'raw' ? 'This request covers too many raw readings. Choose one source or shorten the range.' : 'This result is too large. Choose a source or use coarser data.' })}</p>
                <div className="flex flex-wrap justify-center gap-2">
                  {recovery.canChooseSource && (visibleCardData?.limits.availableSources ?? []).map((source) => (
                    <button key={source.sourceKey} type="button" className="rounded border border-[var(--border)] bg-[var(--surface)] px-2 py-1 font-semibold" onClick={() => handleSourceKeysChange([source.sourceKey])}>
                      {source.label || source.sourceKey}
                    </button>
                  ))}
                  {recovery.canShortenRange && (
                    <button type="button" className="rounded border border-[var(--border)] bg-[var(--surface)] px-2 py-1 font-semibold" onClick={() => timeViewport.setViewport(setTimeViewportRange('12h', new Date(), timeViewport.viewport.range.timezone))}>
                      {t('history.sourceFilter.shorterRange')}
                    </button>
                  )}
                  {recoveryAggregation && (
                    <button type="button" className="rounded border border-[var(--border)] bg-[var(--surface)] px-2 py-1 font-semibold" onClick={() => timeViewport.setViewport({ ...timeViewport.viewport, aggregation: recoveryAggregation })}>
                      {t('history.sourceFilter.coarserAggregation')}
                    </button>
                  )}
                </div>
              </div>
            </div>
          ) : (
            <HistoryCardVisualization
              card={displayCard}
              data={visibleCardData}
              selectedView={selectedView}
              isLoading={cardData.isLoading}
              error={cardData.error}
              advancedData={advancedData.data}
              advancedIsLoading={advancedData.isLoading}
              advancedError={advancedData.error}
              window={chartWindow}
              onInspectDate={handleInspectDate}
              selectedCalendarDate={inspectorSelection?.kind === 'date' ? inspectorSelection.date : null}
              requestedCalendarMonth={requestedCalendarMonth}
            />
          )}
        </HistoryVisualizationSurface>
      </main>
      <HistoryInspectorSheet
        card={displayCard}
        data={cardData.data}
        selection={inspectorSelection}
        isOpen={Boolean(inspectorSelection)}
        onClose={handleCloseInspector}
      />
      {resolvedScope.type === 'zone' && (
        <HistoryExportSheet
          isOpen={exportOpen && canExport}
          onClose={() => setExportOpen(false)}
          zoneId={resolvedScope.zoneId}
          todayIso={todayIso}
          defaultChannels={exportDefaultChannels}
          initialRange={exportRangeAtOpen ?? exportInitialRange}
        />
      )}
    </div>
  );
};
