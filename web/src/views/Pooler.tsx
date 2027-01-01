// Pooler: the opt-in PgBouncer connection pooler surface on Settings.
//
// Off by default. When off, it explains what a pooler does, lets the operator
// pick which app roles to route, and — behind a confirm dialog that states
// exactly what will happen (install the package, start the service, route the
// chosen roles) — turns it on via POST /api/pooler/enable. When on, it shows the
// configured address apps connect to and the host-sized pool settings, each labeled
// by effect. It never changes Postgres or touches data; enabling is the only
// action and it is explicitly confirmed.

import { useState } from "react";
import { ApiError, api } from "@/api/client";
import { useAsync } from "@/lib/hooks";
import { toast } from "sonner";
import { ConfirmDialog, PhraseConfirmDialog } from "@/components/ConfirmDialog";
import {
  Badge,
  Callout,
  EmptyState,
  ErrorNotice,
  Spinner,
} from "@/components/ui";
import { Button } from "@/components/ui/button";
import {
  Card,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
} from "@/components/ui/card";
import { Checkbox } from "@/components/ui/checkbox";
import { Input } from "@/components/ui/input";
import {
  Field,
  FieldDescription,
  FieldGroup,
  FieldLabel,
  FieldLegend,
  FieldSet,
} from "@/components/ui/field";
import {
  Table,
  TableBody,
  TableCaption,
  TableCell,
  TableHead,
  TableRow,
} from "@/components/ui/table";
import { ToggleGroup, ToggleGroupItem } from "@/components/ui/toggle-group";
import type { DatabaseInfo, PoolRecommendation, PoolerStatus, RoleInfo, WorkloadProfile } from "@/api/types";

/** Each pool setting with a plain-English meaning, so no number is an
 *  unexplained knob. Order: what apps see → what Postgres sees → lifecycle. */
const POOL_SETTINGS: {
  key: keyof PoolRecommendation;
  label: string;
  help: string;
  unit?: string;
}[] = [
  {
    key: "max_client_conn",
    label: "Client connections accepted",
    help: "How many app connections the pooler will accept at once. Many clients share a few real Postgres connections.",
  },
  {
    key: "default_pool_size",
    label: "Default connections per user/database pair",
    help: "Real Postgres connections one login role can use for one routed database.",
  },
  {
    key: "max_db_connections",
    label: "Server connection cap per database",
    help: "Hard limit across all login roles, preserving PostgreSQL connections for administration.",
  },
  {
    key: "min_pool_size",
    label: "Kept-warm connections",
    help: "Always ready, so the first request after a quiet spell is fast.",
  },
  {
    key: "reserve_pool_size",
    label: "Burst overflow",
    help: "Extra connections allowed briefly when traffic spikes.",
  },
  {
    key: "server_idle_timeout",
    label: "Idle timeout",
    help: "How long an unused pooled connection stays open before it closes.",
    unit: "s",
  },
];

/** PoolSettingsTable shows the host-sized pool sizing, each row labeled by what
 *  it does. The caller can distinguish live sizing from a pending recommendation
 *  without duplicating the table. */
export function PoolSettingsTable({
  pool,
  caption = "Pool sizing for this server",
}: {
  pool: PoolRecommendation;
  caption?: string;
}) {
  return (
    <Table>
      <TableCaption>{caption}</TableCaption>
      <TableBody>
        {POOL_SETTINGS.map((s) => (
          <TableRow key={s.key}>
            <TableHead
              scope="row"
              className="align-top whitespace-normal font-normal"
            >
              <span className="font-medium">{s.label}</span>
              <span className="text-muted-foreground"> — {s.help}</span>
            </TableHead>
            <TableCell className="text-right align-top font-mono tabular-nums">
              {pool[s.key]}
              {s.unit ?? ""}
            </TableCell>
          </TableRow>
        ))}
      </TableBody>
    </Table>
  );
}

export function Pooler() {
  const status = useAsync<PoolerStatus>(() => api.poolerStatus(), []);
  // Roles drive which app traffic gets routed; only needed to enable, so a roles
  // load error is surfaced inside the panel, not fatal to showing status.
  const roles = useAsync<RoleInfo[]>(() => api.listRoles(), []);
  const databases = useAsync<DatabaseInfo[]>(() => api.listDatabases(), []);

  return (
    <Card>
      <CardHeader>
        <CardTitle>Connection pooler (PgBouncer)</CardTitle>
        <CardDescription>Control exactly which users, databases, and network interfaces the pooler accepts.</CardDescription>
      </CardHeader>
      <CardContent>
        {status.loading ? (
          <Spinner label="Loading pooler status…" />
        ) : status.error ? (
          <ErrorNotice error={status.error} />
        ) : status.data ? (
          <PoolerPanel
            status={status.data}
            roles={roles.data ?? []}
            databases={databases.data ?? []}
            rolesLoading={roles.loading}
            databasesLoading={databases.loading}
            rolesError={roles.error}
            databasesError={databases.error}
            onChanged={status.reload}
          />
        ) : null}
      </CardContent>
    </Card>
  );
}

