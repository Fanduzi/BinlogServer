// Create / edit / adopt form logic ported from frontend/src/composables/useTaskForm.js.
// Same defaults, same validation order and messages, same payloads:
// POST /api/tasks, PUT /api/tasks/{id}, POST /api/tasks/{id}/adopt (adopt never starts replication).
import type { AnyRecord, SourceTLSMode, TaskSourceTLS } from '@/lib/api'

type T = (key: string, params?: Record<string, unknown>) => string

// Form-only value. Omitted from POST /adopt so the server keeps FILE_POS at the highest segment.
export const ADOPT_START_DEFAULT = 'DISK_END'

export const SOURCE_TLS_MODES = [
  'disabled',
  'preferred',
  'required',
  'verify-ca',
  'verify-identity',
] as const

export type FormMode = 'create' | 'edit' | 'adopt'

export type FormFieldKey =
  | 'name'
  | 'cluster_key'
  | 'host'
  | 'port'
  | 'user'
  | 'password'
  | 'flavor'
  | 'server_id'
  | 'tls_mode'
  | 'tls_ca'
  | 'tls_cert'
  | 'tls_key'
  | 'tls_server_name'
  | 'mode'
  | 'file'
  | 'pos'
  | 'gtid_set'
  | 'retention_days'
  | 'local_retention_days'
  | 'bucket_retention_days'

export type FieldErrors = Partial<Record<FormFieldKey, string>>

export interface TaskFormTLS {
  mode: SourceTLSMode
  ca: string
  cert: string
  key: string
  server_name: string
}

export interface TaskForm {
  id: string
  name: string
  cluster_key: string
  source: {
    host: string
    port: number
    user: string
    password: string
    flavor: string
    server_id: number
    semi_sync: boolean
    tls: TaskFormTLS
    [k: string]: unknown
  }
  start: { mode: string; file: string; pos: number; gtid_set: string }
  storage: {
    retention_days: number
    local_retention_days: number
    bucket_retention_days: number
  }
}

export interface TaskFormPrefill {
  name?: string
  cluster_key?: string
  source?: {
    host?: string
    port?: number
    user?: string
    password?: string
    flavor?: string
    server_id?: number
    semi_sync?: boolean
    tls?: TaskSourceTLS
  }
  start?: Partial<TaskForm['start']>
  storage?: Partial<TaskForm['storage']>
}

const NAME_MAX_LENGTH = 255
const CLUSTER_KEY_PATTERN = /^[A-Za-z0-9._-]+$/
const SOURCE_HOST_MAX_LENGTH = 255
const SOURCE_USER_MAX_LENGTH = 128
const SOURCE_FLAVOR_MAX_LENGTH = 32
const START_FILE_MAX_LENGTH = 255
export const RETENTION_DAYS_MIN = 1
export const RETENTION_DAYS_MAX = 3650
const DEFAULT_SERVER_ID_BASE = 200000
const MAX_SERVER_ID = 4294967295

const hasWhitespace = (text: unknown) => /\s/.test(String(text || ''))

/** Derive a safe cluster_key slug from a task name; returns '' when no ASCII characters exist. */
export function deriveClusterKey(name: string): string {
  const slug = name
    .trim()
    .toLowerCase()
    .replace(/[^a-z0-9._-]+/g, '-')
    .replace(/\.{2,}/g, '-')
    .replace(/-+/g, '-')
    .replace(/^[-.]+|[-.]+$/g, '')
  if (!slug || !CLUSTER_KEY_PATTERN.test(slug)) return ''
  return slug
}

/**
 * Split a pasted `host:port` or `[ipv6]:port` string.
 * Returns null for plain hostnames, bare IPv6 addresses, or out-of-range ports.
 */
export function parseHostPortPaste(raw: string): { host: string; port: number } | null {
  const trimmed = raw.trim()
  if (!trimmed || /\s/.test(trimmed)) return null
  const bracketed = /^\[([^\]]+)\]:(\d{1,5})$/.exec(trimmed)
  if (bracketed) {
    const port = Number(bracketed[2])
    if (Number.isInteger(port) && port >= 1 && port <= 65535 && bracketed[1]) {
      return { host: bracketed[1], port }
    }
    return null
  }
  const simple = /^([^:]+):(\d{1,5})$/.exec(trimmed)
  if (!simple) return null
  const port = Number(simple[2])
  if (!Number.isInteger(port) || port < 1 || port > 65535) return null
  return { host: simple[1], port }
}

