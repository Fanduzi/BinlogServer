// Interactive Coverage & Restore-Plan Wizard inside the Task Detail drawer.
// Calls GET /api/tasks/{id}/coverage and POST /api/tasks/{id}/restore-plan,
// with defensive HTTP 501 handling for cluster mode.
import { useEffect, useRef, useState } from 'react'
import {
  CheckCircle2,
  CircleAlert,
  ClipboardCheck,
  Download,
  FileCode2,
  Info,
  Loader2,
  SearchCheck,
  ShieldCheck,
  TriangleAlert,
} from 'lucide-react'
import { toast } from 'sonner'
import { CopyButton } from '@/components/copy-button'
import { Timestamp } from '@/components/timestamp'
import { Alert, AlertDescription, AlertTitle } from '@/components/ui/alert'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from '@/components/ui/table'
import { ToneBadge } from '@/features/tasks/tone-badge'
import {
  buildRestorePlan,
  downloadRestoreBundle,
  getTaskCoverage,
  type AnyRecord,
  type CoverResult,
  type CoverageSegment,
  type RestorePlan,
} from '@/lib/api'
import { inlineErrorText, isNotImplemented } from '@/lib/errors'
import { useI18n } from '@/lib/i18n'
import { createLatest } from '@/lib/latest'
import { notifyErrorAsync } from '@/lib/notify'
import { formatBytes } from '@/lib/time'
import { cn } from '@/lib/utils'
import { formatBreak, saveBlob } from './detail-format'
import {
  buildWizardTargetInputs,
  formatCoverageInstant,
  formatCoveragePos,
  formatLatestWindowForCoverage,
  formatManifestSha256,
  planVerdict,
  precheckName,
  precheckResultLabel,
  precheckTone,
  shortSha256,
  stepKindLabel,
  type RestoreTargetMode,
} from './restore-plan'

const WARNING_ALERT_CLASS =
  'border-amber-500/40 bg-amber-500/10 text-amber-900 dark:text-amber-200 [&>svg]:text-amber-600 dark:[&>svg]:text-amber-400'

const SUCCESS_ALERT_CLASS =
  'border-emerald-500/40 bg-emerald-500/10 text-emerald-900 dark:text-emerald-200 [&>svg]:text-emerald-600 dark:[&>svg]:text-emerald-400'

const CODE_BLOCK_CLASS =
  'bg-muted mt-1.5 max-w-full overflow-x-auto rounded-md border p-2.5 font-mono text-xs whitespace-pre'

