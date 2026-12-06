// Shared GPU-composited micro-interaction helpers.
// All helpers respect prefers-reduced-motion, never mutate DOM text (so exact-text
// assertions stay frame-0 true), and cancel any in-flight animation cleanly.
import { useEffect, useRef } from 'react'

export const EASE_OUT_APPLE = 'cubic-bezier(0.22, 1, 0.36, 1)'

export function prefersReducedMotion(): boolean {
  return (
    typeof window !== 'undefined' &&
    typeof window.matchMedia === 'function' &&
    window.matchMedia('(prefers-reduced-motion: reduce)').matches
  )
}

/**
 * Attaches an interruptible GPU tick (translate3d + opacity) whenever a numeric
 * counter changes AFTER initial hydration. DOM text is always the final value on frame 0.
 */
export function useValuePulse<T extends number | string>(value: T, enabled = true) {
  const ref = useRef<HTMLElement | null>(null)
  const prevRef = useRef<T | null>(null)
  const animRef = useRef<Animation | null>(null)

  useEffect(() => {
    if (!enabled) {
      prevRef.current = null
      return
    }
    const prev = prevRef.current
    prevRef.current = value
    if (prev === null || prev === value) return

    const el = ref.current
    if (!el || typeof el.animate !== 'function') return

    animRef.current?.cancel()

    if (prefersReducedMotion()) {
      animRef.current = el.animate([{ opacity: 0.65 }, { opacity: 1 }], {
        duration: 80,
        easing: 'linear',
        fill: 'none',
      })
      return
    }

    const prevNum = typeof prev === 'number' ? prev : Number(prev)
    const nextNum = typeof value === 'number' ? value : Number(value)
    const goingDown = Number.isFinite(prevNum) && Number.isFinite(nextNum) && nextNum < prevNum
    const yOffset = goingDown ? -4 : 4

    animRef.current = el.animate(
      [
        { opacity: 0.45, transform: `translate3d(0, ${yOffset}px, 0)` },
        { opacity: 1, transform: 'translate3d(0, 0, 0)' },
      ],
      {
        duration: 160,
        easing: EASE_OUT_APPLE,
        fill: 'none',
      },
    )
  }, [value, enabled])

  useEffect(
    () => () => {
      animRef.current?.cancel()
    },
    [],
  )

  return ref
}

const activeShakes = new WeakMap<HTMLElement, Animation>()

/**
 * Restrained 2-cycle horizontal micro-shake on invalid form submit.
 * No-op under prefers-reduced-motion or environments without WAAPI.
 */
export function shakeElement(el: HTMLElement | null) {
  if (!el || prefersReducedMotion() || typeof el.animate !== 'function') return
  activeShakes.get(el)?.cancel()
  const anim = el.animate(
    [
      { transform: 'translate3d(0, 0, 0)' },
      { transform: 'translate3d(-4px, 0, 0)' },
      { transform: 'translate3d(4px, 0, 0)' },
      { transform: 'translate3d(-2px, 0, 0)' },
      { transform: 'translate3d(2px, 0, 0)' },
      { transform: 'translate3d(0, 0, 0)' },
    ],
    {
      duration: 240,
      easing: EASE_OUT_APPLE,
      fill: 'none',
    },
  )
  activeShakes.set(el, anim)
}
