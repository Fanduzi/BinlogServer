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

  await page.route('**/api/findings*', async (route) => {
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
