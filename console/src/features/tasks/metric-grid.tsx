// KPI posture strip: semantic colors stay calm when zero, activate when non-zero,
// and clicking an active filter card on Tasks/Alerts toggles it back off.
import type { Ref } from 'react'
import { Bug, CircleCheck, Hourglass, Layers, Loader, Play, TriangleAlert } from 'lucide-react'
import { useObservation } from '@/context/observation'
import type { DashboardSummary } from '@/lib/api'
import { useI18n } from '@/lib/i18n'
import { useValuePulse } from '@/lib/motion'
import { cn } from '@/lib/utils'
import type { QuickFilter } from './filter'
import { useApplyQuickFilter, useTaskFilter } from './filter-context'

const cards = [
  {
    filter: 'abnormal',
    variant: 'danger',
    icon: TriangleAlert,
    field: 'abnormal',
    valueTestid: 'kpi-abnormal-value',
  },
  {
    filter: 'failed',
    variant: 'danger',
    icon: Bug,
    field: 'failed',
    valueTestid: 'kpi-failed-value',
  },
  {
    filter: 'delayed',
    variant: 'warning',
    icon: Hourglass,
    field: 'delayed',
    valueTestid: 'kpi-delayed-value',
  },
  {
    filter: 'starting',
    variant: 'warning',
    icon: Loader,
    field: 'starting',
    valueTestid: 'kpi-starting-value',
  },
  { filter: 'running', variant: 'neutral', icon: Play, field: 'running', valueTestid: undefined },
  {
    filter: 'normal',
    variant: 'success',
    icon: CircleCheck,
    field: 'normal',
    valueTestid: undefined,
  },
  { filter: 'all', variant: 'neutral', icon: Layers, field: 'total', valueTestid: undefined },
] as const

const labelKey: Record<string, string> = { all: 'metrics.total' }

function KpiCard({
  card,
  val,
  isActive,
  initialized,
  onFilter,
}: {
  card: (typeof cards)[number]
  val: number
  isActive: boolean
  initialized: boolean
  onFilter: (f: QuickFilter) => void
}) {
  const { t } = useI18n()
  const valueRef = useValuePulse(val, initialized)
  const lit = val > 0
  return (
    <button
      type='button'
      data-testid={`kpi-${card.filter}`}
      data-active={isActive}
      aria-pressed={isActive}
      onClick={() => onFilter(card.filter)}
      className={cn(
        'bg-card hover:bg-accent/60 duration-micro ease-out-apple rounded-lg border px-3 py-2.5 text-left shadow-xs transition-[background-color,border-color,box-shadow,scale] active:scale-(--motion-scale-press-card)',
        'data-[active=true]:border-primary/60 data-[active=true]:ring-ring/50 data-[active=true]:ring-2',
        card.filter === 'all' && 'col-span-2 sm:col-span-2 xl:col-span-1',
        card.variant === 'danger' &&
          (lit ? 'border-l-3 border-l-red-500' : 'border-l-3 border-l-border'),
        card.variant === 'warning' &&
          (lit ? 'border-l-3 border-l-amber-500' : 'border-l-3 border-l-border'),
        card.variant === 'success' &&
          (lit ? 'border-l-3 border-l-emerald-500' : 'border-l-3 border-l-border'),
      )}
    >
      <p className='text-muted-foreground flex items-center gap-1.5 text-xs'>
        <card.icon
          className={cn(
            'duration-fast ease-out-apple size-3.5 shrink-0 transition-colors',
            lit && card.variant === 'danger' && 'text-red-600 dark:text-red-400',
            lit && card.variant === 'warning' && 'text-amber-600 dark:text-amber-400',
            lit && card.variant === 'success' && 'text-emerald-600 dark:text-emerald-400',
          )}
        />
        <span className='truncate'>{t(labelKey[card.filter] || `metrics.${card.filter}`)}</span>
      </p>
      <strong
        ref={valueRef as Ref<HTMLElement>}
        className={cn(
          'duration-fast ease-out-apple mt-0.5 block text-xl font-semibold tracking-tight tabular-nums transition-colors sm:text-2xl',
          lit && card.variant === 'danger' && 'text-red-600 dark:text-red-400',
          lit && card.variant === 'warning' && 'text-amber-700 dark:text-amber-300',
          lit && card.variant === 'success' && 'text-emerald-700 dark:text-emerald-400',
        )}
        data-testid={card.valueTestid}
      >
        {val}
      </strong>
    </button>
  )
}

export function MetricGrid({
  summary,
  active,
  onFilter,
  initialized = false,
}: {
  summary: DashboardSummary
  active: QuickFilter
  onFilter: (f: QuickFilter) => void
  initialized?: boolean
}) {
  const { t } = useI18n()
  const total = summary.total
  // Backend summary.abnormal already includes failed tasks; max() avoids double-counting.
  const dangerCount = Math.min(total, Math.max(summary.abnormal, summary.failed))
  const delayedCount = Math.min(Math.max(0, total - dangerCount), summary.delayed)
  const normalCount = Math.min(Math.max(0, total - dangerCount - delayedCount), summary.normal)

  // Cumulative GPU scaleX ratios: red overlays amber, amber overlays emerald — zero layout reflow.
  const dangerRatio = total > 0 ? dangerCount / total : 0
  const delayedCumulativeRatio = total > 0 ? (dangerCount + delayedCount) / total : 0
  const normalCumulativeRatio = total > 0 ? (dangerCount + delayedCount + normalCount) / total : 0

  return (
    <section className='flex flex-col gap-2' aria-label={t('drawerUx.healthPosture')}>
      <div className='grid grid-cols-2 gap-2 sm:grid-cols-4 xl:grid-cols-7'>
        {cards.map((card) => (
          <KpiCard
            key={card.filter}
            card={card}
            val={summary[card.field]}
            isActive={active === card.filter}
            initialized={initialized}
            onFilter={onFilter}
          />
        ))}
      </div>
      {total > 0 && (
        <div
          className='bg-muted relative h-1 w-full overflow-hidden rounded-full'
          role='presentation'
          aria-hidden='true'
        >
          <div
            className='duration-normal ease-out-apple absolute inset-0 origin-left bg-emerald-500 transition-transform'
            style={{ transform: `scaleX(${normalCumulativeRatio})` }}
          />
          <div
            className='duration-normal ease-out-apple absolute inset-0 origin-left bg-amber-500 transition-transform'
            style={{ transform: `scaleX(${delayedCumulativeRatio})` }}
          />
          <div
            className='duration-normal ease-out-apple absolute inset-0 origin-left bg-red-500 transition-transform'
            style={{ transform: `scaleX(${dangerRatio})` }}
          />
        </div>
      )}
    </section>
  )
}

/** The KPI strip the shell shows above every page, as App.vue does. */
export function ShellMetricGrid() {
  const { dashboard, initialized } = useObservation()
  const { activeQuick } = useTaskFilter()
  const applyQuick = useApplyQuickFilter()
  return (
    <MetricGrid
      summary={dashboard.summary}
      active={activeQuick}
      onFilter={applyQuick}
      initialized={initialized}
    />
  )
}