/** Pick the next unused server_id above loaded tasks so new tasks don't collide on the same primary. */
export function suggestServerId(
  rows?: ReadonlyArray<{ task?: { source?: { server_id?: unknown } } }>,
): number {
  let max = DEFAULT_SERVER_ID_BASE
  for (const row of rows || []) {
    const sid = Number(row?.task?.source?.server_id || 0)
    if (Number.isInteger(sid) && sid > max && sid < MAX_SERVER_ID) max = sid
  }
  return max + 1
}

export function defaultTlsForm(raw?: TaskSourceTLS | null): TaskFormTLS {
  const mode = String(raw?.mode || '')
    .trim()
    .toLowerCase()
  return {
    mode: (mode || 'disabled') as SourceTLSMode,
    ca: String(raw?.ca || ''),
    cert: String(raw?.cert || ''),
    key: String(raw?.key || ''),
    server_name: String(raw?.server_name || ''),
  }
}

export function hasConfiguredTls(raw?: TaskSourceTLS | null): boolean {
  const mode = String(raw?.mode || '')
    .trim()
    .toLowerCase()
  return Boolean(mode && mode !== 'disabled')
}

export function defaultForm(): TaskForm {
  return {
    id: '',
    name: '',
    cluster_key: '',
    source: {
      host: '127.0.0.1',
      port: 3306,
      user: 'repl',
      password: '',
      flavor: 'mysql',
      server_id: 200001,
      semi_sync: false,
      tls: defaultTlsForm(),
    },
    start: { mode: 'LATEST', file: '', pos: 0, gtid_set: '' },
    storage: {
      retention_days: 7,
      local_retention_days: 0,
      bucket_retention_days: 0,
    },
  }
}

export function prefillCreateForm(prefill?: TaskFormPrefill, suggestedServerId?: number): TaskForm {
  const base = defaultForm()
  if (suggestedServerId && suggestedServerId >= 1) base.source.server_id = suggestedServerId
  if (!prefill) return base
  const name = prefill.name ?? base.name
  const derived = prefill.cluster_key ?? (name ? deriveClusterKey(name) : '')
  return {
    ...base,
    name,
    cluster_key: derived,
    source: {
      ...base.source,
      ...(prefill.source || {}),
      password: prefill.source?.password ?? '',
      tls: defaultTlsForm(prefill.source?.tls),
    },
    start: { ...base.start, ...(prefill.start || {}) },
    storage: { ...base.storage, ...(prefill.storage || {}) },
  }
}

// Same as openEdit: the stored task over the defaults, password cleared.
export function editForm(task: AnyRecord): TaskForm {
  const base = defaultForm()
  const copy = JSON.parse(JSON.stringify(task)) as AnyRecord
  const form = { ...base, ...copy } as TaskForm
  form.id = String(copy.id ?? '')
  form.source = {
    ...(copy.source ?? base.source),
    password: '',
    tls: defaultTlsForm(copy.source?.tls),
  }
  form.start = copy.start ?? base.start
  form.storage = copy.storage ?? base.storage
  return form
}

export function adoptForm(task: AnyRecord): TaskForm {
  const form = defaultForm()
  form.id = String(task?.id || '')
  form.name = String(task?.name || task?.id || '')
  form.source.host = ''
  form.source.user = ''
  form.start.mode = ADOPT_START_DEFAULT
  const retention = Number(task?.storage?.retention_days || 0)
  form.storage.retention_days =
    Number.isInteger(retention) &&
    retention >= RETENTION_DAYS_MIN &&
    retention <= RETENTION_DAYS_MAX
      ? retention
      : 7
  form.storage.local_retention_days = Number(task?.storage?.local_retention_days || 0)
  form.storage.bucket_retention_days = Number(task?.storage?.bucket_retention_days || 0)
  return form
}

export function hasMeaningfulFormChanges(
  mode: FormMode,
  initial: TaskForm,
  current: TaskForm,
): boolean {
  if (mode !== 'create') {
    return JSON.stringify(initial) !== JSON.stringify(current)
  }
  return (
    current.name.trim() !== initial.name.trim() ||
    current.cluster_key.trim() !== initial.cluster_key.trim() ||
    current.source.host.trim() !== initial.source.host.trim() ||
    current.source.user.trim() !== initial.source.user.trim() ||
    current.source.password !== initial.source.password ||
    JSON.stringify(current.source.tls) !== JSON.stringify(initial.source.tls) ||
    current.start.mode !== initial.start.mode ||
    current.start.file.trim() !== initial.start.file.trim() ||
    current.start.gtid_set.trim() !== initial.start.gtid_set.trim()
  )
}

