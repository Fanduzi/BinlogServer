// Every literal message key either console uses must exist in both catalogs,
// so a missing key fails here instead of showing as raw text on screen.
import { readdirSync, readFileSync, statSync } from 'node:fs'
import { join } from 'node:path'
import { describe, expect, it } from 'vitest'
import { hasCatalogKey, listCatalogKeys, makeT } from '@/lib/i18n'

function files(dir: string, ext: RegExp, out: string[] = []) {
  for (const name of readdirSync(dir)) {
    const p = join(dir, name)
    if (statSync(p).isDirectory()) files(p, ext, out)
    else if (ext.test(name) && !name.includes('.test.')) out.push(p)
  }
  return out
}

function keys(dir: string, ext: RegExp, re: RegExp) {
  const found = new Set<string>()
  for (const f of files(dir, ext)) {
    for (const m of readFileSync(f, 'utf8').matchAll(re)) found.add(m[1])
  }
  return [...found].sort()
}

const KEY = String.raw`([a-zA-Z]+(?:\.[a-zA-Z0-9_]+)+)`
const sources = {
  console: keys(
    join(__dirname, '..'),
    /\.(ts|tsx)$/,
    new RegExp(String.raw`\bt\(\s*'${KEY}'`, 'g'),
  ),
}

function goMatches(relPath: string, re: RegExp) {
  const src = readFileSync(join(__dirname, '../../..', relPath), 'utf8')
  return [...src.matchAll(re)].map((m) => m[1])
}

const backendFindingKinds = [
  ...new Set([
    ...goMatches('internal/tasks/finding.go', /\bFinding\w+\s+FindingKind\s*=\s*"([A-Z0-9_]+)"/g),
    ...goMatches('internal/health/types.go', /\b\w+\s+Kind\s*=\s*"([A-Z0-9_]+)"/g),
    ...goMatches('internal/ownership/state.go', /\bFinding\w+\s*=\s*"([A-Z0-9_]+)"/g),
  ]),
].sort()

const backendFailedReasons = [
  ...new Set(goMatches('internal/ownership/state.go', /\bReason\w+\s*=\s*"([A-Z0-9_]+)"/g)),
].sort()

const backendSeverities = [
  ...new Set([
    ...goMatches('internal/tasks/finding.go', /\bFinding\w+\s+FindingSeverity\s*=\s*"([A-Z]+)"/g),
    ...goMatches('internal/health/types.go', /\b\w+\s+Severity\s*=\s*"([A-Z]+)"/g),
  ]),
].sort()

describe.each(['en', 'zh-CN'] as const)('%s catalog', (locale) => {
  const t = makeT(locale)
  it.each(Object.entries(sources))('has every key the %s console uses', (_, used) => {
    expect(used.length).toBeGreaterThan(20)
    expect(used.filter((k) => !hasCatalogKey(locale, k) || t(k) === k)).toEqual([])
  })
  it('covers every backend FindingKind, FailedReason, and FindingSeverity without fallback', () => {
    expect(backendFindingKinds.length).toBeGreaterThanOrEqual(40)
    expect(backendFailedReasons.length).toBeGreaterThanOrEqual(7)
    expect(backendSeverities).toEqual(['CRITICAL', 'INFO', 'WARNING'])
    expect(backendFindingKinds.filter((k) => !hasCatalogKey(locale, `findingKind.${k}`))).toEqual(
      [],
    )
    expect(backendFailedReasons.filter((k) => !hasCatalogKey(locale, `failedReason.${k}`))).toEqual(
      [],
    )
    expect(
      backendFailedReasons.filter((k) => !hasCatalogKey(locale, `failedReasonHint.${k}`)),
    ).toEqual([])
    expect(backendSeverities.filter((k) => !hasCatalogKey(locale, `findingSeverity.${k}`))).toEqual(
      [],
    )
  })
})

describe('locale catalog parity', () => {
  it('keeps 100% key parity between en and zh-CN catalogs', () => {
    const enKeys = listCatalogKeys('en')
    const zhKeys = listCatalogKeys('zh-CN')
    expect(enKeys.filter((k) => !zhKeys.includes(k))).toEqual([])
    expect(zhKeys.filter((k) => !enKeys.includes(k))).toEqual([])
  })
})
