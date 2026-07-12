import { beforeEach, describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { api } from "@/api/client";
import { DatabaseNetwork } from "./DatabaseNetwork";

vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }));

beforeEach(() => vi.restoreAllMocks());

describe("DatabaseNetwork", () => {
  it("requires NETWORK before applying private ranges and explains restart/rollback", async () => {
    vi.spyOn(api, "databaseNetwork").mockResolvedValue({ mode: "local", listen_addresses: "localhost" });
    const update = vi.spyOn(api, "updateDatabaseNetwork").mockResolvedValue({
      mode: "private", listen_addresses: "*",
      changed: true, restarted: true, backup_path: "/etc/postgresql/pg_hba.conf.indiepg.bak",
    });
    render(<DatabaseNetwork />);
    fireEvent.click(await screen.findByRole("radio", { name: "Private networks" }));
    expect(screen.getByText(/10\/8, 172\.16\/12/)).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Apply network access" }));
    expect(screen.getByText(/current HBA file is backed up first/i)).toBeInTheDocument();
    const apply = screen.getByRole("button", { name: "Apply and restart" });
    expect(apply).toBeDisabled();
    fireEvent.change(screen.getByRole("textbox"), { target: { value: "NETWORK" } });
    fireEvent.click(apply);
    await waitFor(() => expect(update).toHaveBeenCalledWith({ mode: "private", confirm: "NETWORK" }));
  });

  it("calls out the no-TLS internet risk before public exposure", async () => {
    vi.spyOn(api, "databaseNetwork").mockResolvedValue({ mode: "local", listen_addresses: "localhost" });
    render(<DatabaseNetwork />);
    fireEvent.click(await screen.findByRole("radio", { name: "Any network" }));
    expect(screen.getByText("Public PostgreSQL without TLS is dangerous")).toBeInTheDocument();
    expect(screen.getByText(/firewall port 5432 to exact source IPs/i)).toBeInTheDocument();
  });
});
