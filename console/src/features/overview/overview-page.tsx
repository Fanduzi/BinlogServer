// Overview view (App.vue activeView === 'overview'): the shell's KPI strip,
// the cluster panel with its note & Workers link, and source coverage.
import { Link } from '@tanstack/react-router'
import { ArrowRight } from 'lucide-react'
import { Button } from '@/components/ui/button'
import { ClusterFindingsBanner } from '../cluster/cluster-findings-banner'
import { ClusterPanel } from '../cluster/cluster-panel'
import { SourceCoveragePanel } from '../cluster/source-coverage'
import { OverviewAssurancePanel } from './assurance-summary-panel'
import { useObservation } from '@/context/observation'
import { useI18n } from '@/lib/i18n'

export function OverviewPage() {
  const { t } = useI18n()
  const { overview } = useObservation()
  return (
    <div className='flex min-w-0 flex-col gap-4'>
      <ClusterFindingsBanner />
      <ClusterPanel>
        <div className='flex flex-wrap items-center justify-between gap-2'>
          <p className='text-muted-foreground text-sm' data-testid='overview-note'>
            {overview.single_process
              ? t('drawerUx.overviewSingleNote')
              : t('drawerUx.overviewClusterNote')}
          </p>
          {!overview.single_process && (
            <Button asChild variant='ghost' size='xs' className='group text-primary'>
              <Link to='/workers'>
                <span>{t('drawerUx.viewWorkers')}</span>
                <ArrowRight className='duration-instant ease-out-apple size-3.5 transition-transform group-hover:translate-x-0.5' />
              </Link>
            </Button>
          )}
        </div>
      </ClusterPanel>
      <OverviewAssurancePanel />
      <SourceCoveragePanel />
    </div>
  )
}
