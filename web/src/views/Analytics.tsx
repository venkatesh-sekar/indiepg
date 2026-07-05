// Analytics: compact in-panel trends from the local telemetry buffer plus
// best-effort slow-query stats from pg_stat_statements.

import { useEffect, useRef, useState } from "react";
import { Line, LineChart, YAxis } from "recharts";
import { api } from "@/api/client";
import { bytes, count, dateTime, millis, pct, ratioPct } from "@/lib/format";
import { usePolling } from "@/lib/hooks";
import {
  Badge,
  Callout,
  EmptyState,
  ErrorNotice,
  PageHeader,
  StaleBanner,
} from "@/components/ui";
import { Skeleton } from "@/components/ui/skeleton";
import {
  Card,
  CardAction,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
} from "@/components/ui/card";
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table";
import {
  ToggleGroup,
  ToggleGroupItem,
} from "@/components/ui/toggle-group";
import {
  ChartContainer,
  ChartTooltip,
  ChartTooltipContent,
  type ChartConfig,
} from "@/components/ui/chart";
import type {
  AnalyticsData,
  AnalyticsPoint,
  AnalyticsRange,
  AnalyticsSeries,
} from "@/api/types";

const POLL_MS = 10_000;
const RANGES: Array<{ value: AnalyticsRange; label: string }> = [
  { value: "1h", label: "1h" },
  { value: "6h", label: "6h" },
  { value: "24h", label: "24h" },
  { value: "7d", label: "7d" },
  { value: "30d", label: "30d" },
];

const sparklineConfig = {
  value: {
    label: "Value",
    color: "var(--chart-1)",
  },
} satisfies ChartConfig;

export function Analytics() {
  const [range, setRange] = useState<AnalyticsRange>("24h");
  const mounted = useRef(false);
  const state = usePolling<AnalyticsData>(
    (signal) => api.analytics(range, signal),
    POLL_MS,
  );

  useEffect(() => {
    if (!mounted.current) {
      mounted.current = true;
      return;
    }
    state.reload();
  }, [range]);

  if (state.loading && !state.data) return <AnalyticsSkeleton />;
  if (state.error && !state.data) return <ErrorNotice error={state.error} />;
  if (!state.data) return null;

  return (
    <div className="mx-auto flex max-w-[1180px] flex-col gap-5">
      <PageHeader
        title="Analytics"
        description="Compact local trends for the server and Postgres."
        actions={
          <ToggleGroup
            type="single"
            value={range}
            onValueChange={(next) => {
              if (next) setRange(next as AnalyticsRange);
            }}
            variant="outline"
            size="sm"
            spacing={0}
            aria-label="Analytics range"
          >
            {RANGES.map((r) => (
              <ToggleGroupItem key={r.value} value={r.value} aria-label={r.label}>
                {r.label}
              </ToggleGroupItem>
            ))}
          </ToggleGroup>
        }
      />

      {state.error ? <StaleBanner error={state.error} /> : null}

      <div className="grid gap-4 md:grid-cols-2 xl:grid-cols-4">
        {state.data.series.map((series) => (
          <MetricCard key={series.metric} series={series} />
        ))}
      </div>

      <SlowQueries data={state.data} />
    </div>
  );
}

function MetricCard({ series }: { series: AnalyticsSeries }) {
  const hasData = series.points.length > 0;
  return (
    <Card>
      <CardHeader>
        <CardTitle>{series.label}</CardTitle>
        <CardDescription>{hasData ? `${series.points.length} buckets` : "No samples"}</CardDescription>
        <CardAction>
          <Badge tone={hasData ? "info" : "neutral"}>{series.unit}</Badge>
        </CardAction>
      </CardHeader>
      <CardContent className="flex flex-col gap-3">
        <div className="flex items-baseline justify-between gap-3">
          <span className="text-3xl font-bold tabular-nums">
            {hasData ? formatSeriesValue(series.latest, series.unit) : "—"}
          </span>
          <span className="text-right text-xs text-muted-foreground">
            avg {hasData ? formatSeriesValue(series.avg, series.unit) : "—"}
          </span>
        </div>
        <Sparkline points={series.points} unit={series.unit} />
        <div className="grid grid-cols-2 gap-2 text-xs text-muted-foreground">
          <span>min {hasData ? formatSeriesValue(series.min, series.unit) : "—"}</span>
          <span className="text-right">max {hasData ? formatSeriesValue(series.max, series.unit) : "—"}</span>
        </div>
      </CardContent>
    </Card>
  );
}

