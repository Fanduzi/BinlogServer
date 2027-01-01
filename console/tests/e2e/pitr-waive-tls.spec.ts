import { expect, test } from '@playwright/test'
import { createMockSession } from './mocks/mock-handler.js'
import { registerMockRoutes } from './fixtures/mock-routes'

test.use({ permissions: ['clipboard-read', 'clipboard-write'] })

test('Coverage & Restore-Plan Wizard covers check, preflight verdicts, downloads, and 501 cluster fallback', async ({
  page,
}) => {
  await registerMockRoutes(page, { scenario: 'healthy' })

  let coverage501 = false
  let planMode: 'attention' | 'blocked' | 'ready' = 'attention'
  let lastPlanBody: Record<string, unknown> | null = null

  await page.route('**/api/tasks/100/coverage*', async (route) => {
    if (coverage501) {
      return route.fulfill({
        status: 501,
        contentType: 'text/plain',
        body: 'coverage is not supported in cluster mode yet',
      })
    }
    const url = new URL(route.request().url())
    expect(url.searchParams.get('at')).toBe('2024-01-01 00:30:00')
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        covered: true,
        segments: [
          {
            name: 'mysql-bin.000001',
            size: 1024,
            checksum: 'match',
            sha256: '0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef',
            local_path: '/data/1/mysql-bin.000001',
            last_verified_at: '2026-10-14T12:00:00Z',
          },
        ],
        start_from: { segment: 'mysql-bin.000001', pos: 4 },
        stop_at: { segment: 'mysql-bin.000001', pos: 512 },
        window: {
          earliest: '2024-01-01T00:00:00Z',
          latest: '2024-01-01T01:30:00Z',
          breaks: [],
        },
      }),
    })
  })

  await page.route('**/api/tasks/100/restore-plan', async (route) => {
    if (coverage501) {
      return route.fulfill({
        status: 501,
        contentType: 'text/plain',
        body: 'coverage is not supported in cluster mode yet',
      })
    }
    lastPlanBody = route.request().postDataJSON() as Record<string, unknown>
    const prechecks =
      planMode === 'blocked'
        ? [
            { id: 'window', description: 'covered', how: 'GET /coverage', result: 'green' },
            {
              id: 'full_backup_gtid',
              description: 'full backup GTID has a hole against the chain start',
              how: 'SELECT @@gtid_executed',
              result: 'red',
            },
          ]
        : planMode === 'ready'
          ? [
              { id: 'window', description: 'covered', how: 'GET /coverage', result: 'green' },
              { id: 'checksum', description: 'all match', how: 'sha256', result: 'green' },
              {
                id: 'full_backup_gtid',
                description: 'meets chain start cleanly',
                how: 'SELECT @@gtid_executed',
                result: 'green',
              },
            ]
          : [
              { id: 'window', description: 'covered', how: 'GET /coverage', result: 'green' },
              { id: 'checksum', description: 'all match', how: 'sha256', result: 'green' },
              {
                id: 'full_backup_gtid',
                description: 'paste full backup gtid_executed',
                how: 'SELECT @@gtid_executed',
                result: 'manual',
              },
            ]
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        target: lastPlanBody.latest ? { latest: true } : { at: lastPlanBody.at },
        coverage: {
          covered: true,
          segments: [
            {
              name: 'mysql-bin.000001',
              size: 1024,
              checksum: 'match',
              sha256: '0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef',
              local_path: '/data/1/mysql-bin.000001',
            },
          ],
          start_from: { segment: 'mysql-bin.000001', pos: 4 },
          stop_at: { segment: 'mysql-bin.000001', pos: 512 },
          window: {
            earliest: '2024-01-01T00:00:00Z',
            latest: '2024-01-01T01:30:00Z',
            breaks: [],
          },
        },
        prerequisites: ['full backup gtid_executed must contain uuid:1-5'],
        prechecks,
        steps: [
          {
            kind: 'verify',
            files: ['mysql-bin.000001'],
            command: "sha256sum -c <<'EOF'\n0123456789abcdef  /data/1/mysql-bin.000001\nEOF\n",
          },
          {
            kind: 'apply',
            files: ['/data/1/mysql-bin.000001'],
            command:
              'set -o pipefail\nTZ=UTC mysqlbinlog --verify-binlog-checksum /data/1/mysql-bin.000001',
          },
        ],
        manifest: [
          {
            name: 'mysql-bin.000001',
            sha256: '0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef',
            size: 1024,
            local_path: '/data/1/mysql-bin.000001',
          },
        ],
        restore_sh:
          'set -o pipefail\nTZ=UTC mysqlbinlog --verify-binlog-checksum /data/1/mysql-bin.000001',
        readme: 'Times are UTC.',
        bundle: { url: '/api/tasks/100/replay/archive?stop_datetime=2024-01-01+00%3A30%3A01' },
      }),
    })
  })

  await page.goto('/#/tasks/100')
  const wizard = page.getByTestId('task-restore-wizard')
  await wizard.scrollIntoViewIfNeeded()

  // 1) Coverage check via GET /api/tasks/100/coverage
  await wizard.getByTestId('restore-wizard-at').fill('2024-01-01 00:30:00')
  await wizard.getByTestId('restore-wizard-check-coverage').click()
  await expect(wizard.getByTestId('restore-wizard-covered-badge')).toContainText('已覆盖')
  await expect(wizard.getByTestId('restore-wizard-segments')).toContainText('mysql-bin.000001')

  // 2) Build Restore Plan (manual precheck -> attention verdict)
  await wizard.getByTestId('restore-wizard-build-plan').click()
  await expect(wizard.getByTestId('restore-wizard-verdict')).toHaveAttribute(
    'data-verdict',
    'attention',
  )
  await expect(wizard.getByTestId('restore-plan-restore-sh')).toContainText('mysqlbinlog')
  expect(lastPlanBody).toEqual({ at: '2024-01-01 00:30:00' })

  // 3) Blocked verdict with full_backup_gtid hole
  planMode = 'blocked'
  await wizard
    .getByTestId('restore-wizard-full-backup')
    .fill('aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee:1-9')
  await wizard.getByTestId('restore-wizard-build-plan').click()
  await expect(wizard.getByTestId('restore-wizard-verdict')).toHaveAttribute(
    'data-verdict',
    'blocked',
  )
  expect(lastPlanBody).toEqual({
    at: '2024-01-01 00:30:00',
    full_backup_gtid: 'aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee:1-9',
  })

  // 4) Latest target + Ready verdict
  planMode = 'ready'
  await wizard.getByTestId('restore-wizard-mode-latest').click()
  await wizard.getByTestId('restore-wizard-build-plan').click()
  await expect(wizard.getByTestId('restore-wizard-verdict')).toHaveAttribute(
    'data-verdict',
    'ready',
  )
  expect(lastPlanBody).toEqual({
    latest: true,
    full_backup_gtid: 'aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee:1-9',
  })

  // 5) Graceful HTTP 501 cluster fallback
  coverage501 = true
  await wizard.getByTestId('restore-wizard-build-plan').click()
  await expect(wizard.getByTestId('restore-wizard-unsupported')).toBeVisible()
  await expect(wizard.getByTestId('restore-wizard-unsupported')).toContainText(
    'coverage is not supported in cluster mode yet',
  )
})

