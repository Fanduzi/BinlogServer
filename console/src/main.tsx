import { StrictMode } from 'react'
import { createRoot } from 'react-dom/client'
import { RouterProvider, createHashHistory, createRouter } from '@tanstack/react-router'
import { Toaster } from '@/components/ui/sonner'
import { TooltipProvider } from '@/components/ui/tooltip'
import { ObservationProvider } from '@/context/observation'
import { TaskFilterProvider } from '@/features/tasks/filter-context'
import { SourceLookupProvider } from '@/features/sources/lookup-context'
import { TaskObservationSync } from '@/features/tasks/sync'
import { I18nProvider } from '@/lib/i18n'
import { ThemeProvider } from '@/lib/theme'
import { routeTree } from './routeTree.gen'
import './styles/index.css'

// Hash history keeps the Vue console's deep links (#/tasks, #/alerts, ...).
const router = createRouter({ routeTree, history: createHashHistory() })

declare module '@tanstack/react-router' {
  interface Register {
    router: typeof router
  }
}

createRoot(document.getElementById('root')!).render(
  <StrictMode>
    <ThemeProvider>
      <I18nProvider>
        <TooltipProvider>
          <ObservationProvider>
            <TaskFilterProvider>
              <SourceLookupProvider>
                <TaskObservationSync />
                <RouterProvider router={router} />
              </SourceLookupProvider>
            </TaskFilterProvider>
          </ObservationProvider>
        </TooltipProvider>
        <Toaster richColors position='top-right' offset={{ top: 64 }} />
      </I18nProvider>
    </ThemeProvider>
  </StrictMode>,
)