export function RestorePlanWizard({
  taskId,
  flavor,
  recovery,
  onSegmentsObserved,
}: {
  taskId: string | number
  flavor?: string
  recovery: AnyRecord | null
  onSegmentsObserved?: (segments: CoverageSegment[]) => void
}) {
  const { t } = useI18n()
  const [targetMode, setTargetMode] = useState<RestoreTargetMode>('at')
  const [atInput, setAtInput] = useState('')
  const [gtidInput, setGtidInput] = useState('')
  const [fullBackupGtid, setFullBackupGtid] = useState('')
  const [busyMode, setBusyMode] = useState<'coverage' | 'plan' | null>(null)
  const [downloadingBundle, setDownloadingBundle] = useState(false)
  const [coverageResult, setCoverageResult] = useState<CoverResult | null>(null)
  const [planResult, setPlanResult] = useState<RestorePlan | null>(null)
  const [errorText, setErrorText] = useState('')
  const [unsupported501, setUnsupported501] = useState<string | null>(null)
  const gate = useRef(createLatest()).current

  useEffect(() => {
    gate.cancel()
    setTargetMode('at')
    setAtInput('')
    setGtidInput('')
    setFullBackupGtid('')
    setBusyMode(null)
    setCoverageResult(null)
    setPlanResult(null)
    setErrorText('')
    setUnsupported501(null)
  }, [taskId, gate])

  const isMariaDB = String(flavor || '').toLowerCase() === 'mariadb'
  const latestWindowAt = formatLatestWindowForCoverage(recovery?.latest)
  const { coverageQuery, planRequest } = buildWizardTargetInputs(
    targetMode,
    atInput,
    gtidInput,
    fullBackupGtid,
  )

  async function runCoverageCheck() {
    if (!coverageQuery) {
      setErrorText(t('restoreWizard.validationTargetRequired'))
      return
    }
    const token = gate.begin()
    setBusyMode('coverage')
    setErrorText('')
    setUnsupported501(null)
    setPlanResult(null)
    try {
      const res = await getTaskCoverage(taskId, coverageQuery)
      if (!gate.isLatest(token)) return
      setCoverageResult(res)
      if (Array.isArray(res.segments) && res.segments.length > 0) {
        onSegmentsObserved?.(res.segments)
      }
    } catch (err) {
      if (!gate.isLatest(token)) return
      setCoverageResult(null)
      if (isNotImplemented(err)) {
        setUnsupported501(inlineErrorText(err, ''))
      } else {
        setErrorText(inlineErrorText(err, t('msg.unknownError')))
      }
    } finally {
      if (gate.isLatest(token)) setBusyMode(null)
    }
  }

  async function runBuildPlan() {
    if (!planRequest) {
      setErrorText(t('restoreWizard.validationTargetRequired'))
      return
    }
    const token = gate.begin()
    setBusyMode('plan')
    setErrorText('')
    setUnsupported501(null)
    setCoverageResult(null)
    try {
      const res = await buildRestorePlan(taskId, planRequest)
      if (!gate.isLatest(token)) return
      setPlanResult(res)
      if (Array.isArray(res.coverage?.segments) && res.coverage.segments.length > 0) {
        onSegmentsObserved?.(res.coverage.segments)
      }
    } catch (err) {
      if (!gate.isLatest(token)) return
      setPlanResult(null)
      if (isNotImplemented(err)) {
        setUnsupported501(inlineErrorText(err, ''))
      } else {
        setErrorText(inlineErrorText(err, t('msg.unknownError')))
      }
    } finally {
      if (gate.isLatest(token)) setBusyMode(null)
    }
  }

  async function handleDownloadBundle(url: string) {
    if (!url || downloadingBundle) return
    setDownloadingBundle(true)
    try {
      const blob = await downloadRestoreBundle(url)
      saveBlob(`task-${taskId}-replay.tar`, blob)
      toast.success(t('restoreWizard.downloadedBundle'))
    } catch (err) {
      await notifyErrorAsync(err)
    } finally {
      setDownloadingBundle(false)
    }
  }

  function handleDownloadRestoreSh(script: string) {
    if (!script) return
    saveBlob(`task-${taskId}-restore.sh`, new Blob([script], { type: 'text/x-shellscript' }))
    toast.success(t('restoreWizard.downloadedRestoreSh'))
  }

  function handleDownloadManifest(plan: RestorePlan) {
    const content = formatManifestSha256(plan.manifest)
    if (!content) return
    saveBlob(`task-${taskId}-manifest.sha256`, new Blob([`${content}\n`], { type: 'text/plain' }))
    toast.success(t('restoreWizard.downloadedManifest'))
  }

  const activeCoverage = planResult?.coverage ?? coverageResult
  const verdict = planResult ? planVerdict(planResult) : null
  const manifestShaText = planResult ? formatManifestSha256(planResult.manifest) : ''

  return (
    <section
      className='bg-card min-w-0 rounded-lg border p-4 shadow-xs'
      data-testid='task-restore-wizard'
    >
      <div className='mb-3 flex flex-wrap items-start justify-between gap-2'>
        <div>
          <h3 className='flex items-center gap-2 text-sm font-semibold'>
            <span className='text-muted-foreground'>
              <ShieldCheck className='size-4' />
            </span>
            {t('restoreWizard.title')}
          </h3>
          <p className='text-muted-foreground mt-0.5 text-xs leading-relaxed'>
            {t('restoreWizard.hint')}
          </p>
        </div>
      </div>

      <div className='flex flex-col gap-3'>
        <div className='flex flex-col gap-1.5'>
          <Label className='text-muted-foreground text-xs'>
            {t('restoreWizard.targetModeLabel')}
          </Label>
          <div className='flex flex-wrap gap-1.5' role='radiogroup'>
            {(
              [
                ['at', 'restoreWizard.targetAt'],
                ['gtid', 'restoreWizard.targetGtid'],
                ['latest', 'restoreWizard.targetLatest'],
              ] as const
            ).map(([mode, labelKey]) => (
              <Button
                key={mode}
                type='button'
                size='xs'
                variant={targetMode === mode ? 'default' : 'outline'}
                aria-pressed={targetMode === mode}
                data-testid={`restore-wizard-mode-${mode}`}
                onClick={() => {
                  setTargetMode(mode)
                  setErrorText('')
                }}
              >
                {t(labelKey)}
              </Button>
            ))}
          </div>
        </div>

        {targetMode === 'at' && (
          <div className='flex flex-col gap-1.5'>
            <div className='flex flex-wrap items-center justify-between gap-2'>
              <Label htmlFor='restore-wizard-at' className='text-muted-foreground text-xs'>
                {t('restoreWizard.atLabel')}
              </Label>
              {latestWindowAt && (
                <Button
                  type='button'
                  size='xs'
                  variant='ghost'
                  className='text-primary'
                  data-testid='restore-wizard-fill-latest'
                  onClick={() => setAtInput(latestWindowAt)}
                >
                  {t('restoreWizard.useLatestWindow')}
                </Button>
              )}
            </div>
            <Input
              id='restore-wizard-at'
              data-testid='restore-wizard-at'
              className='font-mono text-xs'
              placeholder={t('restoreWizard.atPlaceholder')}
              value={atInput}
              onChange={(e) => setAtInput(e.target.value)}
            />
          </div>
        )}

        {targetMode === 'gtid' && (
          <div className='flex flex-col gap-1.5'>
            <Label htmlFor='restore-wizard-gtid' className='text-muted-foreground text-xs'>
              {t('restoreWizard.gtidLabel')}
            </Label>
            <Input
              id='restore-wizard-gtid'
              data-testid='restore-wizard-gtid'
              className='font-mono text-xs'
              placeholder={t('restoreWizard.gtidPlaceholder')}
              value={gtidInput}
              onChange={(e) => setGtidInput(e.target.value)}
            />
            {isMariaDB && (
              <p className='text-xs text-amber-700 dark:text-amber-300'>
                {t('restoreWizard.gtidMariaDbHint')}
              </p>
            )}
          </div>
        )}

        {targetMode === 'latest' && (
          <p className='text-muted-foreground text-xs'>{t('restoreWizard.latestHint')}</p>
        )}

        <div className='flex flex-col gap-1.5'>
          <Label htmlFor='restore-wizard-full-backup' className='text-muted-foreground text-xs'>
            {t('restoreWizard.fullBackupLabel')}
          </Label>
          <Input
            id='restore-wizard-full-backup'
            data-testid='restore-wizard-full-backup'
            className='font-mono text-xs'
            placeholder={t('restoreWizard.fullBackupPlaceholder')}
            value={fullBackupGtid}
            onChange={(e) => setFullBackupGtid(e.target.value)}
          />
          <p className='text-muted-foreground text-xs'>{t('restoreWizard.fullBackupHint')}</p>
        </div>

        <div className='flex flex-wrap gap-2'>
          {targetMode !== 'latest' && (
            <Button
              type='button'
              size='sm'
              variant='outline'
              disabled={!coverageQuery || busyMode !== null}
              data-testid='restore-wizard-check-coverage'
              onClick={() => void runCoverageCheck()}
            >
              {busyMode === 'coverage' ? (
                <Loader2 className='size-3.5 animate-spin' />
              ) : (
                <SearchCheck className='size-3.5' />
              )}
              {t('restoreWizard.btnCheckCoverage')}
            </Button>
          )}
          <Button
            type='button'
            size='sm'
            disabled={!planRequest || busyMode !== null}
            data-testid='restore-wizard-build-plan'
            onClick={() => void runBuildPlan()}
          >
            {busyMode === 'plan' ? (
              <Loader2 className='size-3.5 animate-spin' />
            ) : (
              <ClipboardCheck className='size-3.5' />
            )}
            {t('restoreWizard.btnBuildPlan')}
          </Button>
        </div>

        {unsupported501 !== null && (
          <Alert
            className={cn('motion-surface-in', WARNING_ALERT_CLASS)}
            data-testid='restore-wizard-unsupported'
          >
            <Info />
            <AlertTitle className='line-clamp-none'>
              {t('restoreWizard.clusterUnsupportedTitle')}
            </AlertTitle>
            <AlertDescription className='space-y-1'>
              <p>{t('restoreWizard.clusterUnsupportedBody')}</p>
              {unsupported501 && <p className='font-mono text-xs opacity-80'>{unsupported501}</p>}
            </AlertDescription>
          </Alert>
        )}

        {errorText && (
          <Alert
            variant='destructive'
            className='motion-surface-in'
            data-testid='restore-wizard-error'
          >
            <CircleAlert />
            <AlertDescription className='break-all'>{errorText}</AlertDescription>
          </Alert>
        )}

        {planResult && verdict && (
          <Alert
            data-testid='restore-wizard-verdict'
            data-verdict={verdict}
            variant={verdict === 'blocked' ? 'destructive' : 'default'}
            className={cn(
              'motion-surface-in',
              verdict === 'ready' && SUCCESS_ALERT_CLASS,
              verdict === 'attention' && WARNING_ALERT_CLASS,
            )}
          >
            {verdict === 'ready' ? (
              <CheckCircle2 />
            ) : verdict === 'attention' ? (
              <TriangleAlert />
            ) : (
              <CircleAlert />
            )}
            <AlertTitle className='line-clamp-none'>
              {verdict === 'ready'
                ? t('restoreWizard.verdictReady')
                : verdict === 'attention'
                  ? t('restoreWizard.verdictAttention')
                  : t('restoreWizard.verdictBlocked')}
            </AlertTitle>
            <AlertDescription>
              {verdict === 'ready'
                ? t('restoreWizard.verdictReadyDesc')
                : verdict === 'attention'
                  ? t('restoreWizard.verdictAttentionDesc')
                  : t('restoreWizard.verdictBlockedDesc')}
            </AlertDescription>
          </Alert>
        )}

        {activeCoverage && <CoverageSummaryCard coverage={activeCoverage} />}

        {planResult && (
          <div className='motion-fade-in flex flex-col gap-3' data-testid='restore-plan-result'>
            {planResult.prechecks?.length > 0 && (
              <div className='rounded-md border p-3' data-testid='restore-plan-prechecks'>
                <strong className='text-xs font-semibold'>
                  {t('restoreWizard.prechecksTitle')}
                </strong>
                <ul className='mt-2 space-y-1.5'>
                  {planResult.prechecks.map((pc, idx) => (
                    <li
                      key={`${pc.id}-${idx}`}
                      data-testid={`restore-precheck-${pc.id}`}
                      className='bg-muted/30 flex flex-wrap items-start justify-between gap-2 rounded-md border px-2.5 py-2 text-xs'
                    >
                      <div className='min-w-0 flex-1 space-y-1'>
                        <div className='flex flex-wrap items-center gap-1.5'>
                          <ToneBadge tone={precheckTone(pc.result)} showDot>
                            {precheckResultLabel(t, pc.result)}
                          </ToneBadge>
                          <span className='font-medium'>{precheckName(t, pc.id)}</span>
                        </div>
                        {pc.description && (
                          <p className='text-muted-foreground break-words'>{pc.description}</p>
                        )}
                        {pc.how && (
                          <div className='flex items-center gap-1.5'>
                            <code className='bg-background/80 rounded border px-1.5 py-0.5 font-mono text-[11px] break-all'>
                              {pc.how}
                            </code>
                            <CopyButton text={pc.how} iconOnly size='icon-xs' variant='ghost' />
                          </div>
                        )}
                      </div>
                    </li>
                  ))}
                </ul>
              </div>
            )}

            {planResult.prerequisites?.length > 0 && (
              <div className='bg-muted/25 rounded-md border p-3 text-xs'>
                <strong className='font-semibold'>{t('restoreWizard.prerequisitesTitle')}</strong>
                <ul className='text-muted-foreground mt-1.5 list-disc space-y-1 pl-4 font-mono'>
                  {planResult.prerequisites.map((line, i) => (
                    <li key={i} className='break-all'>
                      {line}
                    </li>
                  ))}
                </ul>
              </div>
            )}

            {planResult.steps?.length > 0 && (
              <div className='rounded-md border p-3' data-testid='restore-plan-steps'>
                <strong className='text-xs font-semibold'>{t('restoreWizard.stepsTitle')}</strong>
                <ol className='mt-2 space-y-2.5'>
                  {planResult.steps.map((step, idx) => (
                    <li
                      key={`${step.kind}-${idx}`}
                      data-testid={`restore-step-${step.kind}`}
                      className='bg-muted/25 rounded-md border p-2.5 text-xs'
                    >
                      <div className='flex flex-wrap items-center justify-between gap-2'>
                        <div className='flex flex-wrap items-center gap-1.5'>
                          <span className='bg-primary/15 text-primary inline-flex size-5 items-center justify-center rounded-full font-mono text-[11px] font-semibold'>
                            {idx + 1}
                          </span>
                          <span className='font-medium'>{stepKindLabel(t, step.kind)}</span>
                          {Array.isArray(step.files) && step.files.length > 0 && (
                            <span className='text-muted-foreground tabular-nums'>
                              ({t('restoreWizard.stepFilesCount', { count: step.files.length })})
                            </span>
                          )}
                        </div>
                        {step.command && (
                          <CopyButton
                            text={step.command}
                            label={t('restoreWizard.btnCopyStep')}
                            successToast={t('restoreWizard.copiedStep')}
                            size='xs'
                            variant='outline'
                          />
                        )}
                      </div>
                      {step.command && <pre className={CODE_BLOCK_CLASS}>{step.command}</pre>}
                    </li>
                  ))}
                </ol>
              </div>
            )}

            <div className='rounded-md border p-3' data-testid='restore-plan-script'>
              <div className='flex flex-wrap items-center justify-between gap-2'>
                <strong className='flex items-center gap-1.5 text-xs font-semibold'>
                  <FileCode2 className='text-muted-foreground size-3.5' />
                  {t('restoreWizard.restoreShTitle')}
                </strong>
                <div className='flex flex-wrap gap-1.5'>
                  <CopyButton
                    text={planResult.restore_sh || ''}
                    label={t('restoreWizard.btnCopyRestoreSh')}
                    successToast={t('restoreWizard.copiedRestoreSh')}
                    disabled={!planResult.restore_sh}
                    size='xs'
                    variant='outline'
                    testid='restore-plan-copy-sh'
                  />
                  <Button
                    type='button'
                    size='xs'
                    variant='outline'
                    disabled={!planResult.restore_sh}
                    data-testid='restore-plan-download-sh'
                    onClick={() => handleDownloadRestoreSh(planResult.restore_sh)}
                  >
                    <Download className='size-3' />
                    {t('restoreWizard.btnDownloadRestoreSh')}
                  </Button>
                  {manifestShaText && (
                    <Button
                      type='button'
                      size='xs'
                      variant='outline'
                      data-testid='restore-plan-download-manifest'
                      onClick={() => handleDownloadManifest(planResult)}
                    >
                      <Download className='size-3' />
                      {t('restoreWizard.btnDownloadManifest')}
                    </Button>
                  )}
                  {planResult.bundle?.url && (
                    <Button
                      type='button'
                      size='xs'
                      variant='outline'
                      disabled={downloadingBundle}
                      data-testid='restore-plan-download-bundle'
                      onClick={() => void handleDownloadBundle(planResult.bundle.url)}
                    >
                      {downloadingBundle ? (
                        <Loader2 className='size-3 animate-spin' />
                      ) : (
                        <Download className='size-3' />
                      )}
                      {t('restoreWizard.btnDownloadBundle')}
                    </Button>
                  )}
                </div>
              </div>
              {planResult.restore_sh ? (
                <pre className={CODE_BLOCK_CLASS} data-testid='restore-plan-restore-sh'>
                  {planResult.restore_sh}
                </pre>
              ) : (
                <p className='text-muted-foreground mt-2 text-xs'>
                  {t('restoreWizard.manifestEmpty')}
                </p>
              )}
            </div>

            {planResult.manifest?.length > 0 && (
              <div className='rounded-md border p-3' data-testid='restore-plan-manifest'>
                <strong className='text-xs font-semibold'>
                  {t('restoreWizard.manifestTitle', { count: planResult.manifest.length })}
                </strong>
                <div className='mt-2 overflow-x-auto rounded-md border'>
                  <Table>
                    <TableHeader>
                      <TableRow className='bg-muted/40 hover:bg-muted/40'>
                        <TableHead>{t('restoreWizard.colSegment')}</TableHead>
                        <TableHead>{t('restoreWizard.colSize')}</TableHead>
                        <TableHead>{t('restoreWizard.colSha256')}</TableHead>
                        <TableHead>{t('restoreWizard.colLocation')}</TableHead>
                      </TableRow>
                    </TableHeader>
                    <TableBody>
                      {planResult.manifest.map((item, idx) => (
                        <TableRow key={`${item.name}-${idx}`}>
                          <TableCell className='font-mono text-xs'>{item.name}</TableCell>
                          <TableCell className='text-xs tabular-nums'>
                            {item.size ? formatBytes(item.size) : '--'}
                          </TableCell>
                          <TableCell className='font-mono text-xs'>
                            <div className='flex items-center gap-1'>
                              <span title={item.sha256 || undefined}>
                                {shortSha256(item.sha256)}
                              </span>
                              {item.sha256 && (
                                <CopyButton
                                  text={item.sha256}
                                  iconOnly
                                  size='icon-xs'
                                  variant='ghost'
                                />
                              )}
                            </div>
                          </TableCell>
                          <TableCell className='text-muted-foreground font-mono text-xs break-all'>
                            {item.local_path || item.object_key || '--'}
                          </TableCell>
                        </TableRow>
                      ))}
                    </TableBody>
                  </Table>
                </div>
              </div>
            )}

            {planResult.readme && (
              <div className='bg-muted/25 rounded-md border p-3 text-xs'>
                <strong className='font-semibold'>{t('restoreWizard.readmeTitle')}</strong>
                <p className='text-muted-foreground mt-1 leading-relaxed whitespace-pre-line'>
                  {planResult.readme}
                </p>
              </div>
            )}
          </div>
        )}
      </div>
    </section>
  )
}

