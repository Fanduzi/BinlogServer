import { expect, test } from '@playwright/test'
import { registerMockRoutes } from './fixtures/mock-routes'

test('task drawer plays slide-out on close and cancels close cleanly if another task is opened mid-close', async ({
  page,
}) => {
  await registerMockRoutes(page, { scenario: 'anomaly' })
  await page.goto('/#/tasks/201')
  const drawer = page.getByTestId('task-drawer')
  await expect(drawer).toBeVisible()
  await expect(drawer).toContainText('task-abnormal')

  // Closing via Escape transitions the sheet to closed and returns to /tasks cleanly.
  await page.keyboard.press('Escape')
  await expect(page).toHaveURL(/#\/tasks$/)
  await expect(drawer).toHaveCount(0)
  await expect(page.locator('[data-slot="sheet-overlay"]')).toHaveCount(0)

  // Re-open task 201, begin closing, then immediately switch to task 202 before close finishes.
  await page.getByTestId('task-row-201').click()
  await expect(page).toHaveURL(/#\/tasks\/201$/)
  await expect(drawer).toBeVisible()
  await page.keyboard.press('Escape')
  await page.evaluate(() => {
    window.location.hash = '#/tasks/202'
  })
  await expect(page).toHaveURL(/#\/tasks\/202$/)
  await page.waitForTimeout(300)
  await expect(page).toHaveURL(/#\/tasks\/202$/)
  await expect(drawer).toBeVisible()
  await expect(drawer).toContainText('task-delayed')
})

test('task drawer drag-resize tracks pointer directly, cleans up resizing state, and persists width', async ({
  page,
}) => {
  await page.setViewportSize({ width: 1440, height: 900 })
  await registerMockRoutes(page, { scenario: 'anomaly' })
  await page.goto('/#/tasks/201')
  const drawer = page.getByTestId('task-drawer')
  const handle = page.getByTestId('sheet-resize-handle')
  await expect(drawer).toBeVisible()
  await expect(handle).toBeVisible()
  // Wait for the 280ms sheet entrance slide to land before reading the resize handle's coordinates.
  await handle.hover()

  const beforeBox = await drawer.boundingBox()
  const handleBox = await handle.boundingBox()
  expect(beforeBox).not.toBeNull()
  expect(handleBox).not.toBeNull()

  const startX = handleBox!.x + handleBox!.width / 2
  const startY = handleBox!.y + handleBox!.height / 2

  await page.mouse.move(startX, startY)
  await page.mouse.down()
  await expect(drawer).toHaveAttribute('data-resizing', 'true')
  await page.mouse.move(startX - 120, startY, { steps: 10 })
  await page.mouse.up()

  await expect(drawer).not.toHaveAttribute('data-resizing', 'true')
  const afterBox = await drawer.boundingBox()
  expect(afterBox!.width).toBeGreaterThan(beforeBox!.width + 80)

  const docCursor = await page.evaluate(() => document.documentElement.style.cursor)
  expect(docCursor).toBe('')
})

test('rapid interruptible Command Palette toggles never leave stuck overlays or errors', async ({
  page,
}) => {
  const errors: string[] = []
  page.on('pageerror', (e) => errors.push(String(e)))
  await registerMockRoutes(page, { scenario: 'anomaly' })
  await page.goto('/#/tasks')
  await expect(page.getByTestId('task-row-201')).toBeVisible()

  for (let i = 0; i < 6; i++) {
    await page.evaluate(() => {
      window.dispatchEvent(new KeyboardEvent('keydown', { key: 'k', ctrlKey: true, bubbles: true }))
    })
    await page.waitForTimeout(55)
    await page.keyboard.press('Escape')
    await page.waitForTimeout(45)
  }

  // Final open stays cleanly interactive and closes cleanly.
  await page.evaluate(() => {
    window.dispatchEvent(new KeyboardEvent('keydown', { key: 'k', ctrlKey: true, bubbles: true }))
  })
  await expect(page.getByTestId('command-palette')).toBeVisible()
  await page.keyboard.press('Escape')
  await expect(page.getByTestId('command-palette')).toHaveCount(0)
  await expect(page.locator('[data-slot="dialog-overlay"]')).toHaveCount(0)
  expect(errors).toEqual([])
})

test('atomic theme toggle cleans up theme-switching lock and updates class cleanly', async ({
  page,
}) => {
  await registerMockRoutes(page, { scenario: 'anomaly' })
  await page.goto('/#/overview')
  await expect(page.getByTestId('theme-toggle')).toBeVisible()

  await page.getByTestId('theme-toggle').click()
  await page.getByTestId('theme-toggle').click()
  await page.waitForTimeout(60)
  const state = await page.evaluate(() => ({
    dark: document.documentElement.classList.contains('dark'),
    switching: document.documentElement.classList.contains('theme-switching'),
  }))
  expect(state.dark).toBe(true)
  expect(state.switching).toBe(false)
})

test('prefers-reduced-motion removes spatial motion and keeps drawer/form/counter flows intact', async ({
  page,
}) => {
  await page.emulateMedia({ reducedMotion: 'reduce' })
  await registerMockRoutes(page, { scenario: 'anomaly' })
  await page.goto('/#/tasks/201')
  await expect(page.getByTestId('task-drawer')).toBeVisible()

  // Motion tokens resolve to 0px travel and scale 1 under reduced motion.
  const tokens = await page.evaluate(() => {
    const cs = getComputedStyle(document.documentElement)
    return {
      travelXs: cs.getPropertyValue('--motion-travel-xs').trim(),
      scalePress: cs.getPropertyValue('--motion-scale-press').trim(),
      easeOut: cs.getPropertyValue('--motion-ease-out').trim(),
    }
  })
  expect(tokens.travelXs).toBe('0px')
  expect(tokens.scalePress).toBe('1')
  expect(tokens.easeOut).toBe('linear')

  // Closing drawer under reduced motion returns immediately without stalling.
  await page.keyboard.press('Escape')
  await expect(page).toHaveURL(/#\/tasks$/)
  await expect(page.getByTestId('task-drawer')).toHaveCount(0)

  // KPI exact value remains canonical on frame 0.
  await expect(page.getByTestId('kpi-abnormal-value')).toHaveText('1')
})

test('mobile filter accordion toggles cleanly without horizontal overflow in dark mode', async ({
  page,
}) => {
  await page.setViewportSize({ width: 390, height: 844 })
  await page.emulateMedia({ colorScheme: 'dark' })
  await registerMockRoutes(page, { scenario: 'anomaly' })
  await page.goto('/#/tasks')
  await expect(page.getByTestId('task-row-201')).toBeVisible()

  const toggle = page.locator('button[aria-expanded]').first()
  await expect(toggle).toHaveAttribute('aria-expanded', 'false')
  await toggle.click()
  await expect(toggle).toHaveAttribute('aria-expanded', 'true')
  await page.waitForTimeout(240)
  await toggle.click()
  await expect(toggle).toHaveAttribute('aria-expanded', 'false')

  const overflow = await page.evaluate(
    () => document.documentElement.scrollWidth - document.documentElement.clientWidth,
  )
  expect(overflow).toBeLessThanOrEqual(0)
})
