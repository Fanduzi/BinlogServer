import { describe, expect, it } from 'vitest'
import { t } from '@/test/t'
import {
  ADOPT_START_DEFAULT,
  adoptForm,
  buildAdoptPayload,
  buildPayload,
  defaultForm,
  deriveClusterKey,
  editForm,
  hasMeaningfulFormChanges,
  parseHostPortPaste,
  suggestServerId,
  validateAdoptPayload,
  validateTaskFields,
  validateTaskPayload,
} from './task-form'

const valid = () => {
  const f = defaultForm()
  f.name = 'orders'
  f.cluster_key = 'orders'
  return f
}

describe('create/edit payload and validation', () => {
  it('a default form with name and key is valid; empty password is omitted', () => {
    const p = buildPayload(valid())
    expect(validateTaskPayload(t, p)).toBe('')
    expect(p.source).not.toHaveProperty('password')
    expect(p.storage).toEqual({ retention_days: 7 })
  })
  it('validation order and messages', () => {
    const cases: [(f: ReturnType<typeof valid>) => void, string][] = [
      [(f) => (f.name = ' '), 'validation.taskNameInvalid'],
      [(f) => (f.cluster_key = ''), 'validation.clusterKeyEmpty'],
      [(f) => (f.cluster_key = 'a/b'), 'validation.clusterKeyInvalid'],
      [(f) => (f.cluster_key = 'a..b'), 'validation.clusterKeyInvalid'],
      [(f) => (f.source.host = 'a b'), 'validation.hostInvalid'],
      [(f) => (f.source.port = 70000), 'validation.portInvalid'],
      [(f) => (f.source.user = ''), 'validation.userInvalid'],
      [(f) => (f.source.flavor = 'my sql'), 'validation.flavorInvalid'],
      [(f) => (f.start.mode = 'FILE_POS'), 'validation.filePosRequired'],
      [(f) => (f.start.mode = 'GTID'), 'validation.gtidSetRequired'],
      [(f) => (f.storage.retention_days = 0), 'validation.retentionInvalid'],
      [(f) => (f.storage.local_retention_days = 9999), 'validation.localRetentionInvalid'],
      [
        (f) => ((f.storage.local_retention_days = 10), (f.storage.bucket_retention_days = 5)),
        'validation.bucketRetentionShorter',
      ],
    ]
    for (const [mutate, key] of cases) {
      const f = valid()
      mutate(f)
      expect(validateTaskPayload(t, buildPayload(f)), key).toBe(t(key))
    }
  })
  it('FILE_POS and GTID carry their fields', () => {
    const f = valid()
    f.start = { mode: 'FILE_POS', file: ' mysql-bin.000003 ', pos: 4, gtid_set: '' }
    expect(buildPayload(f).start).toEqual({ mode: 'FILE_POS', file: 'mysql-bin.000003', pos: 4 })
  })
  it('editForm keeps the task and clears the password', () => {
    const f = editForm({
      id: 5,
      name: 'x',
      cluster_key: 'x',
      source: { host: 'h', port: 1, user: 'u', password: 'secret' },
    })
    expect(f.id).toBe('5')
    expect(f.source.password).toBe('')
    expect(f.start).toEqual(defaultForm().start)
  })
})

describe('adopt', () => {
  it('default start is omitted; password is required', () => {
    const f = adoptForm({ id: 900, storage: { retention_days: 30 } })
    expect(f.start.mode).toBe(ADOPT_START_DEFAULT)
    f.cluster_key = 'adopted'
    f.source.host = 'h'
    f.source.user = 'repl'
    const p = buildAdoptPayload(f)
    expect(p).not.toHaveProperty('start')
    expect(p.name).toBe('900')
    expect(p.storage).toEqual({ retention_days: 30 })
    expect(validateAdoptPayload(t, p)).toBe(t('validation.passwordRequired'))
    f.source.password = 'pw'
    expect(validateAdoptPayload(t, buildAdoptPayload(f))).toBe('')
  })
  it('an out-of-range stored retention falls back to 7', () => {
    expect(adoptForm({ id: 1, storage: { retention_days: 99999 } }).storage.retention_days).toBe(7)
  })
})

describe('smart form helpers', () => {
  it('deriveClusterKey turns task names into valid slugs and leaves pure CJK blank', () => {
    expect(deriveClusterKey('Orders Prod 01')).toBe('orders-prod-01')
    expect(deriveClusterKey('db..primary/a')).toBe('db-primary-a')
    expect(deriveClusterKey('订单主库')).toBe('')
  })

  it('parseHostPortPaste splits host:port and bracketed IPv6 without breaking bare IPv6', () => {
    expect(parseHostPortPaste(' 10.0.1.8:3307 ')).toEqual({ host: '10.0.1.8', port: 3307 })
    expect(parseHostPortPaste('[2001:db8::1]:3306')).toEqual({ host: '2001:db8::1', port: 3306 })
    expect(parseHostPortPaste('2001:db8::1')).toBeNull()
    expect(parseHostPortPaste('10.0.1.8:99999')).toBeNull()
    expect(parseHostPortPaste('10.0.1.8')).toBeNull()
  })

  it('suggestServerId picks max existing server_id + 1 above 200000', () => {
    expect(suggestServerId([])).toBe(200001)
    expect(
      suggestServerId([
        { task: { source: { server_id: 200005 } } },
        { task: { source: { server_id: 100 } } },
      ]),
    ).toBe(200006)
  })

  it('validateTaskFields collects per-field errors and tracks meaningful changes', () => {
    const base = defaultForm()
    const errs = validateTaskFields(t, buildPayload(base))
    expect(errs.name).toBe(t('validation.taskNameInvalid'))
    expect(errs.cluster_key).toBe(t('validation.clusterKeyEmpty'))
    expect(hasMeaningfulFormChanges('create', base, { ...base })).toBe(false)
    expect(hasMeaningfulFormChanges('create', base, { ...base, name: 'orders' })).toBe(true)
  })
})
