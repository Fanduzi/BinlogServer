// Batch create dialog: live debounced preview validation + explicit preview button,
// one POST /api/tasks/batch, and optional Auto Start per created task.
import {
  createContext,
  useContext,
  useEffect,
  useMemo,
  useRef,
  useState,
  type ReactNode,
} from 'react'
import { Loader2 } from 'lucide-react'
import { toast } from 'sonner'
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
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
import { NumberInput } from '@/components/number-input'
import { PasswordInput } from '@/components/password-input'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from '@/components/ui/select'
import { Switch } from '@/components/ui/switch'
import { DataTable } from '@/components/data-table'
import { useObservation } from '@/context/observation'
import { useDebounced } from '@/hooks/use-debounced'
import { createTasksBatch, startTask } from '@/lib/api'
import { errorText } from '@/lib/errors'
import { useI18n } from '@/lib/i18n'
import { notifyError } from '@/lib/notify'
import { ToneBadge } from '../tasks/tone-badge'
import {
  batchItemError,
  buildBatchPayloads,
  buildPreview,
  defaultBatchForm,
  emptyPreview,
  type BatchForm,
} from './batch'

const BatchContext = createContext<{ openBatchCreate: () => void } | null>(null)

export function useBatchCreate() {
  const ctx = useContext(BatchContext)
  if (!ctx) throw new Error('useBatchCreate outside BatchCreateProvider')
  return ctx
}

