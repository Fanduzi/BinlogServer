// Pure helpers for Coverage & Restore-Plan Wizard (GET /coverage, GET /tasks/{id}/coverage, POST /tasks/{id}/restore-plan).
import type {
  CoveragePos,
  CoverageQueryParams,
  CoverageSegment,
  RestoreFile,
  RestorePlan,
  RestorePlanRequest,
} from '@/lib/api'
import { tKnown, type TFunction } from '@/lib/i18n'
import type { Tone } from '@/features/tasks/format'

export type RestoreTargetMode = 'at' | 'gtid' | 'latest'
export type PlanVerdict = 'ready' | 'attention' | 'blocked'

export function planVerdict(plan: RestorePlan): PlanVerdict {
  if (!plan.coverage?.covered) return 'blocked'
  const prechecks = Array.isArray(plan.prechecks) ? plan.prechecks : []
  if (prechecks.some((p) => p.result === 'red')) return 'blocked'
  if (prechecks.some((p) => p.result === 'yellow' || p.result === 'manual')) return 'attention'
  return 'ready'
}

export function precheckTone(result: string): Tone {
  if (result === 'green') return 'success'
  if (result === 'yellow') return 'warning'
  if (result === 'red') return 'danger'
  return 'info'
}

export function precheckResultLabel(t: TFunction, result: string): string {
  if (result === 'green') return t('restoreWizard.precheckGreen')
  if (result === 'yellow') return t('restoreWizard.precheckYellow')
  if (result === 'red') return t('restoreWizard.precheckRed')
  if (result === 'manual') return t('restoreWizard.precheckManual')
  return result || '--'
}

export function precheckName(t: TFunction, id: string): string {
  const code = String(id || '').trim()
  if (!code) return '--'
  return tKnown(t, `restoreWizard.precheckName.${code}`, code)
}

export function stepKindLabel(t: TFunction, kind: string): string {
  const code = String(kind || '').trim()
  if (!code) return '--'
  return tKnown(t, `restoreWizard.stepKind.${code}`, code)
}

/**
 * Format an ISO UTC timestamp from /window for inclusive /coverage?at= and /restore-plan { at }.
 * Unlike /replay?stop_datetime (exclusive, +1s), /coverage requires at <= window.latest.
 */
export function formatLatestWindowForCoverage(value: unknown): string {
  const text = String(value || '').trim()
  if (!text) return ''
  const ms = Date.parse(text)
  if (!Number.isNaN(ms)) {
    const truncated = new Date(Math.floor(ms / 1000) * 1000)
    return truncated.toISOString().slice(0, 19).replace('T', ' ')
  }
  const m = /^(\d{4}-\d{2}-\d{2})[T ](\d{2}:\d{2}:\d{2})/.exec(text)
  return m ? `${m[1]} ${m[2]}` : ''
}

export function formatCoverageInstant(value?: string): string {
  const text = String(value || '').trim()
  if (!text) return ''
  return text.replace('T', ' ').replace(/\.\d+/, '').replace(/Z$/, ' UTC')
}

export function formatCoveragePos(pos?: CoveragePos): string {
  if (!pos?.segment) return '--'
  return `${pos.segment}:${pos.pos}`
}

export function formatManifestSha256(manifest: RestoreFile[]): string {
  return (manifest || [])
    .filter((f) => Boolean(f.sha256))
    .map((f) => `${f.sha256}  ${f.local_path || f.name}`)
    .join('\n')
}

export function shortSha256(sha256?: string): string {
  const text = String(sha256 || '').trim()
  if (!text) return '--'
  return text.length > 16 ? `${text.slice(0, 12)}…` : text
}

export function buildWizardTargetInputs(
  mode: RestoreTargetMode,
  atRaw: string,
  gtidRaw: string,
  fullBackupRaw: string,
): {
  coverageQuery: CoverageQueryParams | null
  planRequest: RestorePlanRequest | null
} {
  const at = atRaw.trim()
  const gtid = gtidRaw.trim()
  const fullBackup = fullBackupRaw.trim()
  const extra = fullBackup ? { full_backup_gtid: fullBackup } : {}

  if (mode === 'at') {
    if (!at) return { coverageQuery: null, planRequest: null }
    return {
      coverageQuery: { at },
      planRequest: { at, ...extra },
    }
  }
  if (mode === 'gtid') {
    if (!gtid) return { coverageQuery: null, planRequest: null }
    return {
      coverageQuery: { gtid },
      planRequest: { gtid, ...extra },
    }
  }
  return {
    coverageQuery: null,
    planRequest: { latest: true, ...extra },
  }
}

export function isValidCoverageSource(raw: string): boolean {
  const trimmed = raw.trim()
  const colon = trimmed.lastIndexOf(':')
  if (colon <= 0 || colon === trimmed.length - 1) return false
  let host = trimmed.slice(0, colon).trim()
  if (host.startsWith('[') && host.endsWith(']')) {
    host = host.slice(1, -1).trim()
  }
  if (!host || /\s/.test(host)) return false
  const portText = trimmed.slice(colon + 1)
  if (!/^\d{1,5}$/.test(portText)) return false
  const port = Number(portText)
  return Number.isInteger(port) && port >= 1 && port <= 65535
}

export function latestVerifiedFromSegments(segments?: CoverageSegment[]): string | null {
  let bestMs = 0
  let bestRaw: string | null = null
  for (const seg of segments || []) {
    if (!seg?.last_verified_at) continue
    const ms = Date.parse(seg.last_verified_at)
    if (!Number.isNaN(ms) && ms > bestMs) {
      bestMs = ms
      bestRaw = seg.last_verified_at
    }
  }
  return bestRaw
}
