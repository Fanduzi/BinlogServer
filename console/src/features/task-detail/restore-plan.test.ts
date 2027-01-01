import { describe, expect, it } from 'vitest'
import type { RestorePlan } from '@/lib/api'
import { t } from '@/test/t'
import {
  buildWizardTargetInputs,
  formatCoverageInstant,
  formatCoveragePos,
  formatLatestWindowForCoverage,
  formatManifestSha256,
  isValidCoverageSource,
  latestVerifiedFromSegments,
  planVerdict,
  precheckName,
  precheckResultLabel,
  precheckTone,
  shortSha256,
  stepKindLabel,
} from './restore-plan'

function makePlan(covered: boolean, prechecks: RestorePlan['prechecks']): RestorePlan {
  return {
    target: { latest: true },
    coverage: {
      covered,
      reason: covered ? undefined : 'after latest',
      segments: [],
      window: { breaks: [] },
    },
    prerequisites: [],
    prechecks,
    steps: [],
    manifest: [],
    restore_sh: '',
    readme: '',
    bundle: { url: '/api/tasks/1/replay/archive' },
  }
}

describe('restore-plan helpers', () => {
  it('planVerdict returns ready, attention, or blocked strictly from coverage and prechecks', () => {
    expect(
      planVerdict(
        makePlan(true, [
          { id: 'window', description: 'ok', how: 'GET /coverage', result: 'green' },
          { id: 'checksum', description: 'ok', how: 'sha256', result: 'green' },
        ]),
      ),
    ).toBe('ready')

    expect(
      planVerdict(
        makePlan(true, [
          { id: 'window', description: 'ok', how: 'GET /coverage', result: 'green' },
          {
            id: 'checksum',
            description: 'local not recently verified',
            how: 'verify',
            result: 'yellow',
          },
        ]),
      ),
    ).toBe('attention')

    expect(
      planVerdict(
        makePlan(true, [
          { id: 'window', description: 'ok', how: 'GET /coverage', result: 'green' },
          { id: 'full_backup_gtid', description: 'paste gtid', how: 'SELECT', result: 'manual' },
        ]),
      ),
    ).toBe('attention')

    expect(
      planVerdict(
        makePlan(true, [
          { id: 'window', description: 'ok', how: 'GET /coverage', result: 'green' },
          { id: 'full_backup_gtid', description: 'hole', how: 'SELECT', result: 'red' },
        ]),
      ),
    ).toBe('blocked')

    expect(
      planVerdict(
        makePlan(false, [
          { id: 'window', description: 'after latest', how: 'GET /coverage', result: 'green' },
        ]),
      ),
    ).toBe('blocked')
  })

  it('formatLatestWindowForCoverage keeps inclusive UTC instant without adding +1s', () => {
    expect(formatLatestWindowForCoverage('2026-01-01T00:50:00.456Z')).toBe('2026-01-01 00:50:00')
    expect(formatLatestWindowForCoverage('2026-01-01T23:59:59Z')).toBe('2026-01-01 23:59:59')
    expect(formatLatestWindowForCoverage('')).toBe('')
  })

  it('buildWizardTargetInputs enforces at/gtid/latest contract cleanly', () => {
    expect(buildWizardTargetInputs('at', '', '', '')).toEqual({
      coverageQuery: null,
      planRequest: null,
    })
    expect(buildWizardTargetInputs('at', ' 2026-01-01 00:10:00 ', 'ignored', ' uuid:1-5 ')).toEqual(
      {
        coverageQuery: { at: '2026-01-01 00:10:00' },
        planRequest: { at: '2026-01-01 00:10:00', full_backup_gtid: 'uuid:1-5' },
      },
    )
    expect(
      buildWizardTargetInputs('gtid', 'ignored', ' 3e11fa47-71ca-11e1-9e33-c80aa9429562:2 ', ''),
    ).toEqual({
      coverageQuery: { gtid: '3e11fa47-71ca-11e1-9e33-c80aa9429562:2' },
      planRequest: { gtid: '3e11fa47-71ca-11e1-9e33-c80aa9429562:2' },
    })
    expect(buildWizardTargetInputs('latest', 'ignored', 'ignored', 'uuid:1-3')).toEqual({
      coverageQuery: null,
      planRequest: { latest: true, full_backup_gtid: 'uuid:1-3' },
    })
  })

  it('isValidCoverageSource matches backend host:port and [ipv6]:port rules', () => {
    expect(isValidCoverageSource('127.0.0.1:3306')).toBe(true)
    expect(isValidCoverageSource('db.prod.local:3307')).toBe(true)
    expect(isValidCoverageSource('[2001:db8::1]:3306')).toBe(true)
    expect(isValidCoverageSource('127.0.0.1')).toBe(false)
    expect(isValidCoverageSource(':3306')).toBe(false)
    expect(isValidCoverageSource('127.0.0.1:0')).toBe(false)
    expect(isValidCoverageSource('127.0.0.1:70000')).toBe(false)
    expect(isValidCoverageSource('bad host:3306')).toBe(false)
  })

  it('formats manifest sha256, positions, instants, and labels safely', () => {
    expect(
      formatManifestSha256([
        { name: 'mysql-bin.000001', sha256: 'abc123', local_path: '/data/1/mysql-bin.000001' },
        { name: 'mysql-bin.000002', sha256: 'def456' },
        { name: 'mysql-bin.000003' },
      ]),
    ).toBe('abc123  /data/1/mysql-bin.000001\ndef456  mysql-bin.000002')
    expect(shortSha256('0123456789abcdef0123456789abcdef')).toBe('0123456789ab…')
    expect(shortSha256('')).toBe('--')
    expect(formatCoveragePos({ segment: 'mysql-bin.000001', pos: 455 })).toBe(
      'mysql-bin.000001:455',
    )
    expect(formatCoveragePos(undefined)).toBe('--')
    expect(formatCoverageInstant('2026-01-01T00:10:00Z')).toBe('2026-01-01 00:10:00 UTC')

    expect(precheckTone('green')).toBe('success')
    expect(precheckTone('yellow')).toBe('warning')
    expect(precheckTone('red')).toBe('danger')
    expect(precheckTone('manual')).toBe('info')
    expect(precheckResultLabel(t, 'green')).toBe(t('restoreWizard.precheckGreen'))
    expect(precheckResultLabel(t, 'future_state')).toBe('future_state')
    expect(precheckName(t, 'window')).toBe(t('restoreWizard.precheckName.window'))
    expect(precheckName(t, 'custom_check')).toBe('custom_check')
    expect(stepKindLabel(t, 'verify')).toBe(t('restoreWizard.stepKind.verify'))
    expect(stepKindLabel(t, 'custom_step')).toBe('custom_step')
  })

  it('latestVerifiedFromSegments picks the newest valid timestamp', () => {
    expect(latestVerifiedFromSegments([])).toBeNull()
    expect(
      latestVerifiedFromSegments([
        { name: 'a', last_verified_at: '2026-01-01T01:00:00Z' },
        { name: 'b', last_verified_at: '2026-01-02T03:00:00Z' },
        { name: 'c' },
      ]),
    ).toBe('2026-01-02T03:00:00Z')
  })
})
