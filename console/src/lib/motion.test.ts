import { afterEach, describe, expect, it, vi } from 'vitest'
import { prefersReducedMotion, shakeElement } from './motion'

describe('motion helpers', () => {
  afterEach(() => {
    vi.unstubAllGlobals()
  })

  it('prefersReducedMotion handles SSR and matchMedia states safely', () => {
    expect(prefersReducedMotion()).toBe(false)

    vi.stubGlobal('window', {
      matchMedia: vi.fn().mockReturnValue({ matches: true }),
    })
    expect(prefersReducedMotion()).toBe(true)

    vi.stubGlobal('window', {
      matchMedia: vi.fn().mockReturnValue({ matches: false }),
    })
    expect(prefersReducedMotion()).toBe(false)
  })

  it('shakeElement skips animation when prefers-reduced-motion is active and cancels prior shakes', () => {
    const cancel = vi.fn()
    const animate = vi.fn().mockReturnValue({ cancel })
    const el = { animate } as unknown as HTMLElement

    vi.stubGlobal('window', {
      matchMedia: vi.fn().mockReturnValue({ matches: true }),
    })
    shakeElement(el)
    expect(animate).not.toHaveBeenCalled()

    vi.stubGlobal('window', {
      matchMedia: vi.fn().mockReturnValue({ matches: false }),
    })
    shakeElement(el)
    expect(animate).toHaveBeenCalledTimes(1)

    // Re-triggering cancels any active shake cleanly before starting the next.
    shakeElement(el)
    expect(cancel).toHaveBeenCalledTimes(1)
    expect(animate).toHaveBeenCalledTimes(2)
  })
})
