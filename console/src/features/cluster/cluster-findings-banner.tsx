// Surfaces active cluster-level health findings (task_id === "_cluster", ADR 0009/0011)
// on Overview and Workers views. Uses the server-filtered /api/tasks/_cluster/findings
// endpoint so task-level floods cannot crowd out cluster alerts, fetches even when
// /api/cluster/overview fails during a metadata outage (gated only on auth), and renders
// nothing when the cluster is healthy.
import { useEffect, useRef, useState } from 'react'
import { CircleAlert, Info, TriangleAlert } from 'lucide-react'
import { Timestamp } from '@/components/timestamp'
import { Alert, AlertDescription, AlertTitle } from '@/components/ui/alert'
import { useObservation } from '@/context/observation'
import {
  findingKindLabel,
  findingSeverityLabel,
  findingSeverityTone,
} from '@/features/tasks/format'
import { ToneBadge } from '@/features/tasks/tone-badge'
import { listTaskFindings, type Finding } from '@/lib/api'
import { useI18n } from '@/lib/i18n'
import { createLatest } from '@/lib/latest'

const CLUSTER_FINDING_TASK = '_cluster'

const WARNING_CLASS =
  'border-amber-500/40 bg-amber-500/10 text-amber-900 dark:text-amber-200 [&>svg]:text-amber-600 dark:[&>svg]:text-amber-400'

export function ClusterFindingsBanner() {
  const { t } = useI18n()
  const { initialized, authRequired, syncAttempt, nowRefMs } = useObservation()
  const [findings, setFindings] = useState<Finding[]>([])
  const gate = useRef(createLatest()).current

  useEffect(() => {
    if (!initialized || authRequired) {
      if (authRequired) setFindings([])
      return
    }
    const token = gate.begin()
    void listTaskFindings(CLUSTER_FINDING_TASK, 200)
      .then((items) => {
        if (!gate.isLatest(token)) return
        setFindings(
          items.filter((f) => (!f.task_id || f.task_id === CLUSTER_FINDING_TASK) && !f.resolved_at),
        )
      })
      .catch(() => {
        if (gate.isLatest(token)) setFindings([])
      })
    return () => gate.cancel()
  }, [initialized, authRequired, syncAttempt, gate])

  if (findings.length === 0) return null

  const hasCritical = findings.some((f) => f.severity === 'CRITICAL')
  const hasWarning = findings.some((f) => f.severity === 'WARNING')
  const now = nowRefMs()

  return (
    <Alert
      data-testid='cluster-findings-banner'
      className={
        hasCritical
          ? 'motion-surface-in border-destructive/40 bg-destructive/5 [&>svg]:text-red-700 dark:[&>svg]:text-red-300'
          : hasWarning
            ? `motion-surface-in ${WARNING_CLASS}`
            : 'motion-surface-in border-border bg-muted/40'
      }
    >
      {hasCritical ? <CircleAlert /> : hasWarning ? <TriangleAlert /> : <Info />}
      <AlertTitle className={hasCritical ? 'text-red-700 dark:text-red-300' : undefined}>
        {t('diagnostics.clusterFindingsTitle', { count: findings.length })}
      </AlertTitle>
      <AlertDescription className='text-foreground space-y-2'>
        <p className='text-foreground/80 text-xs'>{t('diagnostics.clusterFindingsHint')}</p>
        <ul className='space-y-1.5'>
          {findings.map((f, idx) => (
            <li
              key={`${f.kind}-${f.subject || ''}-${idx}`}
              data-testid='cluster-finding-item'
              className='bg-background/70 text-foreground flex flex-wrap items-start justify-between gap-2 rounded-md border px-2.5 py-2 text-xs'
            >
              <div className='min-w-0 flex-1 space-y-1'>
                <div className='flex flex-wrap items-center gap-1.5'>
                  <ToneBadge tone={findingSeverityTone(f.severity)} showDot>
                    {findingSeverityLabel(t, f.severity)}
                  </ToneBadge>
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
              <div className='text-muted-foreground flex shrink-0 items-center gap-2 tabular-nums'>
                {f.count != null && f.count > 1 && (
                  <span>{t('diagnostics.occurrences', { count: f.count })}</span>
                )}
                {f.last_seen && <Timestamp value={f.last_seen} relative nowMs={now} />}
              </div>
            </li>
          ))}
        </ul>
      </AlertDescription>
    </Alert>
  )
}
