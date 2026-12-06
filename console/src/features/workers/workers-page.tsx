// Workers view (App.vue activeView === 'workers'): the cluster panel with
// the worker list under it.
import { CircleAlert, RotateCw } from 'lucide-react'
import { DataTable, type Column } from '@/components/data-table'
import { EmptyState } from '@/components/empty-state'
import { Timestamp } from '@/components/timestamp'
import { Button } from '@/components/ui/button'
import { useObservation } from '@/context/observation'
import { useI18n } from '@/lib/i18n'
import { ClusterFindingsBanner } from '../cluster/cluster-findings-banner'
import { ClusterPanel } from '../cluster/cluster-panel'
import { workerRows, type WorkerRow } from '../cluster/workers'
import { ToneBadge } from '../tasks/tone-badge'

export function WorkersPage() {
  const { t } = useI18n()
  const { workers, overview, initialized, hasLoadedOnce, lastError, nowRefMs, refresh } =
    useObservation()
  const now = nowRefMs()
  const rows = workerRows(workers, now)
  const columns: Column<WorkerRow>[] = [
    {
      key: 'id',
      header: t('table.worker'),
      cell: (w) => <span className='font-mono font-medium break-all'>{w.worker_id}</span>,
    },
    {
      key: 'status',
      header: t('workersView.status'),
      cell: (w) => (
        <ToneBadge tone={w.online ? 'success' : 'info'} showDot data-online={String(w.online)}>
          {w.online ? t('cluster.workerOnline') : t('cluster.workerOffline')}
        </ToneBadge>
      ),
    },
    {
      key: 'load',
      header: t('workersView.load'),
      className: 'tabular-nums',
      cell: (w) =>
        t('cluster.workerTasks', { tasks: w.task_count, running: w.running, leased: w.leased }),
    },
    {
      key: 'heartbeat',
      header: t('workersView.heartbeat'),
      cell: (w) => (
        <span className='text-muted-foreground text-xs'>
          {t('cluster.lastHeartbeat', { time: '' }).replace(/\s+$/, '')}{' '}
          <Timestamp value={w.last_seen_at} />
        </span>
      ),
    },
  ]
  return (
    <div className='flex min-w-0 flex-col gap-4'>
      <ClusterFindingsBanner />
      <ClusterPanel>
        <DataTable
          testid='worker-table'
          columns={columns}
          rows={rows}
          loading={!initialized}
          rowKey={(w) => w.worker_id}
          rowProps={(w) => ({ 'data-testid': `worker-row-${w.worker_id}` })}
          empty={
            !hasLoadedOnce && lastError ? (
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
            ) : (
              <EmptyState
                title={
                  overview.single_process ? t('cluster.singleProcess') : t('cluster.noWorkers')
                }
                description={overview.single_process ? undefined : t('emptyState.noWorkersDesc')}
              />
            )
          }
          emptyTestid='workers-empty'
        />
      </ClusterPanel>
    </div>
  )
}