function validateClusterKey(t: T, raw: unknown) {
  const clusterKey = String(raw || '').trim()
  if (!clusterKey) return t('validation.clusterKeyEmpty')
  if (
    clusterKey.includes('/') ||
    clusterKey.includes('\\') ||
    clusterKey.includes('..') ||
    !CLUSTER_KEY_PATTERN.test(clusterKey)
  ) {
    return t('validation.clusterKeyInvalid')
  }
  return ''
}

function storagePayload(storage: AnyRecord) {
  const out: AnyRecord = { retention_days: Number(storage?.retention_days) }
  const local = Number(storage?.local_retention_days || 0)
  const bucket = Number(storage?.bucket_retention_days || 0)
  if (Number.isInteger(local) && local > 0) out.local_retention_days = local
  if (Number.isInteger(bucket) && bucket > 0) out.bucket_retention_days = bucket
  return out
}

function optionalRetentionDays(value: unknown) {
  const days = Number(value || 0)
  if (!Number.isInteger(days) || days < 0 || days > RETENTION_DAYS_MAX) return false
  if (days !== 0 && days < RETENTION_DAYS_MIN) return false
  return true
}

function collectStorageErrors(t: T, storage: AnyRecord, out: FieldErrors) {
  const retentionDays = Number(storage?.retention_days || 0)
  if (
    !Number.isInteger(retentionDays) ||
    retentionDays < RETENTION_DAYS_MIN ||
    retentionDays > RETENTION_DAYS_MAX
  ) {
    out.retention_days = t('validation.retentionInvalid')
  }
  if (!optionalRetentionDays(storage?.local_retention_days)) {
    out.local_retention_days = t('validation.localRetentionInvalid')
  }
  if (!optionalRetentionDays(storage?.bucket_retention_days)) {
    out.bucket_retention_days = t('validation.bucketRetentionInvalid')
  }
  if (!out.retention_days && !out.local_retention_days && !out.bucket_retention_days) {
    const local = Number(storage?.local_retention_days || 0) || retentionDays
    const bucket = Number(storage?.bucket_retention_days || 0) || retentionDays
    if (bucket < local) out.bucket_retention_days = t('validation.bucketRetentionShorter')
  }
}

function collectTlsErrors(t: T, tls: TaskSourceTLS | undefined, out: FieldErrors) {
  if (!tls) return
  const mode = String(tls.mode || '')
    .trim()
    .toLowerCase()
  const ca = String(tls.ca || '').trim()
  const cert = String(tls.cert || '').trim()
  const key = String(tls.key || '').trim()
  const serverName = String(tls.server_name || '').trim()
  const hasCertPairMismatch = Boolean(cert) !== Boolean(key)

  if (mode === '' || mode === 'disabled' || mode === 'preferred') {
    if (ca || cert || key || serverName) {
      out.tls_mode = t('tls.validationExtraFields')
    }
    return
  }
  if (mode === 'required') {
    if (ca) out.tls_ca = t('tls.validationCaDisallowed')
    if (serverName) out.tls_server_name = t('tls.validationServerNameDisallowed')
    if (hasCertPairMismatch) {
      if (!cert) out.tls_cert = t('tls.validationCertKeyPair')
      if (!key) out.tls_key = t('tls.validationCertKeyPair')
    }
    return
  }
  if (mode === 'verify-ca') {
    if (!ca) out.tls_ca = t('tls.validationCaRequired')
    if (serverName) out.tls_server_name = t('tls.validationServerNameDisallowed')
    if (hasCertPairMismatch) {
      if (!cert) out.tls_cert = t('tls.validationCertKeyPair')
      if (!key) out.tls_key = t('tls.validationCertKeyPair')
    }
    return
  }
  if (mode === 'verify-identity') {
    if (!ca) out.tls_ca = t('tls.validationCaRequired')
    if (hasCertPairMismatch) {
      if (!cert) out.tls_cert = t('tls.validationCertKeyPair')
      if (!key) out.tls_key = t('tls.validationCertKeyPair')
    }
    return
  }
  out.tls_mode = t('tls.validationInvalidMode')
}

