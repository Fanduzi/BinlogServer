import * as React from "react"
import { cn } from "@/lib/utils"
import { XIcon } from "lucide-react"
import { Dialog as SheetPrimitive } from "radix-ui"

const DEFAULT_SHEET_WIDTH = 920
const MIN_SHEET_WIDTH = 560
const MAX_SHEET_WIDTH_RATIO = 0.92
const RESIZE_BREAKPOINT = 1024

function clampSheetWidth(w: number): number {
  if (typeof window === "undefined") return w
  const max = Math.max(MIN_SHEET_WIDTH, Math.floor(window.innerWidth * MAX_SHEET_WIDTH_RATIO))
  return Math.max(MIN_SHEET_WIDTH, Math.min(Math.round(w), max))
}

function readSheetWidth(key: string): number {
  if (typeof window === "undefined") return DEFAULT_SHEET_WIDTH
  try {
    const raw = localStorage.getItem(key)
    if (raw) {
      const n = Number(raw)
      if (Number.isFinite(n) && n >= MIN_SHEET_WIDTH) return clampSheetWidth(n)
    }
  } catch {
    // ignore storage errors
  }
  return clampSheetWidth(Math.min(DEFAULT_SHEET_WIDTH, Math.floor(window.innerWidth * 0.68)))
}

function persistSheetWidth(key: string, w: number) {
  try {
    localStorage.setItem(key, String(w))
  } catch {
    // ignore storage errors
  }
}

function Sheet({ ...props }: React.ComponentProps<typeof SheetPrimitive.Root>) {
  return <SheetPrimitive.Root data-slot="sheet" {...props} />
}

function SheetTrigger({
  ...props
}: React.ComponentProps<typeof SheetPrimitive.Trigger>) {
  return <SheetPrimitive.Trigger data-slot="sheet-trigger" {...props} />
}

function SheetClose({
  ...props
}: React.ComponentProps<typeof SheetPrimitive.Close>) {
  return <SheetPrimitive.Close data-slot="sheet-close" {...props} />
}

function SheetPortal({
  ...props
}: React.ComponentProps<typeof SheetPrimitive.Portal>) {
  return <SheetPrimitive.Portal data-slot="sheet-portal" {...props} />
}

function SheetOverlay({
  className,
  ...props
}: React.ComponentProps<typeof SheetPrimitive.Overlay>) {
  return (
    <SheetPrimitive.Overlay
      data-slot="sheet-overlay"
      className={cn(
        "motion-overlay motion-overlay-sheet fixed inset-0 z-50 bg-black/40 dark:bg-black/60",
        className
      )}
      {...props}
    />
  )
}

