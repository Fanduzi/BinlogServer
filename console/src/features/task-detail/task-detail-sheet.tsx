// Task detail drawer, ported from frontend/src/components/TaskDetailDrawer.vue
// plus its handlers in App.vue. Rendered by the /tasks/$taskId and
// /alerts/$taskId routes, so a detail link opens directly.
import { useCallback, useEffect, useMemo, useRef, useState, type ReactNode } from 'react'
import {
  CircleAlert,
  Clock,
  Download,
  FileText,
  History,
  Info,
  KeyRound,
  Link2,
  Loader2,
  Play,
  Plus,
  RotateCcw,
  ShieldCheck,
  ShieldOff,
  Square,
  Trash2,
  TriangleAlert,
  Undo2,
  Waves,
} from 'lucide-react'
import { toast } from 'sonner'
import { CopyButton } from '@/components/copy-button'
import { EmptyState } from '@/components/empty-state'
import { Timestamp } from '@/components/timestamp'
import { Alert, AlertDescription, AlertTitle } from '@/components/ui/alert'
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from '@/components/ui/alert-dialog'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { Separator } from '@/components/ui/separator'
import {
  Sheet,
  SheetContent,
  SheetDescription,
  SheetHeader,
  SheetTitle,
} from '@/components/ui/sheet'
import { Skeleton } from '@/components/ui/skeleton'
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from '@/components/ui/table'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'
import { useObservation } from '@/context/observation'
import { isUnwaivableFinding, isWaivableFinding } from '@/features/alerts/waive'
import {
  UnwaiveFindingDialog,
  WaiveFindingDialog,
  type UnwaiveTarget,
} from '@/features/alerts/waive-dialog'
import { useTaskForm } from '@/features/task-form/task-form-dialog'
import {
  deleteTask,
  downloadReplayArchive,
  downloadTaskFile,
  getTask,
  listFiles,
  listPITRReplay,
  listTaskFindings,
  retryUpload,
  startTask,
  stopTask,
  type AnyRecord,
  type Finding,
} from '@/lib/api'
import { inlineErrorText } from '@/lib/errors'
import { createLatest } from '@/lib/latest'
import { pollUntil } from '@/lib/poll'
import { useI18n } from '@/lib/i18n'
import { prefersReducedMotion } from '@/lib/motion'
import { notifyError, notifyErrorAsync } from '@/lib/notify'
import { formatBytes } from '@/lib/time'
import { cn } from '@/lib/utils'
import {
  desiredRunLabel,
  failedReasonHint,
  failedReasonLabel,
  findingKindLabel,
  findingSeverityLabel,
  findingSeverityTone,
  formatDelay,
  formatReplicationReason,
  isConfigFixableFailure,
  isDesiredMismatch,
  leaseRiskLabel,
  replicationStatusLabel,
  replicationTone,
  sourceLabel,
  stateLabel,
  stateTone,
  uploadStateTone,
} from '../tasks/format'
import { ToneBadge } from '../tasks/tone-badge'
import {
  canStartTask,
  canStopTask,
  damagedReplayText,
  diskBase,
  effectiveRetention,
  fileServerLabel,
  formatBreak,
  formatCheckpoint,
  formatReplayCommand,
  formatSourceTls,
  formatStart,
  formatUtcForPitr,
  isLeftoverDiskTask,
  locationLabel,
  pendingDumpTitle,
  recoveryRange,
  replayHint,
  saveBlob,
  showBucketOnly,
  showContinuedBanner,
  showStoppedBanner,
  sourceServers,
  sourceSwitches,
  sortEventsChronologically,
  stoppedMove,
  stoppedReasonText,
  storageAlertLines,
  switchWhere,
} from './detail-format'
import { latestVerifiedFromSegments } from './restore-plan'
import { RestorePlanWizard } from './restore-plan-wizard'
import { RUN_HISTORY_LIMIT, TASK_DETAIL_INVENTORY_LIMIT, useTaskDetail } from './use-task-detail'
import { summarizeTaskVerification } from './verification-status'

const WARNING_ALERT_CLASS =
  'border-amber-500/40 bg-amber-500/10 text-amber-900 dark:text-amber-200 [&>svg]:text-amber-600 dark:[&>svg]:text-amber-400'

type PendingAction = 'start' | 'stop' | 'delete' | 'retry-upload' | null

