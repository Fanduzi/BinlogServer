// Sources view: lookup card, cross-task coverage check, then source coverage for the current query.
import { SourceCoveragePanel } from '../cluster/source-coverage'
import { SourceLookupPanel } from './lookup-panel'
import { SourceCoverageCheckPanel } from './source-coverage-check'

export function SourcesPage() {
  return (
    <div className='flex min-w-0 flex-col gap-4'>
      <SourceLookupPanel />
      <SourceCoverageCheckPanel />
      <SourceCoveragePanel />
    </div>
  )
}
