import { describe, expect, it } from 'vitest'
import { summarizeOverviewAssurance, summarizeTaskVerification } from './verification-status'

describe('verification-status', () => {
  it('reports idle integrity and none drill when no sealed files or drill events exist', () => {
    const summary = summarizeTaskVerification(
      [
        {
          file_name: 'mysql-bin.000001',
          file_path: '/data/1/mysql-bin.000001.open.e1',
          state: 'OPEN',
        },
      ],
      [],
      [{ type: 'TASK_RUNNING', message: 'running', time: '2026-01-01T00:00:00Z' }],
    )
    expect(summary.integrityStatus).toBe('idle')
    expect(summary.sealedCount).toBe(0)
    expect(summary.drillStatus).toBe('none')
    expect(summary.latestDrill).toBeNull()
  })

  it('reports healthy integrity and passed drill from real file digests and RESTORE_DRILL events', () => {
    const summary = summarizeTaskVerification(
      [
        {
          file_name: 'mysql-bin.000001',
          file_path: '/data/1/mysql-bin.000001',
          state: 'SEALED',
          sha256: 'abc123',
          upload_state: 'UPLOADED',
          checksum: 'match',
        },
      ],
      [],
      [
        {
          type: 'RESTORE_DRILL',
          message: 'restore drill failed',
          detail: 'old transient error',
          time: '2026-01-01T00:00:00Z',
        },
        {
          type: 'RESTORE_DRILL',
          message: 'restore drill passed',
          detail: 'restored 2 files to 2026-01-02T00:00:00Z on 127.0.0.1:3307',
          time: '2026-01-02T00:05:00Z',
        },
      ],
      '2026-01-02T00:01:00Z',
    )
    expect(summary.integrityStatus).toBe('healthy')
    expect(summary.sealedCount).toBe(1)
    expect(summary.sha256Count).toBe(1)
    expect(summary.checksumMatched).toBe(1)
    expect(summary.drillStatus).toBe('passed')
    expect(summary.drillEventsCount).toBe(2)
    expect(summary.latestDrill?.detail).toContain('restored 2 files')
    expect(summary.lastVerifiedAt).toBe('2026-01-02T00:01:00Z')
  })

  it('flags checksum mismatch, unverified uploads, verify findings, and drill failures/refusals', () => {
    const warn = summarizeTaskVerification(
      [
        {
          file_name: 'mysql-bin.000001',
          state: 'SEALED',
          sha256: 'abc',
          upload_state: 'UPLOADED',
          checksum: '',
        },
      ],
      [
        {
          task_id: '1',
          kind: 'DRILL_REFUSED',
          severity: 'WARNING',
          detail: 'drill DSN equals task source',
        },
      ],
      [],
    )
    expect(warn.integrityStatus).toBe('warning')
    expect(warn.checksumUnverified).toBe(1)
    expect(warn.drillStatus).toBe('refused')

    const failed = summarizeTaskVerification(
      [
        {
          file_name: 'mysql-bin.000001',
          state: 'SEALED',
          sha256: 'abc',
          upload_state: 'UPLOAD_FAILED',
          checksum: 'mismatch',
        },
      ],
      [
        { task_id: '1', kind: 'OBJECT_CORRUPT', severity: 'CRITICAL', detail: 'bad sha256' },
        { task_id: '1', kind: 'DRILL_FAILED', severity: 'CRITICAL', detail: 'gtid check failed' },
      ],
      [],
    )
    expect(failed.integrityStatus).toBe('failed')
    expect(failed.checksumMismatched).toBe(1)
    expect(failed.openVerifyFindings).toHaveLength(1)
    expect(failed.drillStatus).toBe('failed')
  })

  it('summarizeOverviewAssurance partitions open verify, drill, and GTID_HOLE findings', () => {
    const res = summarizeOverviewAssurance([
      { task_id: '1', kind: 'VERIFY_FAILED', severity: 'CRITICAL' },
      { task_id: '2', kind: 'DRILL_FAILED', severity: 'CRITICAL' },
      { task_id: '2', kind: 'GTID_HOLE', severity: 'CRITICAL' },
      { task_id: '_cluster', kind: 'LOCAL_UNREADABLE', severity: 'WARNING' },
      {
        task_id: '3',
        kind: 'VERIFY_FAILED',
        severity: 'CRITICAL',
        resolved_at: '2026-01-01T00:00:00Z',
      },
      { task_id: '4', kind: 'DUMP_STALLED', severity: 'WARNING' },
    ])
    expect(res.verifyFindings).toHaveLength(2)
    expect(res.drillFindings).toHaveLength(1)
    expect(res.gtidHoleFindings).toHaveLength(1)
    expect(res.affectedTaskIds).toEqual(['1', '2'])
  })
})