export function TaskDetailSheet({ taskId, onClose }: { taskId: string; onClose: () => void }) {
  const { t } = useI18n()
  const { refresh, nowRefMs } = useObservation()
  const { detail, error, loading, needsAuth, reload, setFiles } = useTaskDetail(taskId)
  const [confirmDelete, setConfirmDelete] = useState(false)
  const [confirmStorageStart, setConfirmStorageStart] = useState(false)
  const [pendingAction, setPendingAction] = useState<PendingAction>(null)
  const pendingActionRef = useRef<PendingAction>(null)
  const [settling, setSettling] = useState(false)
  const [downloadingKey, setDownloadingKey] = useState<string | null>(null)
  const task = detail?.task ?? null
  const activeTaskIdRef = useRef<string | null>(taskId)
  activeTaskIdRef.current = taskId
  const [closing, setClosing] = useState(false)
  const closingRef = useRef(false)
  const closeTimerRef = useRef<number | null>(null)
  const onCloseRef = useRef(onClose)
  onCloseRef.current = onClose

  const clearCloseTimer = useCallback(() => {
    if (closeTimerRef.current != null) {
      window.clearTimeout(closeTimerRef.current)
      closeTimerRef.current = null
    }
  }, [])

  const finishClose = useCallback(() => {
    clearCloseTimer()
    if (!closingRef.current) return
    closingRef.current = false
    onCloseRef.current()
  }, [clearCloseTimer])

  const requestClose = useCallback(() => {
    if (closingRef.current) return
    if (typeof document !== 'undefined' && document.activeElement instanceof HTMLElement) {
      document.activeElement.blur()
    }
    if (prefersReducedMotion()) {
      onCloseRef.current()
      return
    }
    closingRef.current = true
    setClosing(true)
    clearCloseTimer()
    closeTimerRef.current = window.setTimeout(finishClose, 220)
  }, [clearCloseTimer, finishClose])

  useEffect(() => {
    activeTaskIdRef.current = taskId
    clearCloseTimer()
    closingRef.current = false
    setClosing(false)
    return () => {
      activeTaskIdRef.current = null
      clearCloseTimer()
      closingRef.current = false
    }
  }, [taskId, clearCloseTimer])
  const reloadRef = useRef(reload)
  reloadRef.current = reload
  const currentTaskRef = useRef(task)
  currentTaskRef.current = task

  function setAction(next: PendingAction) {
    pendingActionRef.current = next
    setPendingAction(next)
  }

  const { openCreate, openEdit } = useTaskForm()

  // After Start/Stop the task passes through STARTING/STOPPING. Poll the task
  // (GET /api/tasks/{id} only) until it settles, then reload the whole drawer
  // and the list once, so the drawer no longer sticks on "Starting".
  const settleGate = useRef(createLatest()).current
  useEffect(() => {
    setSettling(false)
    return () => settleGate.cancel()
  }, [taskId, settleGate])

  async function settle(targetId: string | number) {
    const idStr = String(targetId)
    if (activeTaskIdRef.current !== idStr) return
    const run = settleGate.begin()
    const current = () => settleGate.isLatest(run) && activeTaskIdRef.current === idStr
    setSettling(true)
    try {
      await reloadRef.current()
      if (!current()) return
      const outcome = await pollUntil({
        fetch: () => getTask(idStr),
        done: (tData: AnyRecord) => !TRANSITIONAL_STATES.has(String(tData?.state || '')),
        intervalMs: SETTLE_POLL_MS,
        maxPolls: SETTLE_MAX_POLLS,
        maxFailures: SETTLE_MAX_FAILURES,
        cancelled: () => !current(),
      })
      // settled, exhausted or failed: one final refresh so the drawer never stays on STARTING/STOPPING.
      if (outcome === 'cancelled' || !current()) return
      await refresh()
      if (!current()) return
      await reloadRef.current()
    } finally {
      if (settleGate.isLatest(run)) setSettling(false)
    }
  }

  async function executeStart(targetId?: string | number) {
    const id = targetId ?? currentTaskRef.current?.id
    if (id == null || pendingActionRef.current) return
    setAction('start')
    try {
      await startTask(id)
      toast.success(t('msg.taskStarted', { id }))
      await refresh()
    } catch (err) {
      notifyError(err)
      setAction(null)
      return
    }
    setAction(null)
    if (activeTaskIdRef.current === String(id)) await settle(id)
  }

  function onStartClick() {
    if (!task || pendingActionRef.current || closingRef.current) return
    if (task.storage_alert) {
      setConfirmStorageStart(true)
      return
    }
    void executeStart(task.id)
  }

  async function onStop() {
    if (!task || pendingActionRef.current || closingRef.current) return
    const id = task.id
    const hasStorageAlert = Boolean(task.storage_alert)
    setAction('stop')
    try {
      await stopTask(id)
      toast.success(
        t('msg.taskStopped', { id }),
        hasStorageAlert
          ? undefined
          : {
              action: {
                label: t('drawerUx.restartAction'),
                onClick: () => {
                  const latestTask = currentTaskRef.current
                  if (
                    latestTask &&
                    String(latestTask.id) === String(id) &&
                    latestTask.storage_alert
                  ) {
                    setConfirmStorageStart(true)
                    return
                  }
                  void executeStart(id)
                },
              },
            },
      )
      await refresh()
    } catch (err) {
      notifyError(err)
      setAction(null)
      return
    }
    setAction(null)
    if (activeTaskIdRef.current === String(id)) await settle(id)
  }

  async function onDelete() {
    if (!task || pendingActionRef.current || closingRef.current) return
    const id = task.id
    setAction('delete')
    settleGate.cancel()
    try {
      await deleteTask(id)
      setConfirmDelete(false)
      toast.success(t('msg.taskDeleted', { id }))
      await refresh()
      if (activeTaskIdRef.current === String(id)) requestClose()
    } catch (err) {
      notifyError(err)
    } finally {
      setAction(null)
    }
  }

  async function onRetryUpload() {
    if (!task || pendingActionRef.current || closingRef.current) return
    const id = task.id
    setAction('retry-upload')
    try {
      await retryUpload(id, 100)
      const updated = await listFiles(id, TASK_DETAIL_INVENTORY_LIMIT)
      if (activeTaskIdRef.current === String(id)) setFiles(updated)
      toast.success(t('msg.retryUploadTriggered'))
    } catch (err) {
      notifyError(err)
    } finally {
      setAction(null)
    }
  }

  async function download(key: string, name: string, fetcher: () => Promise<Blob>, okKey: string) {
    if (downloadingKey) return
    setDownloadingKey(key)
    try {
      saveBlob(name, await fetcher())
      toast.success(t(okKey))
    } catch (err) {
      await notifyErrorAsync(err)
    } finally {
      setDownloadingKey(null)
    }
  }

  function createFollowUpFromGtid(gtidSet: string) {
    if (!task) return
    openCreate({
      name: `${task.name || `task-${task.id}`}-next`,
      source: {
        host: task.source?.host || '127.0.0.1',
        port: Number(task.source?.port || 3306),
        user: task.source?.user || 'repl',
        flavor: task.source?.flavor || 'mysql',
        semi_sync: Boolean(task.source?.semi_sync),
        tls: task.source?.tls,
      },
      start: { mode: 'GTID', gtid_set: gtidSet },
      storage: {
        retention_days: Number(task.storage?.retention_days || 7),
        local_retention_days: Number(task.storage?.local_retention_days || 0),
        bucket_retention_days: Number(task.storage?.bucket_retention_days || 0),
      },
    })
  }

  function createForNewPrimary() {
    if (!task) return
    openCreate({
      name: `${task.name || `task-${task.id}`}-new`,
      source: {
        host: task.source?.host || '',
        port: Number(task.source?.port || 3306),
        user: task.source?.user || 'repl',
        flavor: task.source?.flavor || 'mysql',
        semi_sync: Boolean(task.source?.semi_sync),
        tls: task.source?.tls,
      },
      start: { mode: 'LATEST' },
      storage: {
        retention_days: Number(task.storage?.retention_days || 7),
        local_retention_days: Number(task.storage?.local_retention_days || 0),
        bucket_retention_days: Number(task.storage?.bucket_retention_days || 0),
      },
    })
  }

  const canStart = canStartTask(task?.state)
  const canStop = canStopTask(task?.state)
  const busy = pendingAction !== null

  // Without a valid token only the auth dialog shows; the drawer opens once the token is saved.
  return (
    <Sheet open={!needsAuth && !closing} onOpenChange={(open) => !open && requestClose()}>
      <SheetContent
        data-testid='task-drawer'
        resizable
        inert={closing}
        storageKey='binlog_console_detail_width'
        resizeLabel={t('drawerUx.resizeHandle')}
        onAnimationEnd={(e) => {
          if (
            e.target === e.currentTarget &&
            closingRef.current &&
            e.animationName === 'motion-presence-out'
          ) {
            finishClose()
          }
        }}
        className={cn(
          'w-full gap-0 overflow-y-auto p-0 sm:max-w-[min(72vw,1200px)]',
          closing && 'pointer-events-none',
        )}
      >
        <SheetHeader className='bg-background/95 sticky top-0 z-10 gap-2.5 border-b px-4 py-3 pr-12 backdrop-blur-sm'>
          <div className='flex flex-wrap items-center gap-2'>
            <SheetTitle className='truncate text-base font-semibold'>
              {task?.name ? task.name : `${t('detail.center')} #${taskId}`}
            </SheetTitle>
            <span className='bg-muted text-muted-foreground rounded px-1.5 py-0.5 font-mono text-xs tabular-nums'>
              #{task?.id ?? taskId}
            </span>
            {task && (
              <ToneBadge tone={stateTone(task.state)} showDot data-testid='task-drawer-status'>
                {stateLabel(t, task.state)}
              </ToneBadge>
            )}
            {detail?.replication && (
              <ToneBadge
                tone={replicationTone(detail.replication.status)}
                showDot
                data-testid='task-drawer-replication'
              >
                {replicationStatusLabel(t, detail.replication.status)}
              </ToneBadge>
            )}
            {detail && Math.max(Number(task?.open_findings || 0), detail.findings.length) > 0 && (
              <ToneBadge tone='warning' data-testid='task-drawer-findings-badge'>
                {t('diagnostics.openFindingsCount', {
                  count: Math.max(Number(task?.open_findings || 0), detail.findings.length),
                })}
              </ToneBadge>
            )}
            {settling && (
              <span className='motion-surface-in text-muted-foreground inline-flex items-center gap-1 text-xs'>
                <Loader2 className='size-3 animate-spin' />
                {t('drawerUx.settling')}
              </span>
            )}
          </div>
          <SheetDescription className='sr-only'>{t('detail.center')}</SheetDescription>

          {task && (
            <div className='flex flex-wrap items-center gap-1.5' data-testid='task-drawer-actions'>
              {isLeftoverDiskTask(task) ? (
                <Button
                  size='xs'
                  variant='outline'
                  disabled={busy}
                  data-testid='task-action-adopt'
                  onClick={() => openEdit(task, reload)}
                >
                  {t('btn.adopt')}
                </Button>
              ) : (
                <Button
                  size='xs'
                  variant='outline'
                  disabled={busy}
                  data-testid='task-action-edit'
                  onClick={() => openEdit(task, reload)}
                >
                  {t('btn.edit')}
                </Button>
              )}

              <Tooltip>
                <TooltipTrigger asChild>
                  <span>
                    <Button
                      size='xs'
                      variant={!canStart || task.storage_alert ? 'outline' : 'default'}
                      className={cn(
                        canStart &&
                          !task.storage_alert &&
                          'bg-emerald-600 text-white hover:bg-emerald-700',
                        task.storage_alert &&
                          canStart &&
                          'border-amber-500/50 text-amber-700 hover:bg-amber-500/10 dark:text-amber-300',
                      )}
                      disabled={busy || !canStart}
                      data-testid='task-action-start'
                      onClick={onStartClick}
                    >
                      {pendingAction === 'start' ? (
                        <Loader2 className='size-3 animate-spin' />
                      ) : (
                        <Play className='size-3' />
                      )}
                      {t('btn.start')}
                    </Button>
                  </span>
                </TooltipTrigger>
                {!canStart && <TooltipContent>{t('drawerUx.alreadyRunning')}</TooltipContent>}
              </Tooltip>

              <Tooltip>
                <TooltipTrigger asChild>
                  <span>
                    <Button
                      size='xs'
                      variant={!canStop ? 'outline' : 'default'}
                      className={cn(canStop && 'bg-amber-600 text-white hover:bg-amber-700')}
                      disabled={busy || !canStop}
                      data-testid='task-action-stop'
                      onClick={() => void onStop()}
                    >
                      {pendingAction === 'stop' ? (
                        <Loader2 className='size-3 animate-spin' />
                      ) : (
                        <Square className='size-3' />
                      )}
                      {t('btn.stop')}
                    </Button>
                  </span>
                </TooltipTrigger>
                {!canStop && <TooltipContent>{t('drawerUx.alreadyStopped')}</TooltipContent>}
              </Tooltip>

              <Separator orientation='vertical' className='mx-1 h-4' />

              <Button
                size='xs'
                variant='outline'
                disabled={busy}
                className='border-destructive/40 text-destructive hover:bg-destructive/10 hover:text-destructive'
                data-testid='task-action-delete'
                onClick={() => setConfirmDelete(true)}
              >
                <Trash2 className='size-3' />
                {t('btn.delete')}
              </Button>
            </div>
          )}
        </SheetHeader>

        {!detail && loading && <DetailSkeleton />}

        {!detail && !loading && error && (
          <div className='p-4'>
            <Alert variant='destructive' data-testid='task-drawer-error'>
              <CircleAlert />
              <AlertTitle>
                {t('detail.center')} #{taskId}
              </AlertTitle>
              <AlertDescription>{error}</AlertDescription>
            </Alert>
          </div>
        )}

        {detail && task && (
          <DetailBody
            key={task.id}
            detail={detail}
            now={nowRefMs()}
            pendingAction={pendingAction}
            downloadingKey={downloadingKey}
            onRetryUpload={onRetryUpload}
            onEditTask={() => openEdit(task, reload)}
            onReloadTask={async () => {
              await Promise.all([reload(), refresh()])
            }}
            onCreateFollowUp={createFollowUpFromGtid}
            onCreateForNewPrimary={createForNewPrimary}
            onDownloadFile={(name) =>
              download(
                `file:${name}`,
                name,
                () => downloadTaskFile(task.id, name),
                'msg.segmentDownloaded',
              )
            }
            onDownloadReplay={() =>
              download(
                'replay',
                `task-${task.id}-replay.tar`,
                () => downloadReplayArchive(task.id),
                'msg.replayDownloaded',
              )
            }
            onDownloadPitr={(w) =>
              download(
                'pitr',
                `task-${task.id}-replay.tar`,
                () => downloadReplayArchive(task.id, w),
                'msg.pitrDownloaded',
              )
            }
          />
        )}
      </SheetContent>

      <AlertDialog open={confirmDelete} onOpenChange={(v) => !busy && setConfirmDelete(v)}>
        <AlertDialogContent data-testid='task-delete-confirm'>
          <AlertDialogHeader>
            <AlertDialogTitle>
              {task?.name
                ? t('drawerUx.deleteTitle', { name: task.name })
                : t('msg.deleteConfirmTitle')}
            </AlertDialogTitle>
            <AlertDialogDescription>
              {task && canStop
                ? t('drawerUx.deleteRunningBody', { id: task.id, name: task.name || `#${task.id}` })
                : task
                  ? t('drawerUx.deleteBody', { id: task.id, name: task.name || `#${task.id}` })
                  : t('msg.confirmDelete', { id: taskId })}
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel disabled={busy}>{t('btn.cancel')}</AlertDialogCancel>
            <AlertDialogAction
              variant='destructive'
              disabled={busy}
              onClick={(e) => {
                e.preventDefault()
                void onDelete()
              }}
            >
              {pendingAction === 'delete' && <Loader2 className='size-3.5 animate-spin' />}
              {t('btn.delete')}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>

      <AlertDialog open={confirmStorageStart} onOpenChange={setConfirmStorageStart}>
        <AlertDialogContent data-testid='task-storage-start-confirm'>
          <AlertDialogHeader>
            <AlertDialogTitle>{t('drawerUx.storageStartTitle')}</AlertDialogTitle>
            <AlertDialogDescription>{t('drawerUx.storageStartBody')}</AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>{t('btn.cancel')}</AlertDialogCancel>
            <AlertDialogAction
              variant='destructive'
              onClick={() => {
                setConfirmStorageStart(false)
                void executeStart()
              }}
            >
              {t('drawerUx.storageStartConfirm')}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </Sheet>
  )
}

