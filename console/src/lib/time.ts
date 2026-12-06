import type { TFunction } from './i18n'

/** Milliseconds for an API timestamp; 0 when missing or unparseable. */
export function toTimeMs(ts?: string) {
  if (!ts) return 0
  const ms = new Date(ts).getTime()
  return Number.isNaN(ms) ? 0 : ms
}

/**
 * Relative label for timestamps within 24 hours ("2 minutes ago"), else localized date-time.
 * Returns '--' when missing/invalid.
 */
export function formatRelativeTs(locale: string, ts?: string, nowMs = Date.now()): string {
  if (!ts) return '--'
  const ms = toTimeMs(ts)
  if (ms <= 0) return '--'
  const diffSec = Math.round((ms - nowMs) / 1000)
  const abs = Math.abs(diffSec)
  if (abs < 86400 && typeof Intl !== 'undefined' && typeof Intl.RelativeTimeFormat === 'function') {
    const rtf = new Intl.RelativeTimeFormat(locale, { numeric: 'auto' })
    if (abs < 60) return rtf.format(diffSec, 'second')
    if (abs < 3600) return rtf.format(Math.round(diffSec / 60), 'minute')
    return rtf.format(Math.round(diffSec / 3600), 'hour')
  }
  return new Date(ms).toLocaleString(locale)
}

/** Compact freshness string for the header sync pill. */
export function formatFreshness(t: TFunction, updatedAtMs: number, nowMs = Date.now()): string {
  if (updatedAtMs <= 0) return '--'
  const sec = Math.max(0, Math.floor((nowMs - updatedAtMs) / 1000))
  if (sec < 5) return t('freshness.justNow')
  if (sec < 60) return t('freshness.secondsAgo', { n: sec })
  return t('freshness.minutesAgo', { n: Math.floor(sec / 60) })
}

/** Human-readable binary byte size (e.g. "16.4 MB"). Returns '--' for invalid inputs. */
export function formatBytes(bytes: unknown): string {
  const n = Number(bytes)
  if (bytes == null || bytes === '' || !Number.isFinite(n) || n < 0) return '--'
  if (n < 1024) return `${n} B`
  const units = ['KB', 'MB', 'GB', 'TB']
  let val = n / 1024
  let idx = 0
  while (val >= 1024 && idx < units.length - 1) {
    val /= 1024
    idx += 1
  }
  return `${val >= 100 ? val.toFixed(0) : val.toFixed(1)} ${units[idx]}`
}
