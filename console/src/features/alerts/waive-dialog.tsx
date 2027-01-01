// Dialogs for waiving and un-waiving GTID_HOLE findings (POST/DELETE /api/alerts/waive).
import { useEffect, useState } from 'react'
import { CircleAlert, Info, Loader2 } from 'lucide-react'
import { toast } from 'sonner'
import { Alert, AlertDescription } from '@/components/ui/alert'
import { Button } from '@/components/ui/button'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { unwaiveAlert, waiveAlert, type Finding } from '@/lib/api'
import { inlineErrorText, isNotImplemented } from '@/lib/errors'
import { useI18n } from '@/lib/i18n'
import {
  WAIVABLE_FINDING_KIND,
  extractGtidEvidence,
  validateUnwaiveInput,
  validateWaiveInput,
} from './waive'

export function WaiveFindingDialog({
  finding,
  onOpenChange,
  onSuccess,
}: {
  finding: Finding | null
  onOpenChange: (open: boolean) => void
  onSuccess: () => void | Promise<void>
}) {
  const { t } = useI18n()
  const [subject, setSubject] = useState('')
  const [evidence, setEvidence] = useState('')
  const [reason, setReason] = useState('')
  const [actor, setActor] = useState('')
  const [submitting, setSubmitting] = useState(false)
  const [error, setError] = useState('')
  const [unsupported, setUnsupported] = useState(false)

  useEffect(() => {
    if (!finding) return
    setSubject(String(finding.subject || ''))
    setEvidence(extractGtidEvidence(finding.detail))
    setReason('')
    setActor('')
    setError('')
    setUnsupported(false)
  }, [finding])

  async function submit() {
    if (!finding || submitting) return
    const payload = {
      task_id: String(finding.task_id || '').trim(),
      kind: WAIVABLE_FINDING_KIND,
      subject: subject.trim(),
      evidence: evidence.trim(),
      reason: reason.trim(),
      actor: actor.trim() || undefined,
    }
    const validationErr = validateWaiveInput(t, payload)
    if (validationErr) {
      setError(validationErr)
      return
    }
    setError('')
    setUnsupported(false)
    setSubmitting(true)
    try {
      await waiveAlert(payload)
      toast.success(t('waive.waivedToast', { subject: payload.subject }))
      onOpenChange(false)
      await onSuccess()
    } catch (err) {
      if (isNotImplemented(err)) {
        setUnsupported(true)
      } else {
        setError(inlineErrorText(err, t('msg.unknownError')))
      }
    } finally {
      setSubmitting(false)
    }
  }

  return (
    <Dialog open={finding !== null} onOpenChange={(v) => !submitting && onOpenChange(v)}>
      <DialogContent
        data-testid='waive-finding-dialog'
        data-dialog-pause-refresh='true'
        className='sm:max-w-[520px]'
      >
        <DialogHeader>
          <DialogTitle>{t('waive.dialogTitle')}</DialogTitle>
          <DialogDescription>{t('waive.dialogDesc')}</DialogDescription>
        </DialogHeader>

        {finding && (
          <form
            className='flex flex-col gap-3'
            onSubmit={(e) => {
              e.preventDefault()
              void submit()
            }}
          >
            <div className='bg-muted/40 grid grid-cols-2 gap-2 rounded-md border px-3 py-2 text-xs'>
              <div>
                <span className='text-muted-foreground block'>{t('waive.fieldTaskId')}</span>
                <strong className='font-mono' data-testid='waive-task-id'>
                  {finding.task_id}
                </strong>
              </div>
              <div>
                <span className='text-muted-foreground block'>{t('waive.fieldKind')}</span>
                <strong className='font-mono'>{WAIVABLE_FINDING_KIND}</strong>
              </div>
            </div>

            {finding.detail && (
              <p className='bg-muted/30 text-muted-foreground rounded-md border px-2.5 py-2 font-mono text-xs break-all'>
                {finding.detail}
              </p>
            )}

            <div className='flex flex-col gap-1.5'>
              <Label htmlFor='waive-subject'>{t('waive.fieldSubject')}</Label>
              <Input
                id='waive-subject'
                data-testid='waive-subject-input'
                className='font-mono text-xs'
                placeholder={t('waive.fieldSubjectPlaceholder')}
                value={subject}
                onChange={(e) => setSubject(e.target.value)}
              />
            </div>

            <div className='flex flex-col gap-1.5'>
              <Label htmlFor='waive-evidence'>{t('waive.fieldEvidence')}</Label>
              <Input
                id='waive-evidence'
                data-testid='waive-evidence-input'
                className='font-mono text-xs'
                placeholder={t('waive.fieldEvidencePlaceholder')}
                value={evidence}
                onChange={(e) => setEvidence(e.target.value)}
              />
              <p className='text-muted-foreground text-xs'>{t('waive.fieldEvidenceHint')}</p>
            </div>

            <div className='flex flex-col gap-1.5'>
              <Label htmlFor='waive-reason'>{t('waive.fieldReason')}</Label>
              <Input
                id='waive-reason'
                data-testid='waive-reason-input'
                placeholder={t('waive.fieldReasonPlaceholder')}
                value={reason}
                onChange={(e) => setReason(e.target.value)}
              />
            </div>

            <div className='flex flex-col gap-1.5'>
              <Label htmlFor='waive-actor'>{t('waive.fieldActor')}</Label>
              <Input
                id='waive-actor'
                data-testid='waive-actor-input'
                placeholder={t('waive.fieldActorPlaceholder')}
                value={actor}
                onChange={(e) => setActor(e.target.value)}
              />
            </div>

            {unsupported && (
              <Alert data-testid='waive-unsupported-notice'>
                <Info />
                <AlertDescription>{t('waive.unsupportedNotice')}</AlertDescription>
              </Alert>
            )}

            {error && (
              <Alert variant='destructive' data-testid='waive-error'>
                <CircleAlert />
                <AlertDescription className='break-all'>{error}</AlertDescription>
              </Alert>
            )}

            <DialogFooter className='pt-1'>
              <Button
                type='button'
                variant='outline'
                disabled={submitting}
                onClick={() => onOpenChange(false)}
              >
                {t('btn.cancel')}
              </Button>
              <Button type='submit' data-testid='waive-submit-btn' disabled={submitting}>
                {submitting && <Loader2 className='size-3.5 animate-spin' />}
                {t('waive.submitWaive')}
              </Button>
            </DialogFooter>
          </form>
        )}
      </DialogContent>
    </Dialog>
  )
}