function CoverageSummaryCard({ coverage }: { coverage: CoverResult }) {
  const { t } = useI18n()
  const earliest = formatCoverageInstant(coverage.window?.earliest)
  const latest = formatCoverageInstant(coverage.window?.latest)
  const breaks = Array.isArray(coverage.window?.breaks) ? coverage.window.breaks : []
  const segments = Array.isArray(coverage.segments) ? coverage.segments : []

  return (
    <div
      className='bg-muted/25 motion-fade-in flex flex-col gap-2.5 rounded-md border p-3'
      data-testid='restore-wizard-coverage'
    >
      <div className='flex flex-wrap items-center justify-between gap-2'>
        <div className='flex flex-wrap items-center gap-2'>
          <ToneBadge
            tone={coverage.covered ? 'success' : 'danger'}
            showDot
            data-testid='restore-wizard-covered-badge'
          >
            {coverage.covered
              ? t('restoreWizard.coverageCovered')
              : t('restoreWizard.coverageUncovered')}
          </ToneBadge>
          {coverage.reason && (
            <span
              className='text-destructive font-mono text-xs break-all'
              data-testid='restore-wizard-coverage-reason'
            >
              {coverage.reason}
            </span>
          )}
        </div>
        <span className='text-muted-foreground text-xs tabular-nums'>
          {t('restoreWizard.coverageSegmentsTitle', { count: segments.length })}
        </span>
      </div>

      <div className='grid grid-cols-1 gap-2 text-xs sm:grid-cols-3'>
        <div className='bg-background/70 rounded border px-2.5 py-1.5'>
          <span className='text-muted-foreground block'>{t('restoreWizard.coverageWindow')}</span>
          <span className='font-mono break-all tabular-nums'>
            {earliest || latest ? `${earliest || '--'} → ${latest || '--'}` : '--'}
          </span>
        </div>
        <div className='bg-background/70 rounded border px-2.5 py-1.5'>
          <span className='text-muted-foreground block'>
            {t('restoreWizard.coverageStartFrom')}
          </span>
          <span className='font-mono break-all tabular-nums'>
            {formatCoveragePos(coverage.start_from)}
          </span>
        </div>
        <div className='bg-background/70 rounded border px-2.5 py-1.5'>
          <span className='text-muted-foreground block'>{t('restoreWizard.coverageStopAt')}</span>
          <span className='font-mono break-all tabular-nums'>
            {formatCoveragePos(coverage.stop_at)}
          </span>
        </div>
      </div>

      {breaks.length > 0 && (
        <Alert className={WARNING_ALERT_CLASS} data-testid='restore-wizard-breaks'>
          <TriangleAlert />
          <AlertTitle>
            {t('restoreWizard.coverageBreaksTitle', { count: breaks.length })}
          </AlertTitle>
          <AlertDescription>
            <ul className='list-disc pl-4 text-xs'>
              {breaks.map((b, i) => (
                <li key={i} className='break-all'>
                  {formatBreak(b)}
                </li>
              ))}
            </ul>
          </AlertDescription>
        </Alert>
      )}

      {segments.length > 0 && (
        <div className='overflow-x-auto rounded-md border'>
          <Table data-testid='restore-wizard-segments'>
            <TableHeader>
              <TableRow className='bg-muted/40 hover:bg-muted/40'>
                <TableHead>{t('restoreWizard.colSegment')}</TableHead>
                <TableHead>{t('restoreWizard.colSize')}</TableHead>
                <TableHead>{t('restoreWizard.colChecksum')}</TableHead>
                <TableHead>{t('restoreWizard.colSha256')}</TableHead>
                <TableHead>{t('restoreWizard.colVerifiedAt')}</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {segments.map((seg, i) => (
                <TableRow key={`${seg.name}-${i}`}>
                  <TableCell className='font-mono text-xs'>{seg.name}</TableCell>
                  <TableCell className='text-xs tabular-nums'>
                    {seg.size ? formatBytes(seg.size) : '--'}
                  </TableCell>
                  <TableCell className='font-mono text-xs'>{seg.checksum || '--'}</TableCell>
                  <TableCell className='font-mono text-xs' title={seg.sha256 || undefined}>
                    {shortSha256(seg.sha256)}
                  </TableCell>
                  <TableCell className='text-xs'>
                    <Timestamp value={seg.last_verified_at} />
                  </TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        </div>
      )}
    </div>
  )
}
