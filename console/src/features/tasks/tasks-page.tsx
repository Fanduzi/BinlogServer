// Tasks / Alerts view: current-page filter panel, global state/source awareness,
// and server-paged task table.
import { useEffect, useMemo, useRef, useState, type ReactNode } from 'react'
import { useNavigate, useParams } from '@tanstack/react-router'
import {
  Bell,
  ChevronDown,
  ChevronLeft,
  ChevronRight,
  CircleAlert,
  CircleCheck,
  Database,
  Info,
  Plus,
  RotateCcw,
  RotateCw,
  SlidersHorizontal,
  Table2,
  X,
} from 'lucide-react'
import { Button } from '@/components/ui/button'
import { DataTable, type Column } from '@/components/data-table'
import { EmptyState } from '@/components/empty-state'
import { Label } from '@/components/ui/label'
import { Panel } from '@/components/panel'
import { SearchInput } from '@/components/search-input'
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from '@/components/ui/select'
import { Timestamp } from '@/components/timestamp'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'
import { useObservation } from '@/context/observation'
import { OpenFindingsPanel } from '@/features/alerts/open-findings-panel'
import { useSourceLookup } from '@/features/sources/lookup-context'
import { useTaskForm } from '@/features/task-form/task-form-dialog'
import { useDebounced } from '@/hooks/use-debounced'
import type { DashboardRow } from '@/lib/api'
import { useI18n } from '@/lib/i18n'
import { cn } from '@/lib/utils'
import {
  REPLICATION_STATUSES,
  TASK_STATES,
  desiredRunLabel,
  failedReasonLabel,
  formatDelay,
  formatReplicationReason,
  isDesiredMismatch,
  leaseRiskLabel,
  leaseRiskTone,
  ownerWorkerLabel,
  replicationStatusLabel,
  replicationTone,
  sourceLabel,
  stateLabel,
  stateTone,
} from './format'
import { PAGE_SIZES, defaultUiFilter, filterRows, quickFilterState, type UiFilter } from './filter'
import { useApplyQuickFilter, useTaskFilter } from './filter-context'
import { ToneBadge } from './tone-badge'

function countActiveFilters(filter: UiFilter, isAlertsView: boolean): number {
  let count = 0
  if (filter.keyword.trim()) count += 1
  if (filter.sourceKeyword.trim()) count += 1
  if (filter.taskState !== 'ALL') count += 1
  if (filter.replicationStatus !== 'ALL') count += 1
  if (!isAlertsView && filter.onlyAlert) count += 1
  if (filter.sortBy !== defaultUiFilter.sortBy) count += 1
  return count
}

