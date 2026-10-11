import { describe, it, expect, beforeEach, vi } from "vitest";
import { render, screen, fireEvent } from "@testing-library/react";
import type { AsyncState } from "@/lib/hooks";
import { ApiError, api } from "@/api/client";
import type {
  CreateDropoffResult,
  DropoffSession,
  MigrationRecord,
  MigrationSession,
} from "@/api/types";

// Drive the views by stubbing the polling hook directly — no timers, no fetch.
// Every poller in Migrate.tsx calls usePolling exactly once, so a single shared
// state controls whichever sub-component a test renders in isolation.
// Default to a valid zero-state so a forgotten per-test assignment surfaces as a
// failed expectation, not a confusing destructure TypeError in usePolling.
const pollState = vi.hoisted(() => ({
  current: { data: null, error: null, loading: false, reload: () => {} } as unknown,
}));
vi.mock("@/lib/hooks", () => ({
  usePolling: () => pollState.current,
}));
// SessionProgress fires sonner toasts; stub the module so no Toaster need be mounted.
vi.mock("sonner", () => ({
  toast: { info: () => {}, error: () => {}, success: () => {} },
}));

import {
  MigrationHistory,
  DirectJobProgress,
  DropoffPanel,
  DropoffProgress,
  SessionProgress,
  SingleDBForm,
  ClusterForm,
  Migrate,
} from "./Migrate";

function state<T>(over: Partial<AsyncState<T>>): AsyncState<T> {
  return { data: null, error: null, loading: false, reload: () => {}, ...over };
}

const NETWORK_ERR = new ApiError(0, {
  code: "internal",
  message: "Could not reach the panel. Check your connection.",
});

const JOB: MigrationRecord = {
  id: 7,
  mode: "single-db",
  role: "direct",
  status: "importing",
  phase: "restoring",
  source_summary: "app@db.example:5432/shop",
  target_database: "shop",
  overwrite: false,
  code: "",
  progress_done: 1,
  progress_total: 3,
  bytes_total: 0,
  error: "",
  row_counts_src: {},
  row_counts_tgt: {},
  created_at: "2026-06-24T10:00:00Z",
  updated_at: "2026-06-24T10:00:05Z",
  finished_at: null,
};

const SESSION: MigrationSession = {
  code: "XK7M2P",
  database: "shop",
  status: "exporting",
  target_host: "this-box",
  created_at: "2026-06-24T10:00:00Z",
  expires_at: "2026-06-24T11:00:00Z",
};

const CREATED: CreateDropoffResult = {
  code: "ABC123",
  target_database: "shop",
  overwrite: false,
  // Far-future expiry so the countdown reads a positive "Expires in …".
  expires_at: "2999-01-01T00:00:00Z",
  command_docker:
    "curl -fsSL https://example/migrate-push.sh | INDIEPG_DUMP_URL='https://s3/dump?sig=AAA' INDIEPG_META_URL='https://s3/meta?sig=BBB' sh -s -- --db DBNAME --docker CONTAINER",
  command_native:
    "curl -fsSL https://example/migrate-push.sh | INDIEPG_DUMP_URL='https://s3/dump?sig=AAA' INDIEPG_META_URL='https://s3/meta?sig=BBB' sh -s -- --db DBNAME --host SOURCE_HOST --port 5432 --user POSTGRES_USER",
};

const DROP: DropoffSession = {
  code: "ABC123",
  status: "waiting_for_upload",
  target_database: "shop",
  overwrite: false,
  expires_at: "2999-01-01T00:00:00Z",
  byte_size: 0,
};

// Renders the minted progress view from the CREATED fixture using the post-refactor
// prop shape (code/target/overwrite/expiresAt/commands). `commands` present == a
// freshly minted link that still shows the one-time push command.
function mintedProps(overrides: Partial<{ overwrite: boolean }> = {}) {
  return {
    code: CREATED.code,
    target: CREATED.target_database,
    overwrite: overrides.overwrite ?? CREATED.overwrite,
    expiresAt: CREATED.expires_at,
    commands: { docker: CREATED.command_docker, native: CREATED.command_native },
    onReset: () => {},
  };
}

