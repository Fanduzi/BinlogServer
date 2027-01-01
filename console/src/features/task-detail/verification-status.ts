// Pure verification & restore-drill summaries derived strictly from real API fields
// (GET /api/tasks/{id}/files, /findings, /events, /coverage, and GET /api/findings).
import type { AnyRecord, Finding } from '@/lib/api'
import { sortEventsChronologically } from './detail-format'

export const VERIFICATION_FINDING_KINDS = new Set([
  'VERIFY_FAILED',
  'OBJECT_CORRUPT',
  'I6_MISSING_LOCAL',
  'I6_MISSING_OBJECT',
  'I6_OBJECT_SIZE_MISMATCH',
  'LOCAL_UNREADABLE',
  'UPLOAD_UNVERIFIED',
  'UPLOAD_CLOCK_SKEW',
  'SEAL_FACTS_ABSENT',
  'SEGMENT_DAMAGED',
  'SEGMENT_UNREADABLE',
  'SEGMENT_MISSING',
])

export const DRILL_FINDING_KINDS = new Set(['DRILL_FAILED', 'DRILL_REFUSED'])

export const DRILL_EVENT_TYPE = 'RESTORE_DRILL'

export type IntegrityStatus = 'healthy' | 'warning' | 'failed' | 'idle'
export type DrillStatus = 'passed' | 'failed' | 'refused' | 'none'

export interface DrillEventSummary {
  time?: string
  message: string
  detail: string
  passed: boolean
  failed: boolean
}

export interface TaskVerificationSummary {
  integrityStatus: IntegrityStatus
  sealedCount: number
  sha256Count: number
  checksumMatched: number
  checksumMismatched: number
  checksumUnverified: number
  openVerifyFindings: Finding[]
  lastVerifiedAt: string | null
  drillStatus: DrillStatus
  drillEventsCount: number
  latestDrill: DrillEventSummary | null
  openDrillFindings: Finding[]
}

function isOpenSegmentRow(row: AnyRecord): boolean {
  if (String(row?.state || '').toUpperCase() === 'OPEN') return true
  const pathOrName = String(row?.file_path || row?.file_name || '')
  return /\.open\.e\d+$/.test(pathOrName)
}

export function summarizeTaskVerification(
  files: AnyRecord[],
  findings: Finding[],
  events: AnyRecord[],
  lastVerifiedAt: string | null = null,
): TaskVerificationSummary {
  let sealedCount = 0
  let sha256Count = 0
  let checksumMatched = 0
  let checksumMismatched = 0
  let checksumUnverified = 0

  for (const row of files || []) {
    if (!row) continue
    const open = isOpenSegmentRow(row)
    if (!open) {
      sealedCount += 1
      if (String(row.sha256 || '').trim()) sha256Count += 1
    }
    const checksum = String(row.checksum || '')
      .trim()
      .toLowerCase()
    const uploadState = String(row.upload_state || '')
      .trim()
      .toUpperCase()
    if (checksum === 'match') checksumMatched += 1
    else if (checksum === 'mismatch') checksumMismatched += 1
    else if (uploadState === 'UPLOADED') checksumUnverified += 1
  }

  const openFindings = (findings || []).filter((f) => !f.resolved_at)
  const openVerifyFindings = openFindings.filter((f) => VERIFICATION_FINDING_KINDS.has(f.kind))
  const openDrillFindings = openFindings.filter((f) => DRILL_FINDING_KINDS.has(f.kind))

  const hasCriticalVerify = openVerifyFindings.some((f) => f.severity === 'CRITICAL')
  let integrityStatus: IntegrityStatus = 'idle'
  if (checksumMismatched > 0 || hasCriticalVerify) {
    integrityStatus = 'failed'
  } else if (
    openVerifyFindings.length > 0 ||
    checksumUnverified > 0 ||
    (sealedCount > 0 && sha256Count < sealedCount)
  ) {
    integrityStatus = 'warning'
  } else if (sealedCount > 0) {
    integrityStatus = 'healthy'
  }

  const drillEvents = sortEventsChronologically(
    (events || []).filter((ev) => String(ev?.type || '') === DRILL_EVENT_TYPE),
  )
  const rawLatest = drillEvents.length > 0 ? drillEvents[drillEvents.length - 1] : null
  let latestDrill: DrillEventSummary | null = null
  if (rawLatest) {
    const message = String(rawLatest.message || '').trim()
    const detail = String(rawLatest.detail || '').trim()
    const failed = /\bfail(?:ed)?\b/i.test(message)
    const passed = !failed && /\bpass(?:ed)?\b/i.test(message)
    latestDrill = {
      time: rawLatest.time ? String(rawLatest.time) : undefined,
      message,
      detail,
      passed,
      failed,
    }
  }

  const hasDrillFailed = openDrillFindings.some((f) => f.kind === 'DRILL_FAILED')
  const hasDrillRefused = openDrillFindings.some((f) => f.kind === 'DRILL_REFUSED')
  let drillStatus: DrillStatus = 'none'
  if (hasDrillFailed || latestDrill?.failed) {
    drillStatus = 'failed'
  } else if (hasDrillRefused) {
    drillStatus = 'refused'
  } else if (latestDrill?.passed) {
    drillStatus = 'passed'
  }

  return {
    integrityStatus,
    sealedCount,
    sha256Count,
    checksumMatched,
    checksumMismatched,
    checksumUnverified,
    openVerifyFindings,
    lastVerifiedAt,
    drillStatus,
    drillEventsCount: drillEvents.length,
    latestDrill,
    openDrillFindings,
  }
}

export interface OverviewAssuranceSummary {
  verifyFindings: Finding[]
  drillFindings: Finding[]
  gtidHoleFindings: Finding[]
  affectedTaskIds: string[]
}

export function summarizeOverviewAssurance(findings: Finding[]): OverviewAssuranceSummary {
  const open = (findings || []).filter((f) => !f.resolved_at)
  const verifyFindings = open.filter((f) => VERIFICATION_FINDING_KINDS.has(f.kind))
  const drillFindings = open.filter((f) => DRILL_FINDING_KINDS.has(f.kind))
  const gtidHoleFindings = open.filter((f) => f.kind === 'GTID_HOLE')

  const taskSet = new Set<string>()
  for (const list of [verifyFindings, drillFindings, gtidHoleFindings]) {
    for (const f of list) {
      if (f.task_id && f.task_id !== '_cluster') taskSet.add(f.task_id)
    }
  }

  return {
    verifyFindings,
    drillFindings,
    gtidHoleFindings,
    affectedTaskIds: [...taskSet].sort(),
  }
}
