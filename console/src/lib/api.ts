// API layer for the new Console. Endpoints, params and auth handling match
// frontend/src/api.js; pages move over one by one (issue #302) and add their
// calls here as they land.
import axios from 'axios'
import { clearAuthToken, getAuthToken } from './auth'

export const AUTH_REQUIRED_EVENT = 'auth-required'
/** Fired after a new credential is saved, so views that hit a 401 load again. */
export const AUTH_RESTORED_EVENT = 'auth-restored'

export function announceAuthRestored() {
  window.dispatchEvent(new CustomEvent(AUTH_RESTORED_EVENT))
}

const http = axios.create({ baseURL: '/', timeout: 10000 })

let authDialogShown = false

/** True after a 401 until settings are saved, so a shell that mounts after
 * the first 401 still opens the re-auth dialog. */
export function isAuthDialogPending() {
  return authDialogShown
}

export function resetAuthDialogShown() {
  authDialogShown = false
}

// The header the server reads the credential from, learned once from the
// anonymous GET /auth/config: Authorization with the Bearer scheme, or the
// configured API key header. 404 (older servers) keeps Bearer for the session;
// any other failure sends Bearer for that request only and retries the lookup next time.
interface AuthHeader {
  name: string
  scheme: string
}
const BEARER: AuthHeader = { name: 'Authorization', scheme: 'Bearer' }
let authHeaderPromise: Promise<AuthHeader> | null = null

function loadAuthHeader(): Promise<AuthHeader> {
  if (!authHeaderPromise) {
    authHeaderPromise = axios
      .get('/auth/config', { timeout: 5000 })
      .then(({ data }) =>
        data?.mode === 'api_key' && data?.header
          ? { name: String(data.header), scheme: '' }
          : BEARER,
      )
      .catch((err) => {
        // 404: an older server without the route, so Bearer is the answer.
        // Timeouts, network errors and 5xx are not cached; the next request asks again.
        if (err?.response?.status !== 404) authHeaderPromise = null
        return BEARER
      })
  }
  return authHeaderPromise
}

http.interceptors.request.use(async (config) => {
  const token = getAuthToken()
  if (token) {
    const header = await loadAuthHeader()
    config.headers.set(header.name, header.scheme ? `${header.scheme} ${token}` : token)
  }
  return config
})

http.interceptors.response.use(
  (response) => response,
  (error) => {
    if (error?.response?.status === 401) {
      clearAuthToken()
      if (!authDialogShown) {
        authDialogShown = true
        window.dispatchEvent(new CustomEvent(AUTH_REQUIRED_EVENT))
      }
    }
    return Promise.reject(error)
  },
)

export type SourceTLSMode =
  '' | 'disabled' | 'preferred' | 'required' | 'verify-ca' | 'verify-identity'

export interface TaskSourceTLS {
  mode?: SourceTLSMode
  ca?: string
  cert?: string
  key?: string
  server_name?: string
}

export interface TaskSource {
  host?: string
  port?: number
  user?: string
  flavor?: string
  server_id?: number
  semi_sync?: boolean
  tls?: TaskSourceTLS
}

export interface StorageAlertInfo {
  segment?: string
  message?: string
  missing_gtids?: string
  valid_segments?: string[]
  restart_gtid_set?: string
}

export interface Task {
  id: number | string
  name?: string
  state?: string
  desired_run?: string
  failed_reason?: string
  last_error?: string
  open_findings?: number
  storage_alert?: boolean | StorageAlertInfo
  owner_worker_id?: string
  epoch?: number
  updated_at?: string
  source?: TaskSource
}

export interface Finding {
  task_id: string
  kind: string
  subject?: string
  severity: string
  detail?: string
  first_seen?: string
  last_seen?: string
  count?: number
  resolved_at?: string | null
}

export interface CoverageBreak {
  files: string[]
  reason: string
}

export interface CoverageWindow {
  earliest?: string
  latest?: string
  breaks: CoverageBreak[]
}

export interface CoveragePos {
  segment: string
  pos: number
}

export interface CoverageSegment {
  name: string
  source_identity?: string
  epoch?: number
  first_event_time?: string
  last_event_time?: string
  gtid_set?: string
  local_path?: string
  object_key?: string
  upload_state?: string
  checksum?: string
  sha256?: string
  size?: number
  last_verified_at?: string
}