/** PoolerPanel is the presentational + action core, split out so it can be
 *  tested with fixed data (no network). */
export function PoolerPanel({
  status,
  roles,
  databases,
  rolesLoading = false,
  databasesLoading = false,
  rolesError,
  databasesError,
  onChanged,
}: {
  status: PoolerStatus;
  roles: RoleInfo[];
  databases?: DatabaseInfo[];
  rolesLoading?: boolean;
  databasesLoading?: boolean;
  rolesError?: ApiError | null;
  databasesError?: ApiError | null;
  onChanged: () => void;
}) {
  const address = formatPoolerListener(status);
  if (status.enabled || status.running === true) {
    return <EnabledView status={status} address={address} roles={roles} databases={databases ?? []} onChanged={onChanged} />;
  }
  return (
    <DisabledView
      status={status}
      address={address}
      roles={roles}
      databases={databases ?? []}
      rolesLoading={rolesLoading}
      databasesLoading={databasesLoading}
      rolesError={rolesError}
      databasesError={databasesError}
      onChanged={onChanged}
    />
  );
}

function formatPoolerListener(status: PoolerStatus): string {
  const listen = status.listen_addr || status.host || "127.0.0.1";
  if (listen === "*") return `all server interfaces on port ${status.listen_port}`;
  return listen
    .split(",")
    .map((raw) => {
      const host = raw.trim();
      return host.includes(":") ? `[${host}]:${status.listen_port}` : `${host}:${status.listen_port}`;
    })
    .join(", ");
}

/** Show configured or observed runtime state, the saved/recommended pool sizing,
 *  and a confirmed way to stop the service. */