export function BatchCreateProvider({ children }: { children: ReactNode }) {
  const { t } = useI18n()
  const { refresh } = useObservation()
  const [open, setOpen] = useState(false)
  const [form, setForm] = useState<BatchForm>(defaultBatchForm)
  const [preview, setPreview] = useState(emptyPreview)
  const [busy, setBusy] = useState(false)
  const [confirmDiscard, setConfirmDiscard] = useState(false)
  const [failures, setFailures] = useState<string[]>([])
  const tRef = useRef(t)
  tRef.current = t

  const api = useMemo(
    () => ({
      openBatchCreate: () => {
        setForm(defaultBatchForm())
        setPreview(emptyPreview())
        setConfirmDiscard(false)
        setOpen(true)
      },
    }),
    [],
  )
  const set = (patch: Partial<BatchForm>) => setForm((f) => ({ ...f, ...patch }))

  // Silently keep preview synchronized after brief pause in typing so editing one typo
  // does not destroy the whole validation table.
  const debouncedLines = useDebounced(form.lines, 250)
  useEffect(() => {
    if (!open) return
    if (!debouncedLines.trim()) {
      setPreview(emptyPreview())
      return
    }
    const { preview: next } = buildPreview(tRef.current, debouncedLines)
    setPreview(next)
  }, [open, debouncedLines])

  const hasBatchDraft = Boolean(form.lines.trim() || form.user.trim() || form.password)

  function requestClose() {
    if (busy) return
    if (hasBatchDraft) {
      setConfirmDiscard(true)
      return
    }
    setOpen(false)
  }

  function onPreview() {
    const { preview: next, tooManyError } = buildPreview(t, form.lines)
    setPreview(next)
    if (tooManyError) {
      toast.error(tooManyError)
    } else if (!next.rows.length || next.errors.length > 0) {
      toast.warning(
        t('msg.previewComplete', {
          valid: next.validCount,
          errors: next.errors.length,
        }),
      )
    } else {
      toast.success(t('msg.previewPassed', { count: next.validCount }))
    }
  }

  async function onSubmit() {
    if (busy) return
    // Validate synchronously against the latest lines in case debounce hasn't settled yet.
    const { preview: currentPreview, tooManyError } = buildPreview(t, form.lines)
    setPreview(currentPreview)
    if (tooManyError) {
      toast.error(tooManyError)
      return
    }
    if (!currentPreview.canSubmit) return
    setBusy(true)
    try {
      const { errors, submittedRows, payloads } = buildBatchPayloads(t, form, currentPreview.rows)
      let success = 0
      if (payloads.length) {
        const results = await createTasksBatch({ items: payloads })
        for (const result of results) {
          const row = submittedRows[Number(result?.index)]
          const label = row
            ? `${row.name}(${row.host}:${row.port})`
            : result?.cluster_key || 'batch item'
          if (result?.task) {
            try {
              if (form.autoStart) await startTask(result.task.id)
              success += 1
            } catch (err) {
              errors.push(`${label} -> ${errorText(err)}`)
            }
            continue
          }
          errors.push(`${label} -> ${batchItemError(result?.error)}`)
        }
      }
      await refresh()
      if (!errors.length) {
        toast.success(t('msg.batchCreateSuccess', { count: success }))
        setOpen(false)
        return
      }
      toast.warning(t('msg.batchPartialSuccess', { success, failed: errors.length }))
      setFailures(errors)
    } catch (err) {
      notifyError(err)
    } finally {
      setBusy(false)
    }
  }

  return (
    <BatchContext.Provider value={api}>
      {children}
      <Dialog
        open={open}
        onOpenChange={(v) => {
          if (!v) requestClose()
        }}
      >
        <DialogContent
          data-testid='batch-create'
          data-dialog-pause-refresh='true'
          onEscapeKeyDown={(e) => {
            if (busy) {
              e.preventDefault()
              return
            }
            if (hasBatchDraft) {
              e.preventDefault()
              setConfirmDiscard(true)
            }
          }}
          className='max-h-[90vh] overflow-y-auto sm:max-w-[860px]'
        >
          <DialogHeader>
            <DialogTitle>{t('batch.title')}</DialogTitle>
            <DialogDescription>
              {t('batch.formatHint')} <code>name,host,port</code> {t('batch.formatOr')}{' '}
              <code>host,port</code> {t('batch.formatOr')} <code>host:port</code>
            </DialogDescription>
          </DialogHeader>
          <div className='grid min-w-0 grid-cols-1 gap-4 sm:grid-cols-2'>
            <div className='flex min-w-0 flex-col gap-3'>
              <Field label={t('form.replUser')}>
                <Input
                  data-testid='batch-user'
                  value={form.user}
                  onChange={(e) => set({ user: e.target.value })}
                />
              </Field>
              <Field label={t('form.replPassword')}>
                <PasswordInput
                  data-testid='batch-password'
                  autoComplete='new-password'
                  value={form.password}
                  onChange={(e) => set({ password: e.target.value })}
                />
              </Field>
              <Field label={t('form.flavor')} hint={t('form.flavorHint')}>
                <Select value={form.flavor} onValueChange={(v) => set({ flavor: v })}>
                  <SelectTrigger data-testid='batch-flavor' className='w-full'>
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
                    <SelectItem value='mysql'>{t('form.flavorMysql')}</SelectItem>
                    <SelectItem value='mariadb'>{t('form.flavorMariaDB')}</SelectItem>
                  </SelectContent>
                </Select>
              </Field>
              <div className='grid grid-cols-2 gap-3'>
                <Field label={t('form.serverIdStart')}>
                  <NumberInput
                    data-testid='batch-server-id-start'
                    min={1}
                    value={form.serverIdStart}
                    onValueChange={(v) => set({ serverIdStart: v ?? 0 })}
                  />
                </Field>
                <Field label={t('form.retentionDays')}>
                  <NumberInput
                    data-testid='batch-retention'
                    min={1}
                    value={form.retentionDays}
                    onValueChange={(v) => set({ retentionDays: v ?? 0 })}
                  />
                </Field>
              </div>
              <div className='flex flex-wrap gap-6 pt-1'>
                <Field label={t('form.semiSync')}>
                  <Switch checked={form.semiSync} onCheckedChange={(v) => set({ semiSync: v })} />
                </Field>
                <Field label={t('form.autoStart')}>
                  <Switch
                    data-testid='batch-auto-start'
                    checked={form.autoStart}
                    onCheckedChange={(v) => set({ autoStart: v })}
                  />
                </Field>
              </div>
            </div>
            <textarea
              data-testid='batch-lines'
              rows={14}
              placeholder={t('formSections.batchPlaceholder')}
              value={form.lines}
              onChange={(e) => {
                set({ lines: e.target.value })
              }}
              className='border-input focus-visible:border-ring focus-visible:ring-ring/50 dark:bg-input/30 min-h-48 w-full min-w-0 rounded-md border bg-transparent px-3 py-2 font-mono text-sm shadow-xs outline-none focus-visible:ring-[3px]'
            />
          </div>
          <div className='flex min-w-0 flex-col gap-2'>
            <div className='flex flex-wrap items-center justify-between gap-2'>
              <div
                className='flex flex-wrap items-center gap-2 text-sm'
                data-testid='batch-preview-status'
              >
                <span className='text-muted-foreground text-xs'>{t('batch.previewStatus')}</span>
                {!preview.ready && <ToneBadge tone='info'>{t('batch.notPreviewed')}</ToneBadge>}
                {preview.ready && preview.rows.length > 0 && (
                  <ToneBadge tone='info' data-testid='batch-total-rows'>
                    {t('batch.totalRows', { n: preview.rows.length })}
                  </ToneBadge>
                )}
                {preview.ready && preview.canSubmit && (
                  <ToneBadge tone='success'>{t('batch.allPassed')}</ToneBadge>
                )}
                {preview.ready && !preview.canSubmit && (
                  <ToneBadge tone='danger'>
                    {t('batch.hasFailed')} ·{' '}
                    {t('batch.validErrorCount', {
                      valid: preview.validCount,
                      errors: preview.errors.length,
                    })}
                  </ToneBadge>
                )}
              </div>
              <Button variant='outline' size='sm' data-testid='batch-preview' onClick={onPreview}>
                {t('btn.previewValidate')}
              </Button>
            </div>
            {preview.rows.length > 0 && (
              <DataTable
                testid='batch-preview-table'
                className='motion-fade-in max-h-72 overflow-auto'
                rows={preview.rows}
                rowKey={(row) => String(row.lineNo)}
                rowProps={(row) => ({ 'data-valid': row.valid ? 'true' : 'false' })}
                columns={[
                  {
                    key: 'line',
                    header: t('table.lineNo'),
                    className: 'font-mono text-xs tabular-nums',
                    cell: (row) => row.lineNo,
                  },
                  {
                    key: 'name',
                    header: t('form.taskName'),
                    className: 'break-all whitespace-normal font-medium',
                    cell: (row) => row.name,
                  },
                  {
                    key: 'host',
                    header: t('batch.host'),
                    className: 'break-all whitespace-normal font-mono text-xs',
                    cell: (row) => row.host,
                  },
                  {
                    key: 'port',
                    header: t('batch.port'),
                    className: 'font-mono text-xs tabular-nums',
                    cell: (row) => row.port,
                  },
                  {
                    key: 'valid',
                    header: t('table.validation'),
                    cell: (row) => (
                      <ToneBadge tone={row.valid ? 'success' : 'danger'}>
                        {row.valid ? t('batch.passed') : t('batch.failed')}
                      </ToneBadge>
                    ),
                  },
                  {
                    key: 'reason',
                    header: t('batch.reason'),
                    className: 'min-w-48 whitespace-normal text-xs',
                    cell: (row) => row.error,
                  },
                ]}
              />
            )}
          </div>
          <DialogFooter>
            <Button variant='outline' disabled={busy} onClick={requestClose}>
              {t('btn.cancel')}
            </Button>
            <Button
              data-testid='batch-submit'
              disabled={!preview.canSubmit || busy}
              onClick={() => void onSubmit()}
            >
              {busy && <Loader2 className='animate-spin' />}
              {t('btn.startBatchCreate')}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      <AlertDialog open={confirmDiscard} onOpenChange={setConfirmDiscard}>
        <AlertDialogContent data-testid='batch-discard-confirm'>
          <AlertDialogHeader>
            <AlertDialogTitle>{t('formSections.discardTitle')}</AlertDialogTitle>
            <AlertDialogDescription>{t('formSections.discardBody')}</AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>{t('formSections.keepEditing')}</AlertDialogCancel>
            <AlertDialogAction
              variant='destructive'
              onClick={() => {
                setConfirmDiscard(false)
                setOpen(false)
              }}
            >
              {t('formSections.discardAction')}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>

      <AlertDialog open={failures.length > 0} onOpenChange={(v) => !v && setFailures([])}>
        <AlertDialogContent data-testid='batch-failures'>
          <AlertDialogHeader>
            <AlertDialogTitle>{t('msg.batchCreateFailedDetail')}</AlertDialogTitle>
            <AlertDialogDescription asChild>
              <pre className='bg-muted max-h-72 overflow-auto rounded-md p-3 text-xs whitespace-pre-wrap'>
                {failures.join('\n')}
              </pre>
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogAction>{t('btn.gotIt')}</AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </BatchContext.Provider>
  )
}

function Field({ label, hint, children }: { label: string; hint?: string; children: ReactNode }) {
  return (
    <div className='flex min-w-0 flex-col gap-1.5'>
      <Label>{label}</Label>
      {children}
      {hint && <p className='text-muted-foreground text-xs leading-snug'>{hint}</p>}
    </div>
  )
}
