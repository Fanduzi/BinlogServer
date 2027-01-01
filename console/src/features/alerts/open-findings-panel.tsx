// Global open findings panel for the Alerts view (GET /api/findings + POST/DELETE /api/alerts/waive).
import { useCallback, useEffect, useRef, useState } from 'react'
import { ShieldAlert, ShieldOff, Undo2 } from 'lucide-react'
import { Panel } from '@/components/panel'
import { Timestamp } from '@/components/timestamp'
import { Button } from '@/components/ui/button'
import { useObservation } from '@/context/observation'
import {
  findingKindLabel,
  findingSeverityLabel,
  findingSeverityTone,
} from '@/features/tasks/format'
import { ToneBadge } from '@/features/tasks/tone-badge'
import { listOpenFindings, type Finding } from '@/lib/api'
import { useI18n } from '@/lib/i18n'
import { createLatest } from '@/lib/latest'
import { isWaivableFinding } from './waive'
import { UnwaiveFindingDialog, WaiveFindingDialog, type UnwaiveTarget } from './waive-dialog'

export function OpenFindingsPanel({ onOpenTask }: { onOpenTask: (taskId: string) => void }) {
  const { t } = useI18n()
  const { initialized, authRequired, syncAttempt, nowRefMs, refresh } = useObservation()
  const [findings, setFindings] = useState<Finding[]>([])
  const [waiveTarget, setWaiveTarget] = useState<Finding | null>(null)
  const [unwaiveTarget, setUnwaiveTarget] = useState<UnwaiveTarget | null>(null)
  const gate = useRef(createLatest()).current

  const load = useCallback(async () => {
    const token = gate.begin()
    try {
      const items = await listOpenFindings(200)
      if (!gate.isLatest(token)) return
      setFindings(items.filter((f) => !f.resolved_at))
    } catch {
      if (gate.isLatest(token)) setFindings([])
    }
  }, [gate])

  useEffect(() => {
    if (!initialized || authRequired) {
      if (authRequired) setFindings([])
      return
    }
    void load()
    return () => gate.cancel()
  }, [initialized, authRequired, syncAttempt, load, gate])

  const handleWaiveChanged = useCallback(async () => {
    await Promise.all([load(), refresh()])
  }, [load, refresh])

  const now = nowRefMs()

  if (!initialized || authRequired) return null

  return (
    <>
      {findings.length > 0 ? (
        <Panel
          icon={ShieldAlert}
          title={t('waive.openFindingsPanelTitle', { count: findings.length })}
          hint={t('waive.openFindingsPanelHint')}
          testid='alerts-open-findings'
          actions={
            <Button
              size='xs'
              variant='outline'
              data-testid='alerts-unwaive-btn'
              onClick={() => setUnwaiveTarget({})}
            >
              <Undo2 className='size-3' />
              {t('waive.btnManageUnwaive')}
            </Button>
          }
        >
          <ul className='space-y-2'>
            {findings.map((f, idx) => (
              <li
                key={`${f.task_id}-${f.kind}-${f.subject || ''}-${idx}`}
                data-testid='alerts-finding-item'
                className='bg-muted/35 flex flex-wrap items-start justify-between gap-2 rounded-md border px-3 py-2 text-xs'
              >
                <div className='min-w-0 flex-1 space-y-1'>
                  <div className='flex flex-wrap items-center gap-1.5'>
                    <ToneBadge tone={findingSeverityTone(f.severity)} showDot>
                      {findingSeverityLabel(t, f.severity)}
                    </ToneBadge>
                    <span className='font-medium' title={f.kind}>
                      {findingKindLabel(t, f.kind)}
                    </span>
                    <code className='bg-muted text-muted-foreground rounded px-1.5 py-0.5 font-mono text-[11px]'>
                      {f.task_id}
                    </code>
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
                  {f.task_id && f.task_id !== '_cluster' && (
                    <Button
                      size='xs'
                      variant='ghost'
                      data-testid={`alerts-finding-open-${f.task_id}`}
                      onClick={() => onOpenTask(f.task_id)}
                    >
                      {t('waive.viewTask')}
                    </Button>
                  )}
                  {isWaivableFinding(f) && (
                    <Button
                      size='xs'
                      variant='outline'
                      data-testid='finding-waive-btn'
                      onClick={() => setWaiveTarget(f)}
                    >
                      <ShieldOff className='size-3' />
                      {t('waive.btnWaive')}
                    </Button>
                  )}
                </div>
              </li>
            ))}
          </ul>
        </Panel>
      ) : (
        <div
          data-testid='alerts-open-findings-bar'
          className='bg-card flex flex-wrap items-center justify-between gap-2 rounded-lg border px-3.5 py-2 text-xs shadow-xs'
        >
          <span className='text-muted-foreground flex items-center gap-2'>
            <ShieldAlert className='size-3.5' />
            {t('waive.noOpenFindings')}
          </span>
          <Button
            size='xs'
            variant='outline'
            data-testid='alerts-unwaive-btn'
            onClick={() => setUnwaiveTarget({})}
          >
            <Undo2 className='size-3' />
            {t('waive.btnManageUnwaive')}
          </Button>
        </div>
      )}

      <WaiveFindingDialog
        finding={waiveTarget}
        onOpenChange={(open) => {
          if (!open) setWaiveTarget(null)
        }}
        onSuccess={handleWaiveChanged}
      />

      <UnwaiveFindingDialog
        target={unwaiveTarget}
        onOpenChange={(open) => {
          if (!open) setUnwaiveTarget(null)
        }}
        onSuccess={handleWaiveChanged}
      />
    </>
  )
}