describe("Migrate pollers — no error-plus-infinite-spinner on first-load failure", () => {
  beforeEach(() => {
    pollState.current = state({});
  });

  it("MigrationHistory: a failed first load shows the error and NOT a perpetual spinner", () => {
    pollState.current = state<MigrationRecord[]>({ error: NETWORK_ERR });
    render(<MigrationHistory />);

    // The operator is told it failed...
    expect(screen.getByText(NETWORK_ERR.message)).toBeInTheDocument();
    // ...and is NOT also shown a "Loading…" spinner implying progress that isn't happening.
    expect(screen.queryByRole("status")).not.toBeInTheDocument();
  });

  it("DirectJobProgress: a failed first poll shows the error and NOT a 'Starting…' spinner", () => {
    pollState.current = state<MigrationRecord>({ error: NETWORK_ERR });
    render(<DirectJobProgress id={7} onReset={() => {}} />);

    expect(screen.getByText(NETWORK_ERR.message)).toBeInTheDocument();
    expect(screen.queryByRole("status")).not.toBeInTheDocument();
  });

  it("SessionProgress: a failed first poll shows the error and NOT a 'Connecting…' spinner", () => {
    pollState.current = state<MigrationSession>({ error: NETWORK_ERR });
    render(<SessionProgress code="XK7M2P" onReset={() => {}} />);

    expect(screen.getByText(NETWORK_ERR.message)).toBeInTheDocument();
    expect(screen.queryByRole("status")).not.toBeInTheDocument();
  });
});

describe("Migrate pollers — honest about a poll that fails AFTER first success", () => {
  beforeEach(() => {
    pollState.current = state({});
  });

  it("MigrationHistory: keeps the cached list visible but warns the live view stalled", () => {
    pollState.current = state<MigrationRecord[]>({ data: [JOB], error: NETWORK_ERR });
    render(<MigrationHistory />);

    // The cached row is still on screen (we don't blank a working list on a blip)...
    expect(screen.getByText("One database")).toBeInTheDocument();
    // ...but the stale poll is surfaced, not silently swallowed.
    expect(screen.getByText(/Live updates paused/i)).toBeInTheDocument();
  });

  it("MigrationHistory: a clean poll shows neither error nor stale banner", () => {
    pollState.current = state<MigrationRecord[]>({ data: [JOB] });
    render(<MigrationHistory />);

    expect(screen.getByText("One database")).toBeInTheDocument();
    expect(screen.queryByText(/Live updates paused/i)).not.toBeInTheDocument();
    expect(screen.queryByRole("alert")).not.toBeInTheDocument();
  });

  it("DirectJobProgress: a live job + failed poll shows the job AND the stale banner (no silent freeze)", () => {
    pollState.current = state<MigrationRecord>({ data: JOB, error: NETWORK_ERR });
    render(<DirectJobProgress id={7} onReset={() => {}} />);

    expect(screen.getByText(/Live updates paused/i)).toBeInTheDocument();
  });

  it("SessionProgress: a live session + failed poll shows the stale banner", () => {
    pollState.current = state<MigrationSession>({ data: SESSION, error: NETWORK_ERR });
    render(<SessionProgress code="XK7M2P" onReset={() => {}} />);

    expect(screen.getByText(/Live updates paused/i)).toBeInTheDocument();
  });
});