export interface CoverResult {
  covered: boolean
  reason?: string
  segments: CoverageSegment[]
  start_from?: CoveragePos
  stop_at?: CoveragePos
  window: CoverageWindow
}

export interface TaskCoverageItem {
  task_id: string
  coverage: CoverResult
}

export interface SourceCoverageQueryResult {
  source: string
  tasks: TaskCoverageItem[]
}

export interface CoverageQueryParams {
  at?: string
  gtid?: string
}

export interface SourceCoverageQueryParams extends CoverageQueryParams {
  source: string
}

export interface RestorePlanRequest {
  at?: string
  gtid?: string
  latest?: boolean
  full_backup_gtid?: string
}

export interface RestoreTarget {
  at?: string
  gtid?: string
  latest?: boolean
}

export type PrecheckResult = 'green' | 'yellow' | 'red' | 'manual' | string

export interface RestorePrecheck {
  id: string
  description: string
  how: string
  result: PrecheckResult
}

export interface RestoreStep {
  kind: 'download' | 'verify' | 'apply' | string
  files?: string[]
  command?: string
}

export interface RestoreFile {
  name: string
  sha256?: string
  size?: number
  local_path?: string
  object_key?: string
}

export interface RestoreBundle {
  url: string
}

export interface RestorePlan {
  target: RestoreTarget
  coverage: CoverResult
  prerequisites: string[]
  prechecks: RestorePrecheck[]
  steps: RestoreStep[]
  manifest: RestoreFile[]
  restore_sh: string
  readme: string
  bundle: RestoreBundle
}

export interface WaiveAlertRequest {
  task_id: string
  kind: string
  subject: string
  evidence: string
  reason: string
  actor?: string
}

export interface UnwaiveAlertRequest {
  task_id: string
  kind: string
  subject: string
}

export interface WaiveAlertResponse {
  status: string
}

export interface Replication {
  status?: string
  reason?: string
  delay_seconds?: number | null
  has_progress?: boolean
  last_event_at?: string
  last_error?: string
  error?: string
  err?: string
  message?: string
}

export interface DashboardRow {
  task: Task
  replication: Replication
  /** Open findings for the task (ADR 0009); absent when there are none. */
  open_findings?: number
}

export interface DashboardSummary {
  total: number
  starting: number
  running: number
  retry_backoff: number
  stopped: number
  failed: number
  normal: number
  delayed: number
  abnormal: number
}

export interface SourceCoverage {
  host: string
  port: number
  task_count: number
  starting?: number
  running: number
  normal: number
  delayed: number
  abnormal: number
}

export interface Dashboard {
  generated_at: string
  threshold_seconds: number
  total: number
  limit: number
  offset: number
  summary: DashboardSummary
  tasks: DashboardRow[]
  sources: SourceCoverage[]
}

export interface ClusterOverview {
  task_count: number
  worker_count: number
  running_task_count: number
  leased_task_count: number
  single_process: boolean
}

export interface Worker {
  worker_id: string
  online?: boolean
  last_seen_at?: string
  updated_at?: string
  task_count?: number
  running?: number
  leased?: number
}

export type DashboardParams = {
  limit?: number
  offset?: number
  state?: string
  host?: string
  port?: number
}

export async function getDashboard(params: DashboardParams = {}) {
  const { data } = await http.get('/api/dashboard', { params })
  return data
}

export interface SourceLookup {
  exists?: boolean
  count?: number
}

export async function lookupSource(params: { host: string; port: number }): Promise<SourceLookup> {
  const { data } = await http.get('/api/sources/lookup', { params })
  return data
}

export async function getClusterOverview() {
  const { data } = await http.get('/api/cluster/overview')
  return data
}

export async function listWorkers() {
  const { data } = await http.get('/api/workers')
  return data
}

// Route params reach the API path, so encode them (#317 QA).
const enc = (id: string | number) => encodeURIComponent(String(id))

// ---- Task detail drawer (frontend/src/api.js, useTaskDetail.js, App.vue) ----

export type AnyRecord = Record<string, any> // eslint-disable-line @typescript-eslint/no-explicit-any

