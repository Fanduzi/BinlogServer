import { describe, expect, it } from 'vitest'
import {
  buildCoverageParams,
  buildRestorePlanPayload,
  buildSourceCoverageParams,
  buildUnwaiveAlertPayload,
  buildWaiveAlertPayload,
} from './api'

describe('coverage & restore-plan API payload builders', () => {
  it('buildCoverageParams trims and omits empty values', () => {
    expect(buildCoverageParams({ at: ' 2026-01-01 00:10:00 ' })).toEqual({
      at: '2026-01-01 00:10:00',
    })
    expect(buildCoverageParams({ gtid: ' 3e11fa47-71ca-11e1-9e33-c80aa9429562:5 ' })).toEqual({
      gtid: '3e11fa47-71ca-11e1-9e33-c80aa9429562:5',
    })
    expect(buildCoverageParams({ at: '   ', gtid: '' })).toEqual({})
  })

  it('buildSourceCoverageParams includes trimmed source with target', () => {
    expect(
      buildSourceCoverageParams({
        source: ' 127.0.0.1:3306 ',
        at: '2026-01-01 00:10:00',
      }),
    ).toEqual({
      source: '127.0.0.1:3306',
      at: '2026-01-01 00:10:00',
    })
  })

  it('buildRestorePlanPayload sends only populated target and optional full_backup_gtid', () => {
    expect(buildRestorePlanPayload({ latest: true })).toEqual({ latest: true })
    expect(
      buildRestorePlanPayload({
        at: ' 2026-01-01 00:10:00 ',
        latest: false,
        full_backup_gtid: ' 3e11fa47-71ca-11e1-9e33-c80aa9429562:1-10 ',
      }),
    ).toEqual({
      at: '2026-01-01 00:10:00',
      full_backup_gtid: '3e11fa47-71ca-11e1-9e33-c80aa9429562:1-10',
    })
    expect(
      buildRestorePlanPayload({
        gtid: '3e11fa47-71ca-11e1-9e33-c80aa9429562:12',
        full_backup_gtid: '   ',
      }),
    ).toEqual({
      gtid: '3e11fa47-71ca-11e1-9e33-c80aa9429562:12',
    })
  })
})

describe('alert waive / un-waive payload builders', () => {
  it('buildWaiveAlertPayload trims required fields and omits empty actor', () => {
    expect(
      buildWaiveAlertPayload({
        task_id: ' 1 ',
        kind: ' GTID_HOLE ',
        subject: ' mysql-bin.000004 ',
        evidence: ' 3e11fa47-71ca-11e1-9e33-c80aa9429562:4-5 ',
        reason: ' intentional skip ',
        actor: '   ',
      }),
    ).toEqual({
      task_id: '1',
      kind: 'GTID_HOLE',
      subject: 'mysql-bin.000004',
      evidence: '3e11fa47-71ca-11e1-9e33-c80aa9429562:4-5',
      reason: 'intentional skip',
    })
    expect(
      buildWaiveAlertPayload({
        task_id: '1',
        kind: 'GTID_HOLE',
        subject: 'mysql-bin.000004',
        evidence: '3e11fa47-71ca-11e1-9e33-c80aa9429562:4-5',
        reason: 'intentional skip',
        actor: ' dba-alice ',
      }),
    ).toMatchObject({ actor: 'dba-alice' })
  })

  it('buildUnwaiveAlertPayload trims task_id, kind, and subject', () => {
    expect(
      buildUnwaiveAlertPayload({
        task_id: ' 42 ',
        kind: ' GTID_HOLE ',
        subject: ' mysql-bin.000009 ',
      }),
    ).toEqual({
      task_id: '42',
      kind: 'GTID_HOLE',
      subject: 'mysql-bin.000009',
    })
  })
})