describe("Migrate — a failed job is honest about whether the target survived", () => {
  beforeEach(() => {
    pollState.current = state({});
  });

  // An additive (non-overwrite) pull only ever writes a freshly created database,
  // so the source/target data is genuinely untouched on failure.
  it("DirectJobProgress: a failed ADDITIVE pull reassures the target is intact", () => {
    pollState.current = state<MigrationRecord>({
      data: { ...JOB, status: "failed", overwrite: false, error: "pg_restore exited 1" },
    });
    render(<DirectJobProgress id={7} onReset={() => {}} />);

    expect(screen.getByText(/your existing data is intact/i)).toBeInTheDocument();
    expect(screen.queryByText(/may already have been dropped/i)).not.toBeInTheDocument();
  });

  // An overwrite job keeps the original under a temporary name until the copy is
  // verified and puts it back on failure, so the copy must say that — not claim
  // the old data may be gone, and not claim nothing was touched either.
  it("DirectJobProgress: a failed OVERWRITE pull says the original is put back", () => {
    pollState.current = state<MigrationRecord>({
      data: { ...JOB, status: "failed", overwrite: true, error: "pg_restore exited 1" },
    });
    render(<DirectJobProgress id={7} onReset={() => {}} />);

    expect(screen.getByText(/only dropped after its copy is verified/i)).toBeInTheDocument();
    expect(screen.getByText(/put back/i)).toBeInTheDocument();
    expect(screen.queryByText(/may already have been dropped/i)).not.toBeInTheDocument();
    expect(screen.queryByText(/your existing data is intact/i)).not.toBeInTheDocument();
  });
});

describe("Migrate — the result says who owns the data", () => {
  beforeEach(() => {
    pollState.current = state({});
  });

  it("CompletedView lists the migration's notes", () => {
    pollState.current = state<MigrationRecord>({
      data: {
        ...JOB,
        status: "completed",
        phase: "",
        notes: ['The imported objects in "shop" are owned by "shop_app", the database owner.'],
      },
    });
    render(<DirectJobProgress id={7} onReset={() => {}} />);
    expect(screen.getByText("Notes from this migration")).toBeInTheDocument();
    expect(screen.getByText(/owned by "shop_app", the database owner/)).toBeInTheDocument();
  });

  it("a failed job still lists its notes next to the error", () => {
    pollState.current = state<MigrationRecord>({
      data: {
        ...JOB,
        status: "failed",
        phase: "",
        error: "pg_restore exited 1",
        notes: ['Removed cluster-wide powers from migrated roles — "app": SUPERUSER'],
      },
    });
    render(<DirectJobProgress id={7} onReset={() => {}} />);
    expect(screen.getByText("Migration failed")).toBeInTheDocument();
    expect(screen.getByText("Notes from this migration")).toBeInTheDocument();
    expect(screen.getByText(/"app": SUPERUSER/)).toBeInTheDocument();
  });

  it("the cluster form says which powers migrated roles lose", () => {
    render(<ClusterForm />);
    expect(screen.getByText("CREATEROLE")).toBeInTheDocument();
    expect(screen.getByText("pg_read_server_files")).toBeInTheDocument();
    expect(screen.getByText(/lists exactly what was removed from each role/)).toBeInTheDocument();
  });

  it("no notes → no notes callout", () => {
    pollState.current = state<MigrationRecord>({ data: { ...JOB, status: "completed", phase: "" } });
    render(<DirectJobProgress id={7} onReset={() => {}} />);
    expect(screen.queryByText("Notes from this migration")).not.toBeInTheDocument();
  });

  it("the single-db form says the target database's owner gets the data", () => {
    render(<SingleDBForm />);
    expect(screen.getByText("Who will own the imported data")).toBeInTheDocument();
    expect(screen.getByText(/handed to the owner of/i)).toBeInTheDocument();
    expect(screen.getByText(/keep it idle during the copy/i)).toBeInTheDocument();
  });

  it("the overwrite confirmation says the original is kept until the copy is verified", () => {
    render(<SingleDBForm />);
    fireEvent.change(screen.getByLabelText("Host"), { target: { value: "db.example" } });
    fireEvent.change(screen.getByLabelText("Database to copy"), { target: { value: "shop" } });
    fireEvent.click(screen.getByLabelText(/Replace/));
    fireEvent.click(screen.getByRole("button", { name: "Continue…" }));
    expect(screen.getByText("This will replace the existing database")).toBeInTheDocument();
    expect(screen.getByText(/put back if anything fails/i)).toBeInTheDocument();
  });
});

