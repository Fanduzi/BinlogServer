import { useEffect, useMemo, useRef, useState } from 'react'
import { useNavigate } from '@tanstack/react-router'
import {
  Bell,
  Database,
  Globe,
  Layers,
  LayoutGrid,
  Network,
  Plus,
  RefreshCw,
  RotateCw,
  Search,
  Settings,
  SunMoon,
  Table2,
} from 'lucide-react'
import { Dialog, DialogContent, DialogDescription, DialogTitle } from '@/components/ui/dialog'
import { useObservation } from '@/context/observation'
import { useBatchCreate } from '@/features/batch-create/batch-create-dialog'
import { useTaskForm } from '@/features/task-form/task-form-dialog'
import { useTaskFilter } from '@/features/tasks/filter-context'
import { defaultUiFilter } from '@/features/tasks/filter'
import { sourceLabel, stateLabel, stateTone } from '@/features/tasks/format'
import { ToneBadge } from '@/features/tasks/tone-badge'
import { useI18n } from '@/lib/i18n'
import { useTheme } from '@/lib/theme'
import { cn } from '@/lib/utils'

interface CommandEntry {
  id: string
  group: 'views' | 'tasks' | 'actions'
  label: string
  detail?: string
  badge?: { text: string; tone: ReturnType<typeof stateTone> }
  keywords: string
  icon: typeof LayoutGrid
  run: () => void
}

