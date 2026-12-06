import { describe, expect, it } from 'vitest'
import { mergeCatalog, tKnown } from './i18n'
import { formatBytes, formatFreshness, formatRelativeTs, toTimeMs } from './time'
import { createLatest } from './latest'
import { clampNumber, parseNumberInput } from './number'
import { t } from '@/test/t'

describe('createLatest', () => {
  it('only the newest token is current; cancel drops all', () => {
    const g = createLatest()
    const a = g.begin()
    const b = g.begin()
    expect(g.isLatest(a)).toBe(false)
    expect(g.isLatest(b)).toBe(true)
    g.cancel()
    expect(g.isLatest(b)).toBe(false)
  })
})

describe('number helpers', () => {
  it('parseNumberInput', () => {
    expect(parseNumberInput('')).toBeNull()
    expect(parseNumberInput('  ')).toBeNull()
    expect(parseNumberInput('3306')).toBe(3306)
    expect(parseNumberInput('abc')).toBeNull()
  })
  it('clampNumber follows el-input-number on blur', () => {
    expect(clampNumber(70000, 1, 65535)).toBe(65535)
    expect(clampNumber(0, 1, 65535)).toBe(1)
    expect(clampNumber(-5, 1)).toBe(1)
    expect(clampNumber(null, 1, 10)).toBe(1)
    expect(clampNumber(Number.NaN, 0)).toBe(0)
    expect(clampNumber(42, 0)).toBe(42)
  })
})

describe('i18n', () => {
  it('interpolates named params and vue-i18n literals', () => {
    expect(t('msg.taskStarted', { id: 7 })).toContain('7')
    expect(t('form.flavorHint')).toContain('@@server_uuid')
    expect(t('form.flavorHint')).not.toContain("{'")
  })
  it('a missing key returns the key; tKnown returns the fallback instead', () => {
    expect(t('no.such.key')).toBe('no.such.key')
    expect(tKnown(t, 'state.NOPE', 'NOPE')).toBe('NOPE')
    expect(tKnown(t, 'state.RUNNING', 'x')).toBe(t('state.RUNNING'))
  })
})

describe('mergeCatalog', () => {
  it('adds console keys inside a shared namespace without dropping the rest', () => {
    const merged = mergeCatalog(
      { cluster: { a: 'A', b: 'B' }, x: 'X' },
      { cluster: { c: 'C' }, y: 'Y' },
    )
    expect(merged).toEqual({ cluster: { a: 'A', b: 'B', c: 'C' }, x: 'X', y: 'Y' })
  })
})

it('toTimeMs', () => {
  expect(toTimeMs(undefined)).toBe(0)
  expect(toTimeMs('nope')).toBe(0)
  expect(toTimeMs('2026-10-13T00:00:00Z')).toBe(Date.UTC(2026, 9, 13))
})

describe('time and byte formatters', () => {
  it('formatBytes formats human sizes and rejects invalid values', () => {
    expect(formatBytes(null)).toBe('--')
    expect(formatBytes(-1)).toBe('--')
    expect(formatBytes(512)).toBe('512 B')
    expect(formatBytes(1536)).toBe('1.5 KB')
    expect(formatBytes(16 * 1024 * 1024)).toBe('16.0 MB')
    expect(formatBytes(200 * 1024 * 1024)).toBe('200 MB')
  })

  it('formatFreshness transitions cleanly from just now to seconds to minutes', () => {
    const now = Date.UTC(2026, 9, 13, 12, 0, 0)
    expect(formatFreshness(t, 0, now)).toBe('--')
    expect(formatFreshness(t, now - 2_000, now)).toBe(t('freshness.justNow'))
    expect(formatFreshness(t, now - 18_000, now)).toBe(t('freshness.secondsAgo', { n: 18 }))
    expect(formatFreshness(t, now - 130_000, now)).toBe(t('freshness.minutesAgo', { n: 2 }))
  })

  it('formatRelativeTs handles missing/invalid and recent timestamps', () => {
    const now = Date.UTC(2026, 9, 13, 12, 0, 0)
    expect(formatRelativeTs('en', undefined, now)).toBe('--')
    expect(formatRelativeTs('en', 'invalid', now)).toBe('--')
    expect(formatRelativeTs('en', '2026-10-13T11:55:00Z', now)).toContain('5')
  })
})
