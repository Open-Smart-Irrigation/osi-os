import { useCallback, useMemo, useState, type Ref } from 'react';
import { useTranslation } from 'react-i18next';
import type { AnalysisSeries } from '../../analysis/types';
import { computeCorrelation, zonePairs } from '../../analysis/correlation';
import { buildCorrelationOption } from '../../analysis/echartsOptions';
import { axisQuantityLabel, type ChannelMeta } from '../../analysis/channelLabels';
import { useChartTheme } from '../../analysis/chartTheme';
import { canonicalize } from '../../channels/registry';
import { enclosureAxisLabel } from '../../analysis/enclosurePresentation';
import { useQuantityNamer } from '../../analysis/quantityNames';
import { EChart, type EChartHandle } from './EChart';
import { useElementSize } from '../../hooks/useElementSize';
import { CHART_SIZE_STEP } from '../../analysis/chartGeometry';

type AnalysisTranslate = (key: string, options?: Record<string, unknown>) => string;

interface CorrelationPanelProps {
  series: AnalysisSeries[];
  channelMeta: ChannelMeta;
  zoneNameById?: Map<number, string>;
  chartRef?: Ref<EChartHandle>;
}

function distinctChannels(series: AnalysisSeries[]): string[] {
  const seen: string[] = [];
  for (const s of series) {
    const channelKey = canonicalize(s.resolved.channelKey);
    if (!seen.includes(channelKey)) seen.push(channelKey);
  }
  return seen;
}

