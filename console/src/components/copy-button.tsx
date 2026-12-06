import { useEffect, useRef, useState } from 'react'
import { Check, Copy } from 'lucide-react'
import { toast } from 'sonner'
import { Button } from '@/components/ui/button'
import { copyToClipboard } from '@/lib/clipboard'
import { useI18n } from '@/lib/i18n'
import { cn } from '@/lib/utils'

export function CopyButton({
  text,
  label,
  copiedLabel,
  successToast,
  failToast,
  size = 'sm',
  variant = 'outline',
  iconOnly = false,
  disabled,
  className,
  testid,
  onClickStopPropagation = false,
}: {
  text: string
  label?: string
  copiedLabel?: string
  successToast?: string
  failToast?: string
  size?: 'xs' | 'sm' | 'icon' | 'icon-xs' | 'icon-sm'
  variant?: 'outline' | 'ghost' | 'secondary'
  iconOnly?: boolean
  disabled?: boolean
  className?: string
  testid?: string
  onClickStopPropagation?: boolean
}) {
  const { t } = useI18n()
  const [copied, setCopied] = useState(false)
  const [copyCount, setCopyCount] = useState(0)
  const timerRef = useRef<number | null>(null)

  useEffect(
    () => () => {
      if (timerRef.current != null) window.clearTimeout(timerRef.current)
    },
    [],
  )

  async function onCopy(e: React.MouseEvent) {
    if (onClickStopPropagation) e.stopPropagation()
    if (!text) return
    const ok = await copyToClipboard(text)
    if (ok) {
      setCopied(true)
      setCopyCount((n) => n + 1)
      if (timerRef.current != null) window.clearTimeout(timerRef.current)
      timerRef.current = window.setTimeout(() => setCopied(false), 1800)
      if (successToast) toast.success(successToast)
    } else if (failToast) {
      toast.error(failToast)
    }
  }

  const idleText = label ?? t('drawerUx.copy')
  const doneText = copiedLabel ?? t('drawerUx.copied')

  return (
    <Button
      type='button'
      size={size}
      variant={variant}
      disabled={disabled || !text}
      data-testid={testid}
      aria-label={iconOnly ? (copied ? doneText : idleText) : undefined}
      title={copied ? doneText : idleText}
      className={cn(
        copied && 'border-emerald-500/40 text-emerald-700 dark:text-emerald-300',
        className,
      )}
      onClick={(e) => void onCopy(e)}
    >
      <span className='inline-grid size-3.5 shrink-0 place-items-center'>
        {copied ? (
          <Check
            key={`copied-${copyCount}`}
            className='motion-icon-pop size-3.5 text-emerald-600 dark:text-emerald-400'
          />
        ) : (
          <Copy key='idle' className='motion-icon-in size-3.5' />
        )}
      </span>
      {!iconOnly && <span>{copied ? doneText : idleText}</span>}
    </Button>
  )
}
