import { expect, test } from '@playwright/test'
import { registerMockRoutes } from './fixtures/mock-routes'

test('task drawer plays slide-out on close, ignores actions while exiting, and cancels close if switched mid-exit', async ({
  page,
}) => {
  let stopCalls = 0
  await registerMockRoutes(page, { scenario: 'anomaly' })
  await page.route('**/api/tasks/201/stop', async (route) => {
    stopCalls += 1
    await route.fallback()
  })

  await page.goto('/#/tasks/201')
  const drawer = page.getByTestId('task-drawer')
  await expect(drawer).toBeVisible()
  await expect(drawer).toContainText('task-abnormal')

  // Focus Stop, press Escape to dismiss, then immediately press Enter before exit finishes:
  // the exiting drawer must be inert and MUST NOT send POST /stop.
  const stopBtn = page.getByTestId('task-action-stop')
  await stopBtn.focus()
  await page.keyboard.press('Escape')
  await page.keyboard.press('Enter')
  await expect(page).toHaveURL(/#\/tasks$/)
  await expect(drawer).toHaveCount(0)
  await expect(page.locator('[data-slot="sheet-overlay"]')).toHaveCount(0)
  expect(stopCalls).toBe(0)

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

test('interrupting drawer mid-entry reverses smoothly without snapping to fully-open position', async ({
  page,
}) => {
  await page.setViewportSize({ width: 1440, height: 900 })
  await registerMockRoutes(page, { scenario: 'anomaly' })
  await page.goto('/#/tasks')
  await expect(page.getByTestId('task-row-201')).toBeVisible()

  const drawer = page.getByTestId('task-drawer')
  // Wait inside the page's rAF loop until the drawer is mid-slide, then dispatch Escape and
  // sample consecutive frames: it must reverse from its mid-flight position without snapping
  // to its fully-open resting edge (~520px).
  const sample = await page.evaluate(
    () =>
      new Promise<{ atEsc: number; restingX: number; frames: number[] }>((resolve) => {
        const row = document.querySelector<HTMLElement>('[data-testid="task-row-201"]')
        row?.click()
        let tries = 0
        const waitMidSlide = () => {
          const el = document.querySelector<HTMLElement>('[data-testid="task-drawer"]')
          if (el) {
            const rect = el.getBoundingClientRect()
            const restingX = window.innerWidth - rect.width
            if ((rect.x > restingX + 180 && rect.x < window.innerWidth - 120) || ++tries > 40) {
              const atEsc = rect.x
              document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }))
              const frames: number[] = []
              const capture = () => {
                const cur = document.querySelector('[data-testid="task-drawer"]')
                frames.push(cur ? cur.getBoundingClientRect().x : window.innerWidth)
                if (frames.length < 8) {
                  requestAnimationFrame(capture)
                } else {
                  resolve({ atEsc, restingX, frames })
                }
              }
              requestAnimationFrame(capture)
              return
            }
          } else if (++tries > 40) {
            resolve({ atEsc: 0, restingX: 0, frames: [] })
            return
          }
          requestAnimationFrame(waitMidSlide)
        }
        requestAnimationFrame(waitMidSlide)
      }),
  )
  // Drawer was genuinely mid-slide and reversed back toward the right edge without snapping to restingX.
  expect(sample.atEsc).toBeGreaterThan(sample.restingX + 140)
  expect(sample.atEsc).toBeLessThan(1360)
  const deepestX = Math.min(...sample.frames)
  expect(deepestX).toBeGreaterThan(sample.restingX + 80)
  expect(sample.frames[sample.frames.length - 1]).toBeGreaterThan(sample.atEsc)
  await expect(page).toHaveURL(/#\/tasks$/)
  await expect(drawer).toHaveCount(0)
})

test('task drawer drag-resize tracks pointer 1:1 without lag, cleans up across breakpoint, and persists width', async ({
  page,
}) => {
  await page.setViewportSize({ width: 1440, height: 900 })
  await registerMockRoutes(page, { scenario: 'anomaly' })
  await page.goto('/#/tasks/201')
  const drawer = page.getByTestId('task-drawer')
  const handle = page.getByTestId('sheet-resize-handle')
  await expect(drawer).toBeVisible()
  await expect(handle).toBeVisible()
  await handle.hover()

  const beforeBox = await drawer.boundingBox()
  const handleBox = await handle.boundingBox()
  expect(beforeBox).not.toBeNull()
  expect(handleBox).not.toBeNull()

  const startX = handleBox!.x + handleBox!.width / 2
  const startY = handleBox!.y + handleBox!.height / 2
  const delta = 120

  await page.mouse.move(startX, startY)
  await page.mouse.down()
  await expect(drawer).toHaveAttribute('data-resizing', 'true')
  await page.mouse.move(startX - delta, startY, { steps: 10 })
  await page.mouse.up()

  // Width must match target immediately on release (zero 280ms transition trail).
  const immediateBox = await drawer.boundingBox()
  expect(Math.abs(immediateBox!.width - (beforeBox!.width + delta))).toBeLessThanOrEqual(4)
  await expect(drawer).not.toHaveAttribute('data-resizing', 'true')
  expect(await page.evaluate(() => document.documentElement.style.cursor)).toBe('')

  // Persisted width survives reload.
  await page.reload()
  await expect(drawer).toBeVisible()
  await page.waitForTimeout(320)
  const reloadedBox = await drawer.boundingBox()
  expect(Math.abs(reloadedBox!.width - (beforeBox!.width + delta))).toBeLessThanOrEqual(4)

  // Crossing below desktop breakpoint (<1024px) mid-drag cleans up drag lock immediately.
  const h2 = await handle.boundingBox()
  await page.mouse.move(h2!.x + h2!.width / 2, h2!.y + h2!.height / 2)
  await page.mouse.down()
  await expect(drawer).toHaveAttribute('data-resizing', 'true')
  const draggingDocStyles = await page.evaluate(() => ({
    cursor: document.documentElement.style.cursor,
    userSelect:
      document.documentElement.style.getPropertyValue('user-select') ||
      document.documentElement.style.getPropertyValue('-webkit-user-select'),
  }))
  expect(draggingDocStyles).toEqual({ cursor: 'col-resize', userSelect: 'none' })
  await page.setViewportSize({ width: 800, height: 800 })
  await expect(drawer).not.toHaveAttribute('data-resizing', 'true')
  const docStyles = await page.evaluate(() => ({
    cursor: document.documentElement.style.cursor,
    userSelect: document.documentElement.style.getPropertyValue('user-select'),
    webkitUserSelect: document.documentElement.style.getPropertyValue('-webkit-user-select'),
  }))
  expect(docStyles).toEqual({ cursor: '', userSelect: '', webkitUserSelect: '' })
  await page.mouse.up()
})

test('rapid interruptible Command Palette toggles never snap backdrop or leave stuck overlays', async ({
  page,
}) => {
  const errors: string[] = []
  page.on('pageerror', (e) => errors.push(String(e)))
  await registerMockRoutes(page, { scenario: 'anomaly' })
  await page.goto('/#/tasks')
  await expect(page.getByTestId('task-row-201')).toBeVisible()

  // Interrupting Command Palette mid-entry must reverse overlay opacity rather than flashing to 1.
  const overlaySample = await page.evaluate(
    () =>
      new Promise<{ atEsc: number; frames: number[] }>((resolve) => {
        window.dispatchEvent(
          new KeyboardEvent('keydown', { key: 'k', ctrlKey: true, bubbles: true }),
        )
        let tries = 0
        const waitMidEntry = () => {
          const ov = document.querySelector('[data-slot="dialog-overlay"]')
          const op = ov ? parseFloat(getComputedStyle(ov).opacity) : 0
          if ((op > 0.05 && op < 0.92) || ++tries > 30) {
            document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }))
            const frames: number[] = []
            const capture = () => {
              const ov2 = document.querySelector('[data-slot="dialog-overlay"]')
              frames.push(ov2 ? parseFloat(getComputedStyle(ov2).opacity) : 0)
              if (frames.length < 6) {
                requestAnimationFrame(capture)
              } else {
                resolve({ atEsc: op, frames })
              }
            }
            requestAnimationFrame(capture)
            return
          }
          requestAnimationFrame(waitMidEntry)
        }
        requestAnimationFrame(waitMidEntry)
      }),
  )
  expect(overlaySample.atEsc).toBeGreaterThan(0.05)
  expect(overlaySample.atEsc).toBeLessThan(0.95)
  expect(Math.max(...overlaySample.frames)).toBeLessThan(0.99)
  expect(overlaySample.frames[overlaySample.frames.length - 1]).toBeLessThan(overlaySample.atEsc)
  await expect(page.getByTestId('command-palette')).toHaveCount(0)

  // Triggering a real light->dark theme change from Command Palette must keep its exit fade
  // (not snap opacity to 0 on frame 1 when .theme-switching locks surface colors).
  await page.getByTestId('theme-toggle').click() // system -> light
  await page.evaluate(() => {
    window.dispatchEvent(new KeyboardEvent('keydown', { key: 'k', ctrlKey: true, bubbles: true }))
  })
  await expect(page.getByTestId('command-palette')).toBeVisible()
  await page.waitForTimeout(200)
  await page.getByTestId('command-palette-input').fill('theme')
  await expect(page.locator('#cmd-opt-act-theme')).toBeVisible()
  const themeExit = await page.evaluate(
    () =>
      new Promise<{ samples: number[]; dark: boolean }>((resolve) => {
        const opt = document.querySelector<HTMLButtonElement>('#cmd-opt-act-theme')
        opt?.click()
        const samples: number[] = []
        const tick = () => {
          const dlg = document.querySelector('[data-testid="command-palette"]')
          samples.push(dlg ? parseFloat(getComputedStyle(dlg).opacity) : 0)
          if (samples.length < 5) {
            requestAnimationFrame(tick)
          } else {
            resolve({ samples, dark: document.documentElement.classList.contains('dark') })
          }
        }
        requestAnimationFrame(tick)
      }),
  )
  expect(themeExit.dark).toBe(true)
  expect(themeExit.samples.some((op) => op > 0.05 && op < 0.99)).toBe(true)
  await expect(page.getByTestId('command-palette')).toHaveCount(0)

  for (let i = 0; i < 6; i++) {
    await page.evaluate(() => {
      window.dispatchEvent(new KeyboardEvent('keydown', { key: 'k', ctrlKey: true, bubbles: true }))
    })
    await page.waitForTimeout(45)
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

test('closed selects inside open dialog keep unrotated chevron until opened', async ({ page }) => {
  await registerMockRoutes(page, { scenario: 'healthy' })
  await page.goto('/#/tasks')
  await page.getByTestId('create-task').click()
  await expect(page.getByTestId('task-form')).toBeVisible()

  const getChevronRotate = (testid: string) =>
    page.getByTestId(testid).evaluate((el) => {
      const svg = el.querySelector('svg')
      return svg ? getComputedStyle(svg).rotate : ''
    })

  expect(await getChevronRotate('task-form-flavor')).toBe('none')
  expect(await getChevronRotate('task-form-start-mode')).toBe('none')

  await page.getByTestId('task-form-flavor').click()
  await expect(page.getByTestId('task-form-flavor')).toHaveAttribute('data-state', 'open')
  await page.waitForTimeout(200)
  expect(await getChevronRotate('task-form-flavor')).toBe('180deg')
  expect(await getChevronRotate('task-form-start-mode')).toBe('none')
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

test('prefers-reduced-motion zeroes spatial transitions, preserves toast offsets, and keeps flows intact', async ({
  page,
}) => {
  await page.emulateMedia({ reducedMotion: 'reduce' })
  await registerMockRoutes(page, { scenario: 'anomaly' })
  await page.goto('/#/tasks/201')
  await expect(page.getByTestId('task-drawer')).toBeVisible()

  // Motion tokens zero all spatial durations while preserving calm opacity crossfades.
  const tokens = await page.evaluate(() => {
    const cs = getComputedStyle(document.documentElement)
    return {
      travelXs: cs.getPropertyValue('--motion-travel-xs').trim(),
      scalePress: cs.getPropertyValue('--motion-scale-press').trim(),
      easeOut: cs.getPropertyValue('--motion-ease-out').trim(),
      fastDur: cs.getPropertyValue('--motion-duration-fast').trim(),
      normalDur: cs.getPropertyValue('--motion-duration-normal').trim(),
    }
  })
  expect(tokens.travelXs).toBe('0px')
  expect(tokens.scalePress).toBe('1')
  expect(tokens.easeOut).toBe('linear')
  expect(parseFloat(tokens.fastDur)).toBeLessThanOrEqual(0.01)
  expect(parseFloat(tokens.normalDur)).toBeLessThanOrEqual(0.01)

  // Closing drawer under reduced motion returns immediately without stalling.
  await page.keyboard.press('Escape')
  await expect(page).toHaveURL(/#\/tasks$/)
  await expect(page.getByTestId('task-drawer')).toHaveCount(0)

  // Rendered spatial transition durations on mobile filter chevron & panel are <= 1ms.
  const chevronDur = await page
    .locator('button[aria-expanded] svg')
    .first()
    .evaluate((el) => {
      return parseFloat(getComputedStyle(el).transitionDuration)
    })
  expect(chevronDur).toBeLessThanOrEqual(0.001)

  // KPI exact value remains canonical on frame 0.
  await expect(page.getByTestId('kpi-abnormal-value')).toHaveText('1')

  // Invalid form submit under reduced motion shows inline error without shaking,
  // and triggering two error toasts preserves Sonner's stack offsets when hovered/expanded.
  await page.getByTestId('create-task').click()
  await expect(page.getByTestId('task-form')).toBeVisible()
  await page.getByTestId('task-form-submit').click()
  await page.getByTestId('task-form-submit').click()
  await expect(page.getByTestId('task-form').locator('[role="alert"]').first()).toBeVisible()
  const toasts = page.locator('[data-sonner-toast]')
  await expect(toasts).toHaveCount(2)
  await page.keyboard.press('Escape')
  await expect(page.getByTestId('task-form')).toHaveCount(0)
  await toasts.first().hover()
  await page.waitForTimeout(80)
  const boxes = await toasts.evaluateAll((els) => els.map((e) => e.getBoundingClientRect().top))
  expect(Math.abs(boxes[0] - boxes[1])).toBeGreaterThan(20)
})

test('mobile filter accordion opens and focuses search on / shortcut without overflow in dark mode', async ({
  page,
}) => {
  await page.setViewportSize({ width: 390, height: 844 })
  await page.emulateMedia({ colorScheme: 'dark' })
  await registerMockRoutes(page, { scenario: 'anomaly' })
  await page.goto('/#/tasks')
  await expect(page.getByTestId('task-row-201')).toBeVisible()

  const toggle = page.locator('button[aria-expanded]').first()
  await expect(toggle).toHaveAttribute('aria-expanded', 'false')

  // Pressing '/' on mobile must expand the filter panel AND focus the search input.
  await page.keyboard.press('/')
  await expect(toggle).toHaveAttribute('aria-expanded', 'true')
  await expect(page.locator('input[placeholder="按当前页任务 ID/名称搜索"]')).toBeFocused()

  await toggle.click()
  await expect(toggle).toHaveAttribute('aria-expanded', 'false')

  const overflow = await page.evaluate(
    () => document.documentElement.scrollWidth - document.documentElement.clientWidth,
  )
  expect(overflow).toBeLessThanOrEqual(0)
})