function collectSourceErrors(t: T, source: AnyRecord, requirePassword: boolean, out: FieldErrors) {
  const host = String(source.host || '').trim()
  const user = String(source.user || '').trim()
  const flavor = String(source.flavor || '').trim() || 'mysql'
  const port = Number(source.port || 0)
  const serverID = Number(source.server_id || 0)
  if (!host || host.length > SOURCE_HOST_MAX_LENGTH || hasWhitespace(host)) {
    out.host = t('validation.hostInvalid')
  }
  if (!Number.isInteger(port) || port < 1 || port > 65535) {
    out.port = t('validation.portInvalid')
  }
  if (!user || user.length > SOURCE_USER_MAX_LENGTH || hasWhitespace(user)) {
    out.user = t('validation.userInvalid')
  }
  if (requirePassword && !String(source.password || '')) {
    out.password = t('validation.passwordRequired')
  }
  if (!flavor || flavor.length > SOURCE_FLAVOR_MAX_LENGTH || !CLUSTER_KEY_PATTERN.test(flavor)) {
    out.flavor = t('validation.flavorInvalid')
  }
  if (!Number.isInteger(serverID) || serverID < 0 || serverID > MAX_SERVER_ID) {
    out.server_id = t('validation.serverIdInvalid')
  }
  collectTlsErrors(t, source.tls as TaskSourceTLS | undefined, out)
}

function collectStartErrors(t: T, start: AnyRecord, out: FieldErrors) {
  const mode = String(start?.mode || '').trim()
  if (!['LATEST', 'FILE_POS', 'GTID'].includes(mode)) {
    out.mode = t('validation.startModeInvalid')
    return
  }
  if (mode === 'FILE_POS') {
    const file = String(start.file || '').trim()
    const pos = Number(start.pos || 0)
    if (!file || file.length > START_FILE_MAX_LENGTH) {
      out.file = t('validation.filePosRequired')
    }
    if (!Number.isInteger(pos) || pos <= 0) {
      out.pos = t('validation.filePosRequired')
    }
  }
  if (mode === 'GTID' && !String(start.gtid_set || '').trim()) {
    out.gtid_set = t('validation.gtidSetRequired')
  }
}

export function validateTaskFields(t: T, payload: AnyRecord): FieldErrors {
  const out: FieldErrors = {}
  const name = String(payload?.name || '').trim()
  if (!name || name.length > NAME_MAX_LENGTH) out.name = t('validation.taskNameInvalid')
  const ckErr = validateClusterKey(t, payload?.cluster_key)
  if (ckErr) out.cluster_key = ckErr
  collectSourceErrors(t, payload?.source || {}, false, out)
  collectStartErrors(t, payload?.start || {}, out)
  collectStorageErrors(t, payload?.storage, out)
  return out
}

export function validateAdoptFields(t: T, payload: AnyRecord): FieldErrors {
  const out: FieldErrors = {}
  const name = String(payload?.name || '').trim()
  if (name && name.length > NAME_MAX_LENGTH) out.name = t('validation.taskNameInvalid')
  const ckErr = validateClusterKey(t, payload?.cluster_key)
  if (ckErr) out.cluster_key = ckErr
  collectSourceErrors(t, payload?.source || {}, true, out)
  if (payload?.start?.mode) collectStartErrors(t, payload.start, out)
  if (payload?.storage) collectStorageErrors(t, payload.storage, out)
  return out
}

const VALIDATION_ORDER: FormFieldKey[] = [
  'name',
  'cluster_key',
  'host',
  'port',
  'user',
  'password',
  'flavor',
  'server_id',
  'tls_mode',
  'tls_ca',
  'tls_cert',
  'tls_key',
  'tls_server_name',
  'mode',
  'file',
  'pos',
  'gtid_set',
  'retention_days',
  'local_retention_days',
  'bucket_retention_days',
]

function firstFieldError(errors: FieldErrors): string {
  for (const key of VALIDATION_ORDER) {
    if (errors[key]) return errors[key]!
  }
  return ''
}

