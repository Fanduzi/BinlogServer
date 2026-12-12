// Loads the drawer the way useTaskDetail.showDetail does: seven requests
// together, then /lease and /runs allowed to fail.
import { useCallback, useEffect, useRef, useState } from 'react'
import {
  getCheckpoint,
  getRecoveryWindow,
  getReplication,
  getTask,
  getTaskLease,
  listEvents,
  listFiles,
  listReplay,
  listTaskFindings,
  listTaskRuns,
  type AnyRecord,
  type Finding,
  type Task,
} from '@/lib/api'
import { useOnAuthRestored } from '@/hooks/use-auth-restored'
import { inlineErrorText, isUnauthorized } from '@/lib/errors'
import { createLatest } from '@/lib/latest'
import { useI18n } from '@/lib/i18n'
import { notifyError } from '@/lib/notify'
import { shouldFetchCheckpoint } from './detail-format'

export const RUN_HISTORY_LIMIT = 10
// Files window the drawer loads. Replay and its archive take no limit (#305).
export const TASK_DETAIL_INVENTORY_LIMIT = 80

export interface TaskDetail {
  task: Task & AnyRecord
  replication: AnyRecord | null
  lease: AnyRecord | null
  runs: AnyRecord[]
  findings: Finding[]
  checkpoint: AnyRecord | null
  events: AnyRecord[]
  files: AnyRecord[]
  replay: AnyRecord
  recovery: AnyRecord
}

export function useTaskDetail(taskId: string) {
  const { t } = useI18n()
  const tRef = useRef(t)
  tRef.current = t
  const [detail, setDetail] = useState<TaskDetail | null>(null)
  const [error, setError] = useState('')
  const [loading, setLoading] = useState(true)
  // A 401 shows only the auth dialog; the drawer loads again once a token is saved.
  const [needsAuth, setNeedsAuth] = useState(false)
  // Secondary requests (lease/runs/findings) are allowed to fail without blocking the drawer,
  // but if one failed with 401 we still retry once auth is restored.
  const partialNeedsAuthRef = useRef(false)

  // A reload for an older task (or an older reload) must not overwrite a newer one.
  const latest = useRef(createLatest()).current

  const load = useCallback(async () => {
    const id = taskId
    const token = latest.begin()
    try {
      setLoading(true)
      const [task, evs, fs, replaySet, replication, recoveryWindow] = await Promise.all([
        getTask(id),
        listEvents(id, 120),
        listFiles(id, TASK_DETAIL_INVENTORY_LIMIT),
        listReplay(id),
        getReplication(id),
        getRecoveryWindow(id),
      ])
      const hasOpenFindings = Number(task?.open_findings || 0) > 0
      const trackPartialUnauth = <T>(p: Promise<T>): Promise<T> =>
        p.catch((err) => {
          if (isUnauthorized(err) && latest.isLatest(token)) {
            partialNeedsAuthRef.current = true
          }
          throw err
        })
      const [cp, [leaseResult, runsResult, findingsResult]] = await Promise.all([
        shouldFetchCheckpoint(task, fs) ? getCheckpoint(id) : Promise.resolve(null),
        Promise.allSettled([
          trackPartialUnauth(getTaskLease(id)),
          trackPartialUnauth(listTaskRuns(id, RUN_HISTORY_LIMIT)),
          hasOpenFindings
            ? trackPartialUnauth(listTaskFindings(id, 200))
            : Promise.resolve([] as Finding[]),
        ]),
      ])
      const lease = leaseResult.status === 'fulfilled' ? leaseResult.value : null
      const runs = runsResult.status === 'fulfilled' ? runsResult.value : []
      const findings =
        findingsResult.status === 'fulfilled' && Array.isArray(findingsResult.value)
          ? findingsResult.value.filter((f) => !f.resolved_at)
          : []
      const partialUnauth = [leaseResult, runsResult, findingsResult].some(
        (r) => r.status === 'rejected' && isUnauthorized(r.reason),
      )
      if (!latest.isLatest(token)) return
      partialNeedsAuthRef.current = partialUnauth
      setDetail({
        task,
        replication,
        lease,
        runs: Array.isArray(runs) ? runs : [],
        findings,
        checkpoint: cp,
        events: evs || [],
        files: fs || [],
        replay: replaySet || { paths: [] },
        recovery: recoveryWindow || { continuous: true, breaks: [] },
      })
      setError('')
      setNeedsAuth(false)
    } catch (err) {
      if (!latest.isLatest(token)) return
      const fallback = tRef.current('msg.unknownError')
      partialNeedsAuthRef.current = false
      setNeedsAuth(isUnauthorized(err))
      setError(inlineErrorText(err, fallback))
      notifyError(err, fallback)
    } finally {
      if (latest.isLatest(token)) setLoading(false)
    }
  }, [taskId, latest])

  useEffect(() => {
    setDetail(null)
    setError('')
    partialNeedsAuthRef.current = false
    void load()
    return () => latest.cancel()
  }, [load, latest])

  useOnAuthRestored(() => {
    if (needsAuth || partialNeedsAuthRef.current) void load()
  })

  const setFiles = useCallback((files: AnyRecord[]) => {
    setDetail((d) => (d ? { ...d, files } : d))
  }, [])

  return { detail, error, loading, needsAuth, reload: load, setFiles }
}
