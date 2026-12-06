// Create / edit / adopt dialog (TaskCreateDialog.vue + useTaskForm.js).
// TaskFormProvider owns one dialog for the whole app; the header opens it for
// create, the task drawer for edit, adopt, or recovery follow-up.
import {
  createContext,
  useCallback,
  useContext,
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
import { useObservation } from '@/context/observation'
import { adoptTask, createTask, updateTask, type AnyRecord } from '@/lib/api'
import { useI18n } from '@/lib/i18n'
import { shakeElement } from '@/lib/motion'
import { notifyError } from '@/lib/notify'
import { cn } from '@/lib/utils'
import { isLeftoverDiskTask } from '../task-detail/detail-format'
import {
  ADOPT_START_DEFAULT,
  RETENTION_DAYS_MAX,
  adoptForm,
  buildAdoptPayload,
  buildPayload,
  defaultForm,
  deriveClusterKey,
  editForm,
  hasMeaningfulFormChanges,
  parseHostPortPaste,
  prefillCreateForm,
  suggestServerId,
  validateAdoptFields,
  validateTaskFields,
  type FieldErrors,
  type FormFieldKey,
  type FormMode,
  type TaskForm,
  type TaskFormPrefill,
} from './task-form'

type Done = () => void | Promise<void>

interface TaskFormApi {
  openCreate: (prefill?: TaskFormPrefill) => void
  // Edit, or adopt when the task is a leftover directory. onDone runs after a successful save.
  openEdit: (task: AnyRecord, onDone?: Done) => void
}

const TaskFormContext = createContext<TaskFormApi | null>(null)

export function useTaskForm() {
  const ctx = useContext(TaskFormContext)
  if (!ctx) throw new Error('useTaskForm outside TaskFormProvider')
  return ctx
}

const FIELD_TESTID: Partial<Record<FormFieldKey, string>> = {
  name: 'task-form-name',
  cluster_key: 'task-form-cluster-key',
  host: 'task-form-host',
  port: 'task-form-port',
  user: 'task-form-user',
  password: 'task-form-password',
  flavor: 'task-form-flavor',
  server_id: 'task-form-server-id',
  mode: 'task-form-start-mode',
  file: 'task-form-file',
  pos: 'task-form-pos',
  gtid_set: 'task-form-gtid',
  retention_days: 'task-form-retention',
  local_retention_days: 'task-form-local-retention',
  bucket_retention_days: 'task-form-bucket-retention',
}

export function TaskFormProvider({ children }: { children: ReactNode }) {
  const { t } = useI18n()
  const { dashboard, refresh } = useObservation()
  const [open, setOpen] = useState(false)
  const [mode, setMode] = useState<FormMode>('create')
  const [form, setForm] = useState<TaskForm>(defaultForm)
  const [fieldErrors, setFieldErrors] = useState<FieldErrors>({})
  const [clusterKeyAuto, setClusterKeyAuto] = useState(true)
  const [saving, setSaving] = useState(false)
  const [confirmDiscard, setConfirmDiscard] = useState(false)
  const initialFormRef = useRef<TaskForm>(defaultForm())
  const doneRef = useRef<Done | undefined>(undefined)
  const tasksRef = useRef(dashboard.tasks)
  tasksRef.current = dashboard.tasks

  const openCreate = useCallback((prefill?: TaskFormPrefill) => {
    doneRef.current = undefined
    const next = prefillCreateForm(prefill, suggestServerId(tasksRef.current))
    initialFormRef.current = next
    setMode('create')
    setForm(next)
    setFieldErrors({})
    setClusterKeyAuto(!prefill?.cluster_key)
    setConfirmDiscard(false)
    setOpen(true)
  }, [])

  const openEdit = useCallback((task: AnyRecord, onDone?: Done) => {
    doneRef.current = onDone
    const nextMode: FormMode = isLeftoverDiskTask(task) ? 'adopt' : 'edit'
    const next = nextMode === 'adopt' ? adoptForm(task) : editForm(task)
    initialFormRef.current = next
    setMode(nextMode)
    setForm(next)
    setFieldErrors({})
    setClusterKeyAuto(false)
    setConfirmDiscard(false)
    setOpen(true)
  }, [])

  function requestClose() {
    if (saving) return
    if (hasMeaningfulFormChanges(mode, initialFormRef.current, form)) {
      setConfirmDiscard(true)
      return
    }
    setOpen(false)
  }

  function clearFieldError(keys: FormFieldKey[]) {
    setFieldErrors((prev) => {
      let changed = false
      const next = { ...prev }
      for (const k of keys) {
        if (next[k]) {
          delete next[k]
          changed = true
        }
      }
      return changed ? next : prev
    })
  }

  async function submit() {
    if (saving) return
    const adopting = mode === 'adopt'
    const payload = adopting ? buildAdoptPayload(form) : buildPayload(form)
    const errors = adopting ? validateAdoptFields(t, payload) : validateTaskFields(t, payload)
    const keys = Object.keys(errors) as FormFieldKey[]
    if (keys.length > 0) {
      setFieldErrors(errors)
      const firstKey = keys[0]
      toast.error(errors[firstKey]!)
      const testid = FIELD_TESTID[firstKey]
      if (testid) {
        const el = document.querySelector<HTMLElement>(`[data-testid="${testid}"]`)
        el?.focus()
        el?.scrollIntoView({ block: 'nearest' })
        shakeElement(el?.closest<HTMLElement>('[data-field-group]') ?? el)
      }
      return
    }
    setFieldErrors({})
    setSaving(true)
    try {
      if (mode === 'create') {
        await createTask(payload)
        toast.success(t('msg.taskCreated'))
      } else if (adopting) {
        await adoptTask(form.id, payload)
        toast.success(t('msg.taskAdopted'))
      } else {
        await updateTask(form.id, payload)
        toast.success(t('msg.taskUpdated'))
      }
      setForm((f) => ({ ...f, source: { ...f.source, password: '' } }))
      setOpen(false)
      await refresh()
      await doneRef.current?.()
    } catch (err) {
      notifyError(err)
    } finally {
      setSaving(false)
    }
  }

  const api = useMemo(() => ({ openCreate, openEdit }), [openCreate, openEdit])
  const title =
    mode === 'create'
      ? t('btn.createTask')
      : `${mode === 'adopt' ? t('btn.adopt') : t('btn.edit')} #${form.id}`

  return (
    <TaskFormContext.Provider value={api}>
      {children}
      <Dialog
        open={open}
        onOpenChange={(v) => {
          if (!v) requestClose()
        }}
      >
        <DialogContent
          data-testid='task-form'
          data-dialog-pause-refresh='true'
          onEscapeKeyDown={(e) => {
            if (saving) {
              e.preventDefault()
              return
            }
            if (hasMeaningfulFormChanges(mode, initialFormRef.current, form)) {
              e.preventDefault()
              setConfirmDiscard(true)
            }
          }}
          className='max-h-[90vh] overflow-y-auto sm:max-w-[780px]'
        >
          <DialogHeader>
            <DialogTitle data-testid='task-form-title'>{title}</DialogTitle>
            <DialogDescription className='sr-only'>{title}</DialogDescription>
          </DialogHeader>
          <form
            className='flex flex-col gap-5'
            onSubmit={(e) => {
              e.preventDefault()
              void submit()
            }}
          >
            <FormFields
              mode={mode}
              form={form}
              setForm={setForm}
              errors={fieldErrors}
              clearFieldError={clearFieldError}
              clusterKeyAuto={clusterKeyAuto}
              setClusterKeyAuto={setClusterKeyAuto}
            />
            <button type='submit' hidden />
          </form>
          <DialogFooter>
            <Button variant='outline' disabled={saving} onClick={requestClose}>
              {t('btn.cancel')}
            </Button>
            <Button data-testid='task-form-submit' disabled={saving} onClick={() => void submit()}>
              {saving && <Loader2 className='animate-spin' />}
              {mode === 'adopt' ? t('btn.adopt') : t('btn.save')}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      <AlertDialog open={confirmDiscard} onOpenChange={setConfirmDiscard}>
        <AlertDialogContent data-testid='task-form-discard-confirm'>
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
    </TaskFormContext.Provider>
  )
}

function Section({ title, children }: { title: string; children: ReactNode }) {
  return (
    <fieldset className='flex min-w-0 flex-col gap-3 rounded-lg border p-3.5'>
      <legend className='text-muted-foreground px-1 text-xs font-semibold tracking-wide'>
        {title}
      </legend>
      {children}
    </fieldset>
  )
}

function Field({
  label,
  hint,
  error,
  className,
  children,
}: {
  label: string
  hint?: string
  error?: string
  className?: string
  children: ReactNode
}) {
  return (
    <div data-field-group='' className={cn('flex min-w-0 flex-col gap-1.5', className)}>
      <Label
        className={cn(
          'duration-micro ease-out-apple transition-colors',
          error && 'text-destructive',
        )}
      >
        {label}
      </Label>
      {children}
      {error ? (
        <p role='alert' className='motion-surface-in text-destructive text-xs leading-snug'>
          {error}
        </p>
      ) : (
        hint && <p className='text-muted-foreground text-xs leading-snug'>{hint}</p>
      )}
    </div>
  )
}

function FormFields({
  mode,
  form,
  setForm,
  errors,
  clearFieldError,
  clusterKeyAuto,
  setClusterKeyAuto,
}: {
  mode: FormMode
  form: TaskForm
  setForm: React.Dispatch<React.SetStateAction<TaskForm>>
  errors: FieldErrors
  clearFieldError: (keys: FormFieldKey[]) => void
  clusterKeyAuto: boolean
  setClusterKeyAuto: (auto: boolean) => void
}) {
  const { t } = useI18n()
  const top = (patch: Partial<TaskForm>) => setForm((f) => ({ ...f, ...patch }))
  const src = (patch: Partial<TaskForm['source']>) =>
    setForm((f) => ({ ...f, source: { ...f.source, ...patch } }))
  const start = (patch: Partial<TaskForm['start']>) =>
    setForm((f) => ({ ...f, start: { ...f.start, ...patch } }))
  const store = (patch: Partial<TaskForm['storage']>) =>
    setForm((f) => ({ ...f, storage: { ...f.storage, ...patch } }))

  const startMode = form.start.mode
  const showFilePos = startMode === 'FILE_POS'
  const showGtid = startMode === 'GTID'

  return (
    <>
      <Section title={t('formSections.basics')}>
        <div className='grid grid-cols-1 gap-3 sm:grid-cols-2'>
          <Field label={t('form.taskName')} error={errors.name}>
            <Input
              data-testid='task-form-name'
              aria-invalid={Boolean(errors.name)}
              value={form.name}
              onChange={(e) => {
                const name = e.target.value
                clearFieldError(['name', ...(clusterKeyAuto ? (['cluster_key'] as const) : [])])
                if (mode === 'create' && clusterKeyAuto) {
                  top({ name, cluster_key: deriveClusterKey(name) })
                } else {
                  top({ name })
                }
              }}
            />
          </Field>
          <Field
            label={t('form.clusterKey')}
            hint={
              mode === 'create' && clusterKeyAuto && form.cluster_key
                ? t('formSections.clusterKeyAuto')
                : undefined
            }
            error={errors.cluster_key}
          >
            <Input
              data-testid='task-form-cluster-key'
              aria-invalid={Boolean(errors.cluster_key)}
              value={form.cluster_key ?? ''}
              onChange={(e) => {
                setClusterKeyAuto(false)
                clearFieldError(['cluster_key'])
                top({ cluster_key: e.target.value })
              }}
            />
          </Field>
        </div>
      </Section>

      <Section title={t('formSections.source')}>
        <div className='grid grid-cols-1 gap-3 sm:grid-cols-2'>
          <Field label={t('form.host')} error={errors.host}>
            <Input
              data-testid='task-form-host'
              aria-invalid={Boolean(errors.host)}
              placeholder={t('formSections.hostPlaceholder')}
              value={form.source.host ?? ''}
              onPaste={(e) => {
                const pasted = e.clipboardData.getData('text')
                const parsed = parseHostPortPaste(pasted)
                if (!parsed) return
                e.preventDefault()
                clearFieldError(['host', 'port'])
                src({ host: parsed.host, port: parsed.port })
                toast.info(t('formSections.hostPortSplit', parsed))
              }}
              onChange={(e) => {
                clearFieldError(['host'])
                src({ host: e.target.value })
              }}
            />
          </Field>
          <Field label={t('form.port')} error={errors.port}>
            <NumberInput
              data-testid='task-form-port'
              aria-invalid={Boolean(errors.port)}
              min={1}
              max={65535}
              value={form.source.port}
              onValueChange={(v) => {
                clearFieldError(['port'])
                src({ port: v ?? 0 })
              }}
            />
          </Field>
          <Field label={t('form.user')} error={errors.user}>
            <Input
              data-testid='task-form-user'
              aria-invalid={Boolean(errors.user)}
              value={form.source.user ?? ''}
              onChange={(e) => {
                clearFieldError(['user'])
                src({ user: e.target.value })
              }}
            />
          </Field>
          <Field label={t('form.password')} error={errors.password}>
            <PasswordInput
              data-testid='task-form-password'
              aria-invalid={Boolean(errors.password)}
              autoComplete='new-password'
              placeholder={
                mode === 'adopt'
                  ? t('form.passwordRequiredHint')
                  : mode === 'edit'
                    ? t('form.passwordHint')
                    : undefined
              }
              value={form.source.password ?? ''}
              onChange={(e) => {
                clearFieldError(['password'])
                src({ password: e.target.value })
              }}
            />
          </Field>
          <Field label={t('form.flavor')} hint={t('form.flavorHint')} error={errors.flavor}>
            <Select
              value={form.source.flavor || 'mysql'}
              onValueChange={(v) => {
                clearFieldError(['flavor'])
                src({ flavor: v })
              }}
            >
              <SelectTrigger data-testid='task-form-flavor' className='w-full'>
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value='mysql'>{t('form.flavorMysql')}</SelectItem>
                <SelectItem value='mariadb'>{t('form.flavorMariaDB')}</SelectItem>
              </SelectContent>
            </Select>
          </Field>
          <div className='grid grid-cols-[minmax(0,1fr)_auto] items-start gap-3'>
            <Field label={t('form.serverId')} error={errors.server_id}>
              <NumberInput
                data-testid='task-form-server-id'
                aria-invalid={Boolean(errors.server_id)}
                min={1}
                value={form.source.server_id}
                onValueChange={(v) => {
                  clearFieldError(['server_id'])
                  src({ server_id: v ?? 0 })
                }}
              />
            </Field>
            <Field label={t('form.semiSync')} className='pt-0.5'>
              <div className='flex h-9 items-center'>
                <Switch
                  data-testid='task-form-semi-sync'
                  checked={!!form.source.semi_sync}
                  onCheckedChange={(v) => src({ semi_sync: v })}
                />
              </div>
            </Field>
          </div>
        </div>
      </Section>

      <Section title={t('formSections.startAndRetention')}>
        <div className='grid grid-cols-1 gap-3 sm:grid-cols-3'>
          <Field
            label={t('form.startMode')}
            hint={mode === 'adopt' ? t('form.adoptHint') : undefined}
            error={errors.mode}
            className={!showFilePos ? 'sm:col-span-3' : undefined}
          >
            <Select
              value={form.start.mode}
              onValueChange={(v) => {
                clearFieldError(['mode', 'file', 'pos', 'gtid_set'])
                start({ mode: v })
              }}
            >
              <SelectTrigger data-testid='task-form-start-mode' className='w-full'>
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {mode === 'adopt' && (
                  <SelectItem value={ADOPT_START_DEFAULT}>{t('form.startModeDefault')}</SelectItem>
                )}
                <SelectItem value='LATEST'>LATEST</SelectItem>
                <SelectItem value='FILE_POS'>FILE_POS</SelectItem>
                <SelectItem value='GTID'>GTID</SelectItem>
              </SelectContent>
            </Select>
          </Field>
          {showFilePos && (
            <>
              <Field label={t('form.file')} error={errors.file} className='motion-surface-in'>
                <Input
                  data-testid='task-form-file'
                  aria-invalid={Boolean(errors.file)}
                  placeholder='mysql-bin.000001'
                  value={form.start.file ?? ''}
                  onChange={(e) => {
                    clearFieldError(['file'])
                    start({ file: e.target.value })
                  }}
                />
              </Field>
              <Field label={t('form.position')} error={errors.pos} className='motion-surface-in'>
                <NumberInput
                  data-testid='task-form-pos'
                  aria-invalid={Boolean(errors.pos)}
                  min={0}
                  value={form.start.pos ?? 0}
                  onValueChange={(v) => {
                    clearFieldError(['pos'])
                    start({ pos: v ?? 0 })
                  }}
                />
              </Field>
            </>
          )}
          {showGtid && (
            <Field
              label={t('form.gtidSet')}
              error={errors.gtid_set}
              className='motion-surface-in sm:col-span-3'
            >
              <Input
                data-testid='task-form-gtid'
                aria-invalid={Boolean(errors.gtid_set)}
                className='font-mono text-xs'
                placeholder='3e11fa47-71ca-11e1-9e33-c80aa9429562:1-100'
                value={form.start.gtid_set ?? ''}
                onChange={(e) => {
                  clearFieldError(['gtid_set'])
                  start({ gtid_set: e.target.value })
                }}
              />
            </Field>
          )}
        </div>

        <div className='grid grid-cols-1 gap-3 border-t pt-3 sm:grid-cols-3'>
          <Field label={t('form.retentionDays')} error={errors.retention_days}>
            <NumberInput
              data-testid='task-form-retention'
              aria-invalid={Boolean(errors.retention_days)}
              min={1}
              max={RETENTION_DAYS_MAX}
              value={form.storage.retention_days}
              onValueChange={(v) => {
                clearFieldError(['retention_days', 'bucket_retention_days'])
                store({ retention_days: v ?? 0 })
              }}
            />
          </Field>
          <Field label={t('form.localRetentionDays')} error={errors.local_retention_days}>
            <NumberInput
              data-testid='task-form-local-retention'
              aria-invalid={Boolean(errors.local_retention_days)}
              min={0}
              max={RETENTION_DAYS_MAX}
              value={form.storage.local_retention_days ?? 0}
              onValueChange={(v) => {
                clearFieldError(['local_retention_days', 'bucket_retention_days'])
                store({ local_retention_days: v ?? 0 })
              }}
            />
          </Field>
          <Field
            label={t('form.bucketRetentionDays')}
            hint={t('form.retentionSplitHint')}
            error={errors.bucket_retention_days}
          >
            <NumberInput
              data-testid='task-form-bucket-retention'
              aria-invalid={Boolean(errors.bucket_retention_days)}
              min={0}
              max={RETENTION_DAYS_MAX}
              value={form.storage.bucket_retention_days ?? 0}
              onValueChange={(v) => {
                clearFieldError(['bucket_retention_days'])
                store({ bucket_retention_days: v ?? 0 })
              }}
            />
          </Field>
        </div>
      </Section>
    </>
  )
}