export function CommandPalette({
  open,
  onOpenChange,
  onOpenSettings,
}: {
  open: boolean
  onOpenChange: (open: boolean) => void
  onOpenSettings: () => void
}) {
  const { t, locale, changeLocale } = useI18n()
  const { cycleTheme } = useTheme()
  const navigate = useNavigate()
  const { dashboard, refresh, autoRefresh, setAutoRefresh } = useObservation()
  const { openCreate } = useTaskForm()
  const { openBatchCreate } = useBatchCreate()
  const { activeQuick, setActiveQuick, setFilter } = useTaskFilter()
  const [query, setQuery] = useState('')
  const [activeIndex, setActiveIndex] = useState(0)
  const inputRef = useRef<HTMLInputElement>(null)

  useEffect(() => {
    const onKeyDown = (e: KeyboardEvent) => {
      if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === 'k') {
        if (
          document.querySelector(
            '[data-slot="alert-dialog-content"], [data-dialog-pause-refresh="true"]',
          )
        ) {
          return
        }
        e.preventDefault()
        onOpenChange(!open)
      }
    }
    window.addEventListener('keydown', onKeyDown)
    return () => window.removeEventListener('keydown', onKeyDown)
  }, [open, onOpenChange])

  useEffect(() => {
    if (open) {
      setQuery('')
      setActiveIndex(0)
      requestAnimationFrame(() => inputRef.current?.focus())
    }
  }, [open])

  const entries = useMemo<CommandEntry[]>(() => {
    const closeAnd = (fn: () => void) => () => {
      onOpenChange(false)
      fn()
    }

    const views: CommandEntry[] = [
      {
        id: 'view-overview',
        group: 'views',
        label: t('nav.overview'),
        keywords: 'overview summary cluster 总览 集群',
        icon: LayoutGrid,
        run: closeAnd(() => void navigate({ to: '/overview' })),
      },
      {
        id: 'view-tasks',
        group: 'views',
        label: t('nav.tasks'),
        keywords: 'tasks list binlog 任务 列表',
        icon: Table2,
        run: closeAnd(() => {
          if (activeQuick === 'alert') {
            setActiveQuick('all')
            setFilter(defaultUiFilter)
          }
          void navigate({ to: '/tasks' })
        }),
      },
      {
        id: 'view-sources',
        group: 'views',
        label: t('nav.sources'),
        keywords: 'sources lookup host port 源库 反查',
        icon: Database,
        run: closeAnd(() => void navigate({ to: '/sources' })),
      },
      {
        id: 'view-workers',
        group: 'views',
        label: t('nav.workers'),
        keywords: 'workers lease heartbeat 节点',
        icon: Network,
        run: closeAnd(() => void navigate({ to: '/workers' })),
      },
      {
        id: 'view-alerts',
        group: 'views',
        label: t('nav.alerts'),
        keywords: 'alerts abnormal failed delayed 告警 异常 失败',
        icon: Bell,
        run: closeAnd(() => void navigate({ to: '/alerts' })),
      },
    ]

    const tasks: CommandEntry[] = dashboard.tasks.slice(0, 50).map((row) => ({
      id: `task-${row.task.id}`,
      group: 'tasks',
      label: `#${row.task.id} ${row.task.name || ''}`.trim(),
      detail: sourceLabel(row.task),
      badge: { text: stateLabel(t, row.task.state), tone: stateTone(row.task.state) },
      keywords: `${row.task.id} ${row.task.name || ''} ${sourceLabel(row.task)} ${row.task.state || ''}`,
      icon: Table2,
      run: closeAnd(
        () => void navigate({ to: '/tasks/$taskId', params: { taskId: String(row.task.id) } }),
      ),
    }))

    const actions: CommandEntry[] = [
      {
        id: 'act-create',
        group: 'actions',
        label: t('btn.createTask'),
        keywords: 'create new task 新建 创建 任务',
        icon: Plus,
        run: closeAnd(openCreate),
      },
      {
        id: 'act-batch',
        group: 'actions',
        label: t('btn.batchCreate'),
        keywords: 'batch bulk create 批量 创建',
        icon: Layers,
        run: closeAnd(openBatchCreate),
      },
      {
        id: 'act-refresh',
        group: 'actions',
        label: t('btn.refresh'),
        keywords: 'refresh reload sync 刷新 同步',
        icon: RotateCw,
        run: closeAnd(() => void refresh()),
      },
      {
        id: 'act-auto-refresh',
        group: 'actions',
        label: t('command.toggleAutoRefresh'),
        detail: autoRefresh ? 'ON' : 'OFF',
        keywords: 'auto refresh polling 自动刷新',
        icon: RefreshCw,
        run: closeAnd(() => setAutoRefresh(!autoRefresh)),
      },
      {
        id: 'act-theme',
        group: 'actions',
        label: t('command.cycleTheme'),
        keywords: 'theme dark light system 主题 深色 浅色',
        icon: SunMoon,
        run: closeAnd(cycleTheme),
      },
      {
        id: 'act-lang',
        group: 'actions',
        label: t('command.switchLang'),
        keywords: 'language locale chinese english 语言 中文 英文',
        icon: Globe,
        run: closeAnd(() => changeLocale(locale === 'zh-CN' ? 'en' : 'zh-CN')),
      },
      {
        id: 'act-settings',
        group: 'actions',
        label: t('command.openSettings'),
        keywords: 'settings token auth 设置 令牌',
        icon: Settings,
        run: closeAnd(onOpenSettings),
      },
    ]

    return [...views, ...tasks, ...actions]
  }, [
    t,
    locale,
    changeLocale,
    cycleTheme,
    navigate,
    dashboard.tasks,
    refresh,
    autoRefresh,
    setAutoRefresh,
    openCreate,
    openBatchCreate,
    onOpenSettings,
    onOpenChange,
    activeQuick,
    setActiveQuick,
    setFilter,
  ])

  const filtered = useMemo(() => {
    const q = query.trim().toLowerCase()
    if (!q) {
      return [
        ...entries.filter((e) => e.group === 'views'),
        ...entries.filter((e) => e.group === 'tasks').slice(0, 6),
        ...entries.filter((e) => e.group === 'actions'),
      ]
    }
    return entries.filter(
      (e) =>
        e.label.toLowerCase().includes(q) ||
        (e.detail && e.detail.toLowerCase().includes(q)) ||
        e.keywords.toLowerCase().includes(q),
    )
  }, [entries, query])

  useEffect(() => {
    setActiveIndex(0)
  }, [query])

  const grouped = useMemo(() => {
    const order: Array<'views' | 'tasks' | 'actions'> = ['views', 'tasks', 'actions']
    return order
      .map((group) => ({ group, items: filtered.filter((i) => i.group === group) }))
      .filter((g) => g.items.length > 0)
  }, [filtered])

  const flat = useMemo(() => grouped.flatMap((g) => g.items), [grouped])
  const activeOptionId = flat[activeIndex] ? `cmd-opt-${flat[activeIndex].id}` : undefined

  useEffect(() => {
    if (!open || !activeOptionId) return
    const el = document.getElementById(activeOptionId)
    el?.scrollIntoView({ block: 'nearest' })
  }, [open, activeOptionId])

  function onKeyDown(e: React.KeyboardEvent) {
    if (e.key === 'ArrowDown') {
      e.preventDefault()
      setActiveIndex((i) => (flat.length ? (i + 1) % flat.length : 0))
    } else if (e.key === 'ArrowUp') {
      e.preventDefault()
      setActiveIndex((i) => (flat.length ? (i - 1 + flat.length) % flat.length : 0))
    } else if (e.key === 'Enter' && flat[activeIndex]) {
      e.preventDefault()
      flat[activeIndex].run()
    }
  }

  const tasksHeading =
    dashboard.total > dashboard.tasks.length
      ? t('command.tasksPaged', { shown: dashboard.tasks.length, total: dashboard.total })
      : t('command.tasks')

  const groupLabels: Record<'views' | 'tasks' | 'actions', string> = {
    views: t('command.views'),
    tasks: tasksHeading,
    actions: t('command.actions'),
  }

  let runningIndex = 0

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent
        showCloseButton={false}
        motionPreset='palette'
        data-testid='command-palette'
        className='gap-0 overflow-hidden p-0 sm:max-w-[540px]'
      >
        <DialogTitle className='sr-only'>{t('command.trigger')}</DialogTitle>
        <DialogDescription className='sr-only'>{t('command.placeholder')}</DialogDescription>
        <div className='flex items-center gap-2 border-b px-3.5 py-2.5'>
          <Search className='text-muted-foreground size-4 shrink-0' />
          <input
            ref={inputRef}
            role='combobox'
            aria-expanded={open}
            aria-controls='command-palette-listbox'
            aria-activedescendant={activeOptionId}
            aria-autocomplete='list'
            data-testid='command-palette-input'
            value={query}
            onChange={(e) => setQuery(e.target.value)}
            onKeyDown={onKeyDown}
            placeholder={t('command.placeholder')}
            className='placeholder:text-muted-foreground h-7 w-full bg-transparent text-sm outline-none'
          />
          <kbd className='bg-muted text-muted-foreground hidden rounded border px-1.5 py-0.5 font-mono text-[10px] sm:inline-block'>
            ESC
          </kbd>
        </div>
        <div
          id='command-palette-listbox'
          className='max-h-[360px] overflow-y-auto p-2'
          role='listbox'
        >
          {grouped.length === 0 ? (
            <p className='text-muted-foreground py-8 text-center text-sm'>{t('command.empty')}</p>
          ) : (
            grouped.map(({ group, items }) => (
              <div key={group} className='mb-2 last:mb-0'>
                <div className='text-muted-foreground px-2 py-1 text-[11px] font-medium'>
                  {groupLabels[group]}
                </div>
                {items.map((item) => {
                  const idx = runningIndex++
                  const active = idx === activeIndex
                  return (
                    <button
                      key={item.id}
                      id={`cmd-opt-${item.id}`}
                      type='button'
                      role='option'
                      aria-selected={active}
                      onMouseEnter={() => setActiveIndex(idx)}
                      onClick={item.run}
                      className={cn(
                        'flex w-full items-center justify-between gap-2 rounded-md px-2.5 py-2 text-left text-sm transition-none',
                        active ? 'bg-accent text-accent-foreground' : 'hover:bg-accent/60',
                      )}
                    >
                      <span className='flex min-w-0 items-center gap-2'>
                        <item.icon className='text-muted-foreground size-4 shrink-0' />
                        <span className='truncate font-medium'>{item.label}</span>
                      </span>
                      <span className='flex shrink-0 items-center gap-2'>
                        {item.detail && (
                          <span className='text-muted-foreground font-mono text-xs'>
                            {item.detail}
                          </span>
                        )}
                        {item.badge && (
                          <ToneBadge tone={item.badge.tone}>{item.badge.text}</ToneBadge>
                        )}
                      </span>
                    </button>
                  )
                })}
              </div>
            ))
          )}
        </div>
        <div className='text-muted-foreground border-t px-3.5 py-2 text-[11px]'>
          {t('command.hint')}
        </div>
      </DialogContent>
    </Dialog>
  )
}
