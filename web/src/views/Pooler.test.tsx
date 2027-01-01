import { describe, it, expect, vi, beforeEach } from "vitest";
import { render, screen, fireEvent, waitFor } from "@testing-library/react";
import { PoolerPanel } from "./Pooler";
import { api, ApiError } from "@/api/client";
import type { DatabaseInfo, PoolRecommendation, PoolerStatus, RoleInfo } from "@/api/types";

function pool(over: Partial<PoolRecommendation> = {}): PoolRecommendation {
  return {
    profile: "mixed",
    pg_max_connections: 100,
    database_count: 1,
    default_pool_size: 66,
    max_db_connections: 95,
    min_pool_size: 16,
    reserve_pool_size: 13,
    max_client_conn: 660,
    server_idle_timeout: 300,
    ...over,
  };
}

function status(over: Partial<PoolerStatus> = {}): PoolerStatus {
  const result: PoolerStatus = {
    enabled: false,
    running: false,
    config_in_sync: null,
    host: "127.0.0.1",
    listen_port: 6432,
    pool: pool(),
    pooled_roles: [],
    databases: [],
    listen_addr: "127.0.0.1",
    profile: "mixed",
    ...over,
    available_listen_addresses: over.available_listen_addresses ?? ["127.0.0.1", "10.1.0.5"],
    legacy_catch_all: over.legacy_catch_all ?? false,
  };
  if (over.enabled !== undefined && over.running === undefined) result.running = over.enabled;
  return result;
}

function role(name: string, over: Partial<RoleInfo> = {}): RoleInfo {
  return { name, can_login: true, is_superuser: false, ...over };
}

function database(name = "appdb"): DatabaseInfo {
  return { name, owner: "app_owner", size_bytes: 1024 };
}

function renderPanel(props: Partial<Parameters<typeof PoolerPanel>[0]> = {}) {
  const onChanged = vi.fn();
  render(
    <PoolerPanel
      status={status()}
      roles={[role("app")]}
      databases={[database()]}
      onChanged={onChanged}
      {...props}
    />,
  );
  return { onChanged };
}

beforeEach(() => {
  vi.restoreAllMocks();
});

