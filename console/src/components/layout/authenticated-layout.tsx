// App shell: sidebar, header, auth banner, command palette, settings and the
// task form dialog. A 401 from any API call opens settings with the re-auth
// banner, as useAuth.js does.
import { useEffect, useRef, useState } from 'react'
import { Outlet, useRouterState } from '@tanstack/react-router'
import { TriangleAlert } from 'lucide-react'
import { toast } from 'sonner'
import { CommandPalette } from '@/components/command-palette'
import { SettingsDialog } from '@/components/settings-dialog'
import { SidebarInset, SidebarProvider } from '@/components/ui/sidebar'
import { useObservation } from '@/context/observation'
import {
  announceAuthRestored,
  AUTH_REQUIRED_EVENT,
  isAuthDialogPending,
  resetAuthDialogShown,
} from '@/lib/api'
import { setAuthToken } from '@/lib/auth'
import { useI18n } from '@/lib/i18n'
import { EASE_OUT_APPLE, prefersReducedMotion } from '@/lib/motion'
import { BatchCreateProvider } from '@/features/batch-create/batch-create-dialog'
import { TaskFormProvider } from '@/features/task-form/task-form-dialog'
import { ShellMetricGrid } from '@/features/tasks/metric-grid'
import { AppSidebar } from './app-sidebar'
import { Header } from './header'

function topViewKey(pathname: string): string {
  if (pathname.startsWith('/tasks')) return 'tasks'
  if (pathname.startsWith('/sources')) return 'sources'
  if (pathname.startsWith('/workers')) return 'workers'
  if (pathname.startsWith('/alerts')) return 'alerts'
  return 'overview'
}

export function AuthenticatedLayout() {
  const { t, changeLocale } = useI18n()
  const { refresh } = useObservation()
  const pathname = useRouterState({ select: (s) => s.location.pathname })
  const viewKey = topViewKey(pathname)
  const outletWrapRef = useRef<HTMLDivElement>(null)
  const prevViewKeyRef = useRef(viewKey)

  useEffect(() => {
    if (prevViewKeyRef.current === viewKey) return
    prevViewKeyRef.current = viewKey
    const el = outletWrapRef.current
    if (!el || typeof el.animate !== 'function') return
    if (prefersReducedMotion()) return
    const anim = el.animate([{ opacity: 0.01 }, { opacity: 1 }], {
      duration: 120,
      easing: EASE_OUT_APPLE,
      fill: 'none',
    })
    return () => anim.cancel()
  }, [viewKey])
  const [settingsOpen, setSettingsOpen] = useState(false)
  const [commandOpen, setCommandOpen] = useState(false)
  const [needsReauth, setNeedsReauth] = useState(false)
  const tRef = useRef(t)
  tRef.current = t

  useEffect(() => {
    const onAuthRequired = () => {
      setNeedsReauth(true)
      setSettingsOpen(true)
    }
    window.addEventListener(AUTH_REQUIRED_EVENT, onAuthRequired)
    if (isAuthDialogPending()) onAuthRequired()
    return () => window.removeEventListener(AUTH_REQUIRED_EVENT, onAuthRequired)
  }, [])

  return (
    <TaskFormProvider>
      <BatchCreateProvider>
        <SidebarProvider>
          <AppSidebar onCommandOpen={() => setCommandOpen(true)} />
          <SidebarInset className='min-w-0'>
            <Header
              onSettings={() => setSettingsOpen(true)}
              onCommandOpen={() => setCommandOpen(true)}
            />
            <main className='flex min-w-0 flex-1 flex-col gap-4 p-4'>
              <ShellMetricGrid />
              {needsReauth && (
                <div
                  role='alert'
                  data-testid='auth-required-banner'
                  className='motion-surface-in border-destructive/40 bg-destructive/10 text-destructive flex items-start gap-2.5 rounded-lg border p-3 text-sm'
                >
                  <TriangleAlert className='mt-0.5 size-4 shrink-0' />
                  <div>
                    <p className='font-medium'>{t('auth.reauthRequired')}</p>
                    <p>{t('auth.tokenExpired')}</p>
                  </div>
                </div>
              )}
              <div ref={outletWrapRef} className='flex min-w-0 flex-1 flex-col'>
                <Outlet />
              </div>
            </main>
          </SidebarInset>
          <CommandPalette
            open={commandOpen}
            onOpenChange={setCommandOpen}
            onOpenSettings={() => setSettingsOpen(true)}
          />
          <SettingsDialog
            open={settingsOpen}
            onOpenChange={setSettingsOpen}
            onLocaleChange={(locale) => {
              changeLocale(locale)
            }}
            onSave={(token) => {
              setAuthToken(token)
              setSettingsOpen(false)
              setNeedsReauth(false)
              resetAuthDialogShown()
              toast.success(tRef.current('msg.settingsSaved'))
              void refresh()
              announceAuthRestored()
            }}
          />
        </SidebarProvider>
      </BatchCreateProvider>
    </TaskFormProvider>
  )
}
