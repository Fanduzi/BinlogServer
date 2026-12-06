// Shared observation state for every Console page: one refresh runs
// GET /api/dashboard, GET /api/cluster/overview and GET /api/workers together,
// the same trio frontend/src/composables/useDashboard.js refreshAll issues.
//
// The dashboard query is composed from parts owned by different pages, as
// App.vue buildDashboardParams does: the task pager/state filter (Tasks,
// Alerts) and the source host:port filter (Sources). A page updates only its
// part; refresh() always sends the whole query. Overlapping refreshes are
// gated so only the latest response is applied.
import {
  createContext,
  useCallback,
  useContext,
  useEffect,
  useRef,
  useState,
  type ReactNode,
} from 'react'
import {
  getClusterOverview,
  getDashboard,
  isAuthDialogPending,
  listWorkers,
  type ClusterOverview,
  type Dashboard,
  type DashboardParams,
  type Worker,
} from '@/lib/api'
import { inlineErrorText, isUnauthorized } from '@/lib/errors'
import { createLatest } from '@/lib/latest'
import { toTimeMs } from '@/lib/time'
import { notifyError } from '@/lib/notify'

const AUTO_REFRESH_MS = 10_000

const emptyDashboard: Dashboard = {
  generated_at: '',
  threshold_seconds: 30,
  total: 0,
  limit: 100,
  offset: 0,
  summary: {
    total: 0,
    starting: 0,
    running: 0,
    retry_backoff: 0,
    stopped: 0,
    failed: 0,
    normal: 0,
    delayed: 0,
    abnormal: 0,
  },
  tasks: [],
  sources: [],
}

const emptyOverview: ClusterOverview = {
  task_count: 0,
  worker_count: 0,
  running_task_count: 0,
  leased_task_count: 0,
  single_process: false,
}

function applyDashboard(prev: Dashboard, data: Partial<Dashboard> | null): Dashboard {
  if (!data) return prev
  const { total, limit, offset } = data
  if (!Number.isInteger(total) || (total as number) < 0) throw new Error('invalid dashboard total')
  if (!Number.isInteger(limit) || (limit as number) <= 0) throw new Error('invalid dashboard limit')
  if (!Number.isInteger(offset) || (offset as number) < 0)
    throw new Error('invalid dashboard offset')
  return {
    generated_at: data.generated_at || '',
    threshold_seconds: data.threshold_seconds || 30,
    total: total as number,
    limit: limit as number,
    offset: offset as number,
    summary: {
      ...prev.summary,
      ...(data.summary || {}),
      starting: data.summary?.starting ?? 0,
    },
    tasks: Array.isArray(data.tasks) ? data.tasks : [],
    sources: Array.isArray(data.sources) ? data.sources : [],
  }
}

export { toTimeMs }

export interface DashboardQuery {
  /** limit/offset/state from the task pager (features/tasks/sync.tsx). */
  paging: DashboardParams
  /** host/port from the Sources lookup. */
  source: DashboardParams
}

export function composeDashboardParams(query: DashboardQuery): DashboardParams {
  return { ...query.source, ...query.paging }
}

export interface RefreshOptions {
  /** Suppress error toasts (used by background auto-refresh polling). */
  silent?: boolean
}

interface ObservationValue {
  loading: boolean
  initialized: boolean
  hasLoadedOnce: boolean
  authRequired: boolean
  syncAttempt: number
  lastUpdatedAt: number
  lastSyncFailed: boolean
  lastError: string
  autoRefresh: boolean
  setAutoRefresh: (enabled: boolean) => void
  dashboard: Dashboard
  overview: ClusterOverview
  workers: Worker[]
  /** Reference "now": dashboard generated_at when known, else the clock. */
  nowRefMs: () => number
  query: DashboardQuery
  /** Merge the given query parts, then fetch the trio. Resolves false if it failed or was superseded. */
  refresh: (patch?: Partial<DashboardQuery>, options?: RefreshOptions) => Promise<boolean>
}

const ObservationContext = createContext<ObservationValue | null>(null)

function shouldPauseBackgroundRefresh(): boolean {
  if (typeof document === 'undefined') return true
  if (document.hidden) return true
  return document.querySelector('[data-dialog-pause-refresh="true"]') !== null
}