export interface UnwaiveTarget {
  task_id?: string
  subject?: string
  locked?: boolean
}

export function UnwaiveFindingDialog({
  target,
  onOpenChange,
  onSuccess,
}: {
  target: UnwaiveTarget | null
  onOpenChange: (open: boolean) => void
  onSuccess: () => void | Promise<void>
}) {
  const { t } = useI18n()
  const [taskId, setTaskId] = useState('')
  const [subject, setSubject] = useState('')
  const [submitting, setSubmitting] = useState(false)
  const [error, setError] = useState('')
  const [unsupported, setUnsupported] = useState(false)

  useEffect(() => {
    if (!target) return
    setTaskId(String(target.task_id || ''))
    setSubject(String(target.subject || ''))
    setError('')
    setUnsupported(false)
  }, [target])

  async function submit() {
    if (!target || submitting) return
    const payload = {
      task_id: taskId.trim(),
      kind: WAIVABLE_FINDING_KIND,
      subject: subject.trim(),
    }
    const validationErr = validateUnwaiveInput(t, payload)
    if (validationErr) {
      setError(validationErr)
      return
    }
    setError('')
    setUnsupported(false)
    setSubmitting(true)
    try {
      await unwaiveAlert(payload)
      toast.success(t('waive.unwaivedToast', { subject: payload.subject }))
      onOpenChange(false)
      await onSuccess()
    } catch (err) {
      if (isNotImplemented(err)) {
        setUnsupported(true)
      } else {
        setError(inlineErrorText(err, t('msg.unknownError')))
      }
    } finally {
      setSubmitting(false)
    }
  }

  return (
    <Dialog open={target !== null} onOpenChange={(v) => !submitting && onOpenChange(v)}>
      <DialogContent
        data-testid='unwaive-finding-dialog'
        data-dialog-pause-refresh='true'
        className='sm:max-w-[460px]'
      >
        <DialogHeader>
          <DialogTitle>{t('waive.unwaiveTitle')}</DialogTitle>
          <DialogDescription>
            {target?.locked
              ? t('waive.unwaiveConfirmBody', {
                  taskId: target.task_id || '',
                  subject: target.subject || '',
                })
              : t('waive.unwaiveDesc')}
          </DialogDescription>
        </DialogHeader>

        {target && (
          <form
            className='flex flex-col gap-3'
            onSubmit={(e) => {
              e.preventDefault()
              void submit()
            }}
          >
            {target.locked ? (
              <div className='bg-muted/40 grid grid-cols-2 gap-2 rounded-md border px-3 py-2 text-xs'>
                <div>
                  <span className='text-muted-foreground block'>{t('waive.fieldTaskId')}</span>
                  <strong className='font-mono'>{taskId}</strong>
                </div>
                <div>
                  <span className='text-muted-foreground block'>{t('waive.fieldSubject')}</span>
                  <strong className='font-mono break-all'>{subject}</strong>
                </div>
              </div>
            ) : (
              <>
                <div className='flex flex-col gap-1.5'>
                  <Label htmlFor='unwaive-task-id'>{t('waive.fieldTaskId')}</Label>
                  <Input
                    id='unwaive-task-id'
                    data-testid='unwaive-task-id-input'
                    className='font-mono text-xs'
                    value={taskId}
                    onChange={(e) => setTaskId(e.target.value)}
                  />
                </div>
                <div className='flex flex-col gap-1.5'>
                  <Label htmlFor='unwaive-subject'>{t('waive.fieldSubject')}</Label>
                  <Input
                    id='unwaive-subject'
                    data-testid='unwaive-subject-input'
                    className='font-mono text-xs'
                    placeholder={t('waive.fieldSubjectPlaceholder')}
                    value={subject}
                    onChange={(e) => setSubject(e.target.value)}
                  />
                </div>
                <p className='text-muted-foreground text-xs'>{t('waive.onlyGtidHoleHint')}</p>
              </>
            )}

            {unsupported && (
              <Alert data-testid='unwaive-unsupported-notice'>
                <Info />
                <AlertDescription>{t('waive.unsupportedNotice')}</AlertDescription>
              </Alert>
            )}

            {error && (
              <Alert variant='destructive' data-testid='unwaive-error'>
                <CircleAlert />
                <AlertDescription className='break-all'>{error}</AlertDescription>
              </Alert>
            )}

            <DialogFooter className='pt-1'>
              <Button
                type='button'
                variant='outline'
                disabled={submitting}
                onClick={() => onOpenChange(false)}
              >
                {t('btn.cancel')}
              </Button>
              <Button
                type='submit'
                variant='destructive'
                data-testid='unwaive-submit-btn'
                disabled={submitting}
              >
                {submitting && <Loader2 className='size-3.5 animate-spin' />}
                {t('waive.submitUnwaive')}
              </Button>
            </DialogFooter>
          </form>
        )}
      </DialogContent>
    </Dialog>
  )
}