test('Source coverage check on Sources view queries GET /api/coverage and handles 501 gracefully', async ({
  page,
}) => {
  await registerMockRoutes(page, { scenario: 'healthy' })
  let return501 = false

  await page.route('**/api/coverage*', async (route) => {
    if (return501) {
      return route.fulfill({
        status: 501,
        contentType: 'text/plain',
        body: 'coverage is not supported in cluster mode yet',
      })
    }
    const url = new URL(route.request().url())
    expect(url.searchParams.get('source')).toBe('127.0.0.1:3306')
    expect(url.searchParams.get('at')).toBe('2024-01-01 00:30:00')
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        source: '127.0.0.1:3306',
        tasks: [
          {
            task_id: '100',
            coverage: {
              covered: true,
              segments: [{ name: 'mysql-bin.000001' }],
              stop_at: { segment: 'mysql-bin.000001', pos: 256 },
              window: { breaks: [] },
            },
          },
        ],
      }),
    })
  })

  await page.goto('/#/sources')
  const panel = page.getByTestId('source-coverage-check')
  await panel.getByTestId('source-coverage-input').fill('127.0.0.1:3306')
  await panel.getByTestId('source-coverage-target').fill('2024-01-01 00:30:00')
  await panel.getByTestId('source-coverage-submit').click()
  await expect(panel.getByTestId('source-coverage-task-100')).toContainText('已覆盖')

  return501 = true
  await panel.getByTestId('source-coverage-submit').click()
  await expect(panel.getByTestId('source-coverage-unsupported')).toBeVisible()
})

