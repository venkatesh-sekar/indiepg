// Table explorer: the "Explore" tab of the Data page. Pick a database, pick a
// table, and browse rows in a data grid with filters, sorting, and pagination —
// no SQL required. Everything is server-side (parameter-bound SQL on the
// read-only role), so million-row tables page just fine.

import {
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
  type ReactNode,
} from "react";
import { useSearchParams } from "react-router-dom";
import {
  flexRender,
  getCoreRowModel,
  useReactTable,
  type ColumnDef,
  type VisibilityState,
} from "@tanstack/react-table";
import {
  ArrowDown,
  ArrowUp,
  ChevronsUpDown,
  ListFilter,
  RefreshCw,
  Search,
  Settings2,
  Table2,
  X,
} from "lucide-react";
import { ApiError, api } from "@/api/client";
import type {
  DatabaseInfo,
  ExploreFilter,
  ExploreFilterOp,
  ExploreSort,
  TableInfo,
  TableRowsResult,
} from "@/api/types";
import { bytes, count, millis } from "@/lib/format";
import { cn } from "@/lib/utils";
import { EmptyState, ErrorNotice, Spinner } from "@/components/ui";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import {
  InputGroup,
  InputGroupAddon,
  InputGroupInput,
} from "@/components/ui/input-group";
import {
  DropdownMenu,
  DropdownMenuCheckboxItem,
  DropdownMenuContent,
  DropdownMenuGroup,
  DropdownMenuLabel,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";
import { Popover, PopoverContent, PopoverTrigger } from "@/components/ui/popover";
import {
  Select,
  SelectContent,
  SelectGroup,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { ToggleGroup, ToggleGroupItem } from "@/components/ui/toggle-group";
import {
  Pagination,
  PaginationContent,
  PaginationItem,
  PaginationNext,
  PaginationPrevious,
} from "@/components/ui/pagination";
import { ScrollArea } from "@/components/ui/scroll-area";
import { Spinner as InlineSpinner } from "@/components/ui/spinner";
import {
  Sheet,
  SheetContent,
  SheetDescription,
  SheetHeader,
  SheetTitle,
} from "@/components/ui/sheet";
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table";
import { Skeleton } from "@/components/ui/skeleton";
import { toast } from "sonner";

type Row = Array<string | number | boolean | null>;

const PAGE_SIZES = [50, 100, 250, 500];

// The filter vocabulary shown to the user. Friendly labels map onto the wire
// operators; "contains"/"starts with" wrap the value in ILIKE wildcards here
// (LIKE specials in the user's text are escaped so "50%" matches literally).
interface UiOp {
  key: string;
  label: string;
  wire: ExploreFilterOp;
  needsValue: boolean;
  toWire?: (value: string) => { value?: string; values?: string[] };
}

function escapeLike(v: string): string {
  return v.replace(/[\\%_]/g, (m) => `\\${m}`);
}

const UI_OPS: UiOp[] = [
  { key: "eq", label: "equals", wire: "eq", needsValue: true },
  { key: "neq", label: "does not equal", wire: "neq", needsValue: true },
  {
    key: "contains",
    label: "contains",
    wire: "ilike",
    needsValue: true,
    toWire: (v) => ({ value: `%${escapeLike(v)}%` }),
  },
  {
    key: "starts_with",
    label: "starts with",
    wire: "ilike",
    needsValue: true,
    toWire: (v) => ({ value: `${escapeLike(v)}%` }),
  },
  { key: "gt", label: "greater than", wire: "gt", needsValue: true },
  { key: "gte", label: "at least (≥)", wire: "gte", needsValue: true },
  { key: "lt", label: "less than", wire: "lt", needsValue: true },
  { key: "lte", label: "at most (≤)", wire: "lte", needsValue: true },
  {
    key: "in",
    label: "is one of (comma-separated)",
    wire: "in",
    needsValue: true,
    toWire: (v) => ({
      values: v.split(",").map((s) => s.trim()).filter((s) => s !== ""),
    }),
  },
  { key: "is_null", label: "is NULL", wire: "is_null", needsValue: false },
  { key: "not_null", label: "is not NULL", wire: "not_null", needsValue: false },
];

/** One staged filter row in the builder (pre-wire form). */
interface DraftFilter {
  column: string;
  opKey: string;
  value: string;
}

function toWireFilters(drafts: DraftFilter[]): ExploreFilter[] {
  const out: ExploreFilter[] = [];
  for (const d of drafts) {
    const op = UI_OPS.find((o) => o.key === d.opKey);
    if (!d.column || !op) continue;
    if (op.needsValue && d.value.trim() === "") continue;
    const wired = op.toWire ? op.toWire(d.value) : { value: d.value };
    out.push({ column: d.column, op: op.wire, value: wired.value ?? "", values: wired.values });
  }
  return out;
}

/** Compact row estimate for the table rail, e.g. 1234567 -> "1.2M". */
function approx(n: number): string {
  if (n < 0) return "—";
  if (n < 1_000) return String(n);
  if (n < 1_000_000) return `${(n / 1_000).toFixed(n < 10_000 ? 1 : 0)}k`;
  return `${(n / 1_000_000).toFixed(1)}M`;
}

function numericType(dataType: string): boolean {
  return /int|numeric|decimal|real|double|money|serial/.test(dataType);
}

/**
 * Offered when a row fetch fails because the panel's own read-only role has no
 * grant on the table (a database created or changed outside the panel's grant
 * paths). Says exactly what the action does before it does it.
 */
function PanelReadRepair({ database, onGranted }: { database: string; onGranted: () => void }) {
  const [busy, setBusy] = useState(false);
  const grant = async () => {
    setBusy(true);
    try {
      await api.grantPanelRead(database);
      toast.success(`The panel can now read ${database}.`);
      onGranted();
    } catch (err) {
      toast.error(err instanceof ApiError ? err.message : "Could not grant panel read access.");
    } finally {
      setBusy(false);
    }
  };
  return (
    <div className="flex flex-wrap items-center gap-3 rounded-lg border p-3 text-sm">
      <p className="min-w-0 flex-1 text-muted-foreground">
        The panel can list the tables in <span className="font-medium text-foreground">{database}</span> but
        isn&apos;t allowed to read their rows. Granting panel read access gives the panel&apos;s own read-only
        role SELECT on every table in {database}, including tables created later. It grants no write access
        and changes nothing for your apps.
      </p>
      <Button type="button" size="sm" onClick={grant} disabled={busy}>
        {busy ? <InlineSpinner data-icon="inline-start" /> : null}
        Grant panel read access
      </Button>
    </div>
  );
}

export function Explorer() {
  const [searchParams, setSearchParams] = useSearchParams();

  const [dbs, setDbs] = useState<DatabaseInfo[] | null>(null);
  const [db, setDb] = useState<string>(() => searchParams.get("db") ?? "");
  const [tables, setTables] = useState<TableInfo[] | null>(null);
  const [tablesError, setTablesError] = useState<ApiError | null>(null);
  // "schema\u0000name" — NUL can't appear in a catalog name, so the key is
  // unambiguous even for table names containing dots.
  const [tableKey, setTableKey] = useState<string>("");

  const [filters, setFilters] = useState<ExploreFilter[]>([]);
  const [sort, setSort] = useState<ExploreSort[]>([]);
  const [page, setPage] = useState(0);
  const [pageSize, setPageSize] = useState(100);

  const [data, setData] = useState<TableRowsResult | null>(null);
  const [loading, setLoading] = useState(false);
  const [rowsError, setRowsError] = useState<ApiError | null>(null);
  const [refreshTick, setRefreshTick] = useState(0);

  const [columnVisibility, setColumnVisibility] = useState<VisibilityState>({});
  const [detailRow, setDetailRow] = useState<Row | null>(null);

  const [schema, tableName] = useMemo(() => {
    const i = tableKey.indexOf("\u0000");
    return i < 0 ? ["", ""] : [tableKey.slice(0, i), tableKey.slice(i + 1)];
  }, [tableKey]);

  // --- databases: load once, then pick a sensible default -------------------
  useEffect(() => {
    let cancelled = false;
    api
      .listDatabases()
      .then((list) => {
        if (cancelled) return;
        setDbs(list);
        setDb((current) => {
          if (current && list.some((d) => d.name === current)) return current;
          // Default to the first app database; "postgres" is the maintenance
          // DB and rarely what an indie hacker wants to look at.
          const app = list.find((d) => d.name !== "postgres");
          return (app ?? list[0])?.name ?? "";
        });
      })
      .catch((err) => {
        if (!cancelled) setTablesError(err instanceof ApiError ? err : null);
      });
    return () => {
      cancelled = true;
    };
  }, []);

  // --- tables: reload when the database changes ------------------------------
  useEffect(() => {
    if (!db) return;
    let cancelled = false;
    setTables(null);
    setTablesError(null);
    api
      .listTables(db)
      .then((list) => {
        if (cancelled) return;
        setTables(list);
        setTableKey((current) => {
          const stillThere = list.some((t) => `${t.schema}\u0000${t.name}` === current);
          if (current && stillThere) return current;
          const fromURL = searchParams.get("table");
          if (fromURL) {
            const match = list.find((t) => `${t.schema}.${t.name}` === fromURL);
            if (match) return `${match.schema}\u0000${match.name}`;
          }
          return list[0] ? `${list[0].schema}\u0000${list[0].name}` : "";
        });
      })
      .catch((err) => {
        if (cancelled) return;
        setTables([]);
        setTablesError(
          err instanceof ApiError ? err : new ApiError(0, { code: "internal", message: String(err) }),
        );
      });
    return () => {
      cancelled = true;
    };
    // searchParams intentionally omitted: the URL is only a hint for the
    // initial selection, not a live driver.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [db]);

  // Selecting a different table resets the view state.
  const selectTable = useCallback((key: string) => {
    setTableKey(key);
    setFilters([]);
    setSort([]);
    setPage(0);
    setColumnVisibility({});
    setData(null);
  }, []);

  // Keep the URL shareable: /data?db=…&table=schema.name
  useEffect(() => {
    if (!db) return;
    setSearchParams(
      (prev) => {
        const next = new URLSearchParams(prev);
        next.set("db", db);
        if (schema && tableName) next.set("table", `${schema}.${tableName}`);
        else next.delete("table");
        return next;
      },
      { replace: true },
    );
  }, [db, schema, tableName, setSearchParams]);

  // --- rows: the one fetch that reacts to every browsing input ---------------
  const abortRef = useRef<AbortController | null>(null);
  useEffect(() => {
    if (!db || !schema || !tableName) return;
    abortRef.current?.abort();
    const ctrl = new AbortController();
    abortRef.current = ctrl;
    setLoading(true);
    setRowsError(null);
    api
      .tableRows(
        db,
        { schema, table: tableName, filters, sort, limit: pageSize, offset: page * pageSize },
        ctrl.signal,
      )
      .then((res) => {
        if (ctrl.signal.aborted) return;
        setData(res);
        setLoading(false);
      })
      .catch((err) => {
        if (ctrl.signal.aborted) return;
        setRowsError(
          err instanceof ApiError ? err : new ApiError(0, { code: "internal", message: String(err) }),
        );
        setLoading(false);
      });
    return () => ctrl.abort();
  }, [db, schema, tableName, filters, sort, page, pageSize, refreshTick]);

  const toggleSort = useCallback((column: string) => {
    setPage(0);
    setSort((current) => {
      const existing = current.find((s) => s.column === column);
      if (!existing) return [{ column, desc: false }];
      if (!existing.desc) return [{ column, desc: true }];
      return [];
    });
  }, []);

  const applyFilters = useCallback((next: ExploreFilter[]) => {
    setFilters(next);
    setPage(0);
  }, []);

  // --- grid ------------------------------------------------------------------
  const gridColumns = useMemo<ColumnDef<Row>[]>(
    () =>
      (data?.columns ?? []).map((c, idx) => ({
        id: c.name,
        accessorFn: (row: Row) => row[idx],
        meta: { dataType: c.data_type, numeric: numericType(c.data_type) },
        header: c.name,
        cell: (info) => (
          <CellValue value={info.getValue() as Row[number]} numeric={numericType(c.data_type)} />
        ),
      })),
    [data?.columns],
  );

  const table = useReactTable({
    data: (data?.rows ?? []) as Row[],
    columns: gridColumns,
    state: { columnVisibility },
    onColumnVisibilityChange: setColumnVisibility,
    getCoreRowModel: getCoreRowModel(),
  });

  const hasNext = data !== null && data.row_count === pageSize;
  const exactPages =
    data && data.total_kind === "exact" ? Math.max(1, Math.ceil(data.total / pageSize)) : null;

  return (
    <div className="grid gap-4 md:grid-cols-[240px_minmax(0,1fr)]">
      <TableRail
        dbs={dbs}
        db={db}
        onDb={(name) => {
          setDb(name);
          setTableKey("");
          setFilters([]);
          setSort([]);
          setPage(0);
          setData(null);
        }}
        tables={tables}
        tablesError={tablesError}
        tableKey={tableKey}
        onSelect={selectTable}
      />

      <div className="flex min-w-0 flex-col gap-3">
        {tableName ? (
          <>
            <div className="flex flex-wrap items-center gap-2">
              <FilterButton columns={data?.columns.map((c) => c.name) ?? []} filters={filters} onApply={applyFilters} />
              <ColumnsButton table={table} disabled={!data} />
              <Button
                type="button"
                variant="outline"
                size="sm"
                onClick={() => setRefreshTick((t) => t + 1)}
                title="Reload this page of rows"
              >
                <RefreshCw data-icon="inline-start" />
                Refresh
              </Button>
              {filters.length > 0 ? (
                <Button
                  type="button"
                  variant="ghost"
                  size="sm"
                  onClick={() => applyFilters([])}
                  title="Remove all filters"
                >
                  <X data-icon="inline-start" />
                  Clear filters
                </Button>
              ) : null}
              <div className="ms-auto flex items-center gap-2 text-sm text-muted-foreground">
                {data ? (
                  <>
                    <span>{totalLabel(data)}</span>
                    <span aria-hidden>·</span>
                    <span>{millis(data.duration_ms)}</span>
                  </>
                ) : null}
              </div>
            </div>

            {rowsError ? <ErrorNotice error={rowsError} /> : null}
            {rowsError?.details?.repair === "panel_read" ? (
              <PanelReadRepair database={db} onGranted={() => setRefreshTick((t) => t + 1)} />
            ) : null}

            <ScrollArea className="rounded-lg border" style={{ maxHeight: "calc(100vh - 21rem)" }}>
              {loading && !data ? (
                <GridSkeleton />
              ) : data ? (
                <Table>
                  <TableHeader>
                    {table.getHeaderGroups().map((hg) => (
                      <TableRow key={hg.id} className="hover:bg-transparent">
                        {hg.headers.map((header) => {
                          const active = sort.find((s) => s.column === header.column.id);
                          return (
                            <TableHead
                              key={header.id}
                              aria-sort={
                                active ? (active.desc ? "descending" : "ascending") : "none"
                              }
                              className="sticky top-0 z-10 border-b bg-background"
                            >
                              <Button
                                type="button"
                                variant="ghost"
                                size="sm"
                                className="group h-auto w-full justify-start px-0 py-0 text-left"
                                onClick={() => toggleSort(header.column.id)}
                                aria-label={`Sort by ${header.column.id}`}
                                title={`Sort by ${header.column.id}`}
                              >
                                <span className="flex flex-col">
                                  <span className="font-medium">
                                    {flexRender(header.column.columnDef.header, header.getContext())}
                                  </span>
                                  <span className="text-[10px] font-normal text-muted-foreground">
                                    {(header.column.columnDef.meta as { dataType?: string })?.dataType}
                                  </span>
                                </span>
                                {active ? (
                                  active.desc ? (
                                    <ArrowDown />
                                  ) : (
                                    <ArrowUp />
                                  )
                                ) : (
                                  <ChevronsUpDown className="text-muted-foreground/50 opacity-0 transition-opacity group-hover:opacity-100" />
                                )}
                              </Button>
                            </TableHead>
                          );
                        })}
                      </TableRow>
                    ))}
                  </TableHeader>
                  <TableBody className={cn(loading && "opacity-50")}>
                    {table.getRowModel().rows.map((row) => (
                      <TableRow
                        key={row.id}
                        className="cursor-pointer"
                        onClick={() => setDetailRow(row.original)}
                        title="Click to see the full row"
                      >
                        {row.getVisibleCells().map((cell) => (
                          <TableCell
                            key={cell.id}
                            className={cn(
                              "max-w-[28rem] truncate font-mono text-xs",
                              (cell.column.columnDef.meta as { numeric?: boolean })?.numeric &&
                                "text-right tabular-nums",
                            )}
                          >
                            {flexRender(cell.column.columnDef.cell, cell.getContext())}
                          </TableCell>
                        ))}
                      </TableRow>
                    ))}
                  </TableBody>
                </Table>
              ) : null}
              {data && data.rows.length === 0 ? (
                <EmptyState
                  title={filters.length > 0 ? "No rows match your filters" : "This table is empty"}
                  hint={
                    filters.length > 0 ? (
                      <Button type="button" variant="outline" size="sm" onClick={() => applyFilters([])}>
                        Clear filters
                      </Button>
                    ) : undefined
                  }
                />
              ) : null}
            </ScrollArea>

            <div className="flex flex-wrap items-center gap-3">
              <ToggleGroup
                type="single"
                value={String(pageSize)}
                onValueChange={(v) => {
                  if (!v) return;
                  setPageSize(Number(v));
                  setPage(0);
                }}
                variant="outline"
                size="sm"
                spacing={0}
                aria-label="Rows per page"
              >
                {PAGE_SIZES.map((n) => (
                  <ToggleGroupItem key={n} value={String(n)} aria-label={`${n} rows per page`}>
                    {n}
                  </ToggleGroupItem>
                ))}
              </ToggleGroup>
              <div className="ms-auto flex items-center gap-3">
                <span className="text-sm text-muted-foreground">
                  Page {count(page + 1)}
                  {exactPages !== null ? ` of ${count(exactPages)}` : ""}
                </span>
                <Pagination className="w-auto">
                  <PaginationContent>
                    <PaginationItem>
                      <PaginationPrevious
                        href="#"
                        aria-disabled={page === 0 || loading}
                        onClick={(e) => {
                          e.preventDefault();
                          if (page === 0 || loading) return;
                          setPage((p) => Math.max(0, p - 1));
                        }}
                      />
                    </PaginationItem>
                    <PaginationItem>
                      <PaginationNext
                        href="#"
                        aria-disabled={!hasNext || loading}
                        onClick={(e) => {
                          e.preventDefault();
                          if (!hasNext || loading) return;
                          setPage((p) => p + 1);
                        }}
                      />
                    </PaginationItem>
                  </PaginationContent>
                </Pagination>
              </div>
            </div>
          </>
        ) : tables && tables.length === 0 && !tablesError ? (
          <EmptyState
            title="No tables in this database yet"
            hint="Create tables from your app (or the SQL tab) and they'll show up here."
          />
        ) : (
          <Spinner label="Loading tables…" />
        )}
      </div>

      <RowDetailSheet
        row={detailRow}
        columns={data?.columns ?? []}
        tableName={tableName}
        onClose={() => setDetailRow(null)}
      />
    </div>
  );
}

function totalLabel(data: TableRowsResult): string {
  switch (data.total_kind) {
    case "exact":
      return `${count(data.total)} ${data.total === 1 ? "row" : "rows"}`;
    case "estimate":
      return `~${approx(data.total)} rows`;
    case "at_least":
      return `${count(data.total)}+ rows`;
  }
}

// --- left rail ---------------------------------------------------------------

function TableRail({
  dbs,
  db,
  onDb,
  tables,
  tablesError,
  tableKey,
  onSelect,
}: {
  dbs: DatabaseInfo[] | null;
  db: string;
  onDb: (name: string) => void;
  tables: TableInfo[] | null;
  tablesError: ApiError | null;
  tableKey: string;
  onSelect: (key: string) => void;
}) {
  const [search, setSearch] = useState("");

  const filtered = useMemo(() => {
    if (!tables) return null;
    const q = search.trim().toLowerCase();
    if (!q) return tables;
    return tables.filter((t) => `${t.schema}.${t.name}`.toLowerCase().includes(q));
  }, [tables, search]);

  // Group by schema, but hide the group header when everything is in public —
  // one less concept for someone who's never heard of schemas.
  const groups = useMemo(() => {
    if (!filtered) return [];
    const bySchema = new Map<string, TableInfo[]>();
    for (const t of filtered) {
      const list = bySchema.get(t.schema) ?? [];
      list.push(t);
      bySchema.set(t.schema, list);
    }
    return [...bySchema.entries()];
  }, [filtered]);
  const onlyPublic = groups.length === 1 && groups[0][0] === "public";

  return (
    <div className="flex min-w-0 flex-col gap-2.5">
      <Select value={db} onValueChange={onDb}>
        <SelectTrigger aria-label="Database" className="w-full">
          <SelectValue placeholder={dbs ? "Pick a database" : "Loading…"} />
        </SelectTrigger>
        <SelectContent>
          <SelectGroup>
            {(dbs ?? []).map((d) => (
              <SelectItem key={d.name} value={d.name}>
                <span className="truncate">{d.name}</span>
                <span className="ms-auto ps-2 text-xs text-muted-foreground">{bytes(d.size_bytes)}</span>
              </SelectItem>
            ))}
          </SelectGroup>
        </SelectContent>
      </Select>

      <InputGroup>
        <InputGroupAddon>
          <Search />
        </InputGroupAddon>
        <InputGroupInput
          value={search}
          onChange={(e) => setSearch(e.target.value)}
          placeholder="Find a table…"
          aria-label="Find a table"
        />
      </InputGroup>

      {tablesError ? <ErrorNotice error={tablesError} /> : null}

      <ScrollArea className="max-h-[calc(100vh-20rem)] min-h-40 pe-1">
        <nav aria-label="Tables" className="flex flex-col gap-0.5">
          {filtered === null && !tablesError ? (
            <div className="flex flex-col gap-1.5 py-1">
              <Skeleton className="h-7 w-full" />
              <Skeleton className="h-7 w-5/6" />
              <Skeleton className="h-7 w-4/6" />
            </div>
          ) : null}
          {groups.map(([schemaName, list]) => (
            <div key={schemaName} className="flex flex-col gap-0.5">
              {!onlyPublic ? (
                <div className="px-2 pt-2 pb-0.5 text-[11px] font-medium uppercase tracking-wide text-muted-foreground">
                  {schemaName}
                </div>
              ) : null}
              {list.map((t) => {
                const key = `${t.schema}\u0000${t.name}`;
                const active = key === tableKey;
                return (
                  <Button
                    key={key}
                    type="button"
                    variant={active ? "secondary" : "ghost"}
                    size="sm"
                    onClick={() => onSelect(key)}
                    aria-current={active ? "true" : undefined}
                    className="w-full justify-start"
                  >
                    <Table2 data-icon="inline-start" />
                    <span className="min-w-0 flex-1 truncate text-left" title={`${t.schema}.${t.name}`}>
                      {t.name}
                    </span>
                    <span className="shrink-0 text-[11px] tabular-nums text-muted-foreground">
                      {approx(t.row_estimate)}
                    </span>
                  </Button>
                );
              })}
            </div>
          ))}
          {filtered !== null && filtered.length === 0 && (tables?.length ?? 0) > 0 ? (
            <p className="px-2 py-3 text-sm text-muted-foreground">No table matches “{search}”.</p>
          ) : null}
        </nav>
      </ScrollArea>
    </div>
  );
}

// --- filter builder ------------------------------------------------------------

function FilterButton({
  columns,
  filters,
  onApply,
}: {
  columns: string[];
  filters: ExploreFilter[];
  onApply: (filters: ExploreFilter[]) => void;
}) {
  const [open, setOpen] = useState(false);
  const [drafts, setDrafts] = useState<DraftFilter[]>([]);

  // Re-seed the drafts from the applied filters whenever the popover opens, so
  // it always reflects what's actually applied (including "Clear filters").
  const seed = useCallback(() => {
    setDrafts(
      filters.length > 0
        ? filters.map((f) => ({
            column: f.column,
            opKey: uiOpKeyForWire(f),
            value: f.values ? f.values.join(", ") : f.value,
          }))
        : [{ column: columns[0] ?? "", opKey: "eq", value: "" }],
    );
  }, [filters, columns]);

  const apply = () => {
    onApply(toWireFilters(drafts));
    setOpen(false);
  };

  return (
    <Popover
      open={open}
      onOpenChange={(next) => {
        setOpen(next);
        if (next) seed();
      }}
    >
      <PopoverTrigger asChild>
        <Button type="button" variant="outline" size="sm" disabled={columns.length === 0}>
          <ListFilter data-icon="inline-start" />
          Filter
          {filters.length > 0 ? (
            <Badge variant="secondary" className="ms-1 px-1.5">
              {filters.length}
            </Badge>
          ) : null}
        </Button>
      </PopoverTrigger>
      <PopoverContent align="start" className="w-[30rem] max-w-[90vw] p-3">
        <div className="flex flex-col gap-2" role="group" aria-label="Filters">
          {drafts.map((d, i) => {
            const op = UI_OPS.find((o) => o.key === d.opKey);
            return (
              <div key={i} className="flex items-center gap-1.5">
                <Select
                  value={d.column}
                  onValueChange={(v) => setDrafts((ds) => ds.map((x, j) => (j === i ? { ...x, column: v } : x)))}
                >
                  <SelectTrigger size="sm" className="w-36 shrink-0" aria-label="Filter column">
                    <SelectValue placeholder="Column" />
                  </SelectTrigger>
                  <SelectContent>
                    <SelectGroup>
                      {columns.map((c) => (
                        <SelectItem key={c} value={c}>
                          {c}
                        </SelectItem>
                      ))}
                    </SelectGroup>
                  </SelectContent>
                </Select>
                <Select
                  value={d.opKey}
                  onValueChange={(v) => setDrafts((ds) => ds.map((x, j) => (j === i ? { ...x, opKey: v } : x)))}
                >
                  <SelectTrigger size="sm" className="w-40 shrink-0" aria-label="Filter operator">
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
                    <SelectGroup>
                      {UI_OPS.map((o) => (
                        <SelectItem key={o.key} value={o.key}>
                          {o.label}
                        </SelectItem>
                      ))}
                    </SelectGroup>
                  </SelectContent>
                </Select>
                {op?.needsValue ? (
                  <Input
                    value={d.value}
                    onChange={(e) =>
                      setDrafts((ds) => ds.map((x, j) => (j === i ? { ...x, value: e.target.value } : x)))
                    }
                    onKeyDown={(e) => {
                      if (e.key === "Enter") apply();
                    }}
                    placeholder="Value"
                    aria-label="Filter value"
                    className="h-8 min-w-0 flex-1 text-sm"
                  />
                ) : (
                  <div className="flex-1" />
                )}
                <Button
                  type="button"
                  variant="ghost"
                  size="icon-sm"
                  onClick={() => setDrafts((ds) => ds.filter((_, j) => j !== i))}
                  aria-label="Remove this filter"
                >
                  <X />
                </Button>
              </div>
            );
          })}
          <div className="flex items-center justify-between pt-1">
            <Button
              type="button"
              variant="ghost"
              size="sm"
              onClick={() => setDrafts((ds) => [...ds, { column: columns[0] ?? "", opKey: "eq", value: "" }])}
            >
              + Add filter
            </Button>
            <Button type="button" size="sm" onClick={apply}>
              Apply
            </Button>
          </div>
        </div>
      </PopoverContent>
    </Popover>
  );
}

/** Maps an applied wire filter back to the UI op key for re-editing. */
function uiOpKeyForWire(f: ExploreFilter): string {
  if (f.op === "ilike") {
    if (f.value.startsWith("%") && f.value.endsWith("%")) return "contains";
    if (f.value.endsWith("%")) return "starts_with";
  }
  const match = UI_OPS.find((o) => o.wire === f.op && !o.toWire);
  return match?.key ?? "eq";
}

// --- column visibility ---------------------------------------------------------

function ColumnsButton({
  table,
  disabled,
}: {
  table: ReturnType<typeof useReactTable<Row>>;
  disabled: boolean;
}) {
  const all = table.getAllLeafColumns();
  const hidden = all.filter((c) => !c.getIsVisible()).length;
  return (
    <DropdownMenu>
      <DropdownMenuTrigger asChild>
        <Button type="button" variant="outline" size="sm" disabled={disabled}>
          <Settings2 data-icon="inline-start" />
          Columns
          {hidden > 0 ? (
            <Badge variant="secondary" className="ms-1 px-1.5">
              {all.length - hidden}/{all.length}
            </Badge>
          ) : null}
        </Button>
      </DropdownMenuTrigger>
      <DropdownMenuContent align="start" className="max-h-72 overflow-y-auto">
        <DropdownMenuLabel>Show columns</DropdownMenuLabel>
        <DropdownMenuSeparator />
        <DropdownMenuGroup>
          {all.map((column) => (
            <DropdownMenuCheckboxItem
              key={column.id}
              checked={column.getIsVisible()}
              onCheckedChange={(v) => column.toggleVisibility(!!v)}
              onSelect={(e) => e.preventDefault()}
            >
              {column.id}
            </DropdownMenuCheckboxItem>
          ))}
        </DropdownMenuGroup>
      </DropdownMenuContent>
    </DropdownMenu>
  );
}

// --- cells & row detail ----------------------------------------------------------

function CellValue({ value, numeric }: { value: Row[number]; numeric: boolean }): ReactNode {
  if (value === null) return <span className="italic text-muted-foreground/70">NULL</span>;
  if (typeof value === "boolean") {
    return (
      <span className={cn(value ? "text-success" : "text-muted-foreground")}>
        {String(value)}
      </span>
    );
  }
  if (value === "") return <span className="italic text-muted-foreground/70">empty</span>;
  return <span className={cn(numeric && "tabular-nums")}>{String(value)}</span>;
}

function RowDetailSheet({
  row,
  columns,
  tableName,
  onClose,
}: {
  row: Row | null;
  columns: TableRowsResult["columns"];
  tableName: string;
  onClose: () => void;
}) {
  const copyJSON = async () => {
    if (!row) return;
    const obj: Record<string, unknown> = {};
    columns.forEach((c, i) => {
      obj[c.name] = row[i];
    });
    try {
      if (!navigator.clipboard?.writeText) throw new Error("clipboard unavailable");
      await navigator.clipboard.writeText(JSON.stringify(obj, null, 2));
      toast.success("Row copied as JSON.");
    } catch {
      toast.error("Couldn't copy — your browser blocks the clipboard on plain HTTP.");
    }
  };

  return (
    <Sheet open={row !== null} onOpenChange={(open) => (!open ? onClose() : undefined)}>
      <SheetContent className="w-full sm:max-w-md">
        <SheetHeader>
          <SheetTitle>Row details</SheetTitle>
          <SheetDescription>
            One row from <code className="font-mono">{tableName}</code> — read-only.
          </SheetDescription>
        </SheetHeader>
        <ScrollArea className="min-h-0 flex-1 px-4 pb-4">
          <div className="flex flex-col gap-3">
            <div>
              <Button type="button" variant="outline" size="sm" onClick={copyJSON}>
                Copy as JSON
              </Button>
            </div>
            {row ? (
              <Table>
                <TableBody>
                  {columns.map((c, i) => (
                    <TableRow key={c.name}>
                      <TableCell className="align-top">
                        <div className="flex flex-col gap-0.5">
                          <span className="font-medium">{c.name}</span>
                          <span className="text-[10px] text-muted-foreground">{c.data_type}</span>
                        </div>
                      </TableCell>
                      <TableCell className="whitespace-pre-wrap break-all font-mono text-xs">
                        {row[i] === null ? (
                          <span className="italic text-muted-foreground/70">NULL</span>
                        ) : (
                          String(row[i])
                        )}
                      </TableCell>
                    </TableRow>
                  ))}
                </TableBody>
              </Table>
            ) : null}
          </div>
        </ScrollArea>
      </SheetContent>
    </Sheet>
  );
}

// --- loading -----------------------------------------------------------------

function GridSkeleton() {
  return (
    <div className="flex flex-col gap-2 p-3" role="status" aria-label="Loading rows">
      <Skeleton className="h-8 w-full" />
      {Array.from({ length: 8 }).map((_, i) => (
        <Skeleton key={i} className="h-7 w-full" />
      ))}
    </div>
  );
}
