import { memo, useCallback, useId, useMemo, useRef, useState, type PointerEvent } from "react";

import { formatElapsed } from "@/lib/metrics";

/**
 * A dependency-free SVG time-series chart for one measure family: one y-axis, at most two
 * series, an optional dashed reference line (what the Attempt was allotted), and a crosshair
 * that reads every series at the hovered bucket.
 *
 * The two series use the product accent and the info colour from the Era tokens. Both meet
 * WCAG AA as text on the card surface in each theme, so each also clears the 3:1 a chart mark
 * needs, and the second series is drawn as a line over the first one's area.
 */
const SERIES_COLORS = ["var(--era-accent)", "var(--era-info)"] as const;

/** The first series is drawn as an area, a second one as a line over it. */
export type ChartSeries = {
  name: string;
  values: Array<number | undefined>;
};

const WIDTH = 640;
const HEIGHT = 168;
const PAD = { top: 10, right: 12, bottom: 22, left: 64 };
const PLOT_WIDTH = WIDTH - PAD.left - PAD.right;
const PLOT_HEIGHT = HEIGHT - PAD.top - PAD.bottom;

/**
 * A round axis top at or above value. Byte measures round in binary units, so a 16 GiB limit
 * reads against 0, 10 and 20 GiB rather than 0, 9.3 and 18.6.
 */
function niceCeiling(value: number, binary: boolean): number {
  if (value <= 0) return 1;
  if (binary && value >= 1024) {
    const unit = 1024 ** Math.floor(Math.log(value) / Math.log(1024));
    return niceCeiling(value / unit, false) * unit;
  }
  const magnitude = 10 ** Math.floor(Math.log10(value));
  for (const step of [1, 1.25, 1.5, 2, 2.5, 3, 4, 5, 6, 8, 10]) {
    if (step * magnitude >= value) return step * magnitude;
  }
  return 10 * magnitude;
}

/** O(log N) lookup of the sorted bucket closest to `target` seconds. */
function nearestBucket(seconds: readonly number[], target: number): number {
  let lo = 0;
  let hi = seconds.length - 1;
  while (lo < hi) {
    const mid = (lo + hi) >> 1;
    if (seconds[mid] < target) lo = mid + 1;
    else hi = mid;
  }
  if (lo > 0 && Math.abs(seconds[lo - 1] - target) < Math.abs(seconds[lo] - target)) {
    return lo - 1;
  }
  return lo;
}

type PlotGeometry = {
  span: number;
  yMax: number;
  baseline: number;
  ticks: [number, number, number];
  xTicks: [number, number, number];
  areaPath: string | undefined;
  line0Path: string | undefined;
  line1Path: string | undefined;
  refY: number | undefined;
};

function buildPath(
  seconds: readonly number[],
  values: ReadonlyArray<number | undefined>,
  span: number,
  yMax: number,
): string {
  const parts: string[] = [];
  for (let index = 0; index < values.length; index += 1) {
    const px = PAD.left + (seconds[index] / span) * PLOT_WIDTH;
    const py = PAD.top + PLOT_HEIGHT - ((values[index] ?? 0) / yMax) * PLOT_HEIGHT;
    parts.push(`${index === 0 ? "M" : "L"}${px},${py}`);
  }
  return parts.join(" ");
}