function SheetContent({
  className,
  children,
  side = "right",
  showCloseButton = true,
  resizable = false,
  storageKey = "binlog_console_sheet_width",
  resizeLabel = "Resize drawer",
  style,
  ...props
}: React.ComponentProps<typeof SheetPrimitive.Content> & {
  side?: "top" | "right" | "bottom" | "left"
  showCloseButton?: boolean
  resizable?: boolean
  storageKey?: string
  resizeLabel?: string
}) {
  const canResize = resizable && side === "right"
  const contentRef = React.useRef<HTMLDivElement>(null)
  const dragging = React.useRef(false)
  const dragOrigin = React.useRef({ x: 0, width: DEFAULT_SHEET_WIDTH })
  const rafRef = React.useRef<number | null>(null)
  const pendingWidthRef = React.useRef<number | null>(null)
  const prevDocStylesRef = React.useRef<{
    cursor: string
    userSelect: string
    webkitUserSelect: string
  } | null>(null)
  const [isDesktop, setIsDesktop] = React.useState(
    () => typeof window !== "undefined" && window.innerWidth >= RESIZE_BREAKPOINT
  )
  const [sheetWidth, setSheetWidth] = React.useState(() =>
    canResize ? readSheetWidth(storageKey) : DEFAULT_SHEET_WIDTH
  )

  const restoreDragState = React.useCallback(() => {
    dragging.current = false
    if (rafRef.current != null && typeof cancelAnimationFrame === "function") {
      cancelAnimationFrame(rafRef.current)
      rafRef.current = null
    }
    pendingWidthRef.current = null
    if (contentRef.current) {
      delete contentRef.current.dataset.resizing
    }
    if (prevDocStylesRef.current && typeof document !== "undefined") {
      const docStyle = document.documentElement.style
      docStyle.cursor = prevDocStylesRef.current.cursor
      if (prevDocStylesRef.current.userSelect) {
        docStyle.setProperty("user-select", prevDocStylesRef.current.userSelect)
      } else {
        docStyle.removeProperty("user-select")
      }
      if (prevDocStylesRef.current.webkitUserSelect) {
        docStyle.setProperty("-webkit-user-select", prevDocStylesRef.current.webkitUserSelect)
      } else {
        docStyle.removeProperty("-webkit-user-select")
      }
      prevDocStylesRef.current = null
    }
  }, [])

  React.useEffect(() => () => restoreDragState(), [restoreDragState])

  React.useEffect(() => {
    if (!canResize) return
    const onResize = () => {
      const desktop = window.innerWidth >= RESIZE_BREAKPOINT
      setIsDesktop(desktop)
      if (!desktop) {
        if (dragging.current) {
          restoreDragState()
          if (contentRef.current) contentRef.current.style.width = ""
        }
        return
      }
      setSheetWidth((w) => clampSheetWidth(w))
    }
    onResize()
    window.addEventListener("resize", onResize)
    return () => window.removeEventListener("resize", onResize)
  }, [canResize, restoreDragState])

  const appliedStyle: React.CSSProperties | undefined =
    canResize && isDesktop
      ? {
          ...style,
          width: `${sheetWidth}px`,
          maxWidth: `${MAX_SHEET_WIDTH_RATIO * 100}vw`,
        }
      : style

  return (
    <SheetPortal>
      <SheetOverlay />
      <SheetPrimitive.Content
        ref={contentRef}
        data-slot="sheet-content"
        data-side={side}
        className={cn(
          "motion-sheet fixed z-50 flex flex-col gap-4 bg-background shadow-xl",
          side === "right" && "inset-y-0 right-0 h-full w-3/4 border-l sm:max-w-sm",
          side === "left" && "inset-y-0 left-0 h-full w-3/4 border-r sm:max-w-sm",
          side === "top" && "inset-x-0 top-0 h-auto border-b",
          side === "bottom" && "inset-x-0 bottom-0 h-auto border-t",
          className
        )}
        style={appliedStyle}
        {...props}
      >
        {canResize && isDesktop && (
          <div
            role="separator"
            tabIndex={0}
            aria-orientation="vertical"
            aria-label={resizeLabel}
            aria-valuemin={MIN_SHEET_WIDTH}
            aria-valuemax={clampSheetWidth(9999)}
            aria-valuenow={sheetWidth}
            data-testid="sheet-resize-handle"
            title={resizeLabel}
            className="group/resize absolute inset-y-0 left-0 z-30 flex w-2 cursor-col-resize touch-none items-center justify-center transition-colors duration-micro ease-out-apple hover:bg-primary/15 focus-visible:bg-primary/20 active:bg-primary/25"
            onKeyDown={(e) => {
              const step = e.shiftKey ? 80 : 32
              let next: number | null = null
              if (e.key === "ArrowLeft") next = clampSheetWidth(sheetWidth + step)
              else if (e.key === "ArrowRight") next = clampSheetWidth(sheetWidth - step)
              else if (e.key === "Home") next = clampSheetWidth(DEFAULT_SHEET_WIDTH)
              if (next != null) {
                e.preventDefault()
                setSheetWidth(next)
                persistSheetWidth(storageKey, next)
              }
            }}
            onPointerDown={(e) => {
              if (!contentRef.current) return
              dragging.current = true
              dragOrigin.current = {
                x: e.clientX,
                width: contentRef.current.getBoundingClientRect().width,
              }
              contentRef.current.dataset.resizing = "true"
              if (typeof document !== "undefined") {
                const docStyle = document.documentElement.style
                prevDocStylesRef.current = {
                  cursor: docStyle.cursor,
                  userSelect: docStyle.getPropertyValue("user-select"),
                  webkitUserSelect: docStyle.getPropertyValue("-webkit-user-select"),
                }
                docStyle.cursor = "col-resize"
                docStyle.setProperty("user-select", "none")
                docStyle.setProperty("-webkit-user-select", "none")
              }
              ;(e.currentTarget as HTMLElement).setPointerCapture(e.pointerId)
              e.preventDefault()
            }}
            onPointerMove={(e) => {
              if (!dragging.current || !contentRef.current) return
              const delta = dragOrigin.current.x - e.clientX
              pendingWidthRef.current = clampSheetWidth(dragOrigin.current.width + delta)
              if (rafRef.current == null) {
                rafRef.current = requestAnimationFrame(() => {
                  rafRef.current = null
                  if (contentRef.current && pendingWidthRef.current != null) {
                    contentRef.current.style.width = `${pendingWidthRef.current}px`
                  }
                })
              }
            }}
            onPointerUp={(e) => {
              if (!dragging.current || !contentRef.current) return
              const finalPending = pendingWidthRef.current
              if (finalPending != null) {
                contentRef.current.style.width = `${finalPending}px`
              }
              restoreDragState()
              try {
                ;(e.currentTarget as HTMLElement).releasePointerCapture(e.pointerId)
              } catch {
                // ignore if already released
              }
              const raw = finalPending ?? parseInt(contentRef.current.style.width, 10)
              if (!Number.isNaN(raw)) {
                const final = clampSheetWidth(raw)
                setSheetWidth(final)
                persistSheetWidth(storageKey, final)
              }
            }}
            onPointerCancel={() => {
              if (!dragging.current || !contentRef.current) return
              restoreDragState()
              contentRef.current.style.width = `${sheetWidth}px`
            }}
            onLostPointerCapture={() => {
              if (!dragging.current || !contentRef.current) return
              const raw = pendingWidthRef.current ?? parseInt(contentRef.current.style.width, 10)
              restoreDragState()
              if (!Number.isNaN(raw)) {
                const final = clampSheetWidth(raw)
                contentRef.current.style.width = `${final}px`
                setSheetWidth(final)
                persistSheetWidth(storageKey, final)
              }
            }}
          >
            <span className="bg-border group-hover/resize:bg-primary/70 group-active/resize:bg-primary h-10 w-0.5 rounded-full transition-[background-color,scale] duration-micro ease-out-apple group-hover/resize:scale-y-115 group-active/resize:scale-y-125" />
          </div>
        )}
        {children}
        {showCloseButton && (
          <SheetPrimitive.Close className="absolute top-3.5 right-3.5 z-20 flex size-7 items-center justify-center rounded-md opacity-70 ring-offset-background transition-[opacity,background-color,color,scale] duration-instant ease-out-apple hover:bg-accent hover:opacity-100 focus:ring-2 focus:ring-ring focus:ring-offset-2 focus:outline-hidden active:scale-(--motion-scale-press-icon) disabled:pointer-events-none">
            <XIcon className="size-4" />
            <span className="sr-only">Close</span>
          </SheetPrimitive.Close>
        )}
      </SheetPrimitive.Content>
    </SheetPortal>
  )
}

function SheetHeader({ className, ...props }: React.ComponentProps<"div">) {
  return (
    <div
      data-slot="sheet-header"
      className={cn("flex flex-col gap-1.5 p-4", className)}
      {...props}
    />
  )
}

function SheetFooter({ className, ...props }: React.ComponentProps<"div">) {
  return (
    <div
      data-slot="sheet-footer"
      className={cn("mt-auto flex flex-col gap-2 p-4", className)}
      {...props}
    />
  )
}

function SheetTitle({
  className,
  ...props
}: React.ComponentProps<typeof SheetPrimitive.Title>) {
  return (
    <SheetPrimitive.Title
      data-slot="sheet-title"
      className={cn("font-semibold text-foreground", className)}
      {...props}
    />
  )
}

function SheetDescription({
  className,
  ...props
}: React.ComponentProps<typeof SheetPrimitive.Description>) {
  return (
    <SheetPrimitive.Description
      data-slot="sheet-description"
      className={cn("text-sm text-muted-foreground", className)}
      {...props}
    />
  )
}

export {
  Sheet,
  SheetTrigger,
  SheetClose,
  SheetContent,
  SheetHeader,
  SheetFooter,
  SheetTitle,
  SheetDescription,
}
