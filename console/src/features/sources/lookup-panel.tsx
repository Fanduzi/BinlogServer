// "Source Lookup" card (App.vue activeView === 'sources').
import { Loader2, Search } from 'lucide-react'
import { toast } from 'sonner'
import { NumberInput } from '@/components/number-input'
import { Panel } from '@/components/panel'
import { Timestamp } from '@/components/timestamp'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { useObservation } from '@/context/observation'
import { parseHostPortPaste } from '@/features/task-form/task-form'
import { useI18n } from '@/lib/i18n'
import { ToneBadge } from '../tasks/tone-badge'
import { useSourceLookup } from './lookup-context'

export function SourceLookupPanel() {
  const { t } = useI18n()
  const { loading, dashboard } = useObservation()
  const { query, setQuery, lookup, apply, clear } = useSourceLookup()
  const hasAnythingToClear = Boolean(query.host || query.port != null || lookup.checked)

  return (
    <Panel
      icon={Search}
      title={t('source.lookupTitle')}
      hint={t('source.lookupHint')}
      testid='source-lookup'
    >
      <form
        className='flex flex-wrap items-center gap-2'
        onSubmit={(e) => {
          e.preventDefault()
          void apply()
        }}
      >
        <Input
          className='w-full sm:w-64'
          value={query.host}
          placeholder={t('placeholder.hostExample')}
          onPaste={(e) => {
            const parsed = parseHostPortPaste(e.clipboardData.getData('text'))
            if (!parsed) return
            e.preventDefault()
            setQuery({ host: parsed.host, port: parsed.port })
            toast.info(t('formSections.hostPortSplit', parsed))
          }}
          onChange={(e) => setQuery({ ...query, host: e.target.value })}
          aria-label='host'
          data-testid='source-host-input'
        />
        <NumberInput
          className='w-32'
          nullable
          min={1}
          max={65535}
          placeholder='3306'
          value={query.port}
          onValueChange={(port) => setQuery({ ...query, port })}
          aria-label='port'
          data-testid='source-port-input'
        />
        <Button type='submit' disabled={loading} data-testid='source-query'>
          {loading && <Loader2 className='animate-spin' />}
          {t('btn.query')}
        </Button>
        <Button
          type='button'
          variant='outline'
          disabled={!hasAnythingToClear || loading}
          onClick={() => void clear()}
          data-testid='source-clear'
        >
          {t('btn.clear')}
        </Button>
      </form>
      <div className='text-muted-foreground mt-3 flex flex-wrap gap-4 text-xs tabular-nums'>
        <span data-testid='source-threshold'>
          {t('source.delayThreshold', { seconds: dashboard.threshold_seconds })}
        </span>
        <Timestamp value={dashboard.generated_at} />
      </div>
      {lookup.checked && (
        <div
          className='motion-surface-in mt-3 flex items-center gap-2 text-sm'
          data-testid='source-lookup-result'
        >
          <ToneBadge
            tone={lookup.exists ? 'success' : 'info'}
            showDot
            data-exists={String(lookup.exists)}
          >
            {lookup.exists ? t('source.taskExists') : t('source.taskNotFound')}
          </ToneBadge>
          <span data-testid='source-match-count' className='tabular-nums'>
            {t('source.matchCount', { count: lookup.count })}
          </span>
        </div>
      )}
    </Panel>
  )
}