describe("PoolerPanel — enabled", () => {
  it("shows the loopback connection address and the live pool sizing", () => {
    renderPanel({ status: status({ enabled: true }) });
    expect(screen.getByText("The connection pooler is on")).toBeInTheDocument();
    expect(screen.getByText("127.0.0.1:6432")).toBeInTheDocument();
    // A pool figure is rendered (max_client_conn).
    expect(screen.getByText("660")).toBeInTheDocument();
    // No enable affordance once it is on.
    expect(
      screen.queryByRole("button", { name: /enable connection pooler/i }),
    ).not.toBeInTheDocument();
  });

  it("still reports on when pool sizing is unavailable (PG unreachable)", () => {
    renderPanel({ status: status({ enabled: true, pool: null }) });
    expect(screen.getByText("The connection pooler is on")).toBeInTheDocument();
    expect(screen.getByText("Pool sizing unavailable")).toBeInTheDocument();
  });

  it("does not call a persisted-but-dead pooler on", () => {
    renderPanel({ status: status({ enabled: true, running: false }) });
    expect(screen.getByText("The connection pooler is configured but not running")).toBeInTheDocument();
    expect(screen.queryByText("The connection pooler is on")).not.toBeInTheDocument();
  });

  it("surfaces a running service whose saved enable state is off", () => {
    renderPanel({ status: status({ enabled: false, running: true }) });
    expect(screen.getByText("PgBouncer is running outside the saved panel state")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: /disable connection pooler/i })).toBeInTheDocument();
  });

  it("does not describe an indeterminate service state as running", () => {
    renderPanel({ status: status({ enabled: true, running: null }) });
    expect(screen.getByText("PgBouncer service state could not be verified")).toBeInTheDocument();
    expect(screen.queryByText("The connection pooler is on")).not.toBeInTheDocument();
  });

  it("warns until a legacy catch-all database route is replaced", () => {
    renderPanel({ status: status({ enabled: true, legacy_catch_all: true }) });
    expect(screen.getByText("Legacy catch-all database route is active")).toBeInTheDocument();
  });

  it("labels recommended sizing when the running config predates current safety defaults", () => {
    renderPanel({ status: status({ enabled: true, config_in_sync: false }) });
    expect(screen.getByText("Saved PgBouncer config needs an update")).toBeInTheDocument();
    expect(screen.getByText("Pool sizing that Save will apply")).toBeInTheDocument();
    expect(screen.queryByText("Pool sizing for this server")).not.toBeInTheDocument();
  });

  it("adds roles and databases while running through a confirmed live configuration update", async () => {
    const update = vi.spyOn(api, "updatePooler").mockResolvedValue({
      pooled_roles: ["app", "worker"], pool: pool(), config_changed: true,
      userlist_changed: true, reloaded: true, restarted: false, running: true,
    });
    const onChanged = vi.fn();
    render(
      <PoolerPanel
        status={status({ enabled: true, pooled_roles: ["app"], databases: ["appdb"] })}
        roles={[role("app"), role("worker")]}
        databases={[database("appdb"), database("jobs")]}
        onChanged={onChanged}
      />,
    );
    fireEvent.click(screen.getByLabelText("worker"));
    fireEvent.click(screen.getByLabelText("jobs"));
    fireEvent.click(screen.getByRole("button", { name: "Save PgBouncer configuration" }));
    expect(screen.getByText(/live reload without dropping established connections/i)).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Save configuration" }));
    await waitFor(() => expect(onChanged).toHaveBeenCalled());
    expect(update).toHaveBeenCalledWith({
      roles: ["app", "worker"], databases: ["appdb", "jobs"], profile: "mixed",
      listen_addr: "127.0.0.1", confirm: "",
      loaded_roles: ["app"], loaded_databases: ["appdb"],
    });

    // A second save starts from what the first one saved.
    fireEvent.click(screen.getByRole("button", { name: "Save PgBouncer configuration" }));
    fireEvent.click(screen.getByRole("button", { name: "Save configuration" }));
    await waitFor(() => expect(update).toHaveBeenLastCalledWith(expect.objectContaining({
      loaded_roles: ["app", "worker"], loaded_databases: ["appdb", "jobs"],
    })));
  });

  it("requires exposure confirmation and sends a specific external listener", async () => {
    const update = vi.spyOn(api, "updatePooler").mockResolvedValue({
      pooled_roles: ["app"], pool: pool(), config_changed: true,
      userlist_changed: false, reloaded: false, restarted: true, running: true,
    });
    renderPanel({
      status: status({ enabled: true, pooled_roles: ["app"], databases: ["appdb"] }),
    });

    fireEvent.click(screen.getByRole("radio", { name: "Specific server IPs" }));
    expect(screen.getByText(/not the app server/i)).toBeInTheDocument();
    expect(screen.getByText(/10\.1\.0\.5/)).toBeInTheDocument();
    fireEvent.change(screen.getByLabelText("Server listen IP addresses"), {
      target: { value: "10.0.0.5" },
    });
    fireEvent.click(screen.getByRole("button", { name: "Save PgBouncer configuration" }));
    const confirm = screen.getByRole("button", { name: "Save and restart if needed" });
    expect(confirm).toBeDisabled();
    fireEvent.change(screen.getByRole("textbox", { name: /type expose/i }), {
      target: { value: "EXPOSE" },
    });
    fireEvent.click(confirm);

    await waitFor(() => expect(update).toHaveBeenCalledWith({
      roles: ["app"], databases: ["appdb"], profile: "mixed",
      listen_addr: "10.0.0.5", confirm: "EXPOSE",
      loaded_roles: ["app"], loaded_databases: ["appdb"],
    }));
  });

  it("describes a wildcard bind as a listener, not as the unusable host *", () => {
    renderPanel({
      status: status({
        enabled: true,
        host: "*",
        listen_addr: "*",
        pooled_roles: ["app"],
        databases: ["appdb"],
      }),
    });
    expect(screen.getByText("all server interfaces on port 6432")).toBeInTheDocument();
    expect(screen.queryByText("*:6432")).not.toBeInTheDocument();
    expect(screen.getByText("All interfaces may include the public internet")).toBeInTheDocument();
  });
});

