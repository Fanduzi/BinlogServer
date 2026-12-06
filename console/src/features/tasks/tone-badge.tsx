import type { ReactNode } from 'react'
import { Badge } from '@/components/ui/badge'
import { cn } from '@/lib/utils'
import type { Tone } from './format'

const toneClass: Record<Tone, string> = {
  success:
    'border-emerald-500/30 bg-emerald-500/10 text-emerald-700 dark:border-emerald-500/35 dark:bg-emerald-500/15 dark:text-emerald-300',
  warning:
    'border-amber-500/35 bg-amber-500/12 text-amber-800 dark:border-amber-500/35 dark:bg-amber-500/15 dark:text-amber-300',
  danger:
    'border-red-500/35 bg-red-500/10 text-red-700 dark:border-red-500/40 dark:bg-red-500/15 dark:text-red-300',
  info: 'border-border bg-muted/70 text-muted-foreground dark:bg-muted/60',
}

const dotClass: Record<Tone, string> = {
  success: 'bg-emerald-500',
  warning: 'bg-amber-500',
  danger: 'bg-red-500',
  info: 'bg-muted-foreground/60',
}

export function ToneBadge({
  tone,
  children,
  className,
  showDot = false,
  title,
  ...rest
}: {
  tone: Tone
  children: ReactNode
  className?: string
  showDot?: boolean
  title?: string
} & Record<`data-${string}`, string>) {
  return (
    <Badge
      variant='outline'
      title={title}
      className={cn(
        'duration-fast ease-out-apple gap-1.5 font-medium transition-[color,background-color,border-color]',
        toneClass[tone],
        className,
      )}
      {...rest}
    >
      {showDot && (
        <span
          aria-hidden='true'
          className={cn(
            'duration-fast ease-out-apple size-1.5 shrink-0 rounded-full transition-colors',
            dotClass[tone],
          )}
        />
      )}
      {children}
    </Badge>
  )
}