const StaticPlotLayers = memo(function StaticPlotLayers({
  clipId,
  geometry,
  referenceLabel,
  format,
}: {
  clipId: string;
  geometry: PlotGeometry;
  referenceLabel: string | undefined;
  format: (value: number) => string;
}) {
  const { span, yMax, ticks, xTicks, areaPath, line0Path, line1Path, refY } = geometry;
  const x = (second: number) => PAD.left + (second / span) * PLOT_WIDTH;
  const y = (value: number) => PAD.top + PLOT_HEIGHT - (value / yMax) * PLOT_HEIGHT;

  return (
    <>
      <defs>
        <clipPath id={clipId}>
          <rect x={PAD.left} y={PAD.top} width={PLOT_WIDTH} height={PLOT_HEIGHT} />
        </clipPath>
      </defs>
      {ticks.map((tick) => (
        <g key={tick}>
          <line
            x1={PAD.left}
            x2={WIDTH - PAD.right}
            y1={y(tick)}
            y2={y(tick)}
            stroke="var(--border)"
            strokeWidth={1}
          />
          <text
            x={PAD.left - 8}
            y={y(tick)}
            dy="0.32em"
            textAnchor="end"
            className="fill-subtle-foreground text-[10px] tabular-nums"
          >
            {format(tick)}
          </text>
        </g>
      ))}
      {xTicks.map((second, index) => (
        <text
          key={second}
          x={x(second)}
          y={HEIGHT - 6}
          textAnchor={index === 0 ? "start" : index === 2 ? "end" : "middle"}
          className="fill-subtle-foreground text-[10px] tabular-nums"
        >
          {formatElapsed(second)}
        </text>
      ))}
      <g clipPath={`url(#${clipId})`}>
        {areaPath !== undefined && line0Path !== undefined && (
          <>
            <path d={areaPath} fill={SERIES_COLORS[0]} fillOpacity={0.22} />
            <path
              d={line0Path}
              fill="none"
              stroke={SERIES_COLORS[0]}
              strokeWidth={2}
              strokeLinejoin="round"
            />
          </>
        )}
        {line1Path !== undefined && (
          <path
            d={line1Path}
            fill="none"
            stroke={SERIES_COLORS[1]}
            strokeWidth={2}
            strokeLinejoin="round"
          />
        )}
      </g>
      {refY !== undefined && referenceLabel !== undefined && (
        <g>
          <line
            x1={PAD.left}
            x2={WIDTH - PAD.right}
            y1={refY}
            y2={refY}
            stroke="var(--muted-foreground)"
            strokeWidth={1}
            strokeDasharray="4 4"
          />
          <text
            x={WIDTH - PAD.right}
            y={refY - 4}
            textAnchor="end"
            className="fill-muted-foreground text-[10px]"
          >
            {referenceLabel}
          </text>
        </g>
      )}
    </>
  );
});

