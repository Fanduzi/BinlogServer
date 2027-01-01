// Overview assurance strip summarizing open backup verification, restore drill, and GTID_HOLE
// findings from GET /api/findings (zero invented fields).
import { useEffect, useMemo, useRef, useState } from 'react'
import { Link } from '@tanstack/react-router'
import { ArrowRight, ShieldCheck } from 'lucide-react'
import { Panel } from '@/components/panel'
import { Button } from '@/components/ui/button'
import { useObservation } from '@/context/observation'
import { summarizeOverviewAssurance } from '@/features/task-detail/verification-status'
import { ToneBadge } from '@/features/tasks/tone-badge'
import { listOpenFindings, type Finding } from '@/lib/api'
import { useI18n } from '@/lib/i18n'
import { createLatest } from '@/lib/latest'

export function OverviewAssurancePanel() {
  const { t } = useI18n()
  const { initialized, authRequired, syncAttempt } = useObservation()
  const [findings, setFindings] = useState<Finding[]>([])
  const gate = useRef(createLatest()).current

  useEffect(() => {
    if (!initialized || authRequired) {
      if (authRequired) setFindings([])
      return
    }
    const token = gate.begin()
    void listOpenFindings(200)
      .then((items) => {
        if (!gate.isLatest(token)) return
        setFindings(items.filter((f) => !f.resolved_at))
      })
      .catch(() => {
        if (gate.isLatest(token)) setFindings([])
      })
    return () => gate.cancel()
  }, [initialized, authRequired, syncAttempt, gate])

  const summary = useMemo(() => summarizeOverviewAssurance(findings), [findings])

  if (!initialized || authRequired) return null

  const verifyCount = summary.verifyFindings.length
  const verifyCritical = summary.verifyFindings.some((f) => f.severity === 'CRITICAL')
  const drillCount = summary.drillFindings.length
  const drillCritical = summary.drillFindings.some((f) => f.kind === 'DRILL_FAILED')
  const gtidHoleCount = summary.gtidHoleFindings.length
  const hasAnyIssues = verifyCount > 0 || drillCount > 0 || gtidHoleCount > 0

  return (
    <Panel
      icon={ShieldCheck}
      title={t('verification.overviewTitle')}
      hint={t('verification.overviewHint')}
      testid='overview-assurance-panel'
      actions={
        hasAnyIssues ? (
          <Button asChild variant='ghost' size='xs' className='group text-primary'>
            <Link to='/alerts'>
              <span>{t('verification.overviewViewAlerts')}</span>
              <ArrowRight className='duration-instant ease-out-apple size-3.5 transition-transform group-hover:translate-x-0.5' />
            </Link>
          </Button>
        ) : undefined
      }
    >
      <div className='flex flex-wrap items-center gap-2'>
        <ToneBadge
          tone={verifyCount === 0 ? 'success' : verifyCritical ? 'danger' : 'warning'}
          showDot
          data-testid='overview-verify-badge'
        >
          {verifyCount === 0
            ? t('verification.overviewVerifyOk')
            : t('verification.overviewVerifyIssues', { count: verifyCount })}
        </ToneBadge>

        <ToneBadge
          tone={drillCount === 0 ? 'success' : drillCritical ? 'danger' : 'warning'}
          showDot
          data-testid='overview-drill-badge'
        >
          {drillCount === 0
            ? t('verification.overviewDrillOk')
            : t('verification.overviewDrillIssues', { count: drillCount })}
        </ToneBadge>

        {gtidHoleCount > 0 && (
          <ToneBadge tone='danger' showDot data-testid='overview-gtid-hole-badge'>
            {t('verification.overviewGtidHoleIssues', { count: gtidHoleCount })}
          </ToneBadge>
        )}
      </div>

      {summary.affectedTaskIds.length > 0 && (
        <div
          className='mt-2.5 flex flex-wrap items-center gap-1.5 text-xs'
          data-testid='overview-assurance-tasks'
        >
          {summary.affectedTaskIds.map((id) => (
            <Button key={id} asChild size='xs' variant='outline' className='h-6 font-mono text-xs'>
              <Link to='/tasks/$taskId' params={{ taskId: id }}>
                #{id}
              </Link>
            </Button>
          ))}
        </div>
      )}
    </Panel>
  )
}