export function ObservationProvider({ children }: { children: ReactNode }) {
  const [loading, setLoading] = useState(false)
  const [initialized, setInitialized] = useState(false)
  const [hasLoadedOnce, setHasLoadedOnce] = useState(false)
  const [authRequired, setAuthRequired] = useState(false)
  const [syncAttempt, setSyncAttempt] = useState(0)
  const [lastUpdatedAt, setLastUpdatedAt] = useState(0)
  const [lastSyncFailed, setLastSyncFailed] = useState(false)
  const [lastError, setLastError] = useState('')
  const [autoRefresh, setAutoRefresh] = useState(false)
  const [dashboard, setDashboard] = useState<Dashboard>(emptyDashboard)
  const [overview, setOverview] = useState<ClusterOverview>(emptyOverview)
  const [workers, setWorkers] = useState<Worker[]>([])
  const [query, setQuery] = useState<DashboardQuery>({ paging: {}, source: {} })
  const queryRef = useRef(query)
  const dashboardRef = useRef(dashboard)
  dashboardRef.current = dashboard
  const latest = useRef(createLatest()).current

  const refresh = useCallback(
    async (patch?: Partial<DashboardQuery>, options?: RefreshOptions) => {
      if (patch) {
        queryRef.current = { ...queryRef.current, ...patch }
        setQuery(queryRef.current)
      }
      const token = latest.begin()
      setLoading(true)
      try {
        // Settle all three so a fast 500 on one endpoint cannot outrun a slower 401 on another.
        const [dRes, oRes, wRes] = await Promise.allSettled([
          getDashboard(composeDashboardParams(queryRef.current)),
          getClusterOverview(),
          listWorkers(),
        ])
        if (!latest.isLatest(token)) return false
        const rejected = [dRes, oRes, wRes].filter(
          (r): r is PromiseRejectedResult => r.status === 'rejected',
        )
        if (rejected.length > 0) {
          const unauth = rejected.some((r) => isUnauthorized(r.reason)) || isAuthDialogPending()
          const primaryErr =
            rejected.find((r) => isUnauthorized(r.reason))?.reason ?? rejected[0].reason
          setInitialized(true)
          setAuthRequired(unauth)
          if (!unauth) setSyncAttempt((n) => n + 1)
          setLastSyncFailed(true)
          setLastError(inlineErrorText(primaryErr))
          if (!options?.silent) notifyError(primaryErr)
          return false
        }
        const d = (dRes as PromiseFulfilledResult<Dashboard>).value
        const o = (oRes as PromiseFulfilledResult<ClusterOverview>).value
        const w = (wRes as PromiseFulfilledResult<Worker[]>).value
        setDashboard(applyDashboard(dashboardRef.current, d))
        if (o) setOverview((prev) => ({ ...prev, ...o }))
        setWorkers(Array.isArray(w) ? w : [])
        setInitialized(true)
        setHasLoadedOnce(true)
        setAuthRequired(false)
        setSyncAttempt((n) => n + 1)
        setLastUpdatedAt(Date.now())
        setLastSyncFailed(false)
        setLastError('')
        return true
      } catch (err) {
        if (latest.isLatest(token)) {
          const unauth = isUnauthorized(err) || isAuthDialogPending()
          setInitialized(true)
          setAuthRequired(unauth)
          if (!unauth) setSyncAttempt((n) => n + 1)
          setLastSyncFailed(true)
          setLastError(inlineErrorText(err))
          if (!options?.silent) notifyError(err)
        }
        return false
      } finally {
        if (latest.isLatest(token)) setLoading(false)
      }
    },
    [latest],
  )

  useEffect(() => {
    if (!autoRefresh) return
    const tick = () => {
      if (shouldPauseBackgroundRefresh()) return
      void refresh(undefined, { silent: true })
    }
    const id = window.setInterval(tick, AUTO_REFRESH_MS)
    const onVisibility = () => {
      if (!document.hidden && !shouldPauseBackgroundRefresh()) {
        void refresh(undefined, { silent: true })
      }
    }
    document.addEventListener('visibilitychange', onVisibility)
    return () => {
      window.clearInterval(id)
      document.removeEventListener('visibilitychange', onVisibility)
    }
  }, [autoRefresh, refresh])

  const nowRefMs = useCallback(() => {
    const ms = toTimeMs(dashboardRef.current.generated_at)
    return ms > 0 ? ms : Date.now()
  }, [])

  return (
    <ObservationContext.Provider
      value={{
        loading,
        initialized,
        hasLoadedOnce,
        authRequired,
        syncAttempt,
        lastUpdatedAt,
        lastSyncFailed,
        lastError,
        autoRefresh,
        setAutoRefresh,
        dashboard,
        overview,
        workers,
        nowRefMs,
        query,
        refresh,
      }}
    >
      {children}
    </ObservationContext.Provider>
  )
}

export function useObservation() {
  const ctx = useContext(ObservationContext)
  if (!ctx) throw new Error('useObservation must be used inside ObservationProvider')
  return ctx
}
