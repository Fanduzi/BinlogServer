import { useI18n } from '@/lib/i18n'
import { formatRelativeTs, toTimeMs } from '@/lib/time'
import { formatTs } from '@/features/tasks/format'
import { cn } from '@/lib/utils'

/** Consistent timestamp display: relative when recent (optional) with exact full time in tooltip. */
export function Timestamp({
  value,
  relative = false,
  nowMs,
  className,
}: {
  value?: string
  relative?: boolean
  nowMs?: number
  className?: string
}) {
  const { locale } = useI18n()
  const exact = formatTs(locale, value)
  if (exact === '--') return <span className={cn('tabular-nums', className)}>--</span>
  const text = relative ? formatRelativeTs(locale, value, nowMs) : exact
  const iso = toTimeMs(value) > 0 ? new Date(toTimeMs(value)).toISOString() : undefined
  return (
    <time
      dateTime={iso}
      title={exact}
      className={cn(
        'tabular-nums',
        relative && 'underline decoration-dotted underline-offset-2',
        className,
      )}
    >
      {text}
    </time>
  )
}