describe("PoolerPanel — disabled", () => {
  it("previews the address and sizing, and lists only non-superuser login roles", () => {
    renderPanel({
      roles: [
        role("app"),
        role("readonly"),
        role("postgres", { is_superuser: true }),
        role("daemon", { can_login: false }),
      ],
    });
    expect(screen.getByText("A connection pooler is optional")).toBeInTheDocument();
    expect(screen.getByText("127.0.0.1:6432")).toBeInTheDocument();
    expect(screen.getByText("Pool sizing for this server")).toBeInTheDocument();
    // Eligible app roles are offered; superuser and non-login roles are not.
    expect(screen.getByLabelText("app")).toBeInTheDocument();
    expect(screen.getByLabelText("readonly")).toBeInTheDocument();
    expect(screen.queryByLabelText("postgres")).not.toBeInTheDocument();
    expect(screen.queryByLabelText("daemon")).not.toBeInTheDocument();
  });

  it("keeps the enable button disabled until at least one role is chosen", () => {
    renderPanel({ roles: [role("app")] });
    const btn = screen.getByRole("button", { name: /enable connection pooler/i });
    expect(btn).toBeDisabled();
    fireEvent.click(screen.getByLabelText("app"));
    fireEvent.click(screen.getByLabelText("appdb"));
    expect(btn).toBeEnabled();
  });

  it("disables enabling when Postgres is unreachable even with a role selected", () => {
    renderPanel({ status: status({ pool: null }), roles: [role("app")] });
    expect(screen.getByText("Postgres is unreachable")).toBeInTheDocument();
    fireEvent.click(screen.getByLabelText("app"));
    fireEvent.click(screen.getByLabelText("appdb"));
    expect(
      screen.getByRole("button", { name: /enable connection pooler/i }),
    ).toBeDisabled();
  });

  it("shows a loading state (not the empty state) while roles are still loading", () => {
    renderPanel({ roles: [], rolesLoading: true });
    expect(screen.getByText("Loading roles…")).toBeInTheDocument();
    // Must NOT claim there are no app roles while the list is still in flight.
    expect(screen.queryByText("No app roles to route yet")).not.toBeInTheDocument();
    expect(
      screen.getByRole("button", { name: /enable connection pooler/i }),
    ).toBeDisabled();
  });

  it("shows an empty state and no enable when there are no app roles", () => {
    renderPanel({ roles: [role("postgres", { is_superuser: true })] });
    expect(screen.getByText("No app roles to route yet")).toBeInTheDocument();
    expect(
      screen.getByRole("button", { name: /enable connection pooler/i }),
    ).toBeDisabled();
  });

  it("confirm dialog states exactly what enabling does, then enables on confirm", async () => {
    const spy = vi
      .spyOn(api, "enablePooler")
      .mockResolvedValue({
        pooled_roles: ["app"],
        pool: pool(),
        config_changed: true,
        userlist_changed: true,
        reloaded: false,
        restarted: false,
        running: true,
      });
    const { onChanged } = renderPanel({ roles: [role("app")] });

    fireEvent.click(screen.getByLabelText("app"));
    fireEvent.click(screen.getByLabelText("appdb"));
    fireEvent.click(
      screen.getByRole("button", { name: /enable connection pooler/i }),
    );

    // The confirm spells out installation/startup and the routed allowlists.
    expect(screen.getByText("Enable the connection pooler?")).toBeInTheDocument();
    expect(screen.getByText(/installed, enabled at boot, and started now/i)).toBeInTheDocument();
    expect(screen.getByText(/selected 1 database/i)).toBeInTheDocument();
    expect(
      screen.getByText((_, el) => el?.tagName === "STRONG" && el.textContent === "app"),
    ).toBeInTheDocument();
    // Honest about the blast radius: no Postgres restart, no data touched.
    expect(screen.getByText(/does not touch data/i)).toBeInTheDocument();
    // Explicit that the user must repoint apps — the pooler does not reroute them.
    expect(
      screen.getByText(/not repointed automatically/i),
    ).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Enable pooler" }));

    await waitFor(() => expect(onChanged).toHaveBeenCalled());
    // Roles are sent; max_connections is NOT (server sizes the pool).
    expect(spy).toHaveBeenCalledWith({
      roles: ["app"],
      databases: ["appdb"],
      profile: "mixed",
      listen_addr: "127.0.0.1",
      confirm: "",
      loaded_roles: [],
      loaded_databases: [],
    });
  });

  it("surfaces a failed enable without closing the dialog or signalling success", async () => {
    vi.spyOn(api, "enablePooler").mockRejectedValue(
      new ApiError(409, {
        code: "conflict",
        message: "a foreign pgbouncer.ini is present",
      }),
    );
    const { onChanged } = renderPanel({ roles: [role("app")] });

    fireEvent.click(screen.getByLabelText("app"));
    fireEvent.click(screen.getByLabelText("appdb"));
    fireEvent.click(
      screen.getByRole("button", { name: /enable connection pooler/i }),
    );
    fireEvent.click(screen.getByRole("button", { name: "Enable pooler" }));

    await waitFor(() =>
      expect(
        screen.getByText("a foreign pgbouncer.ini is present"),
      ).toBeInTheDocument(),
    );
    expect(onChanged).not.toHaveBeenCalled();
    // Dialog stays open so the operator can read the error.
    expect(screen.getByText("Enable the connection pooler?")).toBeInTheDocument();
  });
});