describe("Migrate — a running cross-panel session cannot be cancelled", () => {
  beforeEach(() => {
    pollState.current = state({});
  });

  it("hides Cancel while the session is exporting or importing", () => {
    for (const status of ["exporting", "importing"] as const) {
      pollState.current = state<MigrationSession>({ data: { ...SESSION, status } });
      const { unmount } = render(<SessionProgress code="XK7M2P" onReset={() => {}} />);
      expect(screen.queryByRole("button", { name: "Cancel" })).not.toBeInTheDocument();
      unmount();
    }
  });

  it("offers Cancel while waiting, and the dialog says nothing here is touched", () => {
    pollState.current = state<MigrationSession>({ data: { ...SESSION, status: "waiting_for_export" } });
    render(<SessionProgress code="XK7M2P" onReset={() => {}} />);
    fireEvent.click(screen.getByRole("button", { name: "Cancel" }));
    expect(screen.getByText(/no database here is touched/i)).toBeInTheDocument();
    expect(screen.queryByText(/Nothing on this server changes/)).not.toBeInTheDocument();
  });
});

describe("Migrate mode tabs", () => {
  beforeEach(() => {
    pollState.current = state({});
  });

  it("defaults to the one-database direct-pull form", () => {
    render(<Migrate />);
    expect(screen.getByText("Pull one database from another server")).toBeInTheDocument();
    expect(
      screen.queryByText("Pull an entire cluster from another server"),
    ).not.toBeInTheDocument();
  });

  it("switching tabs swaps the active form (only one mode mounted at a time)", () => {
    render(<Migrate />);
    // Radix Tabs activates on mousedown (button 0), not a synthetic click.
    fireEvent.mouseDown(screen.getByRole("tab", { name: /whole cluster/i }), { button: 0 });

    expect(screen.getByText("Pull an entire cluster from another server")).toBeInTheDocument();
    expect(
      screen.queryByText("Pull one database from another server"),
    ).not.toBeInTheDocument();
  });
});

describe("Migrate — whole-cluster overwrite says it resets existing roles", () => {
  beforeEach(() => {
    pollState.current = state({});
  });

  it("explains same-name roles before and in the typed OVERWRITE confirmation", () => {
    render(<Migrate />);
    fireEvent.mouseDown(screen.getByRole("tab", { name: /whole cluster/i }), { button: 0 });

    // Up front: roles that already exist here stop the migration unless overwrite is on.
    expect(screen.getByText(/already exists here stops the migration/i)).toBeInTheDocument();
    expect(screen.getByLabelText(/reset roles that already exist here/i)).toBeInTheDocument();

    fireEvent.change(screen.getByLabelText("Host"), { target: { value: "10.0.0.5" } });
    fireEvent.click(screen.getByLabelText(/reset roles that already exist here/i));
    fireEvent.click(screen.getByRole("button", { name: /continue/i }));

    // The confirmation names the role consequence, not just the database drop.
    expect(
      screen.getByText(/passwords, attributes, and memberships/i),
    ).toBeInTheDocument();
  });
});

