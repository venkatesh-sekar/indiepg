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
    label: "Pooled connections per database",
    help: "Real Postgres connections the pooler keeps open and shares across requests.",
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
 *  it does. */
export function PoolSettingsTable({ pool }: { pool: PoolRecommendation }) {
  return (
    <Table>
      <TableCaption>Pool sizing for this server</TableCaption>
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
  if (status.enabled) {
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

/** The pooler is on: show where apps connect, the pool sizing in force, and let
 *  the operator turn it back off behind a confirm that states what stops. */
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
      <Callout tone="ok" title="The connection pooler is on">
        Your apps can connect through PgBouncer at <code>{address}</code> instead
        of connecting to Postgres directly. The pooler shares a small set of real
        Postgres connections across many app connections, so a busy app
        won&apos;t exhaust <code>max_connections</code>.
      </Callout>
      {status.pool ? (
        <PoolSettingsTable pool={status.pool} />
      ) : (
        <Callout tone="info" title="Pool sizing unavailable">
          The panel couldn&apos;t read Postgres just now to show the live pool
          sizing. The pooler is still running.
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
  const [selectedRoles, setSelectedRoles] = useState<string[]>(storedRoles);
  const [selectedDatabases, setSelectedDatabases] = useState<string[]>(initialDatabases);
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
  const canSubmit = Boolean(status.pool && selectedRoles.length && selectedDatabases.length && listenAddr);

  const apply = async (confirm = "") => {
    setBusy(true);
    setError(null);
    const request = { roles: selectedRoles, databases: selectedDatabases, profile, listen_addr: listenAddr, confirm };
    try {
      if (enabled) await api.updatePooler(request);
      else await api.enablePooler(request);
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
        {listenerChanged ? " The listener change restarts PgBouncer and drops current pooled connections; apps should reconnect." : " Role, database, and sizing changes use a live reload without dropping established connections."}
      </p>
      <p>This does not restart Postgres and does not touch data. Apps are not repointed automatically.</p>
      {error ? <ErrorNotice error={error} /> : null}
    </>
  );

  return (
    <div className="flex flex-col gap-4">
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
            {databases.map((database) => (
              <Field orientation="horizontal" key={database.name}>
                <Checkbox id={`pool-db-${database.name}`} checked={selectedDatabases.includes(database.name)} onCheckedChange={() => toggle(selectedDatabases, setSelectedDatabases, database.name)} />
                <FieldLabel htmlFor={`pool-db-${database.name}`} className="font-normal">{database.name}</FieldLabel>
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
            <ToggleGroupItem value="internal">Specific IPs</ToggleGroupItem>
            <ToggleGroupItem value="all">All interfaces</ToggleGroupItem>
          </ToggleGroup>
          {network === "internal" ? (
            <Input aria-label="Listen IP addresses" value={internalAddress} onChange={(event) => setInternalAddress(event.target.value)} placeholder="10.0.0.5, 2001:db8::5" />
          ) : null}
          <FieldDescription>
            {network === "local" ? "Safest: only apps on this machine can connect." : "PgBouncer does not provide TLS here. Restrict port 6432 with your firewall or private overlay network."}
          </FieldDescription>
        </Field>
      </FieldGroup>
      {remote ? <Callout tone="danger" title="Remote PgBouncer traffic is not encrypted">SCRAM protects password verification, but queries and results can be observed or altered on an untrusted network. Prefer a private network or TLS tunnel and firewall the port.</Callout> : null}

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
