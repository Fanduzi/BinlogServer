import type { ComponentProps, Ref } from 'react'
import { Search, X } from 'lucide-react'
import { Input } from '@/components/ui/input'
import { useI18n } from '@/lib/i18n'
import { cn } from '@/lib/utils'

export function SearchInput({
  value,
  onValueChange,
  inputRef,
  className,
  showIcon = true,
  ...props
}: Omit<ComponentProps<typeof Input>, 'value' | 'onChange'> & {
  value: string
  onValueChange: (value: string) => void
  inputRef?: Ref<HTMLInputElement>
  showIcon?: boolean
}) {
  const { t } = useI18n()
  return (
    <div className={cn('relative', className)}>
      {showIcon && (
        <Search className='text-muted-foreground pointer-events-none absolute top-1/2 left-2.5 size-3.5 -translate-y-1/2' />
      )}
      <Input
        {...props}
        ref={inputRef}
        value={value}
        onChange={(e) => onValueChange(e.target.value)}
        className={cn(showIcon && 'pl-8', value && 'pr-8')}
      />
      {value && (
        <button
          type='button'
          aria-label={t('filter.clearInput')}
          onClick={() => onValueChange('')}
          className='motion-icon-in text-muted-foreground hover:text-foreground duration-instant ease-out-apple absolute top-1/2 right-1.5 flex size-6 -translate-y-1/2 items-center justify-center rounded-sm transition-[color,background-color,scale] active:scale-(--motion-scale-press-icon)'
        >
          <X className='size-3.5' />
        </button>
      )}
    </div>
  )
}