describe("Migrate — 'Start another' readies the form for the next run", () => {
  beforeEach(() => {
    pollState.current = state({});
    vi.restoreAllMocks();
  });

  // "Start another" keeps the reusable source connection (host/user/password) so
  // pulling the next database off the same host needs no re-typing, but clears the
  // per-run fields: the database to copy, the target name, and — safety-critical —
  // the destructive "overwrite" flag, which must never survive onto a new target.
  it("keeps the source connection but clears the database, target, and overwrite flag", async () => {
    vi.spyOn(api, "migrateSingleDB").mockResolvedValue({ id: 7 } as MigrationRecord);
    const { container } = render(<SingleDBForm />);

    const host = () => container.querySelector<HTMLInputElement>("#src-host")!;
    const db = () => container.querySelector<HTMLInputElement>("#src-database")!;
    const target = () => container.querySelector<HTMLInputElement>("#single-target")!;
    const overwrite = () => container.querySelector<HTMLButtonElement>("#single-overwrite")!;

    fireEvent.change(host(), { target: { value: "db.old" } });
    fireEvent.change(db(), { target: { value: "shop" } });
    fireEvent.change(target(), { target: { value: "shop_copy" } });
    fireEvent.click(overwrite()); // arm the destructive replace
    expect(overwrite()).toHaveAttribute("aria-checked", "true");

    // Once we submit, the poller reports a finished job so "Start another" shows.
    pollState.current = state<MigrationRecord>({
      data: { ...JOB, status: "completed", target_database: "shop_copy" },
    });

    // Overwrite path: submit opens the typed-name confirm, then start the job.
    fireEvent.click(screen.getByRole("button", { name: /continue/i }));
    fireEvent.change(document.querySelector<HTMLInputElement>("#single-confirm")!, {
      target: { value: "shop_copy" },
    });
    fireEvent.click(screen.getByRole("button", { name: /overwrite & migrate/i }));

    // Land on the terminal job view, then choose to start over.
    fireEvent.click(await screen.findByRole("button", { name: /start another/i }));

    // The source host stays (cheap repeat from the same server)...
    expect(host().value).toBe("db.old");
    // ...but the per-run fields and the destructive flag are cleared.
    expect(db().value).toBe("");
    expect(target().value).toBe("");
    expect(overwrite()).toHaveAttribute("aria-checked", "false");
  });
});

describe("Migrate pollers — first load still shows a spinner while genuinely loading", () => {
  beforeEach(() => {
    pollState.current = state({});
  });

  it("MigrationHistory: no data and no error yet → a loading spinner", () => {
    pollState.current = state<MigrationRecord[]>({ loading: true });
    render(<MigrationHistory />);

    expect(screen.getByRole("status")).toBeInTheDocument();
  });

  it("DirectJobProgress: no job and no error yet → a loading spinner", () => {
    pollState.current = state<MigrationRecord>({ loading: true });
    render(<DirectJobProgress id={7} onReset={() => {}} />);

    expect(screen.getByRole("status")).toBeInTheDocument();
  });

  it("SessionProgress: no session and no error yet → a loading spinner", () => {
    pollState.current = state<MigrationSession>({ loading: true });
    render(<SessionProgress code="XK7M2P" onReset={() => {}} />);

    expect(screen.getByRole("status")).toBeInTheDocument();
  });
});