function Sparkline({ points, unit }: { points: AnalyticsPoint[]; unit: string }) {
  if (points.length === 0) {
    return (
      <div className="grid h-24 place-items-center rounded-md bg-muted/40 text-xs text-muted-foreground">
        No data
      </div>
    );
  }

  const values = points.map((p) => p.value);
  const min = Math.min(...values);
  const max = Math.max(...values);
  const domainPad = (max - min || 1) * 0.12;
  const data = points.map((p) => ({
    ts: p.ts,
    value: p.value,
  }));

  return (
    <ChartContainer
      config={sparklineConfig}
      className="h-24 w-full rounded-md bg-muted/30"
      aria-label={`${unit} trend`}
    >
      <LineChart accessibilityLayer data={data} margin={{ top: 8, right: 4, bottom: 8, left: 4 }}>
        <YAxis hide domain={[min - domainPad, max + domainPad]} />
        <ChartTooltip
          content={
            <ChartTooltipContent
              hideLabel
              formatter={(value) => formatSeriesValue(Number(value), unit)}
            />
          }
        />
        <Line
          type="monotone"
          dataKey="value"
          stroke="var(--color-value)"
          strokeWidth={2}
          dot={false}
          isAnimationActive={false}
        />
      </LineChart>
    </ChartContainer>
  );
}

function SlowQueries({ data }: { data: AnalyticsData }) {
  const slow = data.slow_queries;
  return (
    <Card>
      <CardHeader>
        <CardTitle>Slow queries</CardTitle>
        <CardDescription>
          Mean execution time from pg_stat_statements · refreshed every 10s
        </CardDescription>
        <CardAction>
          {slow.available ? <Badge tone="ok">Available</Badge> : <Badge tone="neutral">Unavailable</Badge>}
        </CardAction>
      </CardHeader>
      <CardContent className="flex flex-col gap-3">
        {!slow.available ? (
          <Callout tone="info">{slow.reason ?? "Slow-query stats are not available."}</Callout>
        ) : slow.rows.length === 0 ? (
          <EmptyState title="No slow queries yet" hint="Stats will appear after Postgres records query activity." />
        ) : (
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead className="min-w-[360px]">Query</TableHead>
                <TableHead className="text-right">Calls</TableHead>
                <TableHead className="text-right">Mean</TableHead>
                <TableHead className="text-right">Max</TableHead>
                <TableHead className="text-right">Total</TableHead>
                <TableHead className="text-right">Rows</TableHead>
                <TableHead className="text-right">Read</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {slow.rows.map((row) => (
                <TableRow key={row.query_id}>
                  <TableCell className="max-w-[520px] whitespace-normal font-mono text-xs leading-relaxed">
                    {row.query}
                  </TableCell>
                  <TableCell className="text-right tabular-nums">{count(row.calls)}</TableCell>
                  <TableCell className="text-right tabular-nums">{millis(row.mean_ms)}</TableCell>
                  <TableCell className="text-right tabular-nums">{millis(row.max_ms)}</TableCell>
                  <TableCell className="text-right tabular-nums">{millis(row.total_ms)}</TableCell>
                  <TableCell className="text-right tabular-nums">{count(row.rows)}</TableCell>
                  <TableCell className="text-right tabular-nums">{bytes(row.shared_blks_read * 8192)}</TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        )}
        <p className="text-xs text-muted-foreground">
          Showing {data.range_label} from <time dateTime={data.from}>{dateTime(data.from)}</time> to{" "}
          <time dateTime={data.to}>{dateTime(data.to)}</time>.
        </p>
      </CardContent>
    </Card>
  );
}

function formatSeriesValue(value: number, unit: string): string {
  if (unit === "%") return pct(value);
  if (unit === "ratio") return ratioPct(value);
  if (unit === "connections") return count(value);
  if (unit === "tx/s") return `${value.toFixed(value >= 10 ? 0 : 1)}/s`;
  return count(value);
}

function AnalyticsSkeleton() {
  return (
    <div className="mx-auto flex max-w-[1180px] flex-col gap-5" role="status" aria-label="Loading analytics…">
      <div className="flex items-start justify-between gap-4">
        <div className="flex flex-col gap-2">
          <Skeleton className="h-7 w-36" />
          <Skeleton className="h-4 w-72" />
        </div>
        <Skeleton className="h-8 w-52" />
      </div>
      <div className="grid gap-4 md:grid-cols-2 xl:grid-cols-4">
        {Array.from({ length: 4 }).map((_, i) => (
          <Skeleton key={i} className="h-64" />
        ))}
      </div>
      <Skeleton className="h-80" />
    </div>
  );
}