function DetailSkeleton() {
  return (
    <div className='flex flex-col gap-4 p-4' aria-busy='true'>
      <div className='grid grid-cols-2 gap-2 sm:grid-cols-4'>
        {Array.from({ length: 4 }, (_, i) => (
          <div key={i} className='bg-muted/40 rounded-md p-3'>
            <Skeleton className='h-3 w-16' />
            <Skeleton className='mt-2 h-4 w-24' />
          </div>
        ))}
      </div>
      <div className='rounded-lg border p-4'>
        <Skeleton className='h-4 w-32' />
        <div className='mt-3 grid grid-cols-2 gap-2 sm:grid-cols-4'>
          {Array.from({ length: 4 }, (_, i) => (
            <Skeleton key={i} className='h-12 w-full rounded-md' />
          ))}
        </div>
      </div>
      <div className='rounded-lg border p-4'>
        <Skeleton className='h-4 w-28' />
        <Skeleton className='mt-3 h-24 w-full rounded-md' />
      </div>
    </div>
  )
}

function SectionPanel({
  icon,
  title,
  actions,
  children,
  ...rest
}: {
  icon: ReactNode
  title: ReactNode
  actions?: ReactNode
  children: ReactNode
} & Record<`data-${string}`, string>) {
  return (
    <section className='bg-card min-w-0 rounded-lg border p-4 shadow-xs' {...rest}>
      <div className='mb-3 flex flex-wrap items-center justify-between gap-2'>
        <h3 className='flex items-center gap-2 text-sm font-semibold'>
          <span className='text-muted-foreground'>{icon}</span>
          {title}
        </h3>
        {actions}
      </div>
      {children}
    </section>
  )
}

function Item({
  label,
  copyText,
  children,
  ...rest
}: {
  label: ReactNode
  copyText?: string
  children: ReactNode
} & Record<`data-${string}`, string>) {
  return (
    <div className='bg-muted/40 min-w-0 rounded-md px-3 py-2'>
      <div className='flex items-center justify-between gap-1'>
        <span className='text-muted-foreground block text-xs'>{label}</span>
        {copyText && <CopyButton text={copyText} iconOnly size='icon-xs' variant='ghost' />}
      </div>
      <strong className='mt-0.5 block text-sm font-medium break-all' {...rest}>
        {children}
      </strong>
    </div>
  )
}

const grid = 'grid grid-cols-1 gap-2 sm:grid-cols-2 xl:grid-cols-4'
const pre =
  'bg-muted mt-2 max-w-full overflow-x-auto rounded-md border p-3 font-mono text-xs whitespace-pre'

const TRANSITIONAL_STATES = new Set(['STARTING', 'STOPPING'])
const SETTLE_POLL_MS = 1500
const SETTLE_MAX_POLLS = 20
const SETTLE_MAX_FAILURES = 3

