// Pure helpers for GTID_HOLE alert waivers (POST/DELETE /api/alerts/waive, ADR 0009 §22.3).
import type { Finding, UnwaiveAlertRequest, WaiveAlertRequest } from '@/lib/api'
import type { TFunction } from '@/lib/i18n'

export const WAIVABLE_FINDING_KIND = 'GTID_HOLE'

export function isWaivableFinding(finding: Pick<Finding, 'kind' | 'resolved_at'>): boolean {
  return finding.kind === WAIVABLE_FINDING_KIND && !finding.resolved_at
}

export function isUnwaivableFinding(finding: Pick<Finding, 'kind' | 'resolved_at'>): boolean {
  return finding.kind === WAIVABLE_FINDING_KIND && Boolean(finding.resolved_at)
}

const MYSQL_GTID_RANGE_RE =
  /[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}(?::[a-zA-Z_][a-zA-Z0-9_]{0,31})?(?::\d+(?:-\d+)?)+/g

const MARIADB_GTID_RANGE_RE = /\b\d+-\d+:\d+(?:-\d+)?\b/g

/**
 * Best-effort extraction of MySQL or MariaDB GTID range evidence from a finding's detail string
 * so operators can review and submit exact canonical evidence without retyping UUIDs.
 */
export function extractGtidEvidence(detail?: string): string {
  const text = String(detail || '')
  if (!text) return ''
  const mysqlMatches = text.match(MYSQL_GTID_RANGE_RE)
  if (mysqlMatches && mysqlMatches.length > 0) {
    return [...new Set(mysqlMatches)].join(',')
  }
  const mariaMatches = text.match(MARIADB_GTID_RANGE_RE)
  if (mariaMatches && mariaMatches.length > 0) {
    return [...new Set(mariaMatches)].join(',')
  }
  return ''
}

export function validateWaiveInput(t: TFunction, input: Partial<WaiveAlertRequest>): string {
  const taskId = String(input.task_id || '').trim()
  const kind = String(input.kind || '').trim()
  const subject = String(input.subject || '').trim()
  const evidence = String(input.evidence || '').trim()
  const reason = String(input.reason || '').trim()
  if (kind && kind !== WAIVABLE_FINDING_KIND) {
    return t('waive.onlyGtidHoleHint')
  }
  if (!taskId || !subject || !evidence || !reason) {
    return t('waive.validationRequired')
  }
  return ''
}

export function validateUnwaiveInput(t: TFunction, input: Partial<UnwaiveAlertRequest>): string {
  const taskId = String(input.task_id || '').trim()
  const kind = String(input.kind || '').trim()
  const subject = String(input.subject || '').trim()
  if (kind && kind !== WAIVABLE_FINDING_KIND) {
    return t('waive.onlyGtidHoleHint')
  }
  if (!taskId || !subject) {
    return t('waive.validationUnwaiveRequired')
  }
  return ''
}
