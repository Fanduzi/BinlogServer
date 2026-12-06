import { expect, test } from '@playwright/test'
import { createMockSession } from '../../../frontend/src/mocks/mock-handler.js'
import { registerMockRoutes } from './fixtures/mock-routes'

test('surfaces structured failed_reason in task row and drawer with 1-click edit for config-fixable errors', async ({
  page,
}) => {
  const session = createMockSession({ scenario: 'anomaly' })
  await registerMockRoutes(page, { scenario: 'anomaly' })
  await page.route('**/api/dashboard*', async (route) => {
    const url = new URL(route.request().url())
    const res = session.request({ method: 'GET', path: '/api/dashboard', query: url.searchParams })
    const body = structuredClone(res.body)
    const row = body.tasks?.find(
      (r: { task?: { id?: string | number } }) => String(r.task?.id) === '201',
    )
    if (row) {
      row.task.state = 'FAILED'
      row.task.failed_reason = 'SOURCE_AUTH'
      row.task.last_error = 'Error 1045: Access denied for user repl'
    }
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify(body),
    })
  })
  await page.route('**/api/tasks/201', async (route) => {
    if (route.request().method() !== 'GET') return route.fallback()
    const res = session.request({ method: 'GET', path: '/api/tasks/201' })
    const body = structuredClone(res.body)
    body.state = 'FAILED'
    body.failed_reason = 'SOURCE_AUTH'
    body.last_error = 'Error 1045: Access denied for user repl'
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify(body),
    })
  })

  await page.goto('/#/tasks')
  await expect(page.getByTestId('task-failed-reason-tag')).toContainText('源库认证失败')

  await page.getByTestId('task-row-201').click()
  const card = page.getByTestId('task-failed-reason')
  await expect(card).toBeVisible()
  await expect(card).toContainText('源库认证失败')
  await expect(card).toContainText('SOURCE_AUTH')
  await expect(page.getByTestId('task-last-error')).toContainText('Error 1045')

  await page.getByTestId('failed-reason-edit-btn').click()
  await expect(page.getByTestId('task-form')).toBeVisible()
})

test('surfaces open_findings badge and drawer findings only when present without extra requests on healthy tasks', async ({
  page,
}) => {
  const session = createMockSession({ scenario: 'anomaly' })
  const findingCalls: string[] = []
  page.on('request', (req) => {
    const p = new URL(req.url()).pathname
    if (p.endsWith('/findings')) findingCalls.push(p)
  })

  await registerMockRoutes(page, { scenario: 'anomaly' })
  await page.route('**/api/dashboard*', async (route) => {
    const url = new URL(route.request().url())
    const res = session.request({ method: 'GET', path: '/api/dashboard', query: url.searchParams })
    const body = structuredClone(res.body)
    const row = body.tasks?.find(
      (r: { task?: { id?: string | number } }) => String(r.task?.id) === '202',
    )
    if (row) {
      row.open_findings = 2
      row.task.open_findings = 2
    }
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify(body),
    })
  })
  await page.route('**/api/tasks/202', async (route) => {
    if (route.request().method() !== 'GET') return route.fallback()
    const res = session.request({ method: 'GET', path: '/api/tasks/202' })
    const body = structuredClone(res.body)
    body.open_findings = 2
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify(body),
    })
  })
  await page.route('**/api/tasks/202/findings*', async (route) => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify([
        {
          task_id: '202',
          kind: 'DUMP_STALLED',
          subject: 'mysql-bin.000012',
          severity: 'CRITICAL',
          detail: 'no binlog event or heartbeat received within read_timeout',
          first_seen: '2026-12-06T09:00:00Z',
          last_seen: '2026-12-06T09:15:00Z',
          count: 4,
        },
        {
          task_id: '202',
          kind: 'UPLOAD_UNVERIFIED',
          subject: 'mysql-bin.000011',
          severity: 'WARNING',
          detail: 'object checksum readback timed out',
          first_seen: '2026-12-06T09:10:00Z',
          last_seen: '2026-12-06T09:14:00Z',
          count: 1,
        },
      ]),
    })
  })

  await page.goto('/#/tasks')
  await expect(page.getByTestId('task-findings-badge')).toContainText('2 项告警')

  // Opening task 201 (open_findings absent/0) must NOT call /api/tasks/201/findings.
  await page.getByTestId('task-row-201').click()
  await expect(page.getByTestId('task-drawer-status')).toBeVisible()
  await expect(page.getByTestId('task-findings')).toHaveCount(0)
  expect(findingCalls).toEqual([])

  // Opening task 202 (open_findings === 2) fetches findings and displays them clearly.
  await page.keyboard.press('Escape')
  await expect(page.getByTestId('task-drawer')).toHaveCount(0)
  await page.getByTestId('task-row-202').click()
  await expect(page.getByTestId('task-drawer-findings-badge')).toContainText('2 项告警')
  const panel = page.getByTestId('task-findings')
  await expect(panel).toBeVisible()
  await expect(panel.getByTestId('task-finding-item')).toHaveCount(2)
  await expect(panel).toContainText('拉取流停滞')
  await expect(panel).toContainText('mysql-bin.000012')
  await expect(panel).toContainText('4 次')
  await expect(panel).toContainText('对象存储上传校验失败')
  expect(findingCalls).toEqual(['/api/tasks/202/findings'])
})