function DetailBody({
  detail,
  now,
  pendingAction,
  downloadingKey,
  onRetryUpload,
  onEditTask,
  onReloadTask,
  onCreateFollowUp,
  onCreateForNewPrimary,
  onDownloadFile,
  onDownloadReplay,
  onDownloadPitr,
}: {
  detail: NonNullable<ReturnType<typeof useTaskDetail>['detail']>
  now: number
  pendingAction: PendingAction
  downloadingKey: string | null
  onRetryUpload: () => void
  onEditTask: () => void
  onReloadTask: () => Promise<void>
  onCreateFollowUp: (gtidSet: string) => void
  onCreateForNewPrimary: () => void
  onDownloadFile: (name: string) => void
  onDownloadReplay: () => void
  onDownloadPitr: (w: { stop: string; start: string; gtid: string; executed: string }) => void
}) {
  const { t } = useI18n()
  const { task, replication, lease, checkpoint, files, replay, recovery, events, findings } = detail
  const runs = detail.runs.slice(0, RUN_HISTORY_LIMIT)
  const servers = sourceServers(task)
  const switches = sourceSwitches(task)

  const [showResolvedFindings, setShowResolvedFindings] = useState(false)
  const [allFindings, setAllFindings] = useState<Finding[] | null>(null)
  const [loadingAllFindings, setLoadingAllFindings] = useState(false)
  const [waiveTarget, setWaiveTarget] = useState<Finding | null>(null)
  const [unwaiveTarget, setUnwaiveTarget] = useState<UnwaiveTarget | null>(null)
  const [observedVerifiedAt, setObservedVerifiedAt] = useState<string | null>(null)
  const findingsHistoryGate = useRef(createLatest()).current

  const [pitr, setPitr] = useState({ stop: '', gtid: '', start: '', executed: '' })
  const [pitrState, setPitrState] = useState<{
    key: string
    result: AnyRecord | null
    error: string
  }>({ key: '', result: null, error: '' })
  const [pitrBuilding, setPitrBuilding] = useState(false)
  const pitrGate = useRef(createLatest()).current

  const pitrKey = JSON.stringify([
    String(task.id),
    pitr.stop.trim(),
    pitr.gtid.trim(),
    pitr.start.trim(),
    pitr.executed.trim(),
  ])

  useEffect(() => {
    pitrGate.cancel()
    findingsHistoryGate.cancel()
    setPitr({ stop: '', gtid: '', start: '', executed: '' })
    setPitrState({ key: '', result: null, error: '' })
    setPitrBuilding(false)
    setShowResolvedFindings(false)
    setAllFindings(null)
    setLoadingAllFindings(false)
    setWaiveTarget(null)
    setUnwaiveTarget(null)
    setObservedVerifiedAt(null)
  }, [task.id, pitrGate, findingsHistoryGate])

  async function loadAllFindingsHistory() {
    const token = findingsHistoryGate.begin()
    setLoadingAllFindings(true)
    try {
      const items = await listTaskFindings(task.id, 200, { all: true })
      if (!findingsHistoryGate.isLatest(token)) return
      setAllFindings(items)
      setShowResolvedFindings(true)
    } catch (err) {
      if (!findingsHistoryGate.isLatest(token)) return
      notifyError(err, t('msg.unknownError'))
    } finally {
      if (findingsHistoryGate.isLatest(token)) setLoadingAllFindings(false)
    }
  }

  async function handleToggleResolvedFindings() {
    if (showResolvedFindings) {
      setShowResolvedFindings(false)
      return
    }
    await loadAllFindingsHistory()
  }

  async function handleWaiveSuccess() {
    await onReloadTask()
    if (showResolvedFindings) {
      await loadAllFindingsHistory()
    }
  }

  const pitrMatches = pitrState.key === pitrKey
  const pitrResult = pitrMatches ? pitrState.result : null
  const pitrError = pitrMatches ? pitrState.error : ''

  const canBuildPitr = Boolean(pitr.stop.trim() || pitr.gtid.trim())
  const pitrBothStops = Boolean(pitr.stop.trim() && pitr.gtid.trim())
  const pitrBothStarts = Boolean(pitr.start.trim() && pitr.executed.trim())
  const pitrCommand = String(pitrResult?.command || '')
  const pitrNote = String(pitrResult?.note || '').trim()
  const replayCommand = useMemo(() => formatReplayCommand(replay), [replay])
  const replayWarning = damagedReplayText(t, task, replay?.warning)
  const pitrWarning = damagedReplayText(t, task, pitrResult?.warning)
  const alertLines = storageAlertLines(t, task)
  const restartGtid =
    task?.storage_alert && typeof task.storage_alert === 'object'
      ? String(task.storage_alert.restart_gtid_set || '').trim()
      : ''
  const breaks: AnyRecord[] = Array.isArray(recovery?.breaks) ? recovery.breaks : []
  const recoveryGtid = String(recovery?.gtid_set || '').trim()
  const latestPitrUtc = formatUtcForPitr(recovery?.latest)
  const stopped = showStoppedBanner(task)
  const continued = showContinuedBanner(task)
  const move = stoppedMove(t, task)
  const checkpointText = formatCheckpoint(t, checkpoint)
  const hasRealCheckpoint = checkpointText !== t('detail.noCheckpoint')
  const delayValue = replication
    ? formatDelay(replication.delay_seconds, replication.has_progress)
    : '--'
  const delayText = delayValue === '--' ? '--' : `${delayValue} ${t('detail.seconds')}`
  const thresholdText =
    replication?.threshold_seconds != null && Number(replication.threshold_seconds) > 0
      ? `${replication.threshold_seconds} ${t('detail.seconds')}`
      : '--'
  const hasUploadFailures = files.some((f) => f.upload_state === 'UPLOAD_FAILED')
  const desiredMismatch = isDesiredMismatch(task.state, task.desired_run)
  const failedReason = String(task.failed_reason || '').trim()
  const showFailedDiagnosis =
    task.state === 'FAILED' &&
    Boolean(failedReason) &&
    !(failedReason === 'STORAGE_INCONSISTENT' && Boolean(task.storage_alert)) &&
    !(failedReason === 'SOURCE_SWITCHOVER' && stopped)
  const failedHint = failedReasonHint(t, failedReason)
  const openFindingCount = Math.max(Number(task.open_findings || 0), findings.length)
  const displayedFindings = showResolvedFindings && allFindings ? allFindings : findings
  const showFindingsSection = openFindingCount > 0 || showResolvedFindings
  const verification = useMemo(
    () => summarizeTaskVerification(files, findings, events, observedVerifiedAt),
    [files, findings, events, observedVerifiedAt],
  )

  async function buildPitr() {
    const stop = pitr.stop.trim()
    const gtid = pitr.gtid.trim()
    if (!stop && !gtid) return
    const buildKey = pitrKey
    const token = pitrGate.begin()
    setPitrBuilding(true)
    setPitrState({ key: buildKey, result: null, error: '' })
    try {
      const res = await listPITRReplay(task.id, {
        stop,
        start: pitr.start.trim(),
        gtid,
        executed: pitr.executed.trim(),
      })
      if (!pitrGate.isLatest(token)) return
      setPitrState({ key: buildKey, result: res, error: '' })
    } catch (err) {
      if (!pitrGate.isLatest(token)) return
      setPitrState({
        key: buildKey,
        result: null,
        error: inlineErrorText(err, t('msg.unknownError')),
      })
    } finally {
      if (pitrGate.isLatest(token)) setPitrBuilding(false)
    }
  }

  return (
    <div className='motion-fade-in flex min-w-0 flex-col gap-4 p-4'>
      <section className='bg-card min-w-0 rounded-lg border p-4 shadow-xs'>
        <div className='text-muted-foreground flex flex-wrap items-center gap-x-4 gap-y-1 text-xs'>
          <span className='font-mono' data-testid='task-drawer-source'>
            {t('detail.source')} {sourceLabel(task)}
          </span>
          <span className='font-mono'>
            {t('detail.clusterKey')} {task.cluster_key || '--'}
          </span>
        </div>

        <div className={cn(grid, 'mt-3')}>
          <Item label={t('detail.desiredRun')}>
            <span
              data-testid='task-desired-run'
              className={cn(desiredMismatch && 'text-amber-700 dark:text-amber-300')}
            >
              {desiredRunLabel(t, task.desired_run)}
            </span>
          </Item>
          <Item label={t('detail.delay')}>
            <span className='tabular-nums'>{delayText}</span>
          </Item>
          <Item label={t('detail.leaseStatus')}>{leaseRiskLabel(t, task, now, lease)}</Item>
          <Item label={t('detail.lastEventTime')}>
            <Timestamp value={replication?.last_event_at} relative nowMs={now} />
          </Item>
        </div>

        {showFailedDiagnosis && (
          <Alert
            className='motion-surface-in border-destructive/40 bg-destructive/5 mt-3 [&>svg]:text-red-700 dark:[&>svg]:text-red-300'
            data-testid='task-failed-reason'
          >
            <CircleAlert />
            <AlertTitle className='line-clamp-none flex flex-wrap items-center gap-2 text-red-700 dark:text-red-300'>
              <span>
                {t('diagnostics.failedTitle', { reason: failedReasonLabel(t, failedReason) })}
              </span>
              <code className='bg-background text-foreground border-border/80 rounded border px-1.5 py-0.5 font-mono text-[11px] font-normal'>
                {failedReason}
              </code>
            </AlertTitle>
            <AlertDescription className='text-foreground space-y-2'>
              {failedHint && <p className='text-foreground'>{failedHint}</p>}
              {task.last_error && (
                <p
                  className='bg-background/90 text-foreground border-border/70 rounded border px-2 py-1.5 font-mono text-xs break-all'
                  data-testid='task-last-error'
                >
                  {task.last_error}
                </p>
              )}
              {isConfigFixableFailure(failedReason) && (
                <div className='pt-1'>
                  <Button
                    size='xs'
                    variant='outline'
                    disabled={pendingAction !== null}
                    data-testid='failed-reason-edit-btn'
                    className='bg-background text-foreground'
                    onClick={onEditTask}
                  >
                    {t('diagnostics.editConfig')}
                  </Button>
                </div>
              )}
            </AlertDescription>
          </Alert>
        )}

        {task.storage_alert && (
          <Alert variant='destructive' className='mt-3' data-testid='task-storage-alert'>
            <CircleAlert />
            <AlertTitle>{t('detail.storageAlert')}</AlertTitle>
            <AlertDescription className='space-y-1.5'>
              {alertLines.map((line, i) => (
                <p key={i} data-testid='task-storage-alert-line'>
                  {line}
                </p>
              ))}
              {restartGtid && (
                <div className='flex flex-wrap items-center gap-2 pt-1.5'>
                  <Button
                    size='xs'
                    variant='outline'
                    data-testid='storage-alert-create-followup'
                    className='bg-background text-foreground'
                    onClick={() => onCreateFollowUp(restartGtid)}
                  >
                    <Plus className='size-3' />
                    {t('drawerUx.createFollowUp')}
                  </Button>
                  <CopyButton
                    text={restartGtid}
                    size='xs'
                    variant='outline'
                    label='GTID'
                    className='bg-background text-foreground'
                  />
                </div>
              )}
            </AlertDescription>
          </Alert>
        )}

        {task.pending_dump_cleanup?.connection_id && (
          <Alert
            className={cn('mt-3', WARNING_ALERT_CLASS)}
            data-testid='task-pending-dump-cleanup'
          >
            <TriangleAlert />
            <AlertTitle className='line-clamp-none'>{pendingDumpTitle(t, task)}</AlertTitle>
          </Alert>
        )}

        {continued && (
          <Alert className={cn('mt-3', WARNING_ALERT_CLASS)} data-testid='task-source-continued'>
            <TriangleAlert />
            <AlertTitle className='line-clamp-none'>{t('detail.sourceContinuedTitle')}</AlertTitle>
            <AlertDescription>{t('detail.sourceContinuedBody')}</AlertDescription>
          </Alert>
        )}

        {stopped && (
          <Alert variant='destructive' className='mt-3' data-testid='task-source-stopped'>
            <CircleAlert />
            <AlertTitle className='line-clamp-none'>{stoppedReasonText(t, task)}</AlertTitle>
            <AlertDescription className='space-y-1.5'>
              {move && <p data-testid='task-source-stopped-move'>{move}</p>}
              <p data-testid='task-source-next'>{t('detail.sourceStoppedNext')}</p>
              <div className='pt-1'>
                <Button
                  size='xs'
                  variant='outline'
                  data-testid='source-stopped-create-new'
                  className='bg-background text-foreground'
                  onClick={onCreateForNewPrimary}
                >
                  <Plus className='size-3' />
                  {t('drawerUx.createNewPrimary')}
                </Button>
              </div>
            </AlertDescription>
          </Alert>
        )}
      </section>

      {showFindingsSection && (
        <SectionPanel
          icon={<TriangleAlert className='size-4 text-amber-600 dark:text-amber-400' />}
          title={t('diagnostics.openFindingsTitle', { count: openFindingCount })}
          data-testid='task-findings'
          actions={
            <div className='flex flex-wrap items-center gap-1.5'>
              <Button
                type='button'
                size='xs'
                variant='outline'
                disabled={loadingAllFindings}
                data-testid='task-findings-toggle-resolved'
                onClick={() => void handleToggleResolvedFindings()}
              >
                {loadingAllFindings ? (
                  <Loader2 className='size-3 animate-spin' />
                ) : (
                  <History className='size-3' />
                )}
                {showResolvedFindings ? t('waive.hideResolved') : t('waive.showResolved')}
              </Button>
              <Button
                type='button'
                size='xs'
                variant='outline'
                data-testid='task-unwaive-btn'
                onClick={() => setUnwaiveTarget({ task_id: String(task.id) })}
              >
                <Undo2 className='size-3' />
                {t('waive.btnManageUnwaive')}
              </Button>
            </div>
          }
        >
          {displayedFindings.length > 0 ? (
            <ul className='space-y-2'>
              {displayedFindings.map((f, idx) => (
                <li
                  key={`${f.kind}-${f.subject || ''}-${f.resolved_at || 'open'}-${idx}`}
                  data-testid='task-finding-item'
                  className='bg-muted/35 flex flex-wrap items-start justify-between gap-2 rounded-md border px-3 py-2 text-xs'
                >
                  <div className='min-w-0 flex-1 space-y-1'>
                    <div className='flex flex-wrap items-center gap-1.5'>
                      <ToneBadge tone={findingSeverityTone(f.severity)} showDot>
                        {findingSeverityLabel(t, f.severity)}
                      </ToneBadge>
                      {f.resolved_at && (
                        <ToneBadge tone='info' data-testid='task-finding-resolved-badge'>
                          {t('waive.resolvedBadge')}
                        </ToneBadge>
                      )}
                      <span className='font-medium' title={f.kind}>
                        {findingKindLabel(t, f.kind)}
                      </span>
                      {f.subject && (
                        <code className='bg-muted text-muted-foreground rounded px-1.5 py-0.5 font-mono text-[11px]'>
                          {f.subject}
                        </code>
                      )}
                    </div>
                    {f.detail && <p className='text-muted-foreground break-words'>{f.detail}</p>}
                  </div>
                  <div className='flex shrink-0 flex-wrap items-center gap-2'>
                    <div className='text-muted-foreground flex items-center gap-2 tabular-nums'>
                      {f.count != null && f.count > 1 && (
                        <span>{t('diagnostics.occurrences', { count: f.count })}</span>
                      )}
                      {f.last_seen && <Timestamp value={f.last_seen} relative nowMs={now} />}
                    </div>
                    {isWaivableFinding(f) && (
                      <Button
                        type='button'
                        size='xs'
                        variant='outline'
                        data-testid='task-finding-waive-btn'
                        onClick={() => setWaiveTarget(f)}
                      >
                        <ShieldOff className='size-3' />
                        {t('waive.btnWaive')}
                      </Button>
                    )}
                    {isUnwaivableFinding(f) && f.subject && (
                      <Button
                        type='button'
                        size='xs'
                        variant='outline'
                        data-testid='task-finding-unwaive-btn'
                        onClick={() =>
                          setUnwaiveTarget({
                            task_id: f.task_id || String(task.id),
                            subject: f.subject,
                            locked: true,
                          })
                        }
                      >
                        <Undo2 className='size-3' />
                        {t('waive.btnUnwaive')}
                      </Button>
                    )}
                  </div>
                </li>
              ))}
            </ul>
          ) : openFindingCount > 0 ? (
            <p className='text-muted-foreground text-xs'>
              {t('diagnostics.findingsFallback', { count: openFindingCount })}
            </p>
          ) : (
            <p className='text-muted-foreground text-xs'>{t('waive.noOpenFindings')}</p>
          )}
        </SectionPanel>
      )}

      <SectionPanel
        icon={<ShieldCheck className='size-4' />}
        title={t('verification.panelTitle')}
        data-testid='task-verification-status'
        actions={
          !showFindingsSection ? (
            <Button
              type='button'
              size='xs'
              variant='outline'
              disabled={loadingAllFindings}
              data-testid='task-verification-history-btn'
              onClick={() => void loadAllFindingsHistory()}
            >
              {loadingAllFindings ? (
                <Loader2 className='size-3 animate-spin' />
              ) : (
                <History className='size-3' />
              )}
              {t('waive.waiveHistoryBtn')}
            </Button>
          ) : undefined
        }
      >
        <p className='text-muted-foreground mb-3 text-xs'>{t('verification.panelHint')}</p>
        <div className='grid grid-cols-1 gap-3 md:grid-cols-2'>
          <div
            className='bg-muted/25 flex flex-col gap-2 rounded-md border p-3'
            data-testid='task-verification-integrity'
          >
            <div className='flex flex-wrap items-center justify-between gap-2'>
              <span className='text-xs font-semibold'>{t('verification.integrityLabel')}</span>
              <ToneBadge
                tone={
                  verification.integrityStatus === 'healthy'
                    ? 'success'
                    : verification.integrityStatus === 'warning'
                      ? 'warning'
                      : verification.integrityStatus === 'failed'
                        ? 'danger'
                        : 'info'
                }
                showDot
                data-testid='task-verification-integrity-badge'
              >
                {verification.integrityStatus === 'healthy'
                  ? t('verification.integrityHealthy')
                  : verification.integrityStatus === 'warning'
                    ? t('verification.integrityWarning')
                    : verification.integrityStatus === 'failed'
                      ? t('verification.integrityFailed')
                      : t('verification.integrityIdle')}
              </ToneBadge>
            </div>
            <div className='grid grid-cols-2 gap-2 text-xs'>
              <div>
                <span className='text-muted-foreground block'>
                  {t('verification.sealedSegments')}
                </span>
                <strong className='font-mono tabular-nums'>{verification.sealedCount}</strong>
              </div>
              <div>
                <span className='text-muted-foreground block'>
                  {t('verification.digestsRecorded')}
                </span>
                <strong className='font-mono tabular-nums'>
                  {verification.sha256Count}/{verification.sealedCount}
                </strong>
              </div>
              <div>
                <span className='text-muted-foreground block'>
                  {t('verification.checksumMatched')}
                </span>
                <strong className='font-mono tabular-nums'>{verification.checksumMatched}</strong>
              </div>
              <div>
                <span className='text-muted-foreground block'>
                  {t('verification.verifyFindingsCount')}
                </span>
                <strong
                  className={cn(
                    'font-mono tabular-nums',
                    verification.openVerifyFindings.length > 0 && 'text-destructive',
                  )}
                >
                  {verification.openVerifyFindings.length}
                </strong>
              </div>
            </div>
            {(verification.checksumMismatched > 0 || verification.checksumUnverified > 0) && (
              <div className='flex flex-wrap gap-1.5 text-xs'>
                {verification.checksumMismatched > 0 && (
                  <ToneBadge tone='danger'>
                    {t('verification.checksumMismatched')}: {verification.checksumMismatched}
                  </ToneBadge>
                )}
                {verification.checksumUnverified > 0 && (
                  <ToneBadge tone='warning'>
                    {t('verification.checksumUnverified')}: {verification.checksumUnverified}
                  </ToneBadge>
                )}
              </div>
            )}
            {verification.lastVerifiedAt && (
              <p className='text-muted-foreground text-xs'>
                {t('verification.lastVerifiedAt')}:{' '}
                <Timestamp value={verification.lastVerifiedAt} relative nowMs={now} />
              </p>
            )}
          </div>

          <div
            className='bg-muted/25 flex flex-col gap-2 rounded-md border p-3'
            data-testid='task-verification-drill'
          >
            <div className='flex flex-wrap items-center justify-between gap-2'>
              <span className='text-xs font-semibold'>{t('verification.drillLabel')}</span>
              <ToneBadge
                tone={
                  verification.drillStatus === 'passed'
                    ? 'success'
                    : verification.drillStatus === 'refused'
                      ? 'warning'
                      : verification.drillStatus === 'failed'
                        ? 'danger'
                        : 'info'
                }
                showDot
                data-testid='task-verification-drill-badge'
              >
                {verification.drillStatus === 'passed'
                  ? t('verification.drillPassed')
                  : verification.drillStatus === 'refused'
                    ? t('verification.drillRefused')
                    : verification.drillStatus === 'failed'
                      ? t('verification.drillFailed')
                      : t('verification.drillNone')}
              </ToneBadge>
            </div>
            {verification.latestDrill ? (
              <div className='space-y-1 text-xs'>
                <div className='text-muted-foreground flex flex-wrap items-center gap-2'>
                  <span>{t('verification.drillLastRun')}:</span>
                  <Timestamp value={verification.latestDrill.time} relative nowMs={now} />
                </div>
                {verification.latestDrill.message && (
                  <p className='font-medium break-words'>{verification.latestDrill.message}</p>
                )}
                {verification.latestDrill.detail && (
                  <p
                    className='text-muted-foreground font-mono text-[11px] break-all'
                    data-testid='task-drill-detail'
                  >
                    {verification.latestDrill.detail}
                  </p>
                )}
                <p className='text-muted-foreground text-[11px] tabular-nums'>
                  {t('verification.drillEventsCount', { count: verification.drillEventsCount })}
                </p>
              </div>
            ) : verification.openDrillFindings.length > 0 ? (
              <div className='space-y-1 text-xs'>
                {verification.openDrillFindings.map((df, i) => (
                  <p key={i} className='text-muted-foreground break-words'>
                    {df.detail || findingKindLabel(t, df.kind)}
                  </p>
                ))}
              </div>
            ) : (
              <p className='text-muted-foreground text-xs'>{t('verification.drillNone')}</p>
            )}
          </div>
        </div>
      </SectionPanel>

      {replication && (
        <SectionPanel
          icon={<Waves className='size-4' />}
          title={t('detail.replicationAndPosition')}
        >
          <div className={grid}>
            <Item
              label={t('detail.checkpoint')}
              copyText={hasRealCheckpoint ? checkpointText : undefined}
              data-testid='task-drawer-checkpoint'
            >
              <span className='font-mono text-xs'>{checkpointText}</span>
            </Item>
            <Item label={t('detail.lastPosition')}>
              <span className='font-mono text-xs tabular-nums'>
                {replication.last_event_file || '-'}:{replication.last_event_pos || 0}
              </span>
            </Item>
            <Item label={t('detail.alertThreshold')}>
              <span className='tabular-nums'>{thresholdText}</span>
            </Item>
            <Item label={t('detail.statusCode')}>
              <span className='font-mono text-xs'>{replication.reason || '--'}</span>
            </Item>
            <Item label={t('detail.errorReason')}>{formatReplicationReason(t, replication)}</Item>
          </div>
        </SectionPanel>
      )}

      <SectionPanel icon={<Info className='size-4' />} title={t('detail.basicInfo')}>
        <div className={grid}>
          <Item label={t('detail.startMode')} data-testid='task-drawer-start'>
            <span className='font-mono text-xs'>{formatStart(task.start)}</span>
          </Item>
          <Item
            label={t('detail.checkpoint')}
            copyText={hasRealCheckpoint ? checkpointText : undefined}
            data-testid='task-drawer-resume'
          >
            <span className='font-mono text-xs'>{checkpointText}</span>
          </Item>
          <Item label={t('form.semiSync')}>
            {task.source?.semi_sync ? t('detail.on') : t('detail.off')}
          </Item>
          <Item label={t('tls.detailLabel')} data-testid='task-drawer-tls'>
            <span className='font-mono text-xs'>{formatSourceTls(t, task.source?.tls)}</span>
          </Item>
          <Item label={t('form.retentionDays')} data-testid='task-drawer-retention'>
            <span className='tabular-nums'>{task.storage?.retention_days || '--'}</span>
          </Item>
          <Item label={t('form.localRetentionDays')} data-testid='task-drawer-local-retention'>
            <span className='tabular-nums'>{effectiveRetention(task.storage, 'local')}</span>
          </Item>
          <Item label={t('form.bucketRetentionDays')} data-testid='task-drawer-bucket-retention'>
            <span className='tabular-nums'>{effectiveRetention(task.storage, 'bucket')}</span>
          </Item>
        </div>
      </SectionPanel>

      {lease && (
        <SectionPanel icon={<KeyRound className='size-4' />} title={t('detail.leaseAndWorker')}>
          <div className={grid}>
            <Item label={t('detail.ownerWorker')} data-testid='task-drawer-worker'>
              <span className='font-mono text-xs'>{lease.owner_worker_id || '--'}</span>
            </Item>
            <Item label={t('detail.epoch')}>
              <span className='tabular-nums'>{lease.epoch || '--'}</span>
            </Item>
            <Item label={t('detail.leaseStatus')}>{leaseRiskLabel(t, task, now, lease)}</Item>
            <Item label={t('detail.updatedAt')}>
              <Timestamp value={lease.updated_at} />
            </Item>
          </div>
        </SectionPanel>
      )}

      {(servers.length > 0 || switches.length > 0) && (
        <SectionPanel
          icon={<Link2 className='size-4' />}
          title={t('detail.sourceChain')}
          data-testid='task-source-chain'
        >
          <p className='text-muted-foreground mb-2 text-xs leading-relaxed'>
            {t('detail.sourceChainHint')}
          </p>
          <ul className='flex flex-col gap-1.5 text-sm'>
            {servers.map((server, index) => (
              <li
                key={`${server.identity}-${index}`}
                data-testid='task-source-server'
                className='flex flex-wrap items-center gap-2'
              >
                <span className='text-muted-foreground text-xs'>
                  {t('detail.serverOrdinal', { n: index + 1 })}
                </span>
                <code className='bg-muted rounded px-1.5 py-0.5 text-xs break-all'>
                  {server.identity}
                </code>
                {server.prefix && server.prefix !== server.identity && (
                  <span className='text-muted-foreground text-xs' data-testid='task-source-stint'>
                    {t('detail.serverPrefix', { prefix: server.prefix })}
                  </span>
                )}
                {server.current && (
                  <ToneBadge tone='success' data-testid='task-source-current'>
                    {t('detail.serverCurrent')}
                  </ToneBadge>
                )}
              </li>
            ))}
          </ul>
          {switches.length > 0 && (
            <ul className='mt-2.5 flex flex-col gap-1.5 border-t pt-2.5 text-sm'>
              {switches.map((sw, index) => (
                <li
                  key={`${sw.old}-${sw.new}-${index}`}
                  data-testid='task-source-switch'
                  className='flex flex-wrap items-center gap-2 text-xs'
                >
                  <Timestamp value={sw.time} className='text-muted-foreground' />
                  <strong className='font-mono break-all'>
                    {sw.old} → {sw.new}
                  </strong>
                  {switchWhere(sw) && (
                    <span className='text-muted-foreground font-mono break-all'>
                      {switchWhere(sw)}
                    </span>
                  )}
                  <ToneBadge tone={sw.continued ? 'success' : sw.resolved ? 'info' : 'danger'}>
                    {sw.continued
                      ? t('detail.switchContinued')
                      : sw.resolved
                        ? t('detail.switchResumed')
                        : t('detail.switchStopped')}
                  </ToneBadge>
                </li>
              ))}
            </ul>
          )}
        </SectionPanel>
      )}

      <SectionPanel icon={<FileText className='size-4' />} title={t('detail.filesAndUpload')}>
        <div className='bg-muted/25 rounded-md border p-3' data-testid='task-recovery-window'>
          <div className='flex flex-wrap items-start justify-between gap-2'>
            <div className='min-w-0'>
              <strong className='text-sm'>{t('detail.recoveryWindow')}</strong>
              <p className='text-muted-foreground text-xs'>{t('detail.recoveryHint')}</p>
            </div>
            {recovery && (
              <ToneBadge
                tone={recovery.continuous ? 'success' : 'warning'}
                showDot
                data-testid='task-recovery-continuous'
              >
                {recovery.continuous ? t('detail.recoveryContinuous') : t('detail.recoveryBroken')}
              </ToneBadge>
            )}
          </div>
          <p
            className='mt-2 font-mono text-sm break-all tabular-nums'
            data-testid='task-recovery-range'
          >
            {recoveryRange(t, recovery)}
          </p>
          {recoveryGtid && (
            <div className='mt-1.5 flex items-start justify-between gap-2'>
              <p
                className='text-muted-foreground font-mono text-xs break-all'
                data-testid='task-recovery-gtid'
              >
                {t('detail.recoveryGtid')}: {recoveryGtid}
              </p>
              <CopyButton text={recoveryGtid} iconOnly size='icon-xs' variant='ghost' />
            </div>
          )}
          {breaks.length > 0 && (
            <Alert className={cn('mt-2', WARNING_ALERT_CLASS)} data-testid='task-recovery-breaks'>
              <TriangleAlert />
              <AlertTitle>{t('detail.recoveryBreaks')}</AlertTitle>
              <AlertDescription>
                <ul className='list-disc pl-4'>
                  {breaks.map((item, index) => (
                    <li key={index} data-testid='task-recovery-break' className='break-all'>
                      {formatBreak(item)}
                    </li>
                  ))}
                </ul>
              </AlertDescription>
            </Alert>
          )}
        </div>

        <div className='mt-3 rounded-md border p-3' data-testid='task-replay'>
          <div className='flex flex-wrap items-start justify-between gap-2'>
            <div className='min-w-0'>
              <strong className='text-sm'>{t('detail.replay')}</strong>
              <p className='text-muted-foreground text-xs' data-testid='task-replay-hint'>
                {replayHint(t, replay)}
              </p>
            </div>
            <div className='flex flex-wrap gap-2'>
              <CopyButton
                text={replayCommand}
                label={t('btn.copyReplay')}
                successToast={t('msg.replayCopied')}
                failToast={t('msg.replayCopyFailed')}
                disabled={!replayCommand}
                testid='task-replay-copy'
              />
              <Button
                size='sm'
                variant='outline'
                disabled={downloadingKey !== null}
                data-testid='task-replay-download'
                onClick={onDownloadReplay}
              >
                {downloadingKey === 'replay' ? (
                  <Loader2 className='size-3.5 animate-spin' />
                ) : (
                  <Download className='size-3.5' />
                )}
                {t('btn.downloadReplay')}
              </Button>
            </div>
          </div>
          {replayWarning && (
            <Alert className={cn('mt-2', WARNING_ALERT_CLASS)} data-testid='task-replay-damaged'>
              <TriangleAlert />
              <AlertTitle className='line-clamp-none'>{replayWarning}</AlertTitle>
            </Alert>
          )}
          {replayCommand ? (
            <pre className={pre} data-testid='task-replay-command'>
              {replayCommand}
            </pre>
          ) : (
            <p className='text-muted-foreground mt-2 text-sm' data-testid='task-replay-command'>
              {t('detail.replayEmpty')}
            </p>
          )}

          <div className='mt-4 border-t pt-3' data-testid='task-pitr'>
            <div className='flex flex-wrap items-center justify-between gap-2'>
              <div>
                <strong className='text-sm'>{t('detail.pitr')}</strong>
                <p className='text-muted-foreground text-xs leading-relaxed'>
                  {t('detail.pitrHint')}
                </p>
              </div>
              {latestPitrUtc && (
                <Button
                  type='button'
                  size='xs'
                  variant='ghost'
                  className='text-primary'
                  data-testid='task-pitr-fill-latest'
                  onClick={() => setPitr((p) => ({ ...p, stop: latestPitrUtc, gtid: '' }))}
                >
                  {t('drawerUx.pitrUseLatest')}
                </Button>
              )}
            </div>
            <div className='mt-2.5 grid grid-cols-1 gap-2.5 sm:grid-cols-2'>
              <div className='flex flex-col gap-1'>
                <Label htmlFor='pitr-stop' className='text-muted-foreground text-xs'>
                  {t('drawerUx.pitrStopLabel')}
                </Label>
                <Input
                  id='pitr-stop'
                  data-testid='task-pitr-stop'
                  value={pitr.stop}
                  placeholder={t('detail.pitrStop')}
                  className='font-mono text-xs'
                  onChange={(e) => setPitr((p) => ({ ...p, stop: e.target.value }))}
                />
              </div>
              <div className='flex flex-col gap-1'>
                <Label htmlFor='pitr-gtid' className='text-muted-foreground text-xs'>
                  {t('drawerUx.pitrGtidLabel')}
                </Label>
                <Input
                  id='pitr-gtid'
                  data-testid='task-pitr-gtid'
                  value={pitr.gtid}
                  placeholder={t('detail.pitrGtid')}
                  className='font-mono text-xs'
                  onChange={(e) => setPitr((p) => ({ ...p, gtid: e.target.value }))}
                />
              </div>
              <div className='flex flex-col gap-1'>
                <Label htmlFor='pitr-start' className='text-muted-foreground text-xs'>
                  {t('drawerUx.pitrStartLabel')}
                </Label>
                <Input
                  id='pitr-start'
                  data-testid='task-pitr-start'
                  value={pitr.start}
                  placeholder={t('detail.pitrStart')}
                  className='font-mono text-xs'
                  onChange={(e) => setPitr((p) => ({ ...p, start: e.target.value }))}
                />
              </div>
              <div className='flex flex-col gap-1'>
                <Label htmlFor='pitr-executed' className='text-muted-foreground text-xs'>
                  {t('drawerUx.pitrExecutedLabel')}
                </Label>
                <Input
                  id='pitr-executed'
                  data-testid='task-pitr-executed'
                  value={pitr.executed}
                  placeholder={t('detail.pitrExecuted')}
                  className='font-mono text-xs'
                  onChange={(e) => setPitr((p) => ({ ...p, executed: e.target.value }))}
                />
              </div>
            </div>
            {(pitrBothStops || pitrBothStarts) && (
              <p className='mt-2 text-xs text-amber-700 dark:text-amber-300'>
                {pitrBothStops ? t('drawerUx.pitrConflictStop') : t('drawerUx.pitrConflictStart')}
              </p>
            )}
            <div className='mt-2.5 flex flex-wrap gap-2'>
              <Button
                size='sm'
                variant='outline'
                data-testid='task-pitr-build'
                disabled={!canBuildPitr || pitrBuilding}
                onClick={() => void buildPitr()}
              >
                {pitrBuilding && <Loader2 className='size-3.5 animate-spin' />}
                {t('btn.buildPitr')}
              </Button>
              <CopyButton
                text={pitrCommand}
                label={t('btn.copyPitr')}
                successToast={t('msg.pitrCopied')}
                failToast={t('msg.pitrCopyFailed')}
                disabled={!pitrCommand}
                testid='task-pitr-copy'
              />
              <Button
                size='sm'
                variant='outline'
                data-testid='task-pitr-download'
                disabled={!canBuildPitr || downloadingKey !== null}
                onClick={() =>
                  onDownloadPitr({
                    stop: pitr.stop.trim(),
                    start: pitr.start.trim(),
                    gtid: pitr.gtid.trim(),
                    executed: pitr.executed.trim(),
                  })
                }
              >
                {downloadingKey === 'pitr' ? (
                  <Loader2 className='size-3.5 animate-spin' />
                ) : (
                  <Download className='size-3.5' />
                )}
                {t('btn.downloadPitr')}
              </Button>
            </div>
            {pitrWarning && (
              <p className='text-muted-foreground mt-2 text-sm' data-testid='task-pitr-damaged'>
                {pitrWarning}
              </p>
            )}
            {pitrError ? (
              <p
                className='motion-surface-in text-destructive mt-2 text-sm break-all'
                data-testid='task-pitr-error'
              >
                {pitrError}
              </p>
            ) : pitrCommand ? (
              <pre className={cn('motion-fade-in', pre)} data-testid='task-pitr-command'>
                {pitrCommand}
              </pre>
            ) : pitrNote ? (
              <p
                className='motion-fade-in text-muted-foreground mt-2 text-sm'
                data-testid='task-pitr-command'
              >
                {pitrNote}
              </p>
            ) : pitrResult ? (
              <p
                className='motion-fade-in text-muted-foreground mt-2 text-sm'
                data-testid='task-pitr-command'
              >
                {t('detail.pitrEmpty')}
              </p>
            ) : null}
          </div>
        </div>

        {hasUploadFailures && (
          <div className='mt-3 flex flex-wrap gap-2'>
            <Button
              size='sm'
              className='bg-amber-600 text-white hover:bg-amber-700'
              disabled={pendingAction !== null}
              data-testid='retry-upload-action'
              onClick={onRetryUpload}
            >
              {pendingAction === 'retry-upload' ? (
                <Loader2 className='size-3.5 animate-spin' />
              ) : (
                <RotateCcw className='size-3.5' />
              )}
              {t('btn.retryUpload')}
            </Button>
          </div>
        )}

        {showBucketOnly(files, replay, pitrResult) && (
          <p
            className='text-muted-foreground mt-2 text-xs leading-relaxed'
            data-testid='task-bucket-only-hint'
          >
            {t('detail.bucketOnly')}
          </p>
        )}

        <div className='mt-3 overflow-x-auto rounded-md border'>
          <Table data-testid='task-files'>
            <TableHeader>
              <TableRow className='bg-muted/40 hover:bg-muted/40'>
                <TableHead>{t('table.file')}</TableHead>
                <TableHead>{t('table.server')}</TableHead>
                <TableHead>{t('table.filePath')}</TableHead>
                <TableHead>{t('table.size')}</TableHead>
                <TableHead>{t('table.startPos')}</TableHead>
                <TableHead>{t('table.endPos')}</TableHead>
                <TableHead>{t('table.location')}</TableHead>
                <TableHead>{t('table.uploadState')}</TableHead>
                <TableHead>{t('table.checksum')}</TableHead>
                <TableHead>{t('table.objectKey')}</TableHead>
                <TableHead>{t('table.actions')}</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {files.map((row, i) => {
                const base = diskBase(row)
                const rawBytes = row.size_bytes
                const isDownloadingThis = downloadingKey === `file:${base}`
                return (
                  <TableRow key={`${base}-${i}`}>
                    <TableCell
                      className='font-mono text-xs font-medium'
                      data-testid={`file-disk-name-${base}`}
                    >
                      {base}
                    </TableCell>
                    <TableCell className='text-xs' data-testid={`file-source-${base}`}>
                      {fileServerLabel(t, row, servers)}
                    </TableCell>
                    <TableCell
                      className='text-muted-foreground font-mono text-xs'
                      data-testid='file-disk-path'
                    >
                      {row.file_path}
                    </TableCell>
                    <TableCell
                      className='text-xs tabular-nums'
                      title={
                        rawBytes != null ? `${Number(rawBytes).toLocaleString()} B` : undefined
                      }
                    >
                      {formatBytes(rawBytes)}
                    </TableCell>
                    <TableCell className='font-mono text-xs tabular-nums'>
                      {row.start_pos}
                    </TableCell>
                    <TableCell className='font-mono text-xs tabular-nums'>{row.end_pos}</TableCell>
                    <TableCell data-testid={`file-location-${base}`}>
                      <ToneBadge tone={row.location === 'both' ? 'success' : 'info'}>
                        {locationLabel(t, row.location)}
                      </ToneBadge>
                    </TableCell>
                    <TableCell data-testid={`file-upload-state-${base}`}>
                      {row.upload_state ? (
                        <ToneBadge tone={uploadStateTone(row.upload_state)}>
                          {row.upload_state}
                        </ToneBadge>
                      ) : (
                        '--'
                      )}
                    </TableCell>
                    <TableCell
                      className='text-muted-foreground font-mono text-xs'
                      data-testid={`file-checksum-${base}`}
                    >
                      {row.checksum || '--'}
                    </TableCell>
                    <TableCell className='text-muted-foreground font-mono text-xs'>
                      {row.object_key || '--'}
                    </TableCell>
                    <TableCell>
                      {base && (
                        <Button
                          size='xs'
                          variant='outline'
                          disabled={downloadingKey !== null}
                          data-testid={`file-download-${base}`}
                          onClick={() => onDownloadFile(base)}
                        >
                          {isDownloadingThis ? (
                            <Loader2 className='size-3 animate-spin' />
                          ) : (
                            <Download className='size-3' />
                          )}
                          {t('btn.download')}
                        </Button>
                      )}
                    </TableCell>
                  </TableRow>
                )
              })}
            </TableBody>
          </Table>
          {files.length === 0 && (
            <EmptyState className='py-6'>{t('emptyState.noFiles')}</EmptyState>
          )}
        </div>
      </SectionPanel>

      <RestorePlanWizard
        taskId={task.id}
        flavor={task.source?.flavor}
        recovery={recovery}
        onSegmentsObserved={(segments) => {
          const latest = latestVerifiedFromSegments(segments)
          if (latest) setObservedVerifiedAt(latest)
        }}
      />

      <SectionPanel
        icon={<Clock className='size-4' />}
        title={t('detail.runHistory', { limit: RUN_HISTORY_LIMIT })}
        data-testid='task-drawer-runs'
      >
        <div className='overflow-x-auto rounded-md border'>
          <Table>
            <TableHeader>
              <TableRow className='bg-muted/40 hover:bg-muted/40'>
                <TableHead>{t('table.runId')}</TableHead>
                <TableHead>{t('table.worker')}</TableHead>
                <TableHead>{t('table.epoch')}</TableHead>
                <TableHead>{t('table.startTime')}</TableHead>
                <TableHead>{t('table.endTime')}</TableHead>
                <TableHead>{t('table.endReason')}</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {runs.map((row, i) => (
                <TableRow key={`${row.run_id}-${i}`}>
                  <TableCell className='font-mono text-xs'>{row.run_id}</TableCell>
                  <TableCell className='font-mono text-xs'>{row.worker_id}</TableCell>
                  <TableCell className='tabular-nums'>{row.epoch}</TableCell>
                  <TableCell className='text-xs'>
                    <Timestamp value={row.started_at} />
                  </TableCell>
                  <TableCell className='text-xs'>
                    <Timestamp value={row.ended_at} />
                  </TableCell>
                  <TableCell className='text-xs'>{row.end_reason || '--'}</TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
          {runs.length === 0 && <EmptyState className='py-6'>{t('empty.noRunHistory')}</EmptyState>}
        </div>
      </SectionPanel>

      <SectionPanel
        icon={<Clock className='size-4' />}
        title={t('detail.eventTimeline')}
        data-testid='task-drawer-events'
      >
        {events.length > 0 ? (
          <ol className='border-border relative ml-2 border-l'>
            {sortEventsChronologically(events).map((ev, idx) => (
              <li
                key={`${ev.sequence}-${ev.type}-${ev.time ?? ''}-${idx}`}
                className='mb-3 ml-4 last:mb-0'
              >
                <span className='bg-primary border-card absolute -left-1.5 mt-1.5 size-3 rounded-full border-2' />
                <Timestamp value={ev.time} className='text-muted-foreground text-xs' />
                <p className='text-sm font-semibold'>{ev.type}</p>
                <p className='text-muted-foreground text-sm break-all'>{ev.message}</p>
                {ev.detail && (
                  <p className='text-muted-foreground mt-0.5 font-mono text-xs break-all'>
                    {ev.detail}
                  </p>
                )}
              </li>
            ))}
          </ol>
        ) : (
          <EmptyState className='py-6'>{t('emptyState.noEvents')}</EmptyState>
        )}
      </SectionPanel>

      <WaiveFindingDialog
        finding={waiveTarget}
        onOpenChange={(open) => {
          if (!open) setWaiveTarget(null)
        }}
        onSuccess={handleWaiveSuccess}
      />

      <UnwaiveFindingDialog
        target={unwaiveTarget}
        onOpenChange={(open) => {
          if (!open) setUnwaiveTarget(null)
        }}
        onSuccess={handleWaiveSuccess}
      />
    </div>
  )
}
