// Cross-task coverage check on the Sources view (GET /api/coverage?source=host:port&at=...&gtid=...).
import { useRef, useState } from 'react'
import { useNavigate } from '@tanstack/react-router'
import { CircleAlert, Info, Loader2, SearchCheck } from 'lucide-react'
import { Panel } from '@/components/panel'
import { Alert, AlertDescription, AlertTitle } from '@/components/ui/alert'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { ToneBadge } from '@/features/tasks/tone-badge'
import { formatCoveragePos, isValidCoverageSource } from '@/features/task-detail/restore-plan'
import { getSourceCoverage, type SourceCoverageQueryResult } from '@/lib/api'
import { inlineErrorText, isNotImplemented } from '@/lib/errors'
import { useI18n } from '@/lib/i18n'
import { createLatest } from '@/lib/latest'
import { useSourceLookup } from './lookup-context'

const WARNING_ALERT_CLASS =
  'border-amber-500/40 bg-amber-500/10 text-amber-900 dark:text-amber-200 [&>svg]:text-amber-600 dark:[&>svg]:text-amber-400'

export function SourceCoverageCheckPanel() {
  const { t } = useI18n()
  const navigate = useNavigate()
  const { query } = useSourceLookup()
  const [source, setSource] = useState('')
  const [targetType, setTargetType] = useState<'at' | 'gtid'>('at')
  const [targetValue, setTargetValue] = useState('')
  const [loading, setLoading] = useState(false)
  const [result, setResult] = useState<SourceCoverageQueryResult | null>(null)
  const [errorText, setErrorText] = useState('')
  const [unsupported501, setUnsupported501] = useState<string | null>(null)
  const gate = useRef(createLatest()).current

  const lookupSourceText =
    query.host && query.port != null
      ? query.host.includes(':') && !query.host.startsWith('[')
        ? `[${query.host}]:${query.port}`
        : `${query.host}:${query.port}`
      : ''

  async function submit() {
    const src = source.trim()
    const val = targetValue.trim()
    if (!isValidCoverageSource(src) || !val) {
      setErrorText(t('restoreWizard.sourceValidationRequired'))
      return
    }
    const token = gate.begin()
    setLoading(true)
    setErrorText('')
    setUnsupported501(null)
    try {
      const res = await getSourceCoverage({
        source: src,
        ...(targetType === 'at' ? { at: val } : { gtid: val }),
      })
      if (!gate.isLatest(token)) return
      setResult(res)
    } catch (err) {
      if (!gate.isLatest(token)) return
      setResult(null)
      if (isNotImplemented(err)) {
        setUnsupported501(inlineErrorText(err, ''))
      } else {
        setErrorText(inlineErrorText(err, t('msg.unknownError')))
      }
    } finally {
      if (gate.isLatest(token)) setLoading(false)
    }
  }

  return (
    <Panel
      icon={SearchCheck}
      title={t('restoreWizard.sourceCheckTitle')}
      hint={t('restoreWizard.sourceCheckHint')}
      testid='source-coverage-check'
    >
      <form
        className='flex flex-col gap-3'
        onSubmit={(e) => {
          e.preventDefault()
          void submit()
        }}
      >
        <div className='grid grid-cols-1 gap-3 md:grid-cols-[minmax(0,1fr)_auto_minmax(0,1fr)_auto] md:items-end'>
          <div className='flex flex-col gap-1.5'>
            <div className='flex items-center justify-between gap-2'>
              <Label htmlFor='source-coverage-addr' className='text-muted-foreground text-xs'>
                {t('restoreWizard.sourceInputLabel')}
              </Label>
              {lookupSourceText && (
                <Button
                  type='button'
                  size='xs'
                  variant='ghost'
                  className='text-primary h-5 px-1.5 text-[11px]'
                  data-testid='source-coverage-fill-lookup'
                  onClick={() => setSource(lookupSourceText)}
                >
                  {t('restoreWizard.sourceFillFromLookup')}
                </Button>
              )}
            </div>
            <Input
              id='source-coverage-addr'
              data-testid='source-coverage-input'
              className='font-mono text-xs'
              placeholder={t('restoreWizard.sourceInputPlaceholder')}
              value={source}
              onChange={(e) => setSource(e.target.value)}
            />
          </div>

          <div className='flex gap-1.5'>
            <Button
              type='button'
              size='sm'
              variant={targetType === 'at' ? 'default' : 'outline'}
              data-testid='source-coverage-mode-at'
              onClick={() => setTargetType('at')}
            >
              at (UTC)
            </Button>
            <Button
              type='button'
              size='sm'
              variant={targetType === 'gtid' ? 'default' : 'outline'}
              data-testid='source-coverage-mode-gtid'
              onClick={() => setTargetType('gtid')}
            >
              GTID
            </Button>
          </div>

          <div className='flex flex-col gap-1.5'>
            <Label htmlFor='source-coverage-target' className='text-muted-foreground text-xs'>
              {targetType === 'at' ? t('restoreWizard.atLabel') : t('restoreWizard.gtidLabel')}
            </Label>
            <Input
              id='source-coverage-target'
              data-testid='source-coverage-target'
              className='font-mono text-xs'
              placeholder={
                targetType === 'at'
                  ? t('restoreWizard.atPlaceholder')
                  : t('restoreWizard.gtidPlaceholder')
              }
              value={targetValue}
              onChange={(e) => setTargetValue(e.target.value)}
            />
          </div>

          <Button type='submit' disabled={loading} data-testid='source-coverage-submit'>
            {loading ? (
              <Loader2 className='size-3.5 animate-spin' />
            ) : (
              <SearchCheck className='size-3.5' />
            )}
            {t('restoreWizard.sourceCheckBtn')}
          </Button>
        </div>
      </form>

      {unsupported501 !== null && (
        <Alert className={`mt-3 ${WARNING_ALERT_CLASS}`} data-testid='source-coverage-unsupported'>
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
        <Alert variant='destructive' className='mt-3' data-testid='source-coverage-error'>
          <CircleAlert />
          <AlertDescription className='break-all'>{errorText}</AlertDescription>
        </Alert>
      )}

      {result && (
        <div className='motion-fade-in mt-3 space-y-2' data-testid='source-coverage-result'>
          <p className='text-muted-foreground text-xs tabular-nums'>
            {result.tasks.length > 0
              ? t('restoreWizard.sourceTasksMatched', {
                  source: result.source,
                  count: result.tasks.length,
                })
              : t('restoreWizard.sourceResultEmpty', { source: result.source })}
          </p>
          {result.tasks.length > 0 && (
            <ul className='space-y-1.5'>
              {result.tasks.map((item) => (
                <li
                  key={item.task_id}
                  data-testid={`source-coverage-task-${item.task_id}`}
                  className='bg-muted/35 flex flex-wrap items-center justify-between gap-2 rounded-md border px-3 py-2 text-xs'
                >
                  <div className='flex flex-wrap items-center gap-2'>
                    <code className='bg-muted rounded px-1.5 py-0.5 font-mono font-medium'>
                      #{item.task_id}
                    </code>
                    <ToneBadge tone={item.coverage.covered ? 'success' : 'danger'} showDot>
                      {item.coverage.covered
                        ? t('restoreWizard.coverageCovered')
                        : t('restoreWizard.coverageUncovered')}
                    </ToneBadge>
                    {item.coverage.reason ? (
                      <span className='text-destructive font-mono break-all'>
                        {item.coverage.reason}
                      </span>
                    ) : (
                      <span className='text-muted-foreground font-mono tabular-nums'>
                        {t('restoreWizard.coverageSegmentsTitle', {
                          count: item.coverage.segments?.length ?? 0,
                        })}
                        {item.coverage.stop_at
                          ? ` · ${formatCoveragePos(item.coverage.stop_at)}`
                          : ''}
                      </span>
                    )}
                  </div>
                  <Button
                    type='button'
                    size='xs'
                    variant='outline'
                    onClick={() =>
                      void navigate({ to: '/tasks/$taskId', params: { taskId: item.task_id } })
                    }
                  >
                    {t('waive.viewTask')}
                  </Button>
                </li>
              ))}
            </ul>
          )}
        </div>
      )}
    </Panel>
  )
}