test('surfaces cluster-level open findings on Overview and Workers and hides banner when healthy', async ({
  page,
}) => {
  await registerMockRoutes(page, { scenario: 'anomaly' })
  let clusterFindings: unknown[] = [
    {
      task_id: '_cluster',
      kind: 'MIXED_VERSION',
      subject: 'worker-legacy-1',
      severity: 'CRITICAL',
      detail: 'live worker registration uses protocol 10 < required 11; claims paused',
      first_seen: '2026-12-06T09:00:00Z',
      last_seen: '2026-12-06T09:10:00Z',
      count: 3,
    },
    {
      task_id: '201',
      kind: 'DUMP_STALLED',
      subject: 'mysql-bin.000001',
      severity: 'WARNING',
      detail: 'task-scoped finding should not appear in cluster banner',
      last_seen: '2026-12-06T09:10:00Z',
      count: 1,
    },
  ]

  await page.route('**/api/tasks/_cluster/findings*', async (route) => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify(clusterFindings),
    })
  })

  await page.goto('/#/overview')
  const banner = page.getByTestId('cluster-findings-banner')
  await expect(banner).toBeVisible()
  await expect(banner.getByTestId('cluster-finding-item')).toHaveCount(1)
  await expect(banner).toContainText('集群存在旧版本节点')
  await expect(banner).toContainText('worker-legacy-1')

  await page.getByTestId('view-nav-workers').click()
  await expect(page.getByTestId('cluster-findings-banner')).toBeVisible()

  // Once cluster findings resolve, the banner disappears cleanly on refresh.
  clusterFindings = []
  await page.getByRole('button', { name: '刷新' }).click()
  await expect(page.getByTestId('cluster-findings-banner')).toHaveCount(0)
})

test('surfaces META_UNREACHABLE cluster banner even when /api/cluster/overview returns 500 during metadata outage', async ({
  page,
}) => {
  await registerMockRoutes(page, { scenario: 'anomaly' })
  await page.route('**/api/cluster/overview*', async (route) => {
    await route.fulfill({
      status: 500,
      contentType: 'application/json',
      body: JSON.stringify({ error: 'metadata database unreachable' }),
    })
  })
  await page.route('**/api/tasks/_cluster/findings*', async (route) => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify([
        {
          task_id: '_cluster',
          kind: 'META_UNREACHABLE',
          subject: 'node-a',
          severity: 'CRITICAL',
          detail: 'meta ping timed out for 45s',
          first_seen: '2026-12-06T09:00:00Z',
          last_seen: '2026-12-06T09:01:00Z',
          count: 2,
        },
      ]),
    })
  })

  await page.goto('/#/overview')
  const banner = page.getByTestId('cluster-findings-banner')
  await expect(banner).toBeVisible()
  await expect(banner).toContainText('元数据库不可达')
  await expect(banner).toContainText('node-a')
})