describe("PoolerPanel — disabling (enabled view)", () => {
  it("offers a disable button only when the pooler is on", () => {
    // On: the disable affordance is present.
    const { rerender } = render(
      <PoolerPanel
        status={status({ enabled: true })}
        roles={[role("app")]}
        databases={[database()]}
        onChanged={vi.fn()}
      />,
    );
    expect(
      screen.getByRole("button", { name: /disable connection pooler/i }),
    ).toBeInTheDocument();

    // Off: no disable affordance (the off view offers enable instead).
    rerender(
      <PoolerPanel status={status()} roles={[role("app")]} databases={[database()]} onChanged={vi.fn()} />,
    );
    expect(
      screen.queryByRole("button", { name: /disable connection pooler/i }),
    ).not.toBeInTheDocument();
  });

  it("confirm dialog states what stops, then disables on confirm", async () => {
    const spy = vi.spyOn(api, "disablePooler").mockResolvedValue(
      status({ enabled: false, pool: null }),
    );
    const { onChanged } = renderPanel({ status: status({ enabled: true }) });

    fireEvent.click(
      screen.getByRole("button", { name: /disable connection pooler/i }),
    );

    // The confirm spells out the consequences before it happens.
    expect(screen.getByText("Disable the connection pooler?")).toBeInTheDocument();
    expect(screen.getByText(/Stop the PgBouncer service/)).toBeInTheDocument();
    expect(screen.getByText(/Prevent it from starting again on reboot/)).toBeInTheDocument();
    expect(screen.getByText(/will fail to connect/i)).toBeInTheDocument();
    // Honest about the blast radius: no Postgres restart, no data touched.
    expect(screen.getByText(/does not touch your data/i)).toBeInTheDocument();

    fireEvent.click(screen.getByRole("button", { name: "Disable pooler" }));

    await waitFor(() => expect(onChanged).toHaveBeenCalled());
    expect(spy).toHaveBeenCalledTimes(1);
  });

  it("surfaces a failed disable without closing the dialog or signalling success", async () => {
    vi.spyOn(api, "disablePooler").mockRejectedValue(
      new ApiError(500, {
        code: "exec",
        message: "disabling the pgbouncer service failed",
      }),
    );
    const { onChanged } = renderPanel({ status: status({ enabled: true }) });

    fireEvent.click(
      screen.getByRole("button", { name: /disable connection pooler/i }),
    );
    fireEvent.click(screen.getByRole("button", { name: "Disable pooler" }));

    await waitFor(() =>
      expect(
        screen.getByText("disabling the pgbouncer service failed"),
      ).toBeInTheDocument(),
    );
    expect(onChanged).not.toHaveBeenCalled();
    // Dialog stays open so the operator can read the error.
    expect(screen.getByText("Disable the connection pooler?")).toBeInTheDocument();
  });
});

describe("PoolerPanel, after a login and a database were deleted", () => {
  const saved = status({ enabled: true, pooled_roles: ["app", "old_app"], databases: ["appdb", "olddb"] });

  it("leaves the login out of the next save, says so, and keeps a database that may only be closed", async () => {
    const save = vi.spyOn(api, "updatePooler").mockResolvedValue({} as never);
    renderPanel({ status: saved });
    expect(screen.getByText(/old_app: the login was deleted/)).toBeInTheDocument();
    expect(screen.getByRole("checkbox", { name: /^olddb \(/ })).toBeChecked();
    fireEvent.click(screen.getByRole("button", { name: "Save PgBouncer configuration" }));
    fireEvent.click(screen.getByRole("button", { name: "Save configuration" }));
    await waitFor(() => expect(save).toHaveBeenCalled());
    expect(save.mock.calls[0][0]).toMatchObject({
      roles: ["app"],
      databases: ["appdb", "olddb"],
      loaded_roles: ["app", "old_app"],
      loaded_databases: ["appdb", "olddb"],
    });
  });

  it("takes an unlisted database out when its box is unticked", async () => {
    const save = vi.spyOn(api, "updatePooler").mockResolvedValue({} as never);
    renderPanel({ status: saved });
    fireEvent.click(screen.getByRole("checkbox", { name: /^olddb \(/ }));
    fireEvent.click(screen.getByRole("button", { name: "Save PgBouncer configuration" }));
    fireEvent.click(screen.getByRole("button", { name: "Save configuration" }));
    await waitFor(() => expect(save).toHaveBeenCalled());
    expect(save.mock.calls[0][0]).toMatchObject({ databases: ["appdb"] });
  });

  it("keeps every saved entry while the lists are not there", () => {
    renderPanel({ status: saved, roles: [], databases: [] });
    expect(screen.queryByText(/was deleted/)).not.toBeInTheDocument();
  });
});
