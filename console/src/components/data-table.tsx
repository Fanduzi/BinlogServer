// The one table every page renders lists with. Columns are data, rows are
// activated by click or Enter (Enter is consumed so it cannot also reach
// whatever takes focus next, e.g. a drawer's close button), and an empty list
// shows the page's empty text.
import type { ReactNode } from 'react'
import { EmptyState } from '@/components/empty-state'
import { Skeleton } from '@/components/ui/skeleton'
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from '@/components/ui/table'
import { cn } from '@/lib/utils'

export interface Column<T> {
  key: string
  header: ReactNode
  cell: (row: T) => ReactNode
  className?: string
  headClassName?: string
}

export function DataTable<T>({
  columns,
  rows,
  rowKey,
  empty,
  emptyTestid,
  onRowActivate,
  rowClassName,
  rowProps,
  selectedRowKey,
  loading = false,
  skeletonRows = 5,
  testid,
  className,
}: {
  columns: Column<T>[]
  rows: T[]
  rowKey: (row: T) => string
  empty?: ReactNode
  emptyTestid?: string
  onRowActivate?: (row: T) => void
  rowClassName?: (row: T) => string | undefined
  rowProps?: (row: T) => Record<`data-${string}`, string>
  selectedRowKey?: string | null
  loading?: boolean
  skeletonRows?: number
  testid?: string
  className?: string
}) {
  const showSkeleton = loading && rows.length === 0
  return (
    <div
      className={cn(
        'bg-card min-w-0 overflow-hidden rounded-lg border [contain:layout_style]',
        className,
      )}
    >
      <Table
        data-testid={testid}
        className='border-separate border-spacing-0 [&_tbody_tr:last-child_td]:border-b-0 [&_td]:border-b [&_th]:border-b'
      >
        <TableHeader className='[&_tr]:border-b-0'>
          <TableRow className='bg-muted/40 hover:bg-muted/40'>
            {columns.map((c) => (
              <TableHead key={c.key} className={c.headClassName ?? c.className}>
                {c.header}
              </TableHead>
            ))}
          </TableRow>
        </TableHeader>
        <TableBody>
          {showSkeleton
            ? Array.from({ length: skeletonRows }, (_, r) => (
                <TableRow key={`skeleton-${r}`} className='hover:bg-transparent'>
                  {columns.map((c) => (
                    <TableCell key={c.key} className={c.className}>
                      <Skeleton className='h-4 w-full max-w-[120px]' />
                    </TableCell>
                  ))}
                </TableRow>
              ))
            : rows.map((row) => {
                const key = rowKey(row)
                const selected = selectedRowKey != null && selectedRowKey === key
                return (
                  <TableRow
                    key={key}
                    data-state={selected ? 'selected' : undefined}
                    {...rowProps?.(row)}
                    className={cn(
                      'group/row',
                      onRowActivate && 'cursor-pointer',
                      selected && 'bg-accent/70 hover:bg-accent/80',
                      rowClassName?.(row),
                    )}
                    tabIndex={onRowActivate ? 0 : undefined}
                    onClick={onRowActivate ? () => onRowActivate(row) : undefined}
                    onKeyDown={
                      onRowActivate
                        ? (e) => {
                            if (e.key !== 'Enter' || e.target !== e.currentTarget) return
                            e.preventDefault()
                            onRowActivate(row)
                          }
                        : undefined
                    }
                  >
                    {columns.map((c) => (
                      <TableCell key={c.key} className={c.className}>
                        {c.cell(row)}
                      </TableCell>
                    ))}
                  </TableRow>
                )
              })}
        </TableBody>
      </Table>
      {!showSkeleton && rows.length === 0 && empty != null && (
        <div data-testid={emptyTestid}>
          {typeof empty === 'string' ? <EmptyState>{empty}</EmptyState> : empty}
        </div>
      )}
    </div>
  )
}