export function TasksPage({ view, children }: { view: 'tasks' | 'alerts'; children?: ReactNode }) {
  const { t } = useI18n()
  const navigate = useNavigate()
  const params = useParams({ strict: false }) as { taskId?: string }
  const { dashboard, initialized, hasLoadedOnce, lastError, nowRefMs, query, refresh } =
    useObservation()
  const { clear: clearSourceLookup } = useSourceLookup()
  const { openCreate } = useTaskForm()
  const { filter, setFilter, pager, setPager, activeQuick, setActiveQuick } = useTaskFilter()
  const [mobileFiltersOpen, setMobileFiltersOpen] = useState(false)
  const searchInputRef = useRef<HTMLInputElement>(null)
  const kw = useDebounced(filter.keyword, 300)
  const skw = useDebounced(filter.sourceKeyword, 300)
  const rows = useMemo(
    () => filterRows(dashboard.tasks, filter, kw, skw),
    [dashboard.tasks, filter, kw, skw],
  )
  const now = nowRefMs()
  const total = dashboard.total
  const isAlertsView = view === 'alerts'
  const activeFilterCount = countActiveFilters(filter, isAlertsView)
  const hasGlobalSourceFilter = Boolean(query.source.host)
  const globalSourceText = query.source.port
    ? `${query.source.host}:${query.source.port}`
    : String(query.source.host || '')

  // Press '/' to jump straight into task search when not typing in an input.
  useEffect(() => {
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key !== '/' || e.metaKey || e.ctrlKey || e.altKey) return
      const target = e.target as HTMLElement | null
      if (
        target &&
        (target.tagName === 'INPUT' ||
          target.tagName === 'TEXTAREA' ||
          target.isContentEditable ||
          target.closest('[role="dialog"]'))
      ) {
        return
      }
      e.preventDefault()
      setMobileFiltersOpen(true)
      requestAnimationFrame(() => searchInputRef.current?.focus())
    }
    window.addEventListener('keydown', onKeyDown)
    return () => window.removeEventListener('keydown', onKeyDown)
  }, [])

  function update(patch: Partial<UiFilter>) {
    setFilter((f) => ({ ...f, ...patch }))
    if ('taskState' in patch || 'replicationStatus' in patch || 'onlyAlert' in patch) {
      setActiveQuick(isAlertsView ? 'alert' : 'all')
    }
  }

  function resetFilters() {
    if (isAlertsView) {
      setFilter({ ...defaultUiFilter, onlyAlert: true })
      setActiveQuick('alert')
    } else {
      setFilter(quickFilterState('all', filter))
      setActiveQuick('all')
    }
  }

  const applyQuick = useApplyQuickFilter()

  function openDetail(id: string | number) {
    const idStr = String(id)
    if (params.taskId === idStr) {
      void navigate({ to: isAlertsView ? '/alerts' : '/tasks' })
      return
    }
    void navigate({
      to: isAlertsView ? '/alerts/$taskId' : '/tasks/$taskId',
      params: { taskId: idStr },
    })
  }

  const pageCount = Math.max(1, Math.ceil(total / pager.pageSize))

  const stickyCell =
    'bg-card group-hover/row:bg-secondary group-data-[state=selected]/row:bg-accent sticky right-0 z-10 border-l shadow-[-6px_0_10px_-6px_rgb(0_0_0/0.14)] transition-colors duration-instant ease-out-apple'
  const stickyHead =
    'bg-muted sticky right-0 z-20 border-l shadow-[-6px_0_10px_-6px_rgb(0_0_0/0.14)]'

  const columns: Column<DashboardRow>[] = [
    {
      key: 'id',
      header: t('table.id'),
      headClassName: 'w-[70px]',
      className: 'font-mono text-xs text-muted-foreground tabular-nums',
      cell: (row) => <span data-testid={`task-row-${row.task.id}`}>{row.task.id}</span>,
    },
    {
      key: 'name',
      header: t('table.name'),
      headClassName: 'min-w-[180px]',
      className: 'font-medium',
      cell: (row) => row.task.name,
    },
    {
      key: 'state',
      header: t('table.taskState'),
      cell: (row) => (
        <div className='flex flex-wrap gap-1'>
          <ToneBadge tone={stateTone(row.task.state)} showDot>
            {stateLabel(t, row.task.state)}
          </ToneBadge>
          {row.task.state === 'FAILED' && row.task.failed_reason && (
            <ToneBadge
              tone='danger'
              data-testid='task-failed-reason-tag'
              title={row.task.failed_reason}
              className='font-normal'
            >
              {failedReasonLabel(t, row.task.failed_reason)}
            </ToneBadge>
          )}
          {(row.open_findings ?? 0) > 0 && (
            <ToneBadge tone='warning' data-testid='task-findings-badge'>
              {t('diagnostics.openFindingsCount', { count: row.open_findings })}
            </ToneBadge>
          )}
          {row.task.storage_alert && (
            <ToneBadge tone='danger' data-testid='task-storage-alert-row'>
              {t('detail.storageAlert')}
            </ToneBadge>
          )}
        </div>
      ),
    },
    {
      key: 'desired',
      header: t('table.desiredRun'),
      cell: (row) => {
        const mismatch = isDesiredMismatch(row.task.state, row.task.desired_run)
        return (
          <span
            data-testid={`task-desired-${row.task.id}`}
            title={mismatch ? t('desiredRun.mismatch') : undefined}
            className={cn(
              'text-xs',
              mismatch ? 'font-medium text-amber-700 dark:text-amber-300' : 'text-muted-foreground',
            )}
          >
            {desiredRunLabel(t, row.task.desired_run)}
          </span>
        )
      },
    },
    {
      key: 'owner',
      header: t('table.ownerWorker'),
      className: 'font-mono text-xs',
      cell: (row) => ownerWorkerLabel(row.task),
    },
    {
      key: 'lease',
      header: t('table.leaseRisk'),
      cell: (row) => (
        <ToneBadge tone={leaseRiskTone(row.task, now)}>
          {leaseRiskLabel(t, row.task, now)}
        </ToneBadge>
      ),
    },
    {
      key: 'replication',
      header: t('table.replicationStatus'),
      cell: (row) => {
        const reason = formatReplicationReason(t, row.replication)
        return (
          <div className='flex items-center gap-1'>
            <ToneBadge tone={replicationTone(row.replication?.status)} showDot>
              {replicationStatusLabel(t, row.replication?.status)}
            </ToneBadge>
            {reason !== '--' && (
              <Tooltip>
                <TooltipTrigger
                  type='button'
                  aria-label={reason}
                  onClick={(e) => e.stopPropagation()}
                  className='text-muted-foreground hover:text-foreground rounded-sm p-0.5'
                >
                  <Info className='size-3.5' />
                </TooltipTrigger>
                <TooltipContent className='max-w-sm'>{reason}</TooltipContent>
              </Tooltip>
            )}
          </div>
        )
      },
    },
    {
      key: 'delay',
      header: t('table.delay'),
      className: 'tabular-nums',
      cell: (row) => formatDelay(row.replication?.delay_seconds, row.replication?.has_progress),
    },
    {
      key: 'source',
      header: t('table.source'),
      className: 'font-mono text-xs',
      cell: (row) => sourceLabel(row.task),
    },
    {
      key: 'lastEvent',
      header: t('table.lastEventTime'),
      className: 'text-muted-foreground text-xs',
      cell: (row) => <Timestamp value={row.replication?.last_event_at} relative nowMs={now} />,
    },
    {
      key: 'semi',
      header: t('table.semiSync'),
      className: 'text-xs text-muted-foreground',
      cell: (row) => (row.task.source?.semi_sync ? t('detail.on') : t('detail.off')),
    },
    {
      key: 'actions',
      header: t('table.actions'),
      headClassName: stickyHead,
      className: stickyCell,
      cell: (row) => (
        <Button
          size='sm'
          variant='outline'
          className='h-7 px-2.5 text-xs'
          data-testid={`task-detail-trigger-${row.task.id}`}
          onClick={(e) => {
            e.stopPropagation()
            openDetail(row.task.id)
          }}
        >
          {t('btn.detail')}
        </Button>
      ),
    },
  ]

  const isAbnormalActive = filter.replicationStatus === 'ABNORMAL'
  const isFailedActive = filter.taskState === 'FAILED'
  const isDelayedActive = filter.replicationStatus === 'DELAYED'

  const emptyContent = (() => {
    if (!hasLoadedOnce && lastError) {
      return (
        <EmptyState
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
      )
    }
    if (total === 0 && activeFilterCount === 0 && !hasGlobalSourceFilter) {
      return (
        <EmptyState
          title={t('emptyState.noTasksTitle')}
          description={t('emptyState.noTasksDesc')}
          action={
            <Button size='sm' onClick={() => openCreate()}>
              <Plus className='size-3.5' />
              {t('btn.createTask')}
            </Button>
          }
        />
      )
    }
    if (isAlertsView && activeFilterCount === 0 && !hasGlobalSourceFilter) {
      return (
        <EmptyState
          icon={CircleCheck}
          title={t('emptyState.noAlertsTitle')}
          description={t('emptyState.noAlertsDesc')}
          action={
            <Button
              size='sm'
              variant='outline'
              onClick={() => {
                setFilter(defaultUiFilter)
                setActiveQuick('all')
                void navigate({ to: '/tasks' })
              }}
            >
              {t('emptyState.viewAllTasks')}
            </Button>
          }
        />
      )
    }
    return (
      <EmptyState
        title={t('emptyState.noMatchesTitle')}
        description={t('emptyState.noMatchesDesc')}
        action={
          activeFilterCount > 0 || hasGlobalSourceFilter ? (
            <div className='flex flex-wrap justify-center gap-2'>
              {activeFilterCount > 0 && (
                <Button size='sm' variant='outline' onClick={resetFilters}>
                  <RotateCcw className='size-3.5' />
                  {t('btn.resetFilter')}
                </Button>
              )}
              {hasGlobalSourceFilter && (
                <Button size='sm' variant='outline' onClick={() => void clearSourceLookup()}>
                  <X className='size-3.5' />
                  {t('filter.clearSource')}
                </Button>
              )}
            </div>
          ) : undefined
        }
      />
    )
  })()

  return (
    <div className='flex flex-col gap-4'>
      {hasGlobalSourceFilter && (
        <div
          data-testid='active-source-filter-banner'
          className='motion-surface-in border-primary/30 bg-primary/8 text-foreground flex flex-wrap items-center justify-between gap-2 rounded-lg border px-3.5 py-2 text-sm'
        >
          <div className='flex items-center gap-2'>
            <Database className='text-primary size-4 shrink-0' />
            <span>{t('filter.sourceBanner', { source: globalSourceText })}</span>
          </div>
          <Button
            size='xs'
            variant='outline'
            data-testid='clear-global-source-filter'
            onClick={() => void clearSourceLookup()}
          >
            <X className='size-3' />
            {t('filter.clearSource')}
          </Button>
        </div>
      )}

      {isAlertsView && <OpenFindingsPanel onOpenTask={(id) => openDetail(id)} />}

      <div className='grid gap-4 lg:grid-cols-[272px_minmax(0,1fr)]'>
        <Panel
          icon={SlidersHorizontal}
          title={
            activeFilterCount > 0
              ? t('filter.activeCount', { count: activeFilterCount })
              : t('filter.title')
          }
          actions={
            <Button
              type='button'
              variant='ghost'
              size='xs'
              className='lg:hidden'
              aria-expanded={mobileFiltersOpen}
              onClick={() => setMobileFiltersOpen((v) => !v)}
            >
              <span>{mobileFiltersOpen ? t('filter.toggleHide') : t('filter.toggleShow')}</span>
              <ChevronDown
                className={cn(
                  'duration-fast ease-out-apple size-3.5 transition-transform',
                  mobileFiltersOpen && 'rotate-180',
                )}
              />
            </Button>
          }
          className={cn('self-start', !mobileFiltersOpen && 'gap-0 lg:gap-3')}
          contentClassName={cn(
            'duration-normal ease-out-apple grid lg:visible lg:grid-rows-[1fr] lg:opacity-100',
            mobileFiltersOpen
              ? 'visible grid-rows-[1fr] opacity-100 transition-[grid-template-rows,opacity]'
              : 'invisible grid-rows-[0fr] opacity-0 transition-[grid-template-rows,opacity,visibility]',
          )}
        >
          <div className='min-h-0 overflow-hidden'>
            <div className='flex flex-col gap-3'>
              <div className='flex flex-wrap gap-1.5'>
                {!isAlertsView && (
                  <Button
                    size='xs'
                    variant={filter.onlyAlert ? 'default' : 'outline'}
                    aria-pressed={filter.onlyAlert}
                    onClick={() => applyQuick('alert')}
                  >
                    {t('btn.alertOnly')}
                  </Button>
                )}
                <Button
                  size='xs'
                  variant={isAbnormalActive ? 'default' : 'outline'}
                  aria-pressed={isAbnormalActive}
                  onClick={() => applyQuick('abnormal')}
                >
                  {t('metrics.abnormal')}
                </Button>
                <Button
                  size='xs'
                  variant={isFailedActive ? 'default' : 'outline'}
                  aria-pressed={isFailedActive}
                  onClick={() => applyQuick('failed')}
                >
                  {t('metrics.failed')}
                </Button>
                <Button
                  size='xs'
                  variant={isDelayedActive ? 'default' : 'outline'}
                  aria-pressed={isDelayedActive}
                  onClick={() => applyQuick('delayed')}
                >
                  {t('metrics.delayed')}
                </Button>
              </div>

              <SearchInput
                inputRef={searchInputRef}
                value={filter.keyword}
                placeholder={t('placeholder.searchTask')}
                onValueChange={(keyword) => update({ keyword })}
              />

              <div className='flex flex-col gap-1.5'>
                <Label className='text-muted-foreground text-xs'>
                  {t('filter.taskStateScope')}
                </Label>
                <Select value={filter.taskState} onValueChange={(v) => update({ taskState: v })}>
                  <SelectTrigger className='w-full' data-testid='filter-task-state'>
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
                    <SelectItem value='ALL'>{t('filter.allTaskStates')}</SelectItem>
                    {TASK_STATES.map((s) => (
                      <SelectItem key={s} value={s}>
                        {stateLabel(t, s)}
                      </SelectItem>
                    ))}
                  </SelectContent>
                </Select>
              </div>

              <div className='flex flex-col gap-1.5'>
                <Label className='text-muted-foreground text-xs'>
                  {t('filter.replicationScope')}
                </Label>
                <Select
                  value={filter.replicationStatus}
                  onValueChange={(v) => update({ replicationStatus: v })}
                >
                  <SelectTrigger className='w-full' data-testid='filter-replication-status'>
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
                    <SelectItem value='ALL'>{t('filter.allReplicationStatuses')}</SelectItem>
                    {REPLICATION_STATUSES.map((s) => (
                      <SelectItem key={s} value={s}>
                        {replicationStatusLabel(t, s)}
                      </SelectItem>
                    ))}
                  </SelectContent>
                </Select>
              </div>

              <SearchInput
                value={filter.sourceKeyword}
                placeholder={t('placeholder.filterSource')}
                onValueChange={(sourceKeyword) => update({ sourceKeyword })}
              />

              <div className='flex flex-col gap-1.5'>
                <Label className='text-muted-foreground text-xs'>{t('filter.sortHint')}</Label>
                <Select
                  value={filter.sortBy}
                  onValueChange={(v) => update({ sortBy: v as UiFilter['sortBy'] })}
                >
                  <SelectTrigger className='w-full'>
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
                    <SelectItem value='delay_desc'>{t('filter.sortByDelay')}</SelectItem>
                    <SelectItem value='updated_desc'>{t('filter.sortByUpdated')}</SelectItem>
                    <SelectItem value='name_asc'>{t('filter.sortByName')}</SelectItem>
                  </SelectContent>
                </Select>
              </div>

              <p
                className='text-muted-foreground text-xs leading-relaxed'
                data-testid='filter-scope-note'
              >
                {t('filter.scopeNote')}
              </p>

              <div className='flex items-center justify-between gap-2 border-t pt-2.5'>
                <p
                  className='text-muted-foreground text-xs tabular-nums'
                  data-testid='filter-summary'
                  aria-live='polite'
                  aria-atomic='true'
                >
                  {t('filter.showingCount', { count: rows.length })}
                </p>
                <Button
                  size='xs'
                  variant='outline'
                  disabled={
                    activeFilterCount === 0 && activeQuick === (isAlertsView ? 'alert' : 'all')
                  }
                  onClick={resetFilters}
                >
                  {t('btn.resetFilter')}
                </Button>
              </div>
            </div>
          </div>
        </Panel>

        <Panel
          icon={isAlertsView ? Bell : Table2}
          title={isAlertsView ? t('nav.alerts') : t('nav.tasks')}
          hint={
            <span data-testid='task-filter-count' className='tabular-nums'>
              {isAlertsView
                ? t('filter.alertFilteredCount', { filtered: rows.length, total })
                : t('filter.filteredCount', { filtered: rows.length, total })}
            </span>
          }
        >
          <DataTable
            columns={columns}
            rows={rows}
            loading={!initialized}
            rowKey={(row) => String(row.task.id)}
            selectedRowKey={params.taskId ?? null}
            rowClassName={(row) => `task-row task-row-${row.task.id}`}
            onRowActivate={(row) => openDetail(row.task.id)}
            empty={emptyContent}
            emptyTestid='task-table-empty'
          />

          <div
            className='mt-3 flex flex-wrap items-center justify-end gap-2 text-sm'
            data-testid='task-pager'
          >
            <span className='text-muted-foreground tabular-nums' data-testid='pager-total'>
              {t('pagination.total', { total })}
            </span>
            <Select
              value={String(pager.pageSize)}
              onValueChange={(v) => setPager({ page: 1, pageSize: Number(v) })}
            >
              <SelectTrigger size='sm' className='w-[110px]' data-testid='pager-size'>
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {PAGE_SIZES.map((s) => (
                  <SelectItem key={s} value={String(s)}>
                    {t('pagination.perPage', { size: s })}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
            <Button
              size='icon'
              variant='outline'
              className='size-8'
              aria-label={t('pagination.prev')}
              disabled={pager.page <= 1}
              onClick={() => setPager((p) => ({ ...p, page: p.page - 1 }))}
            >
              <ChevronLeft />
            </Button>
            {pageWindow(pager.page, pageCount).map((n, i) =>
              n === null ? (
                <span key={`gap-${i}`} className='text-muted-foreground px-1'>
                  …
                </span>
              ) : (
                <Button
                  key={n}
                  size='sm'
                  variant={n === pager.page ? 'default' : 'outline'}
                  className='h-8 min-w-8 px-2 tabular-nums'
                  aria-current={n === pager.page ? 'page' : undefined}
                  data-testid={`pager-page-${n}`}
                  onClick={() => setPager((p) => ({ ...p, page: n }))}
                >
                  {n}
                </Button>
              ),
            )}
            <Button
              size='icon'
              variant='outline'
              className='size-8'
              aria-label={t('pagination.next')}
              disabled={pager.page >= pageCount}
              onClick={() => setPager((p) => ({ ...p, page: p.page + 1 }))}
            >
              <ChevronRight />
            </Button>
          </div>
        </Panel>
      </div>
      {children}
    </div>
  )
}

function pageWindow(page: number, count: number): (number | null)[] {
  if (count <= 7) return Array.from({ length: count }, (_, i) => i + 1)
  const out: (number | null)[] = [1]
  const start = Math.max(2, page - 2)
  const end = Math.min(count - 1, page + 2)
  if (start > 2) out.push(null)
  for (let n = start; n <= end; n++) out.push(n)
  if (end < count - 1) out.push(null)
  out.push(count)
  return out
}
