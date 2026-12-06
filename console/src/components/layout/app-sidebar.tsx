// Console navigation, same five views as frontend/src/components/NavPane.vue.
import type { Ref } from 'react'
import { Link, useRouterState } from '@tanstack/react-router'
import { Bell, Database, LayoutGrid, Network, RefreshCw, Search, Table2, Waves } from 'lucide-react'
import {
  Sidebar,
  SidebarContent,
  SidebarFooter,
  SidebarGroup,
  SidebarHeader,
  SidebarMenu,
  SidebarMenuBadge,
  SidebarMenuButton,
  SidebarMenuItem,
  SidebarRail,
  SidebarSeparator,
  useSidebar,
} from '@/components/ui/sidebar'
import { useObservation } from '@/context/observation'
import { workerCount } from '@/features/cluster/format'
import { defaultUiFilter } from '@/features/tasks/filter'
import { useTaskFilter } from '@/features/tasks/filter-context'
import { useI18n } from '@/lib/i18n'
import { useValuePulse } from '@/lib/motion'
import { cn } from '@/lib/utils'

function NavBadgeCount({ value, initialized }: { value: number; initialized: boolean }) {
  const ref = useValuePulse(value, initialized)
  return (
    <span ref={ref as Ref<HTMLSpanElement>} className='inline-block tabular-nums'>
      {value}
    </span>
  )
}

export function AppSidebar({ onCommandOpen }: { onCommandOpen: () => void }) {
  const { t } = useI18n()
  const { dashboard, overview, workers, initialized, autoRefresh, setAutoRefresh } =
    useObservation()
  const { activeQuick, setActiveQuick, setFilter } = useTaskFilter()
  const { isMobile, setOpenMobile } = useSidebar()
  const pathname = useRouterState({ select: (s) => s.location.pathname })
  const s = dashboard.summary
  // Backend summary.abnormal already includes failed tasks; max() prevents double-counting.
  const alertBadge = Math.max(s.abnormal, s.failed) + s.delayed
  const items = [
    { to: '/overview', key: 'overview', icon: LayoutGrid, badge: s.total, alert: false },
    { to: '/tasks', key: 'tasks', icon: Table2, badge: dashboard.total, alert: false },
    {
      to: '/sources',
      key: 'sources',
      icon: Database,
      badge: dashboard.sources.length,
      alert: false,
    },
    {
      to: '/workers',
      key: 'workers',
      icon: Network,
      badge: workerCount(overview, workers),
      alert: false,
    },
    { to: '/alerts', key: 'alerts', icon: Bell, badge: alertBadge, alert: alertBadge > 0 },
  ] as const

  const isRouteActive = (to: string) => pathname === to || pathname.startsWith(`${to}/`)

  return (
    <Sidebar collapsible='icon'>
      <SidebarHeader>
        <SidebarMenu>
          <SidebarMenuItem>
            <SidebarMenuButton size='lg' asChild>
              <Link
                to='/overview'
                onClick={() => {
                  if (isMobile) setOpenMobile(false)
                }}
              >
                <span className='bg-sidebar-primary text-sidebar-primary-foreground flex size-8 shrink-0 items-center justify-center rounded-lg shadow-xs'>
                  <Waves className='size-4' />
                </span>
                <span className='truncate font-semibold'>{t('nav.brand')}</span>
              </Link>
            </SidebarMenuButton>
          </SidebarMenuItem>
        </SidebarMenu>
      </SidebarHeader>
      <SidebarContent>
        <SidebarGroup>
          <SidebarMenu>
            {items.map((item) => (
              <SidebarMenuItem key={item.key}>
                <SidebarMenuButton
                  asChild
                  isActive={isRouteActive(item.to)}
                  tooltip={t(`nav.${item.key}`)}
                >
                  <Link
                    to={item.to}
                    data-testid={`view-nav-${item.key}`}
                    onClick={() => {
                      if (item.key === 'tasks' && activeQuick === 'alert') {
                        setActiveQuick('all')
                        setFilter(defaultUiFilter)
                      }
                      if (isMobile) setOpenMobile(false)
                    }}
                  >
                    <item.icon />
                    <span>{t(`nav.${item.key}`)}</span>
                  </Link>
                </SidebarMenuButton>
                <SidebarMenuBadge
                  data-testid={`view-nav-badge-${item.key}`}
                  className={cn(
                    'duration-fast ease-out-apple transition-[background-color,color]',
                    item.alert
                      ? 'bg-red-500/15 text-red-700 dark:bg-red-500/20 dark:text-red-300'
                      : 'text-sidebar-foreground/70',
                  )}
                >
                  <NavBadgeCount value={item.badge} initialized={initialized} />
                </SidebarMenuBadge>
              </SidebarMenuItem>
            ))}
          </SidebarMenu>
        </SidebarGroup>
      </SidebarContent>
      <SidebarFooter className='lg:hidden'>
        <SidebarSeparator />
        <SidebarMenu>
          <SidebarMenuItem>
            <SidebarMenuButton
              data-testid='mobile-command-trigger'
              tooltip={t('command.trigger')}
              onClick={() => {
                if (isMobile) setOpenMobile(false)
                onCommandOpen()
              }}
            >
              <Search />
              <span>{t('command.trigger')}</span>
            </SidebarMenuButton>
          </SidebarMenuItem>
          <SidebarMenuItem>
            <SidebarMenuButton
              data-testid='mobile-auto-refresh-toggle'
              aria-pressed={autoRefresh}
              tooltip={autoRefresh ? t('freshness.autoShortOn') : t('freshness.autoShortOff')}
              onClick={() => setAutoRefresh(!autoRefresh)}
            >
              <RefreshCw className={cn(autoRefresh && 'text-emerald-600 dark:text-emerald-400')} />
              <span>{autoRefresh ? t('freshness.autoShortOn') : t('freshness.autoShortOff')}</span>
            </SidebarMenuButton>
          </SidebarMenuItem>
        </SidebarMenu>
      </SidebarFooter>
      <SidebarRail />
    </Sidebar>
  )
}
