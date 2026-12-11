import { useState } from 'react';
import { useTranslation } from 'react-i18next';
import { seriesColor, seriesDash } from '../../analysis/seriesColors';

type AnalysisTranslate = (key: string, options?: Record<string, unknown>) => string;

interface LegendSeries {
  seriesId: string;
  label: string;
}

interface AnalysisChartLegendProps {
  series: LegendSeries[];
  onRename: (seriesId: string, label: string | null) => void;
}

// A dot for the first palette cycle; a short stroke in the chart's dash pattern once colours repeat.
function LegendSwatch({ index }: { index: number }) {
  const dash = seriesDash(index);
  const color = seriesColor(index);
  if (!dash) return <span className="h-2.5 w-2.5 shrink-0 rounded-full" style={{ backgroundColor: color }} aria-hidden />;
  return (
    <svg width="20" height="10" viewBox="0 0 20 10" className="shrink-0" aria-hidden data-dash={dash.join(' ')}>
      <line x1="0" y1="5" x2="20" y2="5" stroke={color} strokeWidth="2" strokeDasharray={dash.join(' ')} />
    </svg>
  );
}

export function AnalysisChartLegend({ series, onRename }: AnalysisChartLegendProps) {
  const { t: translate } = useTranslation();
  const t = translate as AnalysisTranslate;
  const [editingId, setEditingId] = useState<string | null>(null);
  const [draft, setDraft] = useState('');

  if (series.length === 0) return null;

  const startEdit = (s: LegendSeries) => {
    setEditingId(s.seriesId);
    setDraft(s.label);
  };

  const commit = (seriesId: string) => {
    const trimmed = draft.trim();
    onRename(seriesId, trimmed.length === 0 ? null : trimmed);
    setEditingId(null);
  };

  return (
    <ul className="mt-3 flex min-w-0 flex-wrap items-center justify-center gap-x-4 gap-y-2" aria-label={t('analysis.legend.label')}>
      {series.map((s, i) => (
        <li key={s.seriesId} className="flex min-w-0 max-w-full items-center gap-1.5 text-xs text-[var(--text-secondary)]">
          <LegendSwatch index={i} />
          {editingId === s.seriesId ? (
            <input
              autoFocus
              value={draft}
              onChange={(e) => setDraft(e.target.value)}
              onBlur={() => commit(s.seriesId)}
              onKeyDown={(e) => {
                if (e.key === 'Enter') commit(s.seriesId);
                if (e.key === 'Escape') setEditingId(null);
              }}
              className="w-40 max-w-full rounded border border-[var(--border)] bg-[var(--surface)] px-1 py-0.5 text-xs text-[var(--text)] focus:border-[var(--focus)] focus:outline-none"
              aria-label={t('analysis.legend.rename')}
            />
          ) : (
            <button
              type="button"
              onClick={() => startEdit(s)}
              // The label may be cut with an ellipsis; the title carries it in full.
              title={`${s.label} · ${t('analysis.legend.rename')}`}
              className="flex min-w-0 max-w-full rounded px-0.5 hover:bg-[var(--secondary-bg)] focus:outline-none focus-visible:ring-2 focus-visible:ring-[var(--focus)]"
            >
              <span className="truncate">{s.label}</span>
            </button>
          )}
        </li>
      ))}
    </ul>
  );
}
