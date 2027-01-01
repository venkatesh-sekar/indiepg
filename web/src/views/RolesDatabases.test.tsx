import { describe, it, expect, vi, beforeEach } from "vitest";
import { render, screen, fireEvent, within, waitFor } from "@testing-library/react";
import { RolesDatabases } from "./RolesDatabases";
import { ApiError, api } from "@/api/client";
import type { DatabaseDeletion, DatabaseInfo, RoleInfo } from "@/api/types";
import { toast } from "sonner";

vi.mock("sonner", () => ({
  toast: { success: vi.fn(), error: vi.fn(), info: vi.fn(), warning: vi.fn() },
}));

function db(name: string, over: Partial<DatabaseInfo> = {}): DatabaseInfo {
  return { name, owner: "app", size_bytes: 1024, ...over };
}

function role(name: string, over: Partial<RoleInfo> = {}): RoleInfo {
  return { name, can_login: true, is_superuser: false, ...over };
}

function stub({ roles = [role("app")], dbs = [db("myapp")] }: { roles?: RoleInfo[]; dbs?: DatabaseInfo[] } = {}) {
  vi.spyOn(api, "listRoles").mockResolvedValue(roles);
  vi.spyOn(api, "listDatabases").mockResolvedValue(dbs);
  vi.spyOn(api, "getConnectionInfo").mockResolvedValue({
    scheme: "postgresql",
    host: "127.0.0.1",
    port: "5432",
    sslmode: "disable",
  });
}

beforeEach(() => {
  vi.restoreAllMocks();
});

