import { Inbox } from 'lucide-react'
import type { ComponentType, ReactNode } from 'react'
import { cn } from '@/lib/utils'

export function EmptyState({
  icon: Icon = Inbox,
  title,
  description,
  action,
  children,
  testid,
  className,
}: {
  icon?: ComponentType<{ className?: string }>
  title?: ReactNode
  description?: ReactNode
  action?: ReactNode
  children?: ReactNode
  testid?: string
  className?: string
}) {
  return (
    <div
      className={cn(
        'text-muted-foreground flex flex-col items-center justify-center gap-2 px-4 py-10 text-center text-sm',
        className,
      )}
      data-testid={testid}
    >
      <span className='bg-muted/70 text-muted-foreground/80 flex size-10 items-center justify-center rounded-full'>
        <Icon className='size-5' />
      </span>
      {title && <p className='text-foreground font-medium'>{title}</p>}
      {description && <p className='max-w-md text-xs leading-relaxed'>{description}</p>}
      {children}
      {action && (
        <div className='mt-2 flex flex-wrap items-center justify-center gap-2'>{action}</div>
      )}
    </div>
  )
}