export async function getTask(id: string | number) {
  const { data } = await http.get(`/api/tasks/${enc(id)}`)
  return data
}

export async function getCheckpoint(id: string | number) {
  try {
    const { data } = await http.get(`/api/tasks/${enc(id)}/checkpoint`)
    return data
  } catch (err) {
    if ((err as AnyRecord)?.response?.status === 404) return null
    throw err
  }
}

export async function getReplication(id: string | number) {
  const { data } = await http.get(`/api/tasks/${enc(id)}/replication`)
  return data
}

export async function getTaskLease(id: string | number) {
  const { data } = await http.get(`/api/tasks/${enc(id)}/lease`)
  return data
}

export async function listTaskRuns(id: string | number, limit = 10) {
  const { data } = await http.get(`/api/tasks/${enc(id)}/runs`, { params: { limit } })
  return data
}

export async function listOpenFindings(limit = 200): Promise<Finding[]> {
  const { data } = await http.get('/api/findings', { params: { limit } })
  return Array.isArray(data) ? data : []
}

export async function listTaskFindings(
  id: string | number,
  limit = 200,
  options?: { all?: boolean },
): Promise<Finding[]> {
  const params: Record<string, string | number> = { limit }
  if (options?.all) params.all = 1
  const { data } = await http.get(`/api/tasks/${enc(id)}/findings`, { params })
  return Array.isArray(data) ? data : []
}

export function buildWaiveAlertPayload(req: WaiveAlertRequest): WaiveAlertRequest {
  const out: WaiveAlertRequest = {
    task_id: String(req.task_id || '').trim(),
    kind: String(req.kind || '').trim(),
    subject: String(req.subject || '').trim(),
    evidence: String(req.evidence || '').trim(),
    reason: String(req.reason || '').trim(),
  }
  const actor = String(req.actor || '').trim()
  if (actor) out.actor = actor
  return out
}

export function buildUnwaiveAlertPayload(req: UnwaiveAlertRequest): UnwaiveAlertRequest {
  return {
    task_id: String(req.task_id || '').trim(),
    kind: String(req.kind || '').trim(),
    subject: String(req.subject || '').trim(),
  }
}

export async function waiveAlert(req: WaiveAlertRequest): Promise<WaiveAlertResponse> {
  const { data } = await http.post('/api/alerts/waive', buildWaiveAlertPayload(req))
  return data
}

export async function unwaiveAlert(req: UnwaiveAlertRequest): Promise<WaiveAlertResponse> {
  const { data } = await http.delete('/api/alerts/waive', {
    data: buildUnwaiveAlertPayload(req),
  })
  return data
}

export function buildCoverageParams(query: CoverageQueryParams): Record<string, string> {
  const params: Record<string, string> = {}
  const at = String(query.at || '').trim()
  const gtid = String(query.gtid || '').trim()
  if (at) params.at = at
  if (gtid) params.gtid = gtid
  return params
}

export function buildSourceCoverageParams(
  query: SourceCoverageQueryParams,
): Record<string, string> {
  const params = buildCoverageParams(query)
  const source = String(query.source || '').trim()
  if (source) params.source = source
  return params
}

export function buildRestorePlanPayload(req: RestorePlanRequest): RestorePlanRequest {
  const payload: RestorePlanRequest = {}
  const at = String(req.at || '').trim()
  const gtid = String(req.gtid || '').trim()
  const fullBackup = String(req.full_backup_gtid || '').trim()
  if (at) payload.at = at
  if (gtid) payload.gtid = gtid
  if (req.latest) payload.latest = true
  if (fullBackup) payload.full_backup_gtid = fullBackup
  return payload
}

export async function getTaskCoverage(
  id: string | number,
  query: CoverageQueryParams,
): Promise<CoverResult> {
  const { data } = await http.get(`/api/tasks/${enc(id)}/coverage`, {
    params: buildCoverageParams(query),
  })
  return data
}

export async function getSourceCoverage(
  query: SourceCoverageQueryParams,
): Promise<SourceCoverageQueryResult> {
  const { data } = await http.get('/api/coverage', {
    params: buildSourceCoverageParams(query),
  })
  return data
}

