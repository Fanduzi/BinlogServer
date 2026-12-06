import { test, expect } from '@playwright/test'
import { registerMockRoutes } from './fixtures/mock-routes'

test('theme toggle applies dark mode and persists across reload without console errors', async ({
  page,
}) => {
  const errors: string[] = []
  page.on('pageerror', (e) => errors.push(String(e)))
  page.on('console', (msg) => {
    if (msg.type() === 'error') errors.push(msg.text())
  })

  await registerMockRoutes(page, { scenario: 'healthy' })
  await page.goto('/#/overview')

  const toggle = page.getByTestId('theme-toggle')
  await toggle.click() // system -> light
  await expect(page.locator('html')).not.toHaveClass(/\bdark\b/)
  await toggle.click() // light -> dark
  await expect(page.locator('html')).toHaveClass(/\bdark\b/)
  expect(await page.evaluate(() => document.documentElement.style.colorScheme)).toBe('dark')

  await page.reload()
  await expect(page.locator('html')).toHaveClass(/\bdark\b/)
  expect(errors).toEqual([])
})

test('switching language in command palette updates UI in-place without reloading or refetching open drawer', async ({
  page,
}) => {
  const detailCalls: string[] = []
  page.on('request', (req) => {
    const p = new URL(req.url()).pathname
    if (p === '/api/tasks/100') detailCalls.push(p)
  })

  await registerMockRoutes(page, { scenario: 'healthy' })
  await page.goto('/#/tasks/100')
  await expect(page.getByTestId('task-drawer-status')).toContainText('运行中')
  const beforeCount = detailCalls.length

  await page.evaluate(() => {
    window.dispatchEvent(new KeyboardEvent('keydown', { key: 'k', ctrlKey: true, bubbles: true }))
  })
  await expect(page.getByTestId('command-palette')).toBeVisible()
  await page.getByTestId('command-palette-input').fill('English')
  await page.keyboard.press('Enter')

  await expect(page.getByTestId('task-drawer-status')).toContainText('Running')
  expect(detailCalls.length).toBe(beforeCount)
})

test('KPI card toggles off on second click and alerts-to-tasks nav clears alert-only filter', async ({
  page,
}) => {
  await registerMockRoutes(page, { scenario: 'anomaly' })
  await page.goto('/#/tasks')

  const abnormal = page.getByTestId('kpi-abnormal')
  await abnormal.click()
  await expect(abnormal).toHaveAttribute('data-active', 'true')
  await expect(page.getByTestId('task-row-201')).toBeVisible()

  // Clicking the active KPI card a second time resets back to all tasks.
  await abnormal.click()
  await expect(abnormal).toHaveAttribute('data-active', 'false')
  await expect(page.getByTestId('kpi-all')).toHaveAttribute('data-active', 'true')

  // Switching to Alerts then back to Tasks should not leave Tasks stuck in alert-only mode.
  await page.getByTestId('view-nav-alerts').click()
  await expect(page.getByTestId('view-nav-alerts')).toHaveAttribute('data-active', 'true')
  await page.getByTestId('view-nav-tasks').click()
  await expect(page.getByTestId('view-nav-tasks')).toHaveAttribute('data-active', 'true')
  await expect(page.getByTestId('kpi-all')).toHaveAttribute('data-active', 'true')
})

