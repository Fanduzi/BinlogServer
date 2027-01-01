import { describe, expect, it } from 'vitest'
import { t } from '@/test/t'
import {
  WAIVABLE_FINDING_KIND,
  extractGtidEvidence,
  isUnwaivableFinding,
  isWaivableFinding,
  validateUnwaiveInput,
  validateWaiveInput,
} from './waive'

describe('GTID_HOLE waive helpers', () => {
  it('only open GTID_HOLE findings are waivable, only resolved GTID_HOLE findings are un-waivable', () => {
    expect(isWaivableFinding({ kind: 'GTID_HOLE', resolved_at: null })).toBe(true)
    expect(isWaivableFinding({ kind: 'GTID_HOLE', resolved_at: '2026-01-01T00:00:00Z' })).toBe(
      false,
    )
    expect(isWaivableFinding({ kind: 'DUMP_STALLED', resolved_at: null })).toBe(false)

    expect(isUnwaivableFinding({ kind: 'GTID_HOLE', resolved_at: '2026-01-01T00:00:00Z' })).toBe(
      true,
    )
    expect(isUnwaivableFinding({ kind: 'GTID_HOLE', resolved_at: null })).toBe(false)
    expect(
      isUnwaivableFinding({ kind: 'VERIFY_FAILED', resolved_at: '2026-01-01T00:00:00Z' }),
    ).toBe(false)
  })

  it('extractGtidEvidence parses MySQL single, range, tagged, multi-UUID, and MariaDB ranges', () => {
    expect(
      extractGtidEvidence(
        'gtid hole in mysql-bin.000001 at 3e11fa47-71ca-11e1-9e33-c80aa9429562:4',
      ),
    ).toBe('3e11fa47-71ca-11e1-9e33-c80aa9429562:4')
    expect(
      extractGtidEvidence(
        'gtid hole: 3e11fa47-71ca-11e1-9e33-c80aa9429562:4-5:9-12 is stored in no segment',
      ),
    ).toBe('3e11fa47-71ca-11e1-9e33-c80aa9429562:4-5:9-12')
    expect(
      extractGtidEvidence('tagged hole 3e11fa47-71ca-11e1-9e33-c80aa9429562:app_tag:10-15'),
    ).toBe('3e11fa47-71ca-11e1-9e33-c80aa9429562:app_tag:10-15')
    expect(extractGtidEvidence('mariadb gap 0-1:4-5 in mysql-bin.000002')).toBe('0-1:4-5')
    expect(extractGtidEvidence('no gtid mentioned here')).toBe('')
  })

  it('validates waive and un-waive required fields and kind constraint', () => {
    expect(
      validateWaiveInput(t, {
        task_id: '1',
        kind: WAIVABLE_FINDING_KIND,
        subject: 'mysql-bin.000001',
        evidence: '3e11fa47-71ca-11e1-9e33-c80aa9429562:4-5',
        reason: 'intentional empty trx skip',
      }),
    ).toBe('')
    expect(
      validateWaiveInput(t, {
        task_id: '1',
        kind: 'DUMP_STALLED',
        subject: 's',
        evidence: 'e',
        reason: 'r',
      }),
    ).toBe(t('waive.onlyGtidHoleHint'))
    expect(
      validateWaiveInput(t, {
        task_id: '1',
        kind: WAIVABLE_FINDING_KIND,
        subject: 'mysql-bin.000001',
        evidence: '',
        reason: 'skip',
      }),
    ).toBe(t('waive.validationRequired'))

    expect(
      validateUnwaiveInput(t, {
        task_id: '1',
        kind: WAIVABLE_FINDING_KIND,
        subject: 'mysql-bin.000001',
      }),
    ).toBe('')
    expect(
      validateUnwaiveInput(t, {
        task_id: '1',
        kind: WAIVABLE_FINDING_KIND,
        subject: '   ',
      }),
    ).toBe(t('waive.validationUnwaiveRequired'))
  })
})
