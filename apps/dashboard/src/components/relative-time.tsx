import { memo, useMemo } from "react";

import { useAdaptiveNow, useNow } from "@/hooks/use-now";
import { formatAbsoluteTime, formatDuration, formatRelativeTime } from "@/lib/time";

/**
 * Leaf relative timestamp backed by the shared adaptive clock. Isolates periodic ticks to a single
 * text node and memoizes the absolute tooltip string so parent tables do not re-render on ticks.
 */
export const RelativeTime = memo(function RelativeTime({
  timestamp,
  className,
  emptyTitle,
  showTitle = true,
  prefix = "",
}: {
  timestamp: number;
  className?: string;
  emptyTitle?: string;
  showTitle?: boolean;
  prefix?: string;
}) {
  const now = useAdaptiveNow(timestamp);
  const title = useMemo(() => {
    if (!showTitle) return undefined;
    return timestamp > 0 ? formatAbsoluteTime(timestamp) : emptyTitle;
  }, [emptyTitle, showTitle, timestamp]);

  return (
    <span className={className} title={title}>
      {prefix}
      {formatRelativeTime(timestamp, now)}
    </span>
  );
});

/**
 * Leaf elapsed-duration readout. Finished intervals (`end !== undefined`) subscribe to no timer
 * and never re-render; live intervals tick on the shared 5 s clock.
 */
export const LiveDuration = memo(function LiveDuration({
  start,
  end,
  prefix = "",
  className,
}: {
  start: number;
  end?: number;
  prefix?: string;
  className?: string;
}) {
  const now = useNow(end === undefined ? 5_000 : 0);
  const elapsed = (end ?? now) - start;
  const text = `${prefix}${formatDuration(elapsed)}`;
  return className === undefined ? <>{text}</> : <span className={className}>{text}</span>;
});
