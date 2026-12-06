// "Source Coverage" panel shared by Overview and Sources (App.vue).
// Clicking a source card applies the server-side host/port filter at page 1 and opens Tasks.
import { useNavigate } from '@tanstack/react-router'
import { CircleAlert, Database, RotateCw } from 'lucide-react'
import { CopyButton } from '@/components/copy-button'
import { EmptyState } from '@/components/empty-state'
import { Panel } from '@/components/panel'
import { Button } from '@/components/ui/button'
import { Skeleton } from '@/components/ui/skeleton'
import { useObservation } from '@/context/observation'
import { useSourceLookup } from '@/features/sources/lookup-context'
import { defaultUiFilter } from '@/features/tasks/filter'
import { useTaskFilter } from '@/features/tasks/filter-context'
import { useI18n } from '@/lib/i18n'
import { cn } from '@/lib/utils'
import { sourceKey, sourceStats } from './format'

export function SourceCoveragePanel() {
  const { t } = useI18n()
  const navigate = useNavigate()
  const { dashboard, initialized, hasLoadedOnce, lastError, refresh } = useObservation()
  const { filterBySource } = useSourceLookup()
  const { setFilter, setActiveQuick } = useTaskFilter()
  const sources = dashboard.sources

  function openSourceTasks(host: string, port: number) {
    setActiveQuick('all')
    setFilter(defaultUiFilter)
    void filterBySource(host, port)
    void navigate({ to: '/tasks' })
  }

  return (
    <Panel
      icon={Database}
      title={t('panel.sourceCoverage')}
      hint={t('panel.hosts', { count: sources.length })}
      testid='source-coverage'
    >
      {!initialized && sources.length === 0 ? (
        <div className='grid grid-cols-1 gap-2 sm:grid-cols-2 xl:grid-cols-3'>
          {Array.from({ length: 3 }, (_, i) => (
            <div key={i} className='bg-muted/40 rounded-lg border px-3 py-2.5'>
              <Skeleton className='h-4 w-40' />
              <Skeleton className='mt-2 h-3 w-52' />
            </div>
          ))}
        </div>
      ) : !hasLoadedOnce && lastError ? (
        <EmptyState
          testid='sources-load-failed'
          icon={CircleAlert}
          title={t('emptyState.loadFailedTitle')}
          description={lastError}
          action={
            <Button size='sm' variant='outline' onClick={() => void refresh()}>
              <RotateCw className='size-3.5' />
              {t('emptyState.retry')}
            </Button>
          }
        />
      ) : sources.length > 0 ? (
        <div className='grid grid-cols-1 gap-2 sm:grid-cols-2 xl:grid-cols-3'>
          {sources.map((s) => {
            const addr = sourceKey(s)
            const hasAbnormal = s.abnormal > 0
            const hasDelayed = s.delayed > 0
            return (
              <div
                key={addr}
                role='button'
                tabIndex={0}
                data-testid='source-cell'
                title={t('drawerUx.filterSourceTasks', { source: addr })}
                onClick={() => openSourceTasks(s.host, s.port)}
                onKeyDown={(e) => {
                  if (e.target !== e.currentTarget) return
                  if (e.key === 'Enter' || e.key === ' ') {
                    e.preventDefault()
                    openSourceTasks(s.host, s.port)
                  }
                }}
                className={cn(
                  'group bg-muted/35 hover:bg-accent/60 hover:border-primary/40 duration-micro ease-out-apple flex min-w-0 cursor-pointer items-start justify-between gap-2 rounded-lg border px-3 py-2.5 text-left transition-[background-color,border-color,box-shadow,scale] active:scale-(--motion-scale-press-card)',
                  hasAbnormal && 'border-l-3 border-l-red-500',
                  !hasAbnormal && hasDelayed && 'border-l-3 border-l-amber-500',
                )}
              >
                <div className='min-w-0 flex-1'>
                  <div className='flex items-center gap-1.5'>
                    <span
                      aria-hidden='true'
                      className={cn(
                        'size-1.5 shrink-0 rounded-full',
                        hasAbnormal
                          ? 'bg-red-500'
                          : hasDelayed
                            ? 'bg-amber-500'
                            : s.running > 0
                              ? 'bg-emerald-500'
                              : 'bg-muted-foreground/50',
                      )}
                    />
                    <p className='font-mono text-sm font-medium break-all'>{addr}</p>
                  </div>
                  <p className='text-muted-foreground mt-1 text-xs tabular-nums'>
                    {sourceStats(t, s)}
                  </p>
                </div>
                <CopyButton
                  text={addr}
                  iconOnly
                  size='icon-xs'
                  variant='ghost'
                  label={t('drawerUx.copySourceAddr')}
                  successToast={t('drawerUx.sourceCopied', { source: addr })}
                  onClickStopPropagation
                  className='duration-micro ease-out-apple opacity-65 transition-opacity group-hover:opacity-100'
                />
              </div>
            )
          })}
        </div>
      ) : (
        <EmptyState
          testid='sources-empty'
          title={t('empty.noSources')}
          description={t('emptyState.noSourcesDesc')}
        />
      )}
    </Panel>
  )
}
