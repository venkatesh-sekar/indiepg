import { describe, it, expect, vi, beforeEach } from "vitest";
import { render, screen, fireEvent, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { Explorer } from "./Explorer";
import { ApiError, api } from "@/api/client";
import type { DatabaseInfo, TableInfo, TableRowsResult } from "@/api/types";

const DBS: DatabaseInfo[] = [
  { name: "postgres", owner: "postgres", size_bytes: 8_000_000 },
  { name: "appdb", owner: "app_owner", size_bytes: 42_000_000 },
];

const TABLES: TableInfo[] = [
  { schema: "public", name: "users", row_estimate: 1234, size_bytes: 65536 },
  { schema: "public", name: "orders", row_estimate: 2_400_000, size_bytes: 9_000_000 },
];

function rowsResult(over: Partial<TableRowsResult> = {}): TableRowsResult {
  return {
    columns: [
      { name: "id", data_type: "bigint", not_null: true },
      { name: "email", data_type: "text", not_null: false },
    ],
    rows: [
      [1, "alice@example.com"],
      [2, null],
    ],
    row_count: 2,
    total: 1234,
    total_kind: "exact",
    duration_ms: 7,
    ...over,
  };
}

function renderExplorer() {
  return render(
    <MemoryRouter initialEntries={["/data"]}>
      <Explorer />
    </MemoryRouter>,
  );
}

beforeEach(() => {
  vi.restoreAllMocks();
  vi.spyOn(api, "listDatabases").mockResolvedValue(DBS);
  vi.spyOn(api, "listTables").mockResolvedValue(TABLES);
  vi.spyOn(api, "tableRows").mockResolvedValue(rowsResult());
});

describe("Explorer", () => {
  it("auto-selects the first app database and table, then renders the grid", async () => {
    renderExplorer();

    // First table auto-selected → rows fetched for it, on the app db (not
    // the postgres maintenance db).
    await waitFor(() =>
      expect(api.tableRows).toHaveBeenCalledWith(
        "appdb",
        expect.objectContaining({ schema: "public", table: "users", limit: 100, offset: 0 }),
        expect.anything(),
      ),
    );
    expect(api.listTables).toHaveBeenCalledWith("appdb");

    // Grid: headers with type sublabels, values, NULL affordance.
    expect(await screen.findByText("email")).toBeInTheDocument();
    expect(screen.getByText("bigint")).toBeInTheDocument();
    expect(screen.getByText("alice@example.com")).toBeInTheDocument();
    expect(screen.getByText("NULL")).toBeInTheDocument();
    // Honest exact total.
    expect(screen.getByText("1,234 rows")).toBeInTheDocument();
  });

  it("lists tables in the rail with compact row estimates and switches on click", async () => {
    renderExplorer();

    const ordersButton = await screen.findByRole("button", { name: /orders/i });
    // 2.4M rows estimate is shown compactly.
    expect(ordersButton).toHaveTextContent("2.4M");

    fireEvent.click(ordersButton);
    await waitFor(() =>
      expect(api.tableRows).toHaveBeenCalledWith(
        "appdb",
        expect.objectContaining({ table: "orders", offset: 0 }),
        expect.anything(),
      ),
    );
  });

  it("sorts by clicking a column header: asc, then desc, then off", async () => {
    renderExplorer();
    await screen.findByText("alice@example.com");

    const sortByEmail = screen.getByRole("button", { name: /sort by email/i });
    fireEvent.click(sortByEmail);
    await waitFor(() =>
      expect(api.tableRows).toHaveBeenCalledWith(
        "appdb",
        expect.objectContaining({ sort: [{ column: "email", desc: false }] }),
        expect.anything(),
      ),
    );

    fireEvent.click(screen.getByRole("button", { name: /sort by email/i }));
    await waitFor(() =>
      expect(api.tableRows).toHaveBeenCalledWith(
        "appdb",
        expect.objectContaining({ sort: [{ column: "email", desc: true }] }),
        expect.anything(),
      ),
    );

    fireEvent.click(screen.getByRole("button", { name: /sort by email/i }));
    await waitFor(() =>
      expect(api.tableRows).toHaveBeenLastCalledWith(
        "appdb",
        expect.objectContaining({ sort: [] }),
        expect.anything(),
      ),
    );
  });

  it("applies a filter from the builder", async () => {
    renderExplorer();
    await screen.findByText("alice@example.com");

    fireEvent.click(screen.getByRole("button", { name: /^filter$/i }));
    // Default draft: first column + "equals"; just type a value and apply.
    const value = await screen.findByLabelText("Filter value");
    fireEvent.change(value, { target: { value: "42" } });
    fireEvent.click(screen.getByRole("button", { name: /apply/i }));

    await waitFor(() =>
      expect(api.tableRows).toHaveBeenLastCalledWith(
        "appdb",
        expect.objectContaining({
          filters: [{ column: "id", op: "eq", value: "42", values: undefined }],
          offset: 0,
        }),
        expect.anything(),
      ),
    );
    // Applied-filter count shows on the button; a clear affordance appears.
    expect(screen.getByRole("button", { name: /clear filters/i })).toBeInTheDocument();
  });

  it("opens the column picker and hides a selected column", async () => {
    renderExplorer();
    await screen.findByText("alice@example.com");

    fireEvent.keyDown(screen.getByRole("button", { name: /^columns$/i }), { key: "Enter" });
    const emailOption = await screen.findByRole("menuitemcheckbox", { name: "email" });
    expect(emailOption).toHaveAttribute("aria-checked", "true");

    fireEvent.click(emailOption);

    await waitFor(() =>
      expect(screen.queryByRole("button", { name: /sort by email/i })).not.toBeInTheDocument(),
    );
    expect(screen.queryByText("alice@example.com")).not.toBeInTheDocument();
    fireEvent.keyDown(screen.getByRole("menu"), { key: "Escape" });
    expect(screen.getByRole("button", { name: /columns 1\/2/i })).toBeInTheDocument();
  });

  it("pages forward only when the page came back full", async () => {
    // A full page (row_count == limit) means there may be more.
    const fullPage = rowsResult({
      rows: Array.from({ length: 100 }, (_, i) => [i, `u${i}@x.com`]),
      row_count: 100,
      total: 1234,
    });
    vi.spyOn(api, "tableRows").mockResolvedValue(fullPage);
    renderExplorer();
    await screen.findByText("u0@x.com");

    expect(screen.getByText(/page 1 of 13/i)).toBeInTheDocument();
    fireEvent.click(screen.getByRole("link", { name: /next page/i }));
    await waitFor(() =>
      expect(api.tableRows).toHaveBeenLastCalledWith(
        "appdb",
        expect.objectContaining({ offset: 100 }),
        expect.anything(),
      ),
    );
  });

  it("disables next on a short page and labels inexact totals honestly", async () => {
    vi.spyOn(api, "tableRows").mockResolvedValue(
      rowsResult({ total: 2_400_000, total_kind: "estimate" }),
    );
    renderExplorer();
    await screen.findByText("alice@example.com");

    expect(screen.getByText("~2.4M rows")).toBeInTheDocument();
    expect(screen.getByRole("link", { name: /next page/i })).toHaveAttribute("aria-disabled", "true");
  });

  it("opens the row detail sheet when a row is clicked", async () => {
    renderExplorer();
    const cell = await screen.findByText("alice@example.com");

    fireEvent.click(cell);
    expect(await screen.findByText("Row details")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: /copy as json/i })).toBeInTheDocument();
  });

  it("shows a friendly empty state for a table with no rows", async () => {
    vi.spyOn(api, "tableRows").mockResolvedValue(
      rowsResult({ rows: [], row_count: 0, total: 0 }),
    );
    renderExplorer();

    expect(await screen.findByText("This table is empty")).toBeInTheDocument();
  });

  it("shows an empty state when the database has no tables", async () => {
    vi.spyOn(api, "listTables").mockResolvedValue([]);
    renderExplorer();

    expect(await screen.findByText(/no tables in this database yet/i)).toBeInTheDocument();
    expect(api.tableRows).not.toHaveBeenCalled();
  });

  it("offers to grant panel read access when the read role is denied, then reloads", async () => {
    const denied = new ApiError(500, {
      code: "exec",
      message: "fetching rows failed: ERROR: permission denied for table users (SQLSTATE 42501)",
      hint: "the panel's read-only role has no read access to this table",
      details: { repair: "panel_read" },
    });
    const rows = vi.spyOn(api, "tableRows").mockRejectedValueOnce(denied).mockResolvedValue(rowsResult());
    const grant = vi.spyOn(api, "grantPanelRead").mockResolvedValue({ ok: true });
    renderExplorer();

    const button = await screen.findByRole("button", { name: /grant panel read access/i });
    // Says what it does before it does it: read-only, every table, no writes.
    expect(screen.getByText(/SELECT on every table in appdb/)).toBeInTheDocument();
    expect(screen.getByText(/grants no write access/i)).toBeInTheDocument();
    expect(grant).not.toHaveBeenCalled();

    fireEvent.click(button);
    await waitFor(() => expect(grant).toHaveBeenCalledWith("appdb"));
    expect(await screen.findByText("alice@example.com")).toBeInTheDocument();
    expect(rows).toHaveBeenCalledTimes(2);
    expect(screen.queryByRole("button", { name: /grant panel read access/i })).not.toBeInTheDocument();
  });

  it("does not offer the panel read repair for other row errors", async () => {
    vi.spyOn(api, "tableRows").mockRejectedValue(
      new ApiError(500, { code: "exec", message: "fetching rows failed: canceling statement due to statement timeout" }),
    );
    renderExplorer();

    expect(await screen.findByText(/statement timeout/)).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /grant panel read access/i })).not.toBeInTheDocument();
  });

  it("filters the table rail by search", async () => {
    renderExplorer();
    await screen.findByRole("button", { name: /orders/i });

    fireEvent.change(screen.getByLabelText("Find a table"), { target: { value: "ord" } });
    expect(screen.queryByRole("button", { name: /users/i })).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: /orders/i })).toBeInTheDocument();
  });
});
