# Table Explorer (Supabase-style data browsing)

**Date:** 2026-07-05
**Status:** approved (brainstormed in-session)

## Goal

Replace the Query page with a **Data** page whose default mode is a
Supabase-style table explorer: pick a database, pick a table, browse rows in a
polished grid with filters, sorting, and pagination — no SQL required. Raw SQL
stays available as a second tab (unchanged behavior). Everything is
**read-only**: the whole feature rides the existing hardened read path
(`indiepg_readonly` role, `default_transaction_read_only`, 30s
statement_timeout).

Audience: indie hackers. The screen must be easy and dumb-proof — sensible
defaults, no jargon, no way to hurt the database.

## Backend

Two new authenticated endpoints (routes in `internal/server/router.go`):

- `GET /api/databases/{name}/tables` → wires up the existing (previously
  unrouted) `pg.Manager.ListTables`: schema, name, row estimate, size. Powers
  the left rail.
- `POST /api/databases/{name}/table-rows` → new `pg.Manager.ExploreRows`.
  Body: `{schema, table, filters, sort, limit, offset}`. Response: columns
  (name, data_type, not_null from the catalog), rows (normalized like the
  query box), row_count, total + total_kind, duration_ms.

No separate columns endpoint: the rows response carries the column metadata,
so selecting a table is one round-trip.

### Row fetch (internal/pg/explore.go)

- `buildRowsQuery(req, columns)` is a **pure function** (unit-testable) that
  emits SQL + bound args. Identifiers are validated against the table's actual
  catalog columns and quoted with `core.QuoteIdent`; values are always bound
  as parameters — user input never lands in the SQL string.
- Filter ops: `eq, neq, gt, gte, lt, lte, like, ilike, is_null, not_null, in`.
  Typed comparisons cast the *parameter* to the column's catalog type
  (`col > $1::bigint`), so numeric/date comparisons are correct (not text
  ordering). `like/ilike` compare on `col::text`. `in` binds a `text[]` and
  casts each element.
- Sort: validated column + asc/desc, `NULLS LAST`.
- Pagination: `limit` clamped to 1..500 (default 100), `offset >= 0`.
- Row count: a **bounded count** — `SELECT count(*) FROM (SELECT 1 … LIMIT
  50001) c`. Exact when under the cap; when capped: with no filters the
  planner estimate (reltuples) is reported as `total_kind: "estimate"`,
  with filters `"at_least"` 50000. Never an unbounded `COUNT(*)` on a huge
  table.

### Catalog-name validation fix

`ValidateIdentifier` rejects reserved words, so the latent `DescribeTable`
/`ListTables` could not browse the `public` schema or a Prisma-style `"User"`
table. New `core.ValidateCatalogName` (non-empty, ≤63 bytes, no control
chars) replaces it on the **read/browse path only** — safe because these
names are always parameter-bound or QuoteIdent-quoted, and it must accept
names that legitimately exist in a migrated database (hyphens, mixed case,
reserved words).

## Frontend

- Nav item **Query → Data** (route `/data`; `/query` redirects). The page has
  two tabs: **Explore** (default) and **SQL** (the existing editor, extracted
  as `SqlConsole` from Query.tsx, minus its page header).
- Explorer layout: left rail (database `Select`, search box, table list with
  row estimates, grouped by schema) + grid area.
- Grid: **TanStack Table** (headless) rendered with the existing shadcn table
  primitives — the canonical shadcn data-table pattern. Sticky header, type
  sublabels, monospace values, NULL italic, long values truncated; clicking a
  row opens a `Sheet` with the full record (copy JSON).
- Toolbar: Filter popover (column dropdown → operator dropdown → value input,
  multiple filters, count badge), column-visibility dropdown, refresh. Sort
  by clicking column headers (asc → desc → none).
- Footer: page-size select (50/100/250/500), prev/next, honest row-count
  label ("1,384 rows" / "~1.2M rows" / "50,000+ rows").
- Selected db/table live in URL search params so reload/share keeps place.
- Read-only affordance kept (badge), errors surface via `ErrorNotice`.

## Testing

- Go: unit tests for `buildRowsQuery` (op mapping, casting, quoting,
  injection attempts, clamping, unknown column/op rejection),
  `ValidateCatalogName`, validation/not-connected paths of `ExploreRows`;
  update `schema_test.go` expectations (public schema now allowed).
- Web: vitest for the Data view (tabs, table list, grid render, filters
  produce the right API call, pagination), mirroring existing view tests.