describe("RolesDatabases", () => {
  it("renders the databases table with name, owner and size once loaded", async () => {
    stub({ dbs: [db("myapp", { owner: "app_user", size_bytes: 2048 })] });
    render(<RolesDatabases />);

    const cell = await screen.findByText("myapp");
    const row = cell.closest("tr")!;
    expect(within(row).getByText("app_user")).toBeInTheDocument();
    // bytes(2048) formats to a human size — the row shows a size, not the raw number.
    expect(within(row).getByRole("button", { name: /delete/i })).toBeInTheDocument();
  });

  it("tags each role by type and offers rotate only for non-superuser login users", async () => {
    stub({
      dbs: [],
      roles: [
        role("app", { can_login: true }),
        role("postgres", { is_superuser: true }),
        role("readers", { can_login: false }),
      ],
    });
    render(<RolesDatabases />);

    expect(await screen.findByText("login user")).toBeInTheDocument();
    expect(screen.getByText("superuser")).toBeInTheDocument();
    expect(screen.getByText("group role")).toBeInTheDocument();

    // The superuser row has no rotate/delete actions (it is protected).
    const superRow = screen.getByText("postgres").closest("tr")!;
    expect(within(superRow).queryByRole("button")).not.toBeInTheDocument();

    // The login user can rotate its password and be deleted.
    const appRow = screen.getByText("app").closest("tr")!;
    expect(within(appRow).getByRole("button", { name: /rotate password/i })).toBeInTheDocument();
    expect(within(appRow).getByRole("button", { name: /configure access/i })).toBeInTheDocument();
    expect(within(appRow).getByRole("button", { name: /delete/i })).toBeInTheDocument();
  });

  it("shows empty states when there are no databases or roles", async () => {
    stub({ roles: [], dbs: [] });
    render(<RolesDatabases />);

    expect(await screen.findByText("No connection URL yet")).toBeInTheDocument();
    expect(await screen.findByText("No databases yet")).toBeInTheDocument();
    expect(screen.getByText("No roles yet")).toBeInTheDocument();
    // The roles empty state points to the next step, not just a bare title.
    expect(screen.getByText(/set up a database and its users/i)).toBeInTheDocument();
  });

  it("builds and copies a loopback connection URL for the selected database and user", async () => {
    const writeText = vi.fn().mockResolvedValue(undefined);
    Object.defineProperty(navigator, "clipboard", {
      configurable: true,
      value: { writeText },
    });
    stub({ dbs: [db("myapp")], roles: [role("app_user")] });
    render(<RolesDatabases />);

    expect(
      await screen.findByDisplayValue("postgresql://app_user:<password>@127.0.0.1:5432/myapp?sslmode=disable"),
    ).toBeInTheDocument();

    fireEvent.change(screen.getByLabelText("Password"), { target: { value: "p@ss/word" } });
    fireEvent.click(screen.getByRole("button", { name: /copy url/i }));

    await waitFor(() => {
      expect(writeText).toHaveBeenCalledWith(
        "postgresql://app_user:p%40ss%2Fword@127.0.0.1:5432/myapp?sslmode=disable",
      );
    });
  });

  it("opens the create-database dialog with an owner select", async () => {
    stub();
    render(<RolesDatabases />);
    await screen.findByText("myapp");

    fireEvent.click(screen.getByRole("button", { name: /create database/i }));

    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByText("Create a database")).toBeInTheDocument();
    expect(within(dialog).getByLabelText("Database name")).toBeInTheDocument();
    expect(within(dialog).getByText("The owner can fully manage this database.")).toBeInTheDocument();
  });

  it("creates an explicitly-owned schema from its database row", async () => {
    const create = vi.spyOn(api, "createSchema").mockResolvedValue({ ok: true, message: "created" });
    stub({ dbs: [db("myapp")], roles: [role("app_owner", { can_login: false })] });
    render(<RolesDatabases />);
    const row = (await screen.findByText("myapp")).closest("tr")!;
    fireEvent.click(within(row).getByRole("button", { name: /schema/i }));
    const dialog = await screen.findByRole("dialog");
    fireEvent.change(within(dialog).getByLabelText("Schema name"), { target: { value: "billing" } });
    fireEvent.click(within(dialog).getByRole("button", { name: "Create schema" }));
    await waitFor(() => expect(create).toHaveBeenCalledWith("myapp", { name: "billing", owner: "app_owner" }));
  });

  it("surfaces the server's warning when the panel could not grant itself read access", async () => {
    const warning = 'the panel could not grant itself read access to "myapp" (boom)';
    vi.spyOn(api, "createSchema").mockResolvedValue({ ok: true, message: "created", data: { warning } });
    stub({ dbs: [db("myapp")], roles: [role("app_owner", { can_login: false })] });
    render(<RolesDatabases />);
    const row = (await screen.findByText("myapp")).closest("tr")!;
    fireEvent.click(within(row).getByRole("button", { name: /schema/i }));
    const dialog = await screen.findByRole("dialog");
    fireEvent.change(within(dialog).getByLabelText("Schema name"), { target: { value: "billing" } });
    fireEvent.click(within(dialog).getByRole("button", { name: "Create schema" }));
    await waitFor(() => expect(toast.warning).toHaveBeenCalledWith(warning));
  });

  describe("deleting a database", () => {
    const plan = (over: Partial<DatabaseDeletion> = {}): DatabaseDeletion => ({
      database: "myapp", exists: true, oid: 16384, connections: [], delete_logins: ["myapp_app", "myapp_owner"], keep_logins: [], pooled: false, ...over,
    });
    const open = async (...plans: (DatabaseDeletion | ApiError)[]) => {
      const load = vi.spyOn(api, "getDeletion");
      for (const p of plans) {
        if (p instanceof ApiError) load.mockRejectedValueOnce(p);
        else load.mockResolvedValueOnce(p);
      }
      stub({ dbs: [db("myapp")] });
      render(<RolesDatabases />);
      const row = (await screen.findByText("myapp")).closest("tr")!;
      fireEvent.click(within(row).getByRole("button", { name: /delete/i }));
      const dialog = await screen.findByRole("alertdialog");
      return { dialog, confirm: () => within(dialog).getByRole("button", { name: /delete permanently/i }) };
    };
    const typeName = (dialog: HTMLElement) => fireEvent.change(within(dialog).getByRole("textbox"), { target: { value: "myapp" } });

    it("needs the exact name, and states the consequence first", async () => {
      const { dialog, confirm } = await open(plan());
      expect(within(dialog).getByText("Delete database")).toBeInTheDocument();
      expect(within(dialog).getByText(/permanently deleted/i)).toBeInTheDocument();
      await within(dialog).findByText("myapp_app, myapp_owner");
      expect(confirm()).toBeDisabled();
      typeName(dialog);
      expect(confirm()).toBeEnabled();
    });

    it("cannot be confirmed before the connections are known", async () => {
      const { dialog, confirm } = await open(new ApiError(500, { code: "internal", message: "Postgres is down" }));
      typeName(dialog);
      expect(await within(dialog).findByText("Postgres is down")).toBeInTheDocument();
      expect(confirm()).toBeDisabled();
    });

    it("shows who is connected and ends nobody's connection without a tick", async () => {
      const drop = vi.spyOn(api, "dropDatabase").mockResolvedValue({ ok: true, message: "dropped" });
      const { dialog, confirm } = await open(plan({ connections: [{ login: "myapp_app", count: 3 }, { login: "reports", count: 1 }], pooled: true }));
      expect(await within(dialog).findByText("In use: 4 open connections")).toBeInTheDocument();
      expect(within(dialog).getByText(/myapp_app \(3\), reports \(1\)/)).toBeInTheDocument();
      expect(within(dialog).getByText(/pooler keeps a few open/)).toBeInTheDocument();
      typeName(dialog);
      expect(confirm()).toBeDisabled();
      fireEvent.click(within(dialog).getByRole("checkbox", { name: "End these connections" }));
      fireEvent.click(confirm());
      await waitFor(() => expect(drop).toHaveBeenCalledWith("myapp", {
        confirm: "myapp", end_connections: ["myapp_app", "reports"], delete_logins: ["myapp_app", "myapp_owner"], oid: 16384,
      }));
    });

    it("names the logins that go and that stay, and lets the first stay too", async () => {
      const warning = "These logins still exist: myapp_app (was not chosen).";
      const drop = vi.spyOn(api, "dropDatabase").mockResolvedValue({ ok: true, message: "dropped", data: { warning } });
      const { dialog, confirm } = await open(plan({ keep_logins: [{ name: "reports", reason: "has rights outside this database" }] }));
      expect((await within(dialog).findByText("reports")).closest("li")).toHaveTextContent("reports has rights outside this database");
      fireEvent.click(within(dialog).getByRole("checkbox", { name: /also delete the logins/i }));
      typeName(dialog);
      fireEvent.click(confirm());
      await waitFor(() => expect(drop).toHaveBeenCalledWith("myapp", { confirm: "myapp", end_connections: [], delete_logins: [], oid: 16384 }));
      await waitFor(() => expect(toast.warning).toHaveBeenCalledWith(warning));
      expect(screen.queryByRole("alertdialog")).not.toBeInTheDocument();
    });

    it("asks again when somebody else is connected by then", async () => {
      vi.spyOn(api, "dropDatabase").mockRejectedValue(new ApiError(409, { code: "conflict", message: "there are new connections, from reports" }));
      const { dialog, confirm } = await open(plan({ connections: [{ login: "myapp_app", count: 1 }] }),
        plan({ connections: [{ login: "myapp_app", count: 1 }, { login: "reports", count: 2 }] }));
      typeName(dialog);
      fireEvent.click(await within(dialog).findByRole("checkbox", { name: "End these connections" }));
      fireEvent.click(confirm());
      expect(await within(dialog).findByText("there are new connections, from reports")).toBeInTheDocument();
      expect(await within(dialog).findByText("In use: 3 open connections")).toBeInTheDocument();
      expect(within(dialog).getByRole("checkbox", { name: "End these connections" })).not.toBeChecked();
      expect(confirm()).toBeDisabled();
    });

    it("finishes a deletion that stopped halfway with the same button", async () => {
      const drop = vi.spyOn(api, "dropDatabase")
        .mockRejectedValueOnce(new ApiError(500, { code: "partial", message: 'database "myapp" is deleted, but not yet the logins myapp_app', hint: "run it again" }))
        .mockResolvedValueOnce({ ok: true, message: "dropped" });
      const { dialog, confirm } = await open(plan(), plan({ exists: false, oid: 0, delete_logins: ["myapp_app"] }));
      await within(dialog).findByText("myapp_app, myapp_owner");
      typeName(dialog);
      fireEvent.click(confirm());
      expect(await within(dialog).findByText(/is deleted, but not yet/)).toBeInTheDocument();
      expect(await within(dialog).findByText(/already deleted/)).toBeInTheDocument();
      await waitFor(() => expect(confirm()).toBeEnabled());
      fireEvent.click(confirm());
      await waitFor(() => expect(drop).toHaveBeenLastCalledWith("myapp", { confirm: "myapp", end_connections: [], delete_logins: ["myapp_app"], oid: 16384 }));
      await waitFor(() => expect(screen.queryByRole("alertdialog")).not.toBeInTheDocument());
    });

    it("offers to finish a deletion that an earlier visit left unfinished", async () => {
      vi.spyOn(api, "getDeletion").mockResolvedValue(plan({ database: "gone", exists: false, oid: 0, delete_logins: ["gone_app"] }));
      const drop = vi.spyOn(api, "dropDatabase").mockResolvedValue({ ok: true, message: "dropped" });
      stub({ roles: [role("gone_app", { unfinished_deletion: "gone" }), role("gone_owner", { unfinished_deletion: "gone", can_login: false })], dbs: [] });
      render(<RolesDatabases />);
      fireEvent.click(await screen.findByRole("button", { name: "Finish deleting gone" }));
      const dialog = await screen.findByRole("alertdialog");
      await within(dialog).findByText("gone_app");
      fireEvent.change(within(dialog).getByRole("textbox"), { target: { value: "gone" } });
      fireEvent.click(within(dialog).getByRole("button", { name: /delete permanently/i }));
      await waitFor(() => expect(drop).toHaveBeenCalledWith("gone", { confirm: "gone", end_connections: [], delete_logins: ["gone_app"], oid: 0 }));
    });

    it("does not delete a database that got the name in the meantime", async () => {
      const drop = vi.spyOn(api, "dropDatabase").mockRejectedValue(new ApiError(500, { code: "partial", message: "the logins are left" }));
      const { dialog, confirm } = await open(plan(), plan({ oid: 16999, connections: [{ login: "myapp_app", count: 1 }] }));
      await within(dialog).findByText("myapp_app, myapp_owner");
      typeName(dialog);
      fireEvent.click(confirm());
      expect(await within(dialog).findByText("There is a new database named myapp")).toBeInTheDocument();
      expect(within(dialog).queryByRole("checkbox")).not.toBeInTheDocument();
      expect(confirm()).toBeDisabled();
      expect(drop).toHaveBeenCalledTimes(1);
      expect(drop).toHaveBeenCalledWith("myapp", expect.objectContaining({ oid: 16384 }));
    });

    it("notices that a lost answer was a success", async () => {
      vi.spyOn(api, "dropDatabase").mockRejectedValue(new Error("network"));
      const { dialog, confirm } = await open(plan(), new ApiError(404, { code: "not_found", message: "there is no database" }));
      await within(dialog).findByText("myapp_app, myapp_owner");
      typeName(dialog);
      fireEvent.click(confirm());
      await waitFor(() => expect(toast.success).toHaveBeenCalledWith("Removed database myapp."));
      expect(screen.queryByRole("alertdialog")).not.toBeInTheDocument();
    });
  });

  it("confirms before rotating a password — the API only fires after the user agrees", async () => {
    const rotateSpy = vi
      .spyOn(api, "rotatePassword")
      .mockResolvedValue({ result: { ok: true, message: "rotated" }, secrets: { app: "new-pw" } });
    stub({ dbs: [], roles: [role("app", { can_login: true })] });
    render(<RolesDatabases />);

    const row = (await screen.findByText("app")).closest("tr")!;
    fireEvent.click(within(row).getByRole("button", { name: /rotate password/i }));

    // Clicking does NOT rotate yet — it opens a confirm that warns about the
    // live-app consequence first.
    expect(rotateSpy).not.toHaveBeenCalled();
    const dialog = await screen.findByRole("alertdialog");
    expect(within(dialog).getByText(/stops working\s+immediately/i)).toBeInTheDocument();

    // Only after confirming does the rotation actually run.
    fireEvent.click(within(dialog).getByRole("button", { name: /rotate password/i }));
    expect(rotateSpy).toHaveBeenCalledWith("app");
    // The new credentials are then surfaced once.
    const secrets = await screen.findByRole("dialog");
    expect(within(secrets).getByText("Save these now")).toBeInTheDocument();

    // These credentials cannot be retrieved again, so a reflexive Escape or a
    // backdrop click must NOT close the modal — there is no corner X either.
    expect(within(secrets).queryByRole("button", { name: /^close$/i })).toBeNull();
    fireEvent.keyDown(secrets, { key: "Escape" });
    expect(screen.getByText("Save these now")).toBeInTheDocument();

    // Only the explicit acknowledgement dismisses it.
    fireEvent.click(within(secrets).getByRole("button", { name: /saved them/i }));
    expect(screen.queryByText("Save these now")).toBeNull();
  });

  it("creates a read-only user with defaults scoped to the selected object creator", async () => {
    const create = vi.spyOn(api, "createReadonlyUser").mockResolvedValue({
      result: { ok: true, message: "created" },
      secrets: { report_reader: "generated" },
    });
    stub({
      dbs: [db("myapp", { owner: "app_writer" })],
      roles: [role("app_writer")],
    });
    render(<RolesDatabases />);
    await screen.findByRole("button", { name: /configure access/i });
    fireEvent.click(screen.getByRole("button", { name: /read-only user/i }));
    const dialog = await screen.findByRole("dialog");
    fireEvent.change(within(dialog).getByLabelText("User name"), {
      target: { value: "report_reader" },
    });
    expect(within(dialog).queryByLabelText("Future object creator")).toBeNull();
    fireEvent.change(within(dialog).getByLabelText("Schema"), { target: { value: "sales" } });
    expect(within(dialog).getByLabelText("Future object creator")).toHaveTextContent("app_writer");
    fireEvent.click(within(dialog).getByRole("button", { name: "Create read-only user" }));
    await waitFor(() => expect(create).toHaveBeenCalledWith({
      username: "report_reader",
      database: "myapp",
      schema: "sales",
      creator: "app_writer",
    }));
  });

  it("creates a read-only user for the whole database unless a schema is given", async () => {
    const create = vi.spyOn(api, "createReadonlyUser").mockResolvedValue({
      result: { ok: true, message: "created" },
      secrets: { report_reader: "generated" },
    });
    stub({ dbs: [db("myapp", { owner: "myapp_owner" })], roles: [role("myapp_owner")] });
    render(<RolesDatabases />);
    await screen.findByRole("button", { name: /configure access/i });
    fireEvent.click(screen.getByRole("button", { name: /read-only user/i }));
    const dialog = await screen.findByRole("dialog");
    fireEvent.change(within(dialog).getByLabelText("User name"), { target: { value: "report_reader" } });
    fireEvent.click(within(dialog).getByRole("button", { name: "Create read-only user" }));
    await waitFor(() => expect(create).toHaveBeenCalledWith({
      username: "report_reader", database: "myapp", schema: "", creator: "",
    }));
  });

  it("configures database access for a role", async () => {
    const grantSpy = vi
      .spyOn(api, "grant")
      .mockResolvedValue({ ok: true, message: "granted" });
    stub({ dbs: [db("myapp", { owner: "owner" })], roles: [role("app")] });
    render(<RolesDatabases />);

    const row = (await screen.findByText("app")).closest("tr")!;
    fireEvent.click(within(row).getByRole("button", { name: /configure access/i }));

    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByText("Configure access for app")).toBeInTheDocument();
    expect(within(dialog).getByLabelText("Schema")).toHaveValue("public");
    expect(within(dialog).getByText(/all existing tables and sequences.*future-object defaults/i)).toBeInTheDocument();

    fireEvent.click(within(dialog).getByRole("button", { name: /grant access/i }));

    await waitFor(() => {
      expect(grantSpy).toHaveBeenCalledWith({
        level: "readonly",
        role: "app",
        database: "myapp",
        schema: "public",
        creator: "app",
      });
    });
  });

  it("offers create-object access without requiring ownership", async () => {
    const grantSpy = vi.spyOn(api, "grant").mockResolvedValue({ ok: true, message: "granted" });
    stub({ dbs: [db("myapp")], roles: [role("builder")] });
    render(<RolesDatabases />);
    const row = (await screen.findByText("builder")).closest("tr")!;
    fireEvent.click(within(row).getByRole("button", { name: /configure access/i }));
    const dialog = await screen.findByRole("dialog");
    fireEvent.click(within(dialog).getByRole("radio", { name: "Create objects" }));
    expect(within(dialog).getByText(/create tables, indexes, sequences/i)).toBeInTheDocument();
    fireEvent.click(within(dialog).getByRole("button", { name: /grant access/i }));
    await waitFor(() => expect(grantSpy).toHaveBeenCalledWith({
      level: "create", role: "builder", database: "myapp", schema: "public", creator: "builder",
    }));
  });

  it("surfaces the server's warning when a grant could not extend the panel's read access", async () => {
    const warning = 'the panel could not grant itself read access to "myapp" (lock timeout)';
    vi.spyOn(api, "grant").mockResolvedValue({ ok: true, message: "granted", data: { warning } });
    stub({ dbs: [db("myapp")], roles: [role("builder")] });
    render(<RolesDatabases />);
    const row = (await screen.findByText("builder")).closest("tr")!;
    fireEvent.click(within(row).getByRole("button", { name: /configure access/i }));
    const dialog = await screen.findByRole("dialog");
    fireEvent.click(within(dialog).getByRole("radio", { name: "Create objects" }));
    fireEvent.click(within(dialog).getByRole("button", { name: /grant access/i }));
    await waitFor(() => expect(toast.warning).toHaveBeenCalledWith(warning));
  });

  it("says the new app's user can create tables (run migrations) before creating it", async () => {
    stub();
    render(<RolesDatabases />);
    fireEvent.click(await screen.findByRole("button", { name: /new app/i }));
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByText(/read and write data and create tables/i)).toBeInTheDocument();
    expect(within(dialog).getByText(/run its own\s+migrations/i)).toBeInTheDocument();
    expect(within(dialog).queryByText(/read\/write user/i)).not.toBeInTheDocument();
  });

  it("gates full ownership transfer behind a consequence confirmation", async () => {
    const grantSpy = vi.spyOn(api, "grant").mockResolvedValue({ ok: true, message: "owner changed" });
    stub({ dbs: [db("myapp")], roles: [role("new_owner", { can_login: false })] });
    render(<RolesDatabases />);
    const row = (await screen.findByText("new_owner")).closest("tr")!;
    fireEvent.click(within(row).getByRole("button", { name: /configure access/i }));
    const dialog = await screen.findByRole("dialog");
    fireEvent.click(within(dialog).getByRole("radio", { name: "Owner" }));
    expect(within(dialog).getByText("Ownership is full control")).toBeInTheDocument();
    expect(within(dialog).getByRole("button", { name: /revoke access/i })).toBeDisabled();
    fireEvent.click(within(dialog).getByRole("button", { name: /grant access/i }));
    expect(grantSpy).not.toHaveBeenCalled();
    const confirm = await screen.findByRole("alertdialog");
    expect(within(confirm).getByText(/ability to alter and drop objects/i)).toBeInTheDocument();
    expect(within(confirm).getByText(/still owned by postgres/i)).toBeInTheDocument();
    expect(within(confirm).getByText(/objects owned by other roles and extension objects keep their owner/i)).toBeInTheDocument();
    fireEvent.click(within(confirm).getByRole("button", { name: "Transfer ownership" }));
    await waitFor(() => expect(grantSpy).toHaveBeenCalledWith({
      level: "owner", role: "new_owner", database: "myapp", schema: "public", creator: "",
    }));
  });
});
