// Settings: appearance theme, instant UI language switch, and API token.
import { useEffect, useState } from 'react'
import { Monitor, Moon, Sun, Trash2 } from 'lucide-react'
import { PasswordInput } from '@/components/password-input'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
import { Label } from '@/components/ui/label'
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from '@/components/ui/select'
import { getAuthToken } from '@/lib/auth'
import { useI18n, type Locale } from '@/lib/i18n'
import { useTheme, type ThemeMode } from '@/lib/theme'
import { cn } from '@/lib/utils'

const themeOptions: { value: ThemeMode; icon: typeof Sun; key: string }[] = [
  { value: 'system', icon: Monitor, key: 'theme.system' },
  { value: 'light', icon: Sun, key: 'theme.light' },
  { value: 'dark', icon: Moon, key: 'theme.dark' },
]

export function SettingsDialog({
  open,
  onOpenChange,
  onLocaleChange,
  onSave,
}: {
  open: boolean
  onOpenChange: (open: boolean) => void
  onLocaleChange: (locale: Locale) => void
  onSave: (token: string) => void
}) {
  const { t, locale } = useI18n()
  const { theme, setTheme } = useTheme()
  const [token, setToken] = useState('')
  const [hadSavedToken, setHadSavedToken] = useState(false)

  useEffect(() => {
    if (open) {
      const saved = getAuthToken() || ''
      setToken(saved)
      setHadSavedToken(Boolean(saved))
    }
  }, [open])

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent
        data-testid='settings-dialog'
        data-dialog-pause-refresh='true'
        className='sm:max-w-[480px]'
      >
        <DialogHeader>
          <DialogTitle>{t('settings.title')}</DialogTitle>
          <DialogDescription className='sr-only'>{t('settings.title')}</DialogDescription>
        </DialogHeader>
        <form
          className='grid gap-5'
          onSubmit={(e) => {
            e.preventDefault()
            onSave(token.trim())
          }}
        >
          <div className='grid gap-2'>
            <Label>{t('theme.label')}</Label>
            <div className='grid grid-cols-3 gap-2' role='radiogroup' aria-label={t('theme.label')}>
              {themeOptions.map(({ value, icon: Icon, key }) => {
                const active = theme === value
                return (
                  <button
                    key={value}
                    type='button'
                    role='radio'
                    aria-checked={active}
                    data-testid={`settings-theme-${value}`}
                    onClick={() => setTheme(value)}
                    className={cn(
                      'duration-micro ease-out-apple flex items-center justify-center gap-1.5 rounded-md border px-3 py-2 text-xs font-medium transition-[background-color,border-color,color,scale] active:scale-(--motion-scale-press)',
                      active
                        ? 'border-primary bg-primary/10 text-primary'
                        : 'border-border bg-background text-muted-foreground hover:bg-accent hover:text-foreground',
                    )}
                  >
                    <Icon className='size-3.5' />
                    <span>{t(key)}</span>
                  </button>
                )
              })}
            </div>
          </div>

          <div className='grid gap-2'>
            <Label>{t('settings.language')}</Label>
            <Select value={locale} onValueChange={(v) => onLocaleChange(v as Locale)}>
              <SelectTrigger className='w-full' data-testid='settings-locale-select'>
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value='zh-CN'>{t('settings.langZhCN')}</SelectItem>
                <SelectItem value='en'>{t('settings.langEn')}</SelectItem>
              </SelectContent>
            </Select>
          </div>

          <div className='grid gap-2'>
            <div className='flex items-center justify-between gap-2'>
              <Label htmlFor='settings-token'>{t('settings.apiToken')}</Label>
              <Badge
                variant='outline'
                className={cn(
                  'text-[11px] font-normal',
                  hadSavedToken
                    ? 'border-emerald-500/30 bg-emerald-500/10 text-emerald-700 dark:text-emerald-300'
                    : 'text-muted-foreground',
                )}
              >
                {hadSavedToken ? t('formSections.tokenConfigured') : t('formSections.tokenUnset')}
              </Badge>
            </div>
            <div className='flex items-center gap-2'>
              <div className='min-w-0 flex-1'>
                <PasswordInput
                  id='settings-token'
                  data-testid='settings-token-input'
                  value={token}
                  placeholder={t('auth.tokenPlaceholder')}
                  onChange={(e) => setToken(e.target.value)}
                />
              </div>
              {token && (
                <Button
                  type='button'
                  variant='ghost'
                  size='icon'
                  className='motion-icon-in text-muted-foreground hover:text-destructive size-9 shrink-0'
                  aria-label={t('formSections.clearToken')}
                  title={t('formSections.clearToken')}
                  onClick={() => setToken('')}
                >
                  <Trash2 className='size-4' />
                </Button>
              )}
            </div>
            <p className='text-muted-foreground text-xs leading-relaxed'>{t('auth.tokenHint')}</p>
          </div>

          <DialogFooter>
            <Button type='button' variant='outline' onClick={() => onOpenChange(false)}>
              {t('btn.cancel')}
            </Button>
            <Button type='submit'>{t('btn.save')}</Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  )
}