test('does not fetch _cluster findings when a fast overview 500 races ahead of a slower dashboard 401', async ({
  page,
}) => {
  const clusterFindingCalls: string[] = []
  page.on('request', (req) => {
    const p = new URL(req.url()).pathname
    if (p.endsWith('/findings')) clusterFindingCalls.push(p)
  })
  await registerMockRoutes(page, { scenario: 'anomaly' })
  await page.route('**/api/cluster/overview*', async (route) => {
    await route.fulfill({
      status: 500,
      contentType: 'application/json',
      body: JSON.stringify({ error: 'overview failed' }),
    })
  })
  await page.route('**/api/dashboard*', async (route) => {
    await new Promise((r) => setTimeout(r, 120))
    await route.fulfill({
      status: 401,
      contentType: 'application/json',
      body: JSON.stringify({ error: 'unauthorized' }),
    })
  })

  await page.goto('/#/overview')
  await expect(page.getByTestId('settings-dialog')).toBeVisible()
  await page.waitForTimeout(250)
  expect(clusterFindingCalls).toEqual([])
})

test('retries task drawer findings after auth restoration even if token is saved while /runs is still pending', async ({
  page,
}) => {
  const session = createMockSession({ scenario: 'anomaly' })
  let findingsAuthorized = false
  let runsCount = 0
  let releaseFirstRuns: (() => void) | null = null
  const firstRunsGate = new Promise<void>((resolve) => {
    releaseFirstRuns = resolve
  })
  await registerMockRoutes(page, { scenario: 'anomaly' })
  await page.route('**/api/dashboard*', async (route) => {
    const url = new URL(route.request().url())
    const res = session.request({ method: 'GET', path: '/api/dashboard', query: url.searchParams })
    const body = structuredClone(res.body)
    const row = body.tasks?.find(
      (r: { task?: { id?: string | number } }) => String(r.task?.id) === '202',
    )
    if (row) {
      row.open_findings = 1
      row.task.open_findings = 1
    }
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify(body),
    })
  })
  await page.route('**/api/tasks/202', async (route) => {
    if (route.request().method() !== 'GET') return route.fallback()
    const res = session.request({ method: 'GET', path: '/api/tasks/202' })
    const body = structuredClone(res.body)
    body.open_findings = 1
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify(body),
    })
  })
  await page.route('**/api/tasks/202/runs*', async (route) => {
    runsCount += 1
    if (runsCount === 1) await firstRunsGate
    await route.fulfill({ status: 200, contentType: 'application/json', body: '[]' })
  })
  await page.route('**/api/tasks/202/findings*', async (route) => {
    if (!findingsAuthorized) {
      return route.fulfill({
        status: 401,
        contentType: 'application/json',
        body: JSON.stringify({ error: 'unauthorized' }),
      })
    }
    return route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify([
        {
          task_id: '202',
          kind: 'VERIFY_FAILED',
          subject: 'mysql-bin.000014',
          severity: 'CRITICAL',
          detail: 'checksum mismatch after readback',
          last_seen: '2026-12-06T09:15:00Z',
          count: 1,
        },
      ]),
    })
  })

  await page.goto('/#/tasks/202')
  // Save token immediately while the initial /runs request is STILL pending.
  await expect(page.getByTestId('settings-dialog')).toBeVisible()
  findingsAuthorized = true
  await page.getByTestId('settings-token-input').fill('fresh-token')
  await page.getByTestId('settings-dialog').getByRole('button', { name: '保存' }).click()
  releaseFirstRuns?.()

  await expect(page.getByTestId('settings-dialog')).toHaveCount(0)
  await expect(page.getByTestId('task-findings')).toContainText('备份完整性校验失败')
  await expect(page.getByTestId('task-findings')).toContainText('mysql-bin.000014')
})