test('task form auto-derives cluster_key, toggles start-mode fields, blocks Ctrl+K while editing, and guards unsaved edits', async ({
  page,
}) => {
  await registerMockRoutes(page, { scenario: 'healthy' })
  await page.goto('/#/tasks')
  await page.getByTestId('create-task').click()

  const dialog = page.getByTestId('task-form')
  await expect(dialog).toBeVisible()
  await expect(dialog.getByTestId('task-form-file')).toHaveCount(0)
  await expect(dialog.getByTestId('task-form-gtid')).toHaveCount(0)

  await dialog.getByTestId('task-form-name').fill('Orders Prod 01')
  await expect(dialog.getByTestId('task-form-cluster-key')).toHaveValue('orders-prod-01')

  // Command palette shortcut must not open over an active editing form or wipe the draft.
  await page.evaluate(() => {
    window.dispatchEvent(new KeyboardEvent('keydown', { key: 'k', ctrlKey: true, bubbles: true }))
  })
  await expect(page.getByTestId('command-palette')).toHaveCount(0)
  await expect(dialog.getByTestId('task-form-name')).toHaveValue('Orders Prod 01')

  // Switching to FILE_POS reveals file + pos and keeps gtid hidden.
  await dialog.getByTestId('task-form-start-mode').click()
  await page.getByRole('option', { name: 'FILE_POS', exact: true }).click()
  await expect(dialog.getByTestId('task-form-file')).toBeVisible()
  await expect(dialog.getByTestId('task-form-pos')).toBeVisible()
  await expect(dialog.getByTestId('task-form-gtid')).toHaveCount(0)

  // Switching to GTID reveals gtid and hides file + pos.
  await dialog.getByTestId('task-form-start-mode').click()
  await page.getByRole('option', { name: 'GTID', exact: true }).click()
  await expect(dialog.getByTestId('task-form-gtid')).toBeVisible()
  await expect(dialog.getByTestId('task-form-file')).toHaveCount(0)

  // Pressing Cancel with meaningful edits triggers the discard guard.
  await dialog.getByRole('button', { name: '取消' }).click()
  await expect(page.getByTestId('task-form-discard-confirm')).toBeVisible()
  await page
    .getByTestId('task-form-discard-confirm')
    .getByRole('button', { name: '继续编辑' })
    .click()
  await expect(dialog).toBeVisible()

  await dialog.getByRole('button', { name: '取消' }).click()
  await page
    .getByTestId('task-form-discard-confirm')
    .getByRole('button', { name: '放弃修改' })
    .click()
  await expect(dialog).toBeHidden()
})

