import { useState, type ComponentProps } from 'react'
import { Eye, EyeOff } from 'lucide-react'
import { Input } from '@/components/ui/input'
import { useI18n } from '@/lib/i18n'
import { cn } from '@/lib/utils'

export function PasswordInput({
  className,
  disabled,
  ...props
}: Omit<ComponentProps<typeof Input>, 'type'>) {
  const { t } = useI18n()
  const [visible, setVisible] = useState(false)

  return (
    <div className='relative'>
      <Input
        {...props}
        type={visible ? 'text' : 'password'}
        disabled={disabled}
        className={cn('pr-9', className)}
      />
      <button
        type='button'
        disabled={disabled}
        aria-label={visible ? t('formSections.hidePassword') : t('formSections.showPassword')}
        aria-pressed={visible}
        onClick={() => setVisible((v) => !v)}
        className='text-muted-foreground hover:text-foreground duration-instant ease-out-apple absolute top-1/2 right-1.5 flex size-6 -translate-y-1/2 items-center justify-center rounded-sm transition-[color,background-color,scale] active:scale-(--motion-scale-press-icon) disabled:pointer-events-none disabled:opacity-50'
      >
        <span className='inline-grid size-3.5 place-items-center'>
          {visible ? (
            <EyeOff key='hide' className='motion-icon-in size-3.5' />
          ) : (
            <Eye key='show' className='motion-icon-in size-3.5' />
          )}
        </span>
      </button>
    </div>
  )
}