export const MetricChart = memo(function MetricChart({
  title,
  seconds,
  series,
  reference,
  format,
  binary = false,
}: {
  title: string;
  seconds: number[];
  series: ChartSeries[];
  reference?: { label: string; value: number };
  format: (value: number) => string;
  /** The measure is bytes or bytes per second. */
  binary?: boolean;
}) {
  const clipId = useId();
  const [hover, setHover] = useState<number | undefined>(undefined);
  const rectRef = useRef<{ left: number; width: number } | undefined>(undefined);

  const geometry = useMemo<PlotGeometry>(() => {
    const last = seconds.length > 0 ? seconds[seconds.length - 1] : 0;
    const span = Math.max(last, 1);
    let peak = reference?.value ?? 0;
    for (const line of series) {
      for (const value of line.values) {
        if (value !== undefined && value > peak) peak = value;
      }
    }
    const yMax = niceCeiling(peak * 1.05, binary);
    const baseline = PAD.top + PLOT_HEIGHT;

    let line0Path: string | undefined;
    let areaPath: string | undefined;
    if (series[0] !== undefined && seconds.length > 0) {
      line0Path = buildPath(seconds, series[0].values, span, yMax);
      const xFirst = PAD.left + (seconds[0] / span) * PLOT_WIDTH;
      const xLast = PAD.left + (seconds[seconds.length - 1] / span) * PLOT_WIDTH;
      areaPath = `${line0Path} L${xLast},${baseline} L${xFirst},${baseline} Z`;
    }
    const line1Path =
      series[1] !== undefined && seconds.length > 0
        ? buildPath(seconds, series[1].values, span, yMax)
        : undefined;
    const refY =
      reference === undefined
        ? undefined
        : PAD.top + PLOT_HEIGHT - (reference.value / yMax) * PLOT_HEIGHT;

    return {
      span,
      yMax,
      baseline,
      ticks: [0, yMax / 2, yMax],
      xTicks: [0, span / 2, span],
      areaPath,
      line0Path,
      line1Path,
      refY,
    };
  }, [binary, reference, seconds, series]);

  const onPointerEnter = useCallback((event: PointerEvent<SVGSVGElement>) => {
    const box = event.currentTarget.getBoundingClientRect();
    rectRef.current = { left: box.left, width: box.width };
  }, []);

  const onPointerMove = useCallback(
    (event: PointerEvent<SVGSVGElement>) => {
      if (seconds.length === 0) return;
      let box = rectRef.current;
      if (box === undefined || box.width <= 0) {
        const measured = event.currentTarget.getBoundingClientRect();
        box = { left: measured.left, width: measured.width };
        rectRef.current = box;
      }
      const second =
        ((((event.clientX - box.left) / box.width) * WIDTH - PAD.left) / PLOT_WIDTH) *
        geometry.span;
      const nearest = nearestBucket(seconds, second);
      setHover((previous) => (previous === nearest ? previous : nearest));
    },
    [geometry.span, seconds],
  );

  const onPointerLeave = useCallback(() => {
    rectRef.current = undefined;
    setHover(undefined);
  }, []);

  const hoverX =
    hover !== undefined && hover < seconds.length
      ? PAD.left + (seconds[hover] / geometry.span) * PLOT_WIDTH
      : undefined;

  return (
    <figure className="min-w-0 rounded-lg border border-border bg-card p-4">
      <figcaption className="flex flex-wrap items-baseline justify-between gap-2">
        <span className="text-sm font-medium text-foreground">{title}</span>
        {series.length > 1 && (
          <span className="flex items-center gap-3 text-[11px] text-muted-foreground">
            {series.map((line, index) => (
              <span key={line.name} className="flex items-center gap-1.5">
                <span
                  className="inline-block h-0.5 w-3 rounded-full"
                  style={{ backgroundColor: SERIES_COLORS[index] }}
                />
                {line.name}
              </span>
            ))}
          </span>
        )}
      </figcaption>
      <div className="relative mt-3">
        <svg
          viewBox={`0 0 ${WIDTH} ${HEIGHT}`}
          className="block h-auto w-full touch-none select-none"
          role="img"
          aria-label={`${title} over the Attempt`}
          onPointerEnter={onPointerEnter}
          onPointerMove={onPointerMove}
          onPointerLeave={onPointerLeave}
        >
          <StaticPlotLayers
            clipId={clipId}
            geometry={geometry}
            referenceLabel={reference?.label}
            format={format}
          />
          {hoverX !== undefined && (
            <line
              x1={hoverX}
              x2={hoverX}
              y1={PAD.top}
              y2={geometry.baseline}
              stroke="var(--muted-foreground)"
              strokeWidth={1}
            />
          )}
        </svg>
        {hover !== undefined && hoverX !== undefined && (
          <div
            className="pointer-events-none absolute top-0 z-10 min-w-36 rounded-md border border-border bg-popover px-2.5 py-2 text-[11px] shadow-lg"
            style={
              hoverX > WIDTH / 2
                ? { right: `${(1 - (hoverX - 8) / WIDTH) * 100}%` }
                : { left: `${((hoverX + 8) / WIDTH) * 100}%` }
            }
          >
            <p className="mb-1 tabular-nums text-subtle-foreground">
              {formatElapsed(seconds[hover])}
            </p>
            {series.map((line, index) => (
              <p key={line.name} className="flex items-center gap-2">
                <span
                  className="inline-block h-0.5 w-3 rounded-full"
                  style={{ backgroundColor: SERIES_COLORS[index] }}
                />
                <span className="font-medium tabular-nums text-foreground">
                  {line.values[hover] === undefined ? "–" : format(line.values[hover])}
                </span>
                <span className="text-muted-foreground">{line.name}</span>
              </p>
            ))}
          </div>
        )}
      </div>
    </figure>
  );
});
