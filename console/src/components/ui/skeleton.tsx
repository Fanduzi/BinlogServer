import { cn } from "@/lib/utils"

function Skeleton({ className, ...props }: React.ComponentProps<"div">) {
  return (
    <div
      data-slot="skeleton"
      className={cn(
        "relative overflow-hidden rounded-md bg-muted after:pointer-events-none after:absolute after:inset-0 after:bg-linear-to-r after:from-transparent after:via-(--skeleton-sheen) after:to-transparent after:animate-[motion-shimmer_var(--motion-duration-shimmer)_linear_infinite]",
        className
      )}
      {...props}
    />
  )
}

export { Skeleton }