test('source card drills down via server-side filter, PITR latest adds +1s and invalidates stale copy on edit', async ({
  page,
}) => {
  const dashboardCalls: URL[] = []
  page.on('request', (req) => {
    if (req.url().includes('/api/dashboard')) dashboardCalls.push(new URL(req.url()))
  })

  await registerMockRoutes(page, { scenario: 'healthy' })
  await page.goto('/#/overview')

  // Clicking a source card sends server-side host/port filter and shows removable banner on Tasks.
  const firstSource = page.getByTestId('source-cell').first()
  await expect(firstSource).toBeVisible()
  await firstSource.click()
  await expect(page).toHaveURL(/#\/tasks$/)
  await expect(page.getByTestId('active-source-filter-banner')).toBeVisible()
  await expect
    .poll(() =>
      dashboardCalls.some(
        (u) => u.searchParams.get('host') === '127.0.0.1' && u.searchParams.get('port') === '3306',
      ),
    )
    .toBe(true)

  await page.getByTestId('clear-global-source-filter').click()
  await expect(page.getByTestId('active-source-filter-banner')).toHaveCount(0)

  // Open running task drawer: Start is disabled, Stop is enabled, sidebar Tasks stays active.
  await page.getByTestId('task-detail-trigger-100').click()
  await expect(page.getByTestId('task-drawer')).toBeVisible()
  await expect(page.getByTestId('view-nav-tasks')).toHaveAttribute('data-active', 'true')
  await expect(page.getByTestId('task-action-start')).toBeDisabled()
  await expect(page.getByTestId('task-action-stop')).toBeEnabled()

  // Build PITR for an earlier stop time, then click Use latest (+1s exclusive stop):
  // stale command must clear and Copy must disable until rebuilt.
  await page.getByTestId('task-pitr-stop').fill('2024-01-01 00:30:00')
  await page.getByTestId('task-pitr-build').click()
  await expect(page.getByTestId('task-pitr-copy')).toBeEnabled()

  await page.getByTestId('task-pitr-fill-latest').click()
  await expect(page.getByTestId('task-pitr-stop')).toHaveValue('2024-01-01 02:30:01')
  await expect(page.getByTestId('task-pitr-copy')).toBeDisabled()
})

test('mobile viewport renders without horizontal overflow and exposes auto-refresh & command palette', async ({
  page,
}) => {
  await page.setViewportSize({ width: 390, height: 844 })
  await registerMockRoutes(page, { scenario: 'anomaly' })
  await page.goto('/#/tasks')
  await expect(page.getByTestId('task-row-201')).toBeVisible()
  const overflow = await page.evaluate(
    () => document.documentElement.scrollWidth - document.documentElement.clientWidth,
  )
  expect(overflow).toBeLessThanOrEqual(0)

  // Open mobile sidebar drawer and tap auto-refresh + command palette triggers.
  await page.locator('[data-sidebar="trigger"]').click()
  const autoRefreshBtn = page.getByTestId('mobile-auto-refresh-toggle')
  await expect(autoRefreshBtn).toBeVisible()
  await autoRefreshBtn.click()
  await expect(autoRefreshBtn).toHaveAttribute('aria-pressed', 'true')

  await page.getByTestId('mobile-command-trigger').click()
  await expect(page.getByTestId('command-palette')).toBeVisible()
})

test('delayed Stop on one task does not overwrite another task drawer navigated to while pending', async ({
  page,
}) => {
  let markStopReached!: () => void
  const stopReached = new Promise<void>((resolve) => {
    markStopReached = resolve
  })
  let releaseStop!: () => void
  const stopGate = new Promise<void>((resolve) => {
    releaseStop = resolve
  })

  await registerMockRoutes(page, { scenario: 'anomaly' })
  await page.route('**/api/tasks/201/stop', async (route) => {
    markStopReached()
    await stopGate
    await route.fulfill({ status: 200, contentType: 'application/json', body: '{}' })
  })

  await page.goto('/#/tasks/201')
  await expect(page.getByTestId('task-drawer')).toContainText('task-abnormal')
  await page.getByTestId('task-action-stop').click()
  await stopReached

  // Navigate to task 202 via command palette while task 201's stop request is still pending.
  await page.evaluate(() => {
    window.dispatchEvent(new KeyboardEvent('keydown', { key: 'k', ctrlKey: true, bubbles: true }))
  })
  await expect(page.getByTestId('command-palette')).toBeVisible()
  await page.getByTestId('command-palette-input').fill('202')
  await page.keyboard.press('Enter')
  await expect(page).toHaveURL(/#\/tasks\/202$/)
  await expect(page.getByTestId('task-drawer')).toContainText('task-delayed')

  // Let task 201's Stop complete; drawer must stay on task 202 and never revert to 201.
  releaseStop()
  await page.waitForTimeout(300)
  await expect(page).toHaveURL(/#\/tasks\/202$/)
  await expect(page.getByTestId('task-drawer')).toContainText('task-delayed')
  await expect(page.getByTestId('task-drawer')).not.toContainText('task-abnormal')
})

test('delayed Delete from alerts drawer does not close a tasks drawer navigated to while pending', async ({
  page,
}) => {
  let markDeleteReached!: () => void
  const deleteReached = new Promise<void>((resolve) => {
    markDeleteReached = resolve
  })
  let releaseDelete!: () => void
  const deleteGate = new Promise<void>((resolve) => {
    releaseDelete = resolve
  })

  await registerMockRoutes(page, { scenario: 'anomaly' })
  await page.route('**/api/tasks/201', async (route) => {
    if (route.request().method() === 'DELETE') {
      markDeleteReached()
      await deleteGate
      await route.fulfill({ status: 204, body: '' })
      return
    }
    await route.fallback()
  })

  await page.goto('/#/alerts/201')
  await expect(page.getByTestId('task-drawer')).toContainText('task-abnormal')
  await page.getByTestId('task-action-delete').click()
  await page
    .getByTestId('task-delete-confirm')
    .getByRole('button', { name: /删除|Delete/ })
    .click()
  await deleteReached

  // Navigate to a different route's drawer (/tasks/202), unmounting the /alerts/201 drawer.
  await page.evaluate(() => {
    window.location.hash = '#/tasks/202'
  })
  await expect(page).toHaveURL(/#\/tasks\/202$/)
  await expect(page.getByTestId('task-drawer')).toContainText('task-delayed')

  // Releasing the delayed DELETE must NOT invoke the unmounted /alerts drawer's onClose().
  releaseDelete()
  await page.waitForTimeout(300)
  await expect(page).toHaveURL(/#\/tasks\/202$/)
  await expect(page.getByTestId('task-drawer')).toContainText('task-delayed')
})
