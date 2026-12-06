import { useEffect, useState } from 'react'
import { useRouterState } from '@tanstack/react-router'
import { Layers, Monitor, Moon, Plus, RotateCw, Search, Settings, Sun } from 'lucide-react'
import { Button } from '@/components/ui/button'
import { Separator } from '@/components/ui/separator'
import { SidebarTrigger } from '@/components/ui/sidebar'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'
import { useObservation } from '@/context/observation'
import { useBatchCreate } from '@/features/batch-create/batch-create-dialog'
import { useTaskForm } from '@/features/task-form/task-form-dialog'
import { formatTs } from '@/features/tasks/format'
import { useI18n } from '@/lib/i18n'
import { useTheme } from '@/lib/theme'
import { formatFreshness } from '@/lib/time'
import { cn } from '@/lib/utils'

function currentViewKey(pathname: string): string {
  if (pathname.startsWith('/tasks')) return 'nav.tasks'
  if (pathname.startsWith('/sources')) return 'nav.sources'
  if (pathname.startsWith('/workers')) return 'nav.workers'
  if (pathname.startsWith('/alerts')) return 'nav.alerts'
  return 'nav.overview'
}

export function Header({
  onSettings,
  onCommandOpen,
}: {
  onSettings: () => void
  onCommandOpen: () => void
}) {
  const { t, locale } = useI18n()
  const { theme, cycleTheme } = useTheme()
  const { loading, refresh, lastUpdatedAt, lastSyncFailed, autoRefresh, setAutoRefresh } =
    useObservation()
  const { openCreate } = useTaskForm()
  const { openBatchCreate } = useBatchCreate()
  const pathname = useRouterState({ select: (s) => s.location.pathname })
  const [nowMs, setNowMs] = useState(() => Date.now())

  useEffect(() => {
    if (!lastUpdatedAt) return
    const id = window.setInterval(() => setNowMs(Date.now()), 5_000)
    return () => window.clearInterval(id)
  }, [lastUpdatedAt])

  const ThemeIcon = theme === 'dark' ? Moon : theme === 'light' ? Sun : Monitor
  const themeLabel = t(`theme.${theme}`)
  const freshnessLabel =
    loading && !lastUpdatedAt
      ? t('freshness.syncing')
      : lastSyncFailed
        ? t('freshness.failed')
        : formatFreshness(t, lastUpdatedAt, nowMs)
  const exactUpdated = lastUpdatedAt
    ? formatTs(locale, new Date(lastUpdatedAt).toISOString())
    : '--'

  return (
    <header className='bg-background/90 sticky top-0 z-10 flex h-14 shrink-0 items-center gap-2 border-b px-4 backdrop-blur-sm sm:gap-2.5'>
      <SidebarTrigger className='-ml-1' />
      <Separator orientation='vertical' className='h-5' />
      <div className='min-w-0 flex-1'>
        <div className='flex min-w-0 items-baseline gap-2'>
          <h1
            key={currentViewKey(pathname)}
            className='motion-view-in shrink-0 truncate text-sm font-semibold sm:text-base'
          >
            {t(currentViewKey(pathname))}
          </h1>
          <span className='text-muted-foreground hidden truncate text-xs xl:inline'>
            {t('app.title')}
          </span>
        </div>
      </div>

      <Button
        variant='outline'
        size='sm'
        data-testid='command-palette-trigger'
        className='text-muted-foreground hidden h-8 gap-2 px-2.5 font-normal lg:inline-flex'
        onClick={onCommandOpen}
      >
        <Search className='size-3.5' />
        <span className='text-xs'>{t('command.trigger')}</span>
        <kbd className='bg-muted text-muted-foreground rounded border px-1 py-0.5 font-mono text-[10px]'>
          ⌘K
        </kbd>
      </Button>

      <div className='bg-card inline-flex h-8 shrink-0 items-center rounded-md border shadow-xs'>
        <Tooltip>
          <TooltipTrigger asChild>
            <button
              type='button'
              data-testid='auto-refresh-toggle'
              aria-pressed={autoRefresh}
              onClick={() => setAutoRefresh(!autoRefresh)}
              className={cn(
                'hover:bg-accent duration-instant ease-out-apple hidden h-full items-center gap-1.5 rounded-l-md border-r px-2.5 text-xs transition-colors sm:inline-flex',
                lastSyncFailed ? 'text-destructive' : 'text-muted-foreground hover:text-foreground',
              )}
            >
              <span
                className={cn(
                  'duration-fast ease-out-apple size-1.5 rounded-full transition-colors',
                  lastSyncFailed
                    ? 'bg-destructive'
                    : autoRefresh
                      ? cn('bg-emerald-500', loading && 'motion-live-dot')
                      : 'bg-muted-foreground/40',
                )}
              />
              <span className='tabular-nums'>{freshnessLabel}</span>
            </button>
          </TooltipTrigger>
          <TooltipContent className='max-w-xs'>
            <p>{autoRefresh ? t('freshness.autoOn') : t('freshness.autoOff')}</p>
            {lastUpdatedAt > 0 && (
              <p className='opacity-80'>{t('freshness.lastUpdated', { time: exactUpdated })}</p>
            )}
          </TooltipContent>
        </Tooltip>
        <Tooltip>
          <TooltipTrigger asChild>
            <button
              type='button'
              aria-label={t('btn.refresh')}
              disabled={loading}
              onClick={() => void refresh()}
              className='hover:bg-accent duration-instant ease-out-apple inline-flex h-full items-center justify-center rounded-md px-2 text-xs font-medium transition-[background-color,color,opacity,scale] active:not-disabled:scale-(--motion-scale-press-icon) disabled:pointer-events-none disabled:opacity-50 sm:rounded-l-none'
            >
              <RotateCw className={cn('size-3.5', loading && 'animate-spin')} />
            </button>
          </TooltipTrigger>
          <TooltipContent>{t('btn.refresh')}</TooltipContent>
        </Tooltip>
      </div>

      <Button
        size='sm'
        className='h-8'
        data-testid='create-task'
        aria-label={t('btn.createTask')}
        onClick={() => openCreate()}
      >
        <Plus />
        <span className='hidden sm:inline'>{t('btn.createTask')}</span>
      </Button>

      <Button
        variant='outline'
        size='sm'
        className='h-8'
        data-testid='batch-create-open'
        aria-label={t('btn.batchCreate')}
        onClick={openBatchCreate}
      >
        <Layers />
        <span className='hidden md:inline'>{t('btn.batchCreate')}</span>
      </Button>

      <Tooltip>
        <TooltipTrigger asChild>
          <Button
            variant='outline'
            size='icon-sm'
            data-testid='theme-toggle'
            aria-label={t('theme.switchTooltip', { mode: themeLabel })}
            onClick={cycleTheme}
          >
            <span className='inline-grid size-4 place-items-center'>
              <ThemeIcon key={theme} className='motion-theme-icon-in size-4' />
            </span>
          </Button>
        </TooltipTrigger>
        <TooltipContent>{t('theme.switchTooltip', { mode: themeLabel })}</TooltipContent>
      </Tooltip>

      <Tooltip>
        <TooltipTrigger asChild>
          <Button
            variant='outline'
            size='icon-sm'
            aria-label={t('btn.settings')}
            onClick={onSettings}
          >
            <Settings className='size-4' />
          </Button>
        </TooltipTrigger>
        <TooltipContent>{t('btn.settings')}</TooltipContent>
      </Tooltip>
    </header>
  )
}
