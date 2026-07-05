import { describe, it, expect, vi, beforeEach } from "vitest";
import { render, screen, fireEvent } from "@testing-library/react";
import type { AsyncState } from "@/lib/hooks";
import type { AnalyticsData } from "@/api/types";

const reload = vi.fn();
const pollState = vi.hoisted(() => ({ current: null as unknown }));
vi.mock("@/lib/hooks", () => ({
  usePolling: () => pollState.current,
}));

import { Analytics } from "./Analytics";

function state(over: Partial<AsyncState<AnalyticsData>>): AsyncState<AnalyticsData> {
  return { data: null, error: null, loading: false, reload, ...over };
}

const SAMPLE: AnalyticsData = {
  range: "24h",
  range_label: "24 hours",
  from: "2026-07-04T10:00:00Z",
  to: "2026-07-05T10:00:00Z",
  bucket_seconds: 900,
  series: [
    {
      metric: "host.cpu.percent",
      label: "CPU",
      unit: "%",
      latest: 22,
      avg: 15,
      min: 10,
      max: 22,
      points: [
        { ts: "2026-07-05T09:45:00Z", value: 10, min: 10, max: 10, count: 1 },
        { ts: "2026-07-05T10:00:00Z", value: 22, min: 22, max: 22, count: 1 },
      ],
    },
    {
      metric: "pg.connections",
      label: "Connections",
      unit: "connections",
      latest: 7,
      avg: 5,
      min: 3,
      max: 7,
      points: [{ ts: "2026-07-05T10:00:00Z", value: 7, min: 7, max: 7, count: 1 }],
    },
  ],
  slow_queries: {
    available: true,
    rows: [
      {
        query_id: "1",
        query: "SELECT * FROM invoices WHERE account_id = $1",
        calls: 12,
        total_ms: 1200,
        mean_ms: 100,
        max_ms: 250,
        rows: 48,
        shared_blks_read: 3,
      },
    ],
  },
};

describe("Analytics", () => {
  beforeEach(() => {
    reload.mockClear();
    pollState.current = null;
  });

  it("renders compact metric cards and slow-query rows", () => {
    pollState.current = state({ data: SAMPLE });
    render(<Analytics />);

    expect(screen.getByText("Analytics")).toBeInTheDocument();
    expect(screen.getByText("CPU")).toBeInTheDocument();
    expect(screen.getByText("Connections")).toBeInTheDocument();
    expect(screen.getByText("22%")).toBeInTheDocument();
    expect(screen.getByText("SELECT * FROM invoices WHERE account_id = $1")).toBeInTheDocument();
    expect(screen.getByText("Available")).toBeInTheDocument();
  });

  it("shows an unavailable callout when slow-query stats cannot be read", () => {
    pollState.current = state({
      data: {
        ...SAMPLE,
        slow_queries: {
          available: false,
          reason: "Postgres is not connected.",
          rows: [],
        },
      },
    });
    render(<Analytics />);

    expect(screen.getByText("Unavailable")).toBeInTheDocument();
    expect(screen.getByText("Postgres is not connected.")).toBeInTheDocument();
  });

  it("reloads when a different range is selected", () => {
    pollState.current = state({ data: SAMPLE });
    render(<Analytics />);

    fireEvent.click(screen.getByRole("radio", { name: "30d" }));
    expect(reload).toHaveBeenCalled();
  });

  it("shows a labeled loading skeleton on first load", () => {
    pollState.current = state({ loading: true });
    render(<Analytics />);
    expect(screen.getByRole("status", { name: "Loading analytics…" })).toBeInTheDocument();
  });
});
