// The card every Console page is built from (the Vue panel-card): an icon and
// title, an optional hint or actions on the right, then the body.
import type { ComponentType, ReactNode, Ref } from 'react'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { useValuePulse } from '@/lib/motion'
import { cn } from '@/lib/utils'

export function Panel({
  icon: Icon,
  title,
  hint,
  actions,
  children,
  className,
  contentClassName,
  testid,
}: {
  icon?: ComponentType<{ className?: string }>
  title: ReactNode
  hint?: ReactNode
  actions?: ReactNode
  children?: ReactNode
  className?: string
  contentClassName?: string
  testid?: string
}) {
  return (
    <Card className={cn('min-w-0 gap-3 py-4 shadow-xs', className)} data-testid={testid}>
      <CardHeader className='flex flex-row flex-wrap items-center justify-between gap-2 px-4'>
        <CardTitle className='flex items-center gap-2 text-sm font-semibold'>
          {Icon && <Icon className='text-muted-foreground size-4 shrink-0' />}
          {title}
        </CardTitle>
        {(hint != null || actions) && (
          <div className='flex flex-wrap items-center gap-2'>
            {hint != null && <span className='text-muted-foreground text-xs'>{hint}</span>}
            {actions}
          </div>
        )}
      </CardHeader>
      {children != null && (
        <CardContent className={cn('min-w-0 px-4', contentClassName)}>{children}</CardContent>
      )}
    </Card>
  )
}

export function StatCell({
  label,
  value,
  testid,
  pulseEnabled = false,
}: {
  label: ReactNode
  value: ReactNode
  testid?: string
  pulseEnabled?: boolean
}) {
  const pulseKey = typeof value === 'number' || typeof value === 'string' ? value : ''
  const pulseRef = useValuePulse(
    pulseKey,
    pulseEnabled && (typeof value === 'number' || typeof value === 'string'),
  )
  return (
    <div className='bg-muted/45 min-w-0 rounded-lg border px-3.5 py-2.5'>
      <p className='text-muted-foreground text-xs'>{label}</p>
      <strong
        ref={pulseRef as Ref<HTMLElement>}
        className='mt-0.5 block text-2xl font-semibold tracking-tight tabular-nums'
        data-testid={testid}
      >
        {value}
      </strong>
    </div>
  )
}