test('Alert Waive and Un-waive flows call POST and DELETE /api/alerts/waive and refresh findings', async ({
  page,
}) => {
  const session = createMockSession({ scenario: 'anomaly' })
  await registerMockRoutes(page, { scenario: 'anomaly' })

  let waived = false
  let waivePostBody: Record<string, unknown> | null = null
  let waiveDeleteBody: Record<string, unknown> | null = null

  const openHole = {
    task_id: '202',
    kind: 'GTID_HOLE',
    subject: 'mysql-bin.000004',
    severity: 'CRITICAL',
    detail: 'gtid hole in mysql-bin.000004 at 3e11fa47-71ca-11e1-9e33-c80aa9429562:4-5',
    first_seen: '2026-12-06T09:00:00Z',
    last_seen: '2026-12-06T09:15:00Z',
    count: 2,
  }
  const resolvedHole = {
    ...openHole,
    resolved_at: '2026-12-06T09:20:00Z',
  }

  await page.route('**/api/dashboard*', async (route) => {
    const url = new URL(route.request().url())
    const res = session.request({ method: 'GET', path: '/api/dashboard', query: url.searchParams })
    const body = structuredClone(res.body)
    const row = body.tasks?.find(
      (r: { task?: { id?: string | number } }) => String(r.task?.id) === '202',
    )
    if (row) {
      row.open_findings = waived ? 0 : 1
      row.task.open_findings = waived ? 0 : 1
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
    body.open_findings = waived ? 0 : 1
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify(body),
    })
  })

  await page.route('**/api/findings*', async (route) => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify(waived ? [] : [openHole]),
    })
  })

  await page.route('**/api/tasks/202/findings*', async (route) => {
    const url = new URL(route.request().url())
    const includeAll = url.searchParams.get('all') === '1'
    const items = waived ? (includeAll ? [resolvedHole] : []) : [openHole]
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify(items),
    })
  })

  await page.route('**/api/alerts/waive', async (route) => {
    const method = route.request().method()
    if (method === 'POST') {
      waivePostBody = route.request().postDataJSON() as Record<string, unknown>
      waived = true
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ status: 'waived' }),
      })
    }
    if (method === 'DELETE') {
      waiveDeleteBody = route.request().postDataJSON() as Record<string, unknown>
      waived = false
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ status: 'unwaived' }),
      })
    }
    return route.fallback()
  })

  // 1) Waive from Alerts view (auto-extracts GTID evidence from detail)
  await page.goto('/#/alerts')
  const findingsPanel = page.getByTestId('alerts-open-findings')
  await expect(findingsPanel).toBeVisible()
  await findingsPanel.getByTestId('finding-waive-btn').click()

  const dialog = page.getByTestId('waive-finding-dialog')
  await expect(dialog).toBeVisible()
  await expect(dialog.getByTestId('waive-evidence-input')).toHaveValue(
    '3e11fa47-71ca-11e1-9e33-c80aa9429562:4-5',
  )
  await dialog.getByTestId('waive-reason-input').fill('intentional gtid_next skip')
  await dialog.getByTestId('waive-actor-input').fill('dba-oncall')
  await dialog.getByTestId('waive-submit-btn').click()

  await expect(dialog).toBeHidden()
  expect(waivePostBody).toEqual({
    task_id: '202',
    kind: 'GTID_HOLE',
    subject: 'mysql-bin.000004',
    evidence: '3e11fa47-71ca-11e1-9e33-c80aa9429562:4-5',
    reason: 'intentional gtid_next skip',
    actor: 'dba-oncall',
  })
  await expect(page.getByTestId('alerts-open-findings-bar')).toBeVisible()

  // 2) Open Task 202 drawer -> load finding history (?all=1) -> Un-waive resolved GTID_HOLE
  await page.goto('/#/tasks/202')
  await page.getByTestId('task-verification-history-btn').click()
  const taskFindings = page.getByTestId('task-findings')
  await expect(taskFindings).toBeVisible()
  await expect(taskFindings.getByTestId('task-finding-resolved-badge')).toBeVisible()
  await taskFindings.getByTestId('task-finding-unwaive-btn').click()

  const unwaiveDialog = page.getByTestId('unwaive-finding-dialog')
  await expect(unwaiveDialog).toBeVisible()
  await unwaiveDialog.getByTestId('unwaive-submit-btn').click()
  await expect(unwaiveDialog).toBeHidden()
  expect(waiveDeleteBody).toEqual({
    task_id: '202',
    kind: 'GTID_HOLE',
    subject: 'mysql-bin.000004',
  })
})