describe("Migrate — drop-off link mode", () => {
  beforeEach(() => {
    pollState.current = state({});
    vi.restoreAllMocks();
  });

  it("the new tab reveals the drop-off receive form", () => {
    render(<Migrate />);
    // Radix Tabs activates on mousedown (button 0), not a synthetic click.
    fireEvent.mouseDown(screen.getByRole("tab", { name: /receive a drop/i }), { button: 0 });

    expect(screen.getByText(/Receive a drop from a server you can.t reach/i)).toBeInTheDocument();
    expect(
      screen.queryByText("Pull one database from another server"),
    ).not.toBeInTheDocument();
  });

  it("Start import is disabled until the upload (meta.json) lands, then enables", () => {
    pollState.current = state<DropoffSession>({ data: { ...DROP, status: "waiting_for_upload" } });
    const { rerender } = render(<DropoffProgress {...mintedProps()} />);

    const startBtn = () => screen.getByRole("button", { name: /start import/i });
    expect(startBtn()).toBeDisabled();
    expect(screen.getByText(/once the source finishes uploading/i)).toBeInTheDocument();

    // The source has now pushed the dump + manifest: the badge flips to uploaded
    // and Start becomes the live, enabled action.
    pollState.current = state<DropoffSession>({ data: { ...DROP, status: "uploaded", byte_size: 4096 } });
    rerender(<DropoffProgress {...mintedProps()} />);
    expect(startBtn()).toBeEnabled();
  });

  it("generates a paste-ready Docker command before showing Copy", () => {
    pollState.current = state<DropoffSession>({ data: { ...DROP, status: "waiting_for_upload" } });
    render(<DropoffProgress {...mintedProps()} />);

    expect(screen.getByRole("button", { name: /generate command/i })).toBeDisabled();
    expect(screen.queryByRole("button", { name: /^copy$/i })).not.toBeInTheDocument();

    fireEvent.change(screen.getByLabelText(/database to copy/i), { target: { value: "shop" } });
    fireEvent.change(screen.getByLabelText(/container name/i), { target: { value: "pg-main" } });
    fireEvent.click(screen.getByRole("button", { name: /generate command/i }));

    expect(
      screen.getByText(
        "curl -fsSL https://example/migrate-push.sh | INDIEPG_DUMP_URL='https://s3/dump?sig=AAA' INDIEPG_META_URL='https://s3/meta?sig=BBB' sh -s -- --db 'shop' --docker 'pg-main' --user 'postgres'",
      ),
    ).toBeInTheDocument();
    expect(screen.queryByText(CREATED.command_docker)).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: /^copy$/i })).toBeInTheDocument();
    expect(screen.getByText(/expires in/i)).toBeInTheDocument();
    // And the password-handling safety callout is present.
    expect(screen.getByText(/treat these links like a password/i)).toBeInTheDocument();
  });

  it("generates a native command with source fields, password, and shell quoting", () => {
    pollState.current = state<DropoffSession>({ data: { ...DROP, status: "waiting_for_upload" } });
    render(<DropoffProgress {...mintedProps()} />);

    fireEvent.mouseDown(screen.getByRole("tab", { name: /native/i }), { button: 0 });
    fireEvent.change(screen.getByLabelText(/host/i), { target: { value: "db.old-server" } });
    fireEvent.change(screen.getByLabelText(/port/i), { target: { value: "6543" } });
    fireEvent.change(screen.getByLabelText(/database to copy/i), {
      target: { value: "customer's db" },
    });
    fireEvent.change(screen.getByLabelText(/postgres user/i), { target: { value: "app user" } });
    fireEvent.change(screen.getByLabelText(/password/i), { target: { value: "s'ec ret" } });
    fireEvent.click(screen.getByRole("button", { name: /generate command/i }));

    expect(
      screen.getByText(
        "curl -fsSL https://example/migrate-push.sh | PGPASSWORD='s'\\''ec ret' INDIEPG_DUMP_URL='https://s3/dump?sig=AAA' INDIEPG_META_URL='https://s3/meta?sig=BBB' sh -s -- --db 'customer'\\''s db' --host 'db.old-server' --port '6543' --user 'app user'",
      ),
    ).toBeInTheDocument();
    expect(screen.queryByText(CREATED.command_native)).not.toBeInTheDocument();
  });

  it("an expired link swaps the command for a clear callout and offers Start another", () => {
    pollState.current = state<DropoffSession>({ data: { ...DROP, status: "expired" } });
    render(<DropoffProgress {...mintedProps()} />);

    expect(screen.getByText(/this drop-off link expired/i)).toBeInTheDocument();
    // No live command once expired, and the terminal action is "Start another".
    expect(screen.queryByText(CREATED.command_docker)).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: /start another/i })).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /start import/i })).not.toBeInTheDocument();
  });

  it("hands off to the per-job progress view once the import has a migration id", () => {
    pollState.current = state<DropoffSession>({
      data: { ...DROP, status: "importing", migration_id: 42 },
    });
    render(<DropoffProgress {...mintedProps()} />);

    // DirectJobProgress (reused) owns the live view — its card title appears and
    // the drop-off command does not.
    expect(screen.getByText(/migration in progress/i)).toBeInTheDocument();
    expect(screen.queryByText(CREATED.command_docker)).not.toBeInTheDocument();
  });

  it("a failed import offers Retry import (reusing the kept dump) and re-starts it", async () => {
    const startSpy = vi
      .spyOn(api, "startDropoff")
      .mockResolvedValue({ id: 99, status: "importing" });
    // The session has a migration id (so it handed off) and is failed-but-not-expired,
    // so its dump is still in S3 for a retry.
    pollState.current = state({
      data: { ...DROP, status: "failed", migration_id: 7, error: "pg_restore exited 1" },
    });
    render(<DropoffProgress {...mintedProps()} />);

    const retry = screen.getByRole("button", { name: /retry import/i });
    fireEvent.click(retry);
    // A non-overwrite retry sends an empty confirm (no DROP to re-affirm).
    expect(startSpy).toHaveBeenCalledWith("ABC123", "");
  });

  it("surfaces the S3-required mint error as a helpful, mode-named callout", async () => {
    vi.spyOn(api, "createDropoff").mockRejectedValue(
      new ApiError(500, {
        code: "internal",
        message: "drop-off link migration requires S3 object storage",
        hint: "configure an S3 backup target in Settings, or use Direct pull which needs no S3",
      }),
    );
    const { container } = render(<DropoffPanel />);

    fireEvent.change(container.querySelector<HTMLInputElement>("#drop-target")!, {
      target: { value: "shop" },
    });
    fireEvent.click(screen.getByRole("button", { name: /create drop-off link/i }));

    expect(await screen.findByText(/drop-off link needs s3/i)).toBeInTheDocument();
  });

  it("re-affirms a destructive overwrite by name at Start (the DROP runs now, not at mint)", () => {
    const startSpy = vi
      .spyOn(api, "startDropoff")
      .mockResolvedValue({ id: 5, status: "importing" });
    pollState.current = state<DropoffSession>({
      data: { ...DROP, status: "uploaded", overwrite: true, byte_size: 1024 },
    });
    render(<DropoffProgress {...mintedProps({ overwrite: true })} />);

    // First click opens the re-affirmation modal — it must NOT drop the database yet.
    fireEvent.click(screen.getByRole("button", { name: /start import/i }));
    expect(startSpy).not.toHaveBeenCalled();
    expect(screen.getByText(/this drops the database now/i)).toBeInTheDocument();

    // Typing the name and confirming runs the import — the typed confirm is sent to
    // the server, which re-checks it (a direct API call cannot bypass this).
    fireEvent.change(screen.getByPlaceholderText("shop"), { target: { value: "shop" } });
    fireEvent.click(screen.getByRole("button", { name: /drop & import/i }));
    expect(startSpy).toHaveBeenCalledWith("ABC123", "shop");
  });

  it("a resumed session (no command) hides the one-time push command but still offers Start", () => {
    pollState.current = state<DropoffSession>({
      data: { ...DROP, status: "uploaded", byte_size: 2048 },
    });
    // No `commands` prop == re-attached from the pending list after a reload.
    render(
      <DropoffProgress
        code="ABC123"
        target="shop"
        overwrite={false}
        expiresAt="2999-01-01T00:00:00Z"
        onReset={() => {}}
      />,
    );

    // The one-time command is gone (served once, never re-served)...
    expect(screen.queryByText(CREATED.command_docker)).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /^copy$/i })).not.toBeInTheDocument();
    // ...but the recovery note and an enabled Start are present.
    expect(screen.getByText(/resumed an open drop-off/i)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: /start import/i })).toBeEnabled();
  });
});
