import { describe, expect, it } from 'vitest'
import { t } from '@/test/t'
import {
  canStartTask,
  canStopTask,
  effectiveRetention,
  formatCheckpoint,
  formatReplayCommand,
  formatSourceTls,
  formatStart,
  formatUtcForPitr,
  isLeftoverDiskTask,
  shellToken,
  shouldFetchCheckpoint,
  sortEventsChronologically,
  stoppedReasonText,
} from './detail-format'

describe('detail-format', () => {
  it('formatCheckpoint accepts the field spellings the server has used', () => {
    expect(formatCheckpoint(t, null)).toBe(t('detail.noCheckpoint'))
    expect(formatCheckpoint(t, { file: 'mysql-bin.000004', pos: 455 })).toBe('mysql-bin.000004:455')
    expect(formatCheckpoint(t, { File: 'b.1', Pos: 4, gtid_set: 'u:1-5' })).toBe('b.1:4 GTID u:1-5')
  })
  it('formatStart', () => {
    expect(formatStart({ mode: 'LATEST' })).toContain('LATEST')
    expect(formatStart({ mode: 'FILE_POS', file: 'b.1', pos: 4 })).toContain('b.1:4')
  })
  it('shellToken quotes only when needed', () => {
    expect(shellToken('/data/1/mysql-bin.000001')).toBe('/data/1/mysql-bin.000001')
    expect(shellToken("/data/it's here")).not.toBe("/data/it's here")
  })
  it('formatReplayCommand is empty without paths', () => {
    expect(formatReplayCommand({ paths: [] })).toBe('')
    expect(formatReplayCommand(null)).toBe('')
  })
  it('formatReplayCommand keeps a client failure visible and verifies the restore', () => {
    const mysql = formatReplayCommand({
      client: 'mysqlbinlog',
      paths: ['/data/1/mysql-bin.000001', '/data/1/mysql-bin.000002'],
    })
    expect(
      mysql.startsWith('set -o pipefail\nTZ=UTC mysqlbinlog --verify-binlog-checksum \\\n'),
    ).toBe(true)
    expect(mysql).toContain('/data/1/mysql-bin.000001')
    expect(mysql).toContain('/data/1/mysql-bin.000002')
    expect(mysql).toContain('@@gtid_executed')
    expect(mysql).not.toContain('--skip-gtid-strict-mode')
    expect(mysql).not.toContain('| mysql')
    const maria = formatReplayCommand({
      client: 'mariadb-binlog',
      paths: ['/data/1/a', '/data/1/b'],
    })
    expect(maria).toContain(
      'TZ=UTC mariadb-binlog --skip-gtid-strict-mode --verify-binlog-checksum',
    )
    expect(maria).toContain('@@gtid_current_pos')
    expect(maria).toContain('stops after the first file')
  })
  it('effectiveRetention falls back to retention_days', () => {
    expect(effectiveRetention({ retention_days: 7 }, 'local')).toBe('7')
    expect(effectiveRetention({ retention_days: 7, bucket_retention_days: 30 }, 'bucket')).toBe(
      '30',
    )
  })
  it('isLeftoverDiskTask', () => {
    expect(isLeftoverDiskTask({ id: '900', source: { host: '', user: '' }, cluster_key: '' })).toBe(
      true,
    )
    expect(
      isLeftoverDiskTask({ id: '1', source: { host: 'h', user: 'u' }, cluster_key: 'k' }),
    ).toBe(false)
  })
  it('an unknown switch reason shows the raw reason, not a catalog key', () => {
    const task = {
      source_chain: {
        switches: [{ continued: false, resolved: false, reason: 'BRAND_NEW', old: 'a', new: 'b' }],
      },
    }
    const text = stoppedReasonText(t, task)
    expect(text).not.toContain('detail.switchReason')
  })
  it('formatUtcForPitr adds 1 second for exclusive PITR stop_datetime semantics', () => {
    expect(formatUtcForPitr('2024-01-01T01:30:45.123Z')).toBe('2024-01-01 01:30:46')
    expect(formatUtcForPitr('2024-01-01T23:59:59Z')).toBe('2024-01-02 00:00:00')
    expect(formatUtcForPitr('')).toBe('')
  })
  it('canStartTask and canStopTask match backend lifecycle transitions', () => {
    expect(canStartTask('RUNNING')).toBe(false)
    expect(canStopTask('RUNNING')).toBe(true)
    expect(canStartTask('STOPPED')).toBe(true)
    expect(canStopTask('STOPPED')).toBe(false)
    expect(canStartTask('RETRY_BACKOFF')).toBe(true)
    expect(canStopTask('RETRY_BACKOFF')).toBe(true)
    expect(canStartTask('LEASE_DEGRADED')).toBe(true)
    expect(canStopTask('LEASE_DEGRADED')).toBe(true)
    expect(canStartTask('REBUILDING_FILE')).toBe(false)
    expect(canStopTask('REBUILDING_FILE')).toBe(false)
    // Ownerless control-plane nodes permit Start during STOPPING; the UI must not lock it out.
    expect(canStartTask('STOPPING')).toBe(true)
    expect(canStopTask('STOPPING')).toBe(false)
  })
  it('shouldFetchCheckpoint skips never-started CREATED tasks with no files', () => {
    expect(shouldFetchCheckpoint({ state: 'CREATED', epoch: 0 }, [])).toBe(false)
    expect(shouldFetchCheckpoint({ state: 'CREATED' }, [])).toBe(false)
    expect(shouldFetchCheckpoint({ state: 'CREATED', epoch: 0 }, [{ file_name: 'b.1' }])).toBe(true)
    expect(shouldFetchCheckpoint({ state: 'STOPPED', epoch: 0 }, [])).toBe(true)
    expect(shouldFetchCheckpoint({ state: 'RUNNING', epoch: 1 }, [])).toBe(true)
    expect(shouldFetchCheckpoint({ state: 'FAILED', epoch: 0 }, [])).toBe(true)
    expect(shouldFetchCheckpoint(null, [])).toBe(false)
  })
  it('sortEventsChronologically puts delayed rejected events in event-time order', () => {
    const input = [
      { sequence: 1, type: 'TASK_CREATED', time: '2026-12-12T10:00:00Z' },
      { sequence: 3, type: 'TASK_RUNNING', time: '2026-12-12T10:00:30Z' },
      { sequence: 2, type: 'TASK_START_REJECTED', time: '2026-12-12T10:00:05Z' },
      { sequence: 4, type: 'TASK_STOPPED', time: '2026-12-12T10:00:30Z' },
    ]
    const sorted = sortEventsChronologically(input)
    expect(sorted.map((e) => e.type)).toEqual([
      'TASK_CREATED',
      'TASK_START_REJECTED',
      'TASK_RUNNING',
      'TASK_STOPPED',
    ])
    // Does not mutate caller array.
    expect(input[1].type).toBe('TASK_RUNNING')
  })
  it('formatSourceTls summarizes plaintext, mode, server_name, and mTLS cleanly', () => {
    expect(formatSourceTls(t, undefined)).toBe(t('tls.detailPlaintext'))
    expect(formatSourceTls(t, { mode: 'disabled' })).toBe(t('tls.detailPlaintext'))
    expect(formatSourceTls(t, { mode: 'preferred' })).toBe('preferred')
    expect(
      formatSourceTls(t, {
        mode: 'verify-identity',
        ca: '/ca.pem',
        server_name: 'db.internal',
        cert: '/c.pem',
        key: '/k.pem',
      }),
    ).toBe(`verify-identity · db.internal · ${t('tls.detailMtls')}`)
  })
})