export function CorrelationPanel({ series, channelMeta, zoneNameById, chartRef }: CorrelationPanelProps) {
  const { t: translate } = useTranslation();
  const t = translate as AnalysisTranslate;
  const channels = useMemo(() => distinctChannels(series), [series]);
  const [channelX, setChannelX] = useState(channels[0] ?? '');
  const [channelY, setChannelY] = useState(channels.find((c) => c !== channels[0]) ?? '');
  const [pooled, setPooled] = useState(false);
  const [chartBoxRef, chartBox] = useElementSize<HTMLDivElement>({ step: CHART_SIZE_STEP });
  const chartTheme = useChartTheme();

  const canonicalChannelX = canonicalize(channelX);
  const canonicalChannelY = canonicalize(channelY);
  const x = channels.includes(canonicalChannelX) ? canonicalChannelX : channels[0] ?? '';
  const y = channels.includes(canonicalChannelY) && canonicalChannelY !== x
    ? canonicalChannelY
    : channels.find((c) => c !== x) ?? '';

  const namer = useQuantityNamer();
  const quantityLabel = useCallback((channelKey: string) => {
    const unit = channelMeta.get(channelKey)?.unit ?? null;
    const drawn = series.filter((item) => canonicalize(item.resolved.channelKey) === channelKey);
    return enclosureAxisLabel(drawn, unit, namer) ?? axisQuantityLabel(channelKey, unit, undefined, namer);
  }, [channelMeta, namer, series]);

  const pairs = useMemo(() => (x && y ? zonePairs(series, x, y, zoneNameById) : []), [series, x, y, zoneNameById]);
  const result = useMemo(
    () => (x && y ? computeCorrelation(series, x, y, { pooled, zoneNames: zoneNameById }) : { groups: [], pooled: null }),
    [series, x, y, pooled, zoneNameById],
  );
  const optionInput = useMemo(
    () => ({
      zonePairs: pairs,
      // The channel, not the first device that reports it: a zone's points can come from other devices.
      channelXLabel: quantityLabel(x),
      channelYLabel: quantityLabel(y),
      channelXUnit: channelMeta.get(x)?.unit,
      channelYUnit: channelMeta.get(y)?.unit,
      viewport: chartBox ?? undefined,
    }),
    [pairs, x, y, channelMeta, quantityLabel, chartBox],
  );
  const option = useMemo(() => buildCorrelationOption({ ...optionInput, theme: chartTheme }), [optionInput, chartTheme]);
  // The PNG export is drawn on white: a dark-theme chart exports from the light option.
  const exportOption = useMemo(() => (chartTheme ? buildCorrelationOption(optionInput) : undefined), [optionInput, chartTheme]);

  if (channels.length < 2) {
    return (
      <div className="flex min-h-[320px] items-center justify-center rounded-md border border-dashed border-[var(--border)] bg-[var(--card)] px-4 text-center text-sm text-[var(--text-secondary)]">
        {t('analysis.correlation.needTwoChannels')}
      </div>
    );
  }

  const rows = [...result.groups, ...(result.pooled ? [result.pooled] : [])];

  return (
    <div className="analysis-correlation flex h-full min-h-[500px] flex-col gap-4">
      <div className="flex flex-wrap items-end gap-3 rounded-md border border-[var(--border)] bg-[var(--card)] p-3">
        <label className="flex min-w-44 max-w-full flex-col gap-1 text-xs font-medium text-[var(--text-secondary)]">
          {t('analysis.correlation.x')}
          <select
            className="max-w-full truncate rounded-md border border-[var(--border)] bg-[var(--surface)] px-3 py-2 text-sm font-normal text-[var(--text)]"
            value={x}
            onChange={(e) => setChannelX(canonicalize(e.target.value))}
          >
            {channels.map((c) => <option key={c} value={c}>{quantityLabel(c)}</option>)}
          </select>
        </label>
        <label className="flex min-w-44 max-w-full flex-col gap-1 text-xs font-medium text-[var(--text-secondary)]">
          {t('analysis.correlation.y')}
          <select
            className="max-w-full truncate rounded-md border border-[var(--border)] bg-[var(--surface)] px-3 py-2 text-sm font-normal text-[var(--text)]"
            value={y}
            onChange={(e) => setChannelY(canonicalize(e.target.value))}
          >
            {channels.map((c) => (
              <option key={c} value={c} disabled={c === x}>{quantityLabel(c)}</option>
            ))}
          </select>
        </label>
        <label className="flex items-center gap-2 rounded-md border border-[var(--border)] px-3 py-2 text-sm text-[var(--text-secondary)]">
          <input
            type="checkbox"
            checked={pooled}
            onChange={(e) => setPooled(e.target.checked)}
            title={t('analysis.pooled.tooltip')}
          />
          {t('analysis.correlation.pooled')}
        </label>
      </div>

      <div ref={chartBoxRef} className="min-h-[320px] flex-1 rounded-md border border-[var(--border)] bg-[var(--card)] p-2">
        <EChart ref={chartRef} option={option} exportOption={exportOption} className="h-full min-h-[320px]" />
      </div>

      <div className="overflow-x-auto rounded-md border border-[var(--border)] bg-[var(--card)]">
        <table className="min-w-full text-left text-sm">
          <thead className="bg-[var(--surface)] text-xs uppercase text-[var(--text-secondary)]">
            <tr>
              <th className="px-3 py-2 font-semibold">{t('analysis.correlation.zone')}</th>
              <th className="px-3 py-2 font-semibold">n</th>
              <th className="px-3 py-2 font-semibold">{t('analysis.correlation.droppedPairs')}</th>
              <th className="px-3 py-2 font-semibold">r</th>
            </tr>
          </thead>
          <tbody className="divide-y divide-[var(--border)]">
            {rows.map((group) => (
              <tr key={group.groupId}>
                <td className="px-3 py-2 font-medium text-[var(--text)]">{group.label}</td>
                <td className="px-3 py-2 text-[var(--text-secondary)]">{group.n}</td>
                <td className="px-3 py-2 text-[var(--text-secondary)]">{group.droppedPairs}</td>
                <td className="px-3 py-2 text-[var(--text-secondary)]">
                  {group.suppressed
                    ? group.suppressionReason === 'ambiguous'
                      ? t('analysis.correlation.ambiguous')
                      : group.suppressionReason === 'missing_device_source'
                        ? t('analysis.correlation.missingSource')
                        : t('analysis.correlation.insufficient', { n: group.n })
                    : group.r?.toFixed(2)}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
      <p className="text-xs text-[var(--text-tertiary)]">{t('analysis.correlation.exploratory')}</p>
    </div>
  );
}