function EnabledView({
  status,
  address,
  roles,
  databases,
  onChanged,
}: {
  status: PoolerStatus;
  address: string;
  roles: RoleInfo[];
  databases: DatabaseInfo[];
  onChanged: () => void;
}) {
  const [confirming, setConfirming] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const observedRunning = status.running ?? null;
  const health = observedRunning === false
    ? { tone: "danger" as const, title: "The connection pooler is configured but not running" }
    : observedRunning === null
      ? { tone: "warn" as const, title: "PgBouncer service state could not be verified" }
    : !status.enabled && observedRunning === true
      ? { tone: "warn" as const, title: "PgBouncer is running outside the saved panel state" }
      : { tone: "ok" as const, title: "The connection pooler is on" };

  const disable = async () => {
    setBusy(true);
    setError(null);
    try {
      await api.disablePooler();
      toast.success("Connection pooler disabled.");
      // Close before reloading status so the panel doesn't re-render (loading on)
      // while the dialog is still marked open.
      setConfirming(false);
      onChanged();
    } catch (err) {
      setError(
        err instanceof ApiError
          ? err
          : new ApiError(0, { code: "internal", message: String(err) }),
      );
      // Keep the dialog open so the operator sees what failed, but stop "Working…".
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="flex flex-col gap-4">
      <Callout tone={health.tone} title={health.title}>
        {observedRunning === false ? (
          <>Apps cannot currently connect through <code>{address}</code>. Review <code>systemctl status pgbouncer</code>, or disable and re-enable the pooler after fixing the reported service error.</>
        ) : observedRunning === null ? (
          <>indiepg could not confirm whether the configured service is accepting connections at <code>{address}</code>. Check <code>systemctl status pgbouncer</code> before repointing an app.</>
        ) : !status.enabled ? (
          <>The service is accepting connections at <code>{address}</code>, but indiepg does not have a matching enabled state. Disable it here to return to a known-safe state before reconfiguring it.</>
        ) : (
          <>Your apps can connect through PgBouncer at <code>{address}</code> instead of connecting to Postgres directly. The pooler shares a bounded set of real Postgres connections across many app connections.</>
        )}
      </Callout>
      {status.legacy_catch_all ? (
        <Callout tone="danger" title="Legacy catch-all database route is active">
          This older configuration accepts any database name and cannot be bounded safely. Select explicit routed databases below and save to replace it.
        </Callout>
      ) : null}
      {status.config_in_sync === false ? (
        <Callout tone="warn" title="Saved PgBouncer config needs an update">
          This running config predates the current safety defaults. Review and save below to apply bounded per-database sizing. Until then, the table shows what Save will apply.
        </Callout>
      ) : null}
      {status.pool ? (
        <PoolSettingsTable
          pool={status.pool}
          caption={status.config_in_sync === false ? "Pool sizing that Save will apply" : undefined}
        />
      ) : (
        <Callout tone="info" title="Pool sizing unavailable">
          The panel couldn&apos;t read Postgres just now to calculate safe pool
          sizing. No sizing change was applied.
        </Callout>
      )}

      <PoolerConfiguration
        status={status}
        roles={roles}
        databases={databases}
        enabled
        onChanged={onChanged}
      />

      <div className="flex">
        <Button
          variant="destructive"
          onClick={() => {
            setError(null);
            setConfirming(true);
          }}
        >
          Disable connection pooler
        </Button>
      </div>

      <ConfirmDialog
        open={confirming}
        title="Disable the connection pooler?"
        confirmLabel="Disable pooler"
        tone="danger"
        busy={busy}
        onCancel={() => setConfirming(false)}
        onConfirm={disable}
        message={
          <>
            <p>Disabling the pooler will, on this server:</p>
            <ul>
              <li>
                Stop the PgBouncer service — it will no longer accept connections
                at <code>{address}</code>.
              </li>
              <li>Prevent it from starting again on reboot.</li>
            </ul>
            <p>
              Any app still pointed at <code>{address}</code> will fail to connect
              until you point it back at Postgres directly. This does{" "}
              <strong>not</strong> restart Postgres and does not touch your data.
              You can re-enable the pooler at any time.
            </p>
            {error ? <ErrorNotice error={error} /> : null}
          </>
        }
      />
    </div>
  );
}

/** The pooler is off: explain it, preview sizing, then show the same editor used
 * while running so adding databases/users later is never a separate workflow. */
function DisabledView({
  status, address, roles, databases, rolesLoading, databasesLoading,
  rolesError, databasesError, onChanged,
}: {
  status: PoolerStatus;
  address: string;
  roles: RoleInfo[];
  databases: DatabaseInfo[];
  rolesLoading: boolean;
  databasesLoading: boolean;
  rolesError?: ApiError | null;
  databasesError?: ApiError | null;
  onChanged: () => void;
}) {
  return (
    <div className="flex flex-col gap-4">
      <div className="flex justify-end"><Badge tone="neutral">Off</Badge></div>
      <Callout tone="info" title="A connection pooler is optional">
        PgBouncer lets many app connections share fewer real Postgres connections.
        Apps keep connecting directly until you change their connection URL.
      </Callout>
      {status.pool ? (
        <>
          <p className="text-muted-foreground">When enabled, apps connect at <code>{address}</code>. The pool is sized for this server:</p>
          <PoolSettingsTable pool={status.pool} />
        </>
      ) : (
        <Callout tone="warn" title="Postgres is unreachable">
          Start Postgres before enabling; pool sizing depends on its live <code>max_connections</code>.
        </Callout>
      )}
      {rolesError ? <ErrorNotice error={rolesError} /> : null}
      {databasesError ? <ErrorNotice error={databasesError} /> : null}
      <PoolerConfiguration
        status={status}
        roles={roles}
        databases={databases}
        rolesLoading={rolesLoading}
        databasesLoading={databasesLoading}
        enabled={false}
        onChanged={onChanged}
      />
    </div>
  );
}

function PoolerConfiguration({
  status, roles, databases, rolesLoading = false, databasesLoading = false, enabled, onChanged,
}: {
  status: PoolerStatus;
  roles: RoleInfo[];
  databases: DatabaseInfo[];
  rolesLoading?: boolean;
  databasesLoading?: boolean;
  enabled: boolean;
  onChanged: () => void;
}) {
  const eligible = roles.filter((role) => role.can_login && !role.is_superuser);
  const storedRoles = status.pooled_roles ?? [];
  const storedDatabases = status.databases ?? [];
  const initialDatabases = storedDatabases.length > 0 ? storedDatabases : enabled ? databases.map((db) => db.name) : [];
  const initialListen = status.listen_addr || status.host || "127.0.0.1";
  const initiallyLoopback = initialListen.split(",").every((address) => ["127.0.0.1", "::1"].includes(address.trim()));
  const [chosenRoles, setSelectedRoles] = useState<string[]>(storedRoles);
  const [selectedDatabases, setSelectedDatabases] = useState<string[]>(initialDatabases);
  // Saved logins that were deleted in Postgres since have no checkbox, so nobody
  // could take them out. A saved database that is not in the list may only be closed
  // for a while: it stays until somebody takes it out. An empty list may just have
  // failed to load.
  const goneRoles = roles.length > 0 ? storedRoles.filter((name) => !roles.some((role) => role.name === name && role.can_login)) : [];
  const unlisted = storedDatabases.filter((name) => !databases.some((db) => db.name === name));
  const selectedRoles = chosenRoles.filter((name) => !goneRoles.includes(name));
  // What the selection below started from. The server refuses to save over a
  // change that was made elsewhere since then.
  const [loaded, setLoaded] = useState({ loaded_roles: storedRoles, loaded_databases: storedDatabases });
  const [profile, setProfile] = useState<WorkloadProfile>(status.profile || "mixed");
  const [network, setNetwork] = useState<"local" | "internal" | "all">(
    initialListen === "*" ? "all" : initiallyLoopback ? "local" : "internal",
  );
  const [internalAddress, setInternalAddress] = useState(initialListen === "*" || initiallyLoopback ? "" : initialListen);
  const [confirming, setConfirming] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);

  const toggle = (values: string[], setValues: (next: string[]) => void, value: string) =>
    setValues(values.includes(value) ? values.filter((item) => item !== value) : [...values, value]);
  const listenAddr = network === "local" ? "127.0.0.1" : network === "all" ? "*" : internalAddress.trim();
  const listenerChanged = listenAddr !== initialListen;
  const remote = network !== "local";
  const detectedServerAddresses = (status.available_listen_addresses ?? []).filter(
    (address) => address !== "127.0.0.1" && address !== "::1",
  );
  const canSubmit = Boolean(status.pool && selectedRoles.length && selectedDatabases.length && listenAddr);

  const apply = async (confirm = "") => {
    setBusy(true);
    setError(null);
    const request = { roles: selectedRoles, databases: selectedDatabases, profile, listen_addr: listenAddr, confirm, ...loaded };
    try {
      if (enabled) await api.updatePooler(request);
      else await api.enablePooler(request);
      setLoaded({ loaded_roles: selectedRoles, loaded_databases: selectedDatabases });
      toast.success(enabled ? "PgBouncer configuration updated." : "Connection pooler enabled.");
      setConfirming(false);
      onChanged();
    } catch (err) {
      setError(err instanceof ApiError ? err : new ApiError(0, { code: "internal", message: String(err) }));
    } finally {
      setBusy(false);
    }
  };

  const actionLabel = enabled ? "Save PgBouncer configuration" : "Enable connection pooler";
  const confirmationMessage = (
    <>
      {!enabled ? <p>PgBouncer will be installed, enabled at boot, and started now.</p> : null}
      <p>
        New connections will accept only <strong>{selectedRoles.join(", ")}</strong> for the selected {selectedDatabases.length} database{selectedDatabases.length === 1 ? "" : "s"}.
        {remote ? <> PgBouncer will bind <code>{listenAddr}</code>; this is a server listener, not a client-IP allowlist.</> : null}
        {listenerChanged ? " The listener change restarts PgBouncer and drops current pooled connections; apps should reconnect." : " Role, database, and sizing changes use a live reload without dropping established connections."}
      </p>
      <p>This does not restart Postgres and does not touch data. Apps are not repointed automatically.</p>
      {error ? <ErrorNotice error={error} /> : null}
    </>
  );

  return (
    <div className="flex flex-col gap-4">
      {goneRoles.length > 0 && (
        <Callout tone="warn" title="Some saved logins can no longer be used">
          {goneRoles.join(", ")}: the login was deleted, or may no longer log in. Saving removes{" "}
          {goneRoles.length === 1 ? "it" : "them"} from the pooler.
        </Callout>
      )}
      <FieldSet>
        <FieldLegend variant="label">Allowed login roles</FieldLegend>
        <FieldDescription>PgBouncer stores SCRAM verifiers only for these roles. Add or remove roles while it is running.</FieldDescription>
        {rolesLoading ? <Spinner label="Loading roles…" /> : eligible.length === 0 ? (
          <EmptyState title="No app roles to route yet" hint="Create a login role on Roles & Databases first." />
        ) : (
          <FieldGroup>
            {eligible.map((role) => (
              <Field orientation="horizontal" key={role.name}>
                <Checkbox id={`pool-role-${role.name}`} checked={selectedRoles.includes(role.name)} onCheckedChange={() => toggle(selectedRoles, setSelectedRoles, role.name)} />
                <FieldLabel htmlFor={`pool-role-${role.name}`} className="font-normal">{role.name}</FieldLabel>
              </Field>
            ))}
          </FieldGroup>
        )}
      </FieldSet>

      <FieldSet>
        <FieldLegend variant="label">Routed databases</FieldLegend>
        <FieldDescription>Only selected databases receive routes. This replaces the broad catch-all route.</FieldDescription>
        {databasesLoading ? <Spinner label="Loading databases…" /> : databases.length === 0 ? (
          <EmptyState title="No databases to route" hint="Create a database on Roles & Databases first." />
        ) : (
          <FieldGroup>
            {[...databases.map((db) => db.name), ...unlisted].map((name) => (
              <Field orientation="horizontal" key={name}>
                <Checkbox id={`pool-db-${name}`} checked={selectedDatabases.includes(name)} onCheckedChange={() => toggle(selectedDatabases, setSelectedDatabases, name)} />
                <FieldLabel htmlFor={`pool-db-${name}`} className="font-normal">
                  {name}{unlisted.includes(name) ? " (closed or deleted; stays routed until you untick it)" : ""}
                </FieldLabel>
              </Field>
            ))}
          </FieldGroup>
        )}
      </FieldSet>

      <FieldGroup>
        <Field>
          <FieldLabel id="pool-profile-label">Workload profile</FieldLabel>
          <ToggleGroup type="single" value={profile} onValueChange={(value) => value && setProfile(value as WorkloadProfile)} variant="outline" aria-labelledby="pool-profile-label">
            <ToggleGroupItem value="oltp">Web / OLTP</ToggleGroupItem>
            <ToggleGroupItem value="mixed">Mixed</ToggleGroupItem>
            <ToggleGroupItem value="olap">Analytics / OLAP</ToggleGroupItem>
          </ToggleGroup>
          <FieldDescription>Changes pool sizing from the live Postgres connection limit.</FieldDescription>
        </Field>

        <Field>
          <FieldLabel id="pool-network-label">Listener</FieldLabel>
          <ToggleGroup type="single" value={network} onValueChange={(value) => value && setNetwork(value as typeof network)} variant="outline" aria-labelledby="pool-network-label">
            <ToggleGroupItem value="local">This server only</ToggleGroupItem>
            <ToggleGroupItem value="internal">Specific server IPs</ToggleGroupItem>
            <ToggleGroupItem value="all">All interfaces</ToggleGroupItem>
          </ToggleGroup>
          {network === "internal" ? (
            <Input aria-label="Server listen IP addresses" value={internalAddress} onChange={(event) => setInternalAddress(event.target.value)} placeholder="10.0.0.5, 2001:db8::5" />
          ) : null}
          <FieldDescription>
            {network === "local" ? "Safest: only apps on this machine can connect." : network === "internal" ? (
              <>
                Enter IPs assigned to this database server—not the app server. This controls where PgBouncer binds, not which clients may connect.
                {detectedServerAddresses.length > 0 ? <> Detected here: <code>{detectedServerAddresses.join(", ")}</code>.</> : null}
              </>
            ) : "Binds every server interface, including public ones. PgBouncer does not provide TLS here; firewall port 6432 to trusted sources."}
          </FieldDescription>
        </Field>
      </FieldGroup>
      {remote ? <Callout tone="danger" title={network === "all" ? "All interfaces may include the public internet" : "Remote PgBouncer traffic is not encrypted"}>SCRAM protects password verification, but queries and results can be observed or altered on an untrusted network. Prefer a private server IP or TLS tunnel and firewall the port to exact app sources.</Callout> : null}

      <div className="flex"><Button disabled={!canSubmit} onClick={() => { setError(null); setConfirming(true); }}>{actionLabel}</Button></div>
      {remote ? (
        <PhraseConfirmDialog
          open={confirming}
          title={enabled ? "Expose and save PgBouncer?" : "Expose and enable PgBouncer?"}
          phrase="EXPOSE"
          message={confirmationMessage}
          confirmLabel={enabled ? "Save and restart if needed" : "Enable PgBouncer"}
          busy={busy}
          onCancel={() => setConfirming(false)}
          onConfirm={(typed) => void apply(typed)}
        />
      ) : (
        <ConfirmDialog
          open={confirming}
          title={enabled ? "Save PgBouncer configuration?" : "Enable the connection pooler?"}
          message={confirmationMessage}
          confirmLabel={enabled ? "Save configuration" : "Enable pooler"}
          busy={busy}
          onCancel={() => setConfirming(false)}
          onConfirm={() => void apply()}
        />
      )}
    </div>
  );
}
