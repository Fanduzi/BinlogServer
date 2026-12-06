import {
  createContext,
  useCallback,
  useContext,
  useEffect,
  useMemo,
  useState,
  type ReactNode,
} from 'react'

export type ThemeMode = 'system' | 'light' | 'dark'
export type ResolvedTheme = 'light' | 'dark'

const THEME_KEY = 'binlog_console_theme'

export function readStoredTheme(): ThemeMode {
  try {
    const raw = localStorage.getItem(THEME_KEY)
    if (raw === 'light' || raw === 'dark' || raw === 'system') return raw
  } catch {
    // ignore storage failures
  }
  return 'system'
}

function prefersDark(): boolean {
  return (
    typeof window !== 'undefined' &&
    typeof window.matchMedia === 'function' &&
    window.matchMedia('(prefers-color-scheme: dark)').matches
  )
}

export function resolveTheme(mode: ThemeMode, systemDark = prefersDark()): ResolvedTheme {
  if (mode === 'light' || mode === 'dark') return mode
  return systemDark ? 'dark' : 'light'
}

let themeSwitchRaf = 0

function applyThemeToDom(resolved: ResolvedTheme) {
  if (typeof document === 'undefined') return
  const root = document.documentElement
  const wantDark = resolved === 'dark'
  const changed = root.classList.contains('dark') !== wantDark

  if (changed) {
    if (themeSwitchRaf && typeof cancelAnimationFrame === 'function') {
      cancelAnimationFrame(themeSwitchRaf)
      themeSwitchRaf = 0
    }
    // Lock all surface transitions for 1 frame so light/dark swap lands atomically without muddy half-flashes.
    root.classList.add('theme-switching')
  }

  root.classList.toggle('dark', wantDark)
  root.style.colorScheme = resolved

  if (changed) {
    void root.offsetHeight
    if (typeof requestAnimationFrame === 'function') {
      themeSwitchRaf = requestAnimationFrame(() => {
        root.classList.remove('theme-switching')
        themeSwitchRaf = 0
      })
    } else {
      root.classList.remove('theme-switching')
    }
  }
}

interface ThemeValue {
  theme: ThemeMode
  resolvedTheme: ResolvedTheme
  setTheme: (next: ThemeMode) => void
  cycleTheme: () => void
}

const ThemeContext = createContext<ThemeValue | null>(null)

const CYCLE_ORDER: ThemeMode[] = ['system', 'light', 'dark']

export function ThemeProvider({ children }: { children: ReactNode }) {
  const [theme, setThemeState] = useState<ThemeMode>(readStoredTheme)
  const [systemDark, setSystemDark] = useState<boolean>(prefersDark)
  const resolvedTheme = resolveTheme(theme, systemDark)

  useEffect(() => {
    applyThemeToDom(resolvedTheme)
  }, [resolvedTheme])

  useEffect(() => {
    if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') return
    const mql = window.matchMedia('(prefers-color-scheme: dark)')
    const onChange = (e: MediaQueryListEvent) => setSystemDark(e.matches)
    mql.addEventListener('change', onChange)
    return () => mql.removeEventListener('change', onChange)
  }, [])

  useEffect(() => {
    const onStorage = (e: StorageEvent) => {
      if (e.key === THEME_KEY) setThemeState(readStoredTheme())
    }
    window.addEventListener('storage', onStorage)
    return () => window.removeEventListener('storage', onStorage)
  }, [])

  const setTheme = useCallback((next: ThemeMode) => {
    setThemeState(next)
    try {
      localStorage.setItem(THEME_KEY, next)
    } catch {
      // ignore
    }
  }, [])

  const cycleTheme = useCallback(() => {
    setThemeState((prev) => {
      const next = CYCLE_ORDER[(CYCLE_ORDER.indexOf(prev) + 1) % CYCLE_ORDER.length]
      try {
        localStorage.setItem(THEME_KEY, next)
      } catch {
        // ignore
      }
      return next
    })
  }, [])

  const value = useMemo(
    () => ({ theme, resolvedTheme, setTheme, cycleTheme }),
    [theme, resolvedTheme, setTheme, cycleTheme],
  )

  return <ThemeContext.Provider value={value}>{children}</ThemeContext.Provider>
}

export function useTheme() {
  const ctx = useContext(ThemeContext)
  if (!ctx) throw new Error('useTheme must be used inside ThemeProvider')
  return ctx
}