test('source.tls configures verify-identity on create and sends explicit disabled when clearing on edit', async ({
  page,
}) => {
  await registerMockRoutes(page, { scenario: 'healthy' })

  let createBody: Record<string, unknown> | null = null
  let updateBody: Record<string, unknown> | null = null

  await page.route('**/api/tasks', async (route) => {
    if (route.request().method() !== 'POST') return route.fallback()
    createBody = route.request().postDataJSON() as Record<string, unknown>
    await route.fulfill({
      status: 201,
      contentType: 'application/json',
      body: JSON.stringify({
        id: 999,
        name: createBody.name,
        cluster_key: createBody.cluster_key,
        state: 'CREATED',
        source: createBody.source,
        start: createBody.start,
        storage: createBody.storage,
      }),
    })
  })

  await page.route('**/api/tasks/100', async (route) => {
    if (route.request().method() === 'GET') {
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          id: 100,
          name: 'tls-prod',
          cluster_key: 'tls-prod',
          state: 'STOPPED',
          desired_run: 'STOP',
          source: {
            host: '10.0.0.10',
            port: 3306,
            user: 'repl',
            flavor: 'mysql',
            server_id: 200100,
            tls: {
              mode: 'verify-identity',
              ca: '/etc/certs/ca.pem',
              server_name: 'db.prod.internal',
            },
          },
          start: { mode: 'LATEST' },
          storage: { retention_days: 7 },
        }),
      })
    }
    if (route.request().method() === 'PUT') {
      updateBody = route.request().postDataJSON() as Record<string, unknown>
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ id: 100, ...updateBody, state: 'STOPPED' }),
      })
    }
    return route.fallback()
  })

  // 1) Create with verify-identity + mTLS
  await page.goto('/#/tasks')
  await page.getByTestId('create-task').click()
  const dialog = page.getByTestId('task-form')
  await dialog.getByTestId('task-form-name').fill('TLS Orders')
  await dialog.getByTestId('task-form-tls-toggle').click()
  await dialog.getByTestId('task-form-tls-mode').click()
  await page.getByRole('option', { name: /verify-identity/ }).click()
  await dialog.getByTestId('task-form-tls-ca').fill('/etc/certs/ca.pem')
  await dialog.getByTestId('task-form-tls-server-name').fill('orders.db.internal')
  await dialog.getByTestId('task-form-tls-cert').fill('/etc/certs/client.pem')
  await dialog.getByTestId('task-form-tls-key').fill('/etc/certs/client.key')
  await dialog.getByTestId('task-form-submit').click()
  await expect(dialog).toBeHidden()
  expect((createBody?.source as Record<string, unknown>)?.tls).toEqual({
    mode: 'verify-identity',
    ca: '/etc/certs/ca.pem',
    cert: '/etc/certs/client.pem',
    key: '/etc/certs/client.key',
    server_name: 'orders.db.internal',
  })

  // 2) Open TLS-configured task drawer, verify display, edit and clear TLS -> sends mode: disabled
  await page.goto('/#/tasks/100')
  await expect(page.getByTestId('task-drawer-tls')).toContainText(
    'verify-identity · db.prod.internal',
  )
  await page.getByTestId('task-action-edit').click()
  await expect(dialog).toBeVisible()
  await expect(dialog.getByTestId('task-form-tls-ca')).toHaveValue('/etc/certs/ca.pem')
  await dialog.getByTestId('task-form-tls-mode').click()
  await page.getByRole('option', { name: /disabled/ }).click()
  await dialog.getByTestId('task-form-submit').click()
  await expect(dialog).toBeHidden()
  expect((updateBody?.source as Record<string, unknown>)?.tls).toEqual({ mode: 'disabled' })
})

test('Backup Verification & Restore Drill status surfaces real file digests, RESTORE_DRILL events, and Overview assurance', async ({
  page,
}) => {
  await registerMockRoutes(page, { scenario: 'healthy' })

  await page.route('**/api/findings*', async (route) => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify([
        {
          task_id: '100',
          kind: 'VERIFY_FAILED',
          subject: 'mysql-bin.000001',
          severity: 'CRITICAL',
          detail: 'sha256 mismatch',
        },
        {
          task_id: '100',
          kind: 'DRILL_REFUSED',
          severity: 'WARNING',
          detail: 'drill DSN matches source',
        },
      ]),
    })
  })

  await page.route('**/api/tasks/100/events*', async (route) => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify([
        {
          task_id: '100',
          type: 'RESTORE_DRILL',
          message: 'restore drill passed',
          detail: 'restored 2 files to 2026-10-14T11:00:00Z on 127.0.0.1:3307',
          time: '2026-10-14T11:05:00Z',
          sequence: 9,
        },
      ]),
    })
  })

  await page.goto('/#/overview')
  const overviewAssurance = page.getByTestId('overview-assurance-panel')
  await expect(overviewAssurance).toBeVisible()
  await expect(overviewAssurance.getByTestId('overview-verify-badge')).toContainText('1')
  await expect(overviewAssurance.getByTestId('overview-drill-badge')).toContainText('1')
  await expect(overviewAssurance.getByTestId('overview-assurance-tasks')).toContainText('#100')

  await page.goto('/#/tasks/100')
  const verificationPanel = page.getByTestId('task-verification-status')
  await expect(verificationPanel).toBeVisible()
  await expect(verificationPanel.getByTestId('task-verification-drill-badge')).toContainText(
    '演练通过',
  )
  await expect(verificationPanel.getByTestId('task-drill-detail')).toContainText('restored 2 files')
})