export async function buildRestorePlan(
  id: string | number,
  req: RestorePlanRequest,
): Promise<RestorePlan> {
  const { data } = await http.post(
    `/api/tasks/${enc(id)}/restore-plan`,
    buildRestorePlanPayload(req),
  )
  return data
}

export async function downloadRestoreBundle(url: string): Promise<Blob> {
  const { data } = await http.get(url, { responseType: 'blob', timeout: 0 })
  return data
}

export async function listEvents(id: string | number, limit = 120) {
  const { data } = await http.get(`/api/tasks/${enc(id)}/events`, { params: { limit } })
  return data
}

export async function listFiles(id: string | number, limit = 80) {
  const { data } = await http.get(`/api/tasks/${enc(id)}/files`, { params: { limit } })
  return data
}

// Without a limit replay lists every file a restore needs (#305).
export async function listReplay(id: string | number, limit?: number) {
  const params = limit ? { limit } : {}
  const { data } = await http.get(`/api/tasks/${enc(id)}/replay`, { params })
  return data
}

export async function getRecoveryWindow(id: string | number) {
  const { data } = await http.get(`/api/tasks/${enc(id)}/window`)
  return data
}

export interface PitrWindow {
  stop?: string
  start?: string
  gtid?: string
  executed?: string
}

export async function listPITRReplay(id: string | number, w: PitrWindow) {
  const params: Record<string, string> = {}
  const stop = String(w.stop || '').trim()
  const gtid = String(w.gtid || '').trim()
  if (stop) params.stop_datetime = stop
  if (gtid) params.stop_gtid = gtid
  const start = String(w.start || '').trim()
  if (start) params.start_datetime = start
  const executed = String(w.executed || '').trim()
  if (executed) params.start_gtid_set = executed
  const { data } = await http.get(`/api/tasks/${enc(id)}/replay`, { params })
  return data
}

export async function downloadTaskFile(id: string | number, name: string): Promise<Blob> {
  const path = `/api/tasks/${encodeURIComponent(String(id))}/files/${encodeURIComponent(name)}`
  const { data } = await http.get(path, { responseType: 'blob', timeout: 0 })
  return data
}

// No limit: the archive holds every replay file (#305).
export async function downloadReplayArchive(id: string | number, w?: PitrWindow): Promise<Blob> {
  const path = `/api/tasks/${encodeURIComponent(String(id))}/replay/archive`
  const params: Record<string, string> = {}
  const stop = String(w?.stop || '').trim()
  const gtid = String(w?.gtid || '').trim()
  const executed = String(w?.executed || '').trim()
  if (stop || gtid || executed) {
    if (stop) params.stop_datetime = stop
    if (gtid) params.stop_gtid = gtid
    if (executed) params.start_gtid_set = executed
    const start = String(w?.start || '').trim()
    if (start) params.start_datetime = start
  }
  const { data } = await http.get(path, { params, responseType: 'blob', timeout: 0 })
  return data
}

// POST /api/tasks/batch: one result per item, {index, task} or {index, error}.
export async function createTasksBatch(payload: { items: AnyRecord[] }): Promise<AnyRecord[]> {
  const { data } = await http.post('/api/tasks/batch', payload)
  return data
}

export async function createTask(payload: AnyRecord): Promise<Task> {
  const { data } = await http.post('/api/tasks', payload)
  return data
}

export async function updateTask(id: string | number, payload: AnyRecord): Promise<Task> {
  const { data } = await http.put(`/api/tasks/${enc(id)}`, payload)
  return data
}

export async function adoptTask(id: string | number, payload: AnyRecord): Promise<Task> {
  const { data } = await http.post(`/api/tasks/${enc(id)}/adopt`, payload)
  return data
}

export async function startTask(id: string | number) {
  await http.post(`/api/tasks/${enc(id)}/start`)
}

export async function stopTask(id: string | number) {
  await http.post(`/api/tasks/${enc(id)}/stop`)
}

export async function deleteTask(id: string | number) {
  await http.delete(`/api/tasks/${enc(id)}`)
}

export async function retryUpload(id: string | number, limit = 100) {
  const { data } = await http.post(`/api/tasks/${enc(id)}/files/retry-upload`, null, {
    params: { limit },
  })
  return data
}