/**
 * Serializes form TLS state to the exact backend `source.tls` contract (ADR 0012):
 * - Omitted on create/adopt (or edit when previously unset) if disabled.
 * - Explicit `{ mode: 'disabled' }` on edit when clearing a previously configured TLS block.
 * - Strips fields forbidden by the active mode (e.g. `ca` on `required`, `server_name` on `verify-ca`).
 */
export function buildTlsPayload(
  tls: TaskSourceTLS | undefined,
  options?: { hadInitialTls?: boolean },
): TaskSourceTLS | undefined {
  const mode = String(tls?.mode || '')
    .trim()
    .toLowerCase()
  const ca = String(tls?.ca || '').trim()
  const cert = String(tls?.cert || '').trim()
  const key = String(tls?.key || '').trim()
  const serverName = String(tls?.server_name || '').trim()

  if (!mode || mode === 'disabled') {
    return options?.hadInitialTls ? { mode: 'disabled' } : undefined
  }
  if (mode === 'preferred') {
    return { mode: 'preferred' }
  }
  if (mode === 'required') {
    const out: TaskSourceTLS = { mode: 'required' }
    if (cert) out.cert = cert
    if (key) out.key = key
    return out
  }
  if (mode === 'verify-ca') {
    const out: TaskSourceTLS = { mode: 'verify-ca' }
    if (ca) out.ca = ca
    if (cert) out.cert = cert
    if (key) out.key = key
    return out
  }
  if (mode === 'verify-identity') {
    const out: TaskSourceTLS = { mode: 'verify-identity' }
    if (ca) out.ca = ca
    if (cert) out.cert = cert
    if (key) out.key = key
    if (serverName) out.server_name = serverName
    return out
  }
  // Preserve invalid mode verbatim so client/server validation rejects it cleanly.
  const out: TaskSourceTLS = { mode: mode as SourceTLSMode }
  if (ca) out.ca = ca
  if (cert) out.cert = cert
  if (key) out.key = key
  if (serverName) out.server_name = serverName
  return out
}

export function buildPayload(form: TaskForm, options?: { hadInitialTls?: boolean }): AnyRecord {
  const payload: AnyRecord = {
    name: form.name.trim(),
    cluster_key: form.cluster_key?.trim(),
    source: {
      ...form.source,
      host: form.source.host?.trim() || '',
      user: form.source.user?.trim() || '',
      flavor: form.source.flavor?.trim() || '',
      semi_sync: !!form.source.semi_sync,
    },
    start: { mode: form.start.mode },
    storage: storagePayload(form.storage),
  }
  if (!payload.source.password) delete payload.source.password
  const tls = buildTlsPayload(form.source.tls, options)
  if (tls) payload.source.tls = tls
  else delete payload.source.tls
  if (payload.start.mode === 'FILE_POS') {
    payload.start.file = form.start.file?.trim() || ''
    payload.start.pos = Number(form.start.pos || 0)
  }
  if (payload.start.mode === 'GTID') payload.start.gtid_set = form.start.gtid_set?.trim() || ''
  return payload
}

export function validateTaskPayload(t: T, payload: AnyRecord) {
  return firstFieldError(validateTaskFields(t, payload))
}

export function buildAdoptPayload(form: TaskForm): AnyRecord {
  const payload: AnyRecord = {
    cluster_key: form.cluster_key?.trim(),
    source: {
      host: form.source.host?.trim() || '',
      port: Number(form.source.port || 0),
      user: form.source.user?.trim() || '',
      password: form.source.password,
      flavor: form.source.flavor?.trim() || '',
      server_id: Number(form.source.server_id || 0),
      semi_sync: !!form.source.semi_sync,
    },
  }
  const tls = buildTlsPayload(form.source.tls)
  if (tls) payload.source.tls = tls
  const name = form.name.trim()
  if (name) payload.name = name
  const mode = String(form.start.mode || '').trim()
  if (mode && mode !== ADOPT_START_DEFAULT) {
    payload.start = { mode }
    if (mode === 'FILE_POS') {
      payload.start.file = form.start.file?.trim() || ''
      payload.start.pos = Number(form.start.pos || 0)
    }
    if (mode === 'GTID') payload.start.gtid_set = form.start.gtid_set?.trim() || ''
  }
  if (Number(form.storage.retention_days || 0)) payload.storage = storagePayload(form.storage)
  return payload
}

export function validateAdoptPayload(t: T, payload: AnyRecord) {
  return firstFieldError(validateAdoptFields(t, payload))
}
