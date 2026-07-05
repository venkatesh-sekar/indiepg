import { describe, it, expect, vi, beforeEach } from "vitest";
import { render, screen, fireEvent } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { Data } from "./Data";
import { api } from "@/api/client";

function renderData(url = "/data") {
  return render(
    <MemoryRouter initialEntries={[url]}>
      <Data />
    </MemoryRouter>,
  );
}

beforeEach(() => {
  vi.restoreAllMocks();
  vi.spyOn(api, "listDatabases").mockResolvedValue([]);
  vi.spyOn(api, "listTables").mockResolvedValue([]);
});

describe("Data", () => {
  it("shows the page header with the read-only affordance and both tabs", () => {
    renderData();
    expect(screen.getByRole("heading", { name: "Data" })).toBeInTheDocument();
    expect(screen.getByText("Read-only")).toBeInTheDocument();
    expect(screen.getByRole("tab", { name: "Explore" })).toBeInTheDocument();
    expect(screen.getByRole("tab", { name: "SQL" })).toBeInTheDocument();
  });

  it("defaults to the Explore tab", () => {
    renderData();
    expect(screen.getByRole("tab", { name: "Explore" })).toHaveAttribute(
      "aria-selected",
      "true",
    );
  });

  it("switches to the SQL console via the tab", async () => {
    renderData();
    // Radix Tabs activate on mousedown, not click.
    fireEvent.mouseDown(screen.getByRole("tab", { name: "SQL" }));
    fireEvent.click(screen.getByRole("tab", { name: "SQL" }));
    expect(await screen.findByLabelText("SQL query editor")).toBeInTheDocument();
  });

  it("opens directly on the SQL tab from ?tab=sql (the /query redirect target)", async () => {
    renderData("/data?tab=sql");
    expect(screen.getByRole("tab", { name: "SQL" })).toHaveAttribute(
      "aria-selected",
      "true",
    );
    expect(await screen.findByLabelText("SQL query editor")).toBeInTheDocument();
  });
});
