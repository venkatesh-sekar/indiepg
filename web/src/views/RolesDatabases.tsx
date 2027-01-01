// Roles & Databases: list users and databases, with guided create flows and
// confirmation dialogs. Destructive drops require typing the object name.

import { useEffect, useMemo, useState, type FormEvent } from "react";
import { CopyIcon } from "lucide-react";
import { ApiError, api } from "@/api/client";
import { bytes } from "@/lib/format";
import { useAsync } from "@/lib/hooks";
import { Modal } from "@/components/Modal";
import { ConfirmDialog, TypedConfirmDialog } from "@/components/ConfirmDialog";
import { DeleteDatabaseDialog } from "@/components/DeleteDatabaseDialog";
import { toast } from "sonner";
import {
  Badge,
  Callout,
  EmptyState,
  ErrorNotice,
  PageHeader,
  SecretValue,
  Spinner,
} from "@/components/ui";
import { Button } from "@/components/ui/button";
import {
  Card,
  CardAction,
  CardContent,
  CardHeader,
  CardTitle,
} from "@/components/ui/card";
import { Input } from "@/components/ui/input";
import { InputGroup, InputGroupInput } from "@/components/ui/input-group";
import { Spinner as InlineSpinner } from "@/components/ui/spinner";
import { ToggleGroup, ToggleGroupItem } from "@/components/ui/toggle-group";
import {
  Field,
  FieldDescription,
  FieldError,
  FieldGroup,
  FieldLabel,
} from "@/components/ui/field";
import {
  Select,
  SelectContent,
  SelectGroup,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table";
import type { ConnectionInfo, CredentialResult, DatabaseInfo, Result, RoleInfo } from "@/api/types";
import type { AccessLevel } from "@/api/types";

type CreateFlow =
  | { kind: "none" }
  | { kind: "user" }
  | { kind: "readonly" }
  | { kind: "database" }
  | { kind: "schema"; database: string }
  | { kind: "new-app" };

type DropTarget =
  | { kind: "role"; name: string }
  | { kind: "database"; name: string }
  | null;

export function RolesDatabases() {
  const roles = useAsync<RoleInfo[]>(() => api.listRoles(), []);
  const dbs = useAsync<DatabaseInfo[]>(() => api.listDatabases(), []);
  const connectionInfo = useAsync<ConnectionInfo>(() => api.getConnectionInfo(), []);

  const [flow, setFlow] = useState<CreateFlow>({ kind: "none" });
  const [dropTarget, setDropTarget] = useState<DropTarget>(null);
  const [dropBusy, setDropBusy] = useState(false);
  const [secrets, setSecrets] = useState<CredentialResult | null>(null);
  const [rotateTarget, setRotateTarget] = useState<string | null>(null);
  const [rotateBusy, setRotateBusy] = useState(false);
  const [accessTarget, setAccessTarget] = useState<RoleInfo | null>(null);

  const unfinished = [...new Set((roles.data ?? []).flatMap((role) => role.unfinished_deletion || []))];

  const reloadAll = () => {
    roles.reload();
    dbs.reload();
  };

  const onCreated = (msg: string, creds?: CredentialResult) => {
    setFlow({ kind: "none" });
    reloadAll();
    if (creds && creds.secrets && Object.keys(creds.secrets).length > 0) {
      setSecrets(creds);
    } else {
      toast.success(msg);
    }
  };

  const doDrop = async (typed: string) => {
    if (!dropTarget) return;
    setDropBusy(true);
    try {
      await api.dropRole(dropTarget.name, { confirm: typed });
      toast.success(`Removed user ${dropTarget.name}.`);
      setDropTarget(null);
      reloadAll();
    } catch (err) {
      toast.error(err instanceof ApiError ? err.message : "Could not delete.");
    } finally {
      setDropBusy(false);
    }
  };

  const doRotate = async () => {
    if (!rotateTarget) return;
    setRotateBusy(true);
    try {
      const creds = await api.rotatePassword(rotateTarget);
      setRotateTarget(null);
      setSecrets(creds);
    } catch (err) {
      toast.error(err instanceof ApiError ? err.message : "Could not rotate password.");
    } finally {
      setRotateBusy(false);
    }
  };

  return (
    <div className="mx-auto flex max-w-[1100px] flex-col gap-5">
      <PageHeader
        title="Roles & Databases"
        description="Create databases and users safely. Every action here is guided and confirmed."
        actions={<Button onClick={() => setFlow({ kind: "new-app" })}>+ New app (one-click)</Button>}
      />

      <Callout tone="info" title="What is a “role”?">
        In Postgres, a <strong>role</strong> is a login user or a group. Use{" "}
        <strong>New app</strong> below to create everything an application needs in one step:
        a database, an app user that can read, write and create tables, and a read-only user, each
        with a strong password.
      </Callout>

      <ConnectionURLCard
        databases={dbs.data ?? []}
        roles={roles.data ?? []}
        connectionInfo={connectionInfo.data ?? null}
        loading={dbs.loading || roles.loading || connectionInfo.loading}
        error={connectionInfo.error}
      />

      {/* Databases */}
      <Card>
        <CardHeader>
          <CardTitle>Databases</CardTitle>
          <CardAction>
          <Button variant="outline" size="sm" onClick={() => setFlow({ kind: "database" })}>
            + Create database
          </Button>
          </CardAction>
        </CardHeader>
        <CardContent>
        {unfinished.map((name) => (
          <Callout key={name} tone="warn" title={`The deletion of ${name} was interrupted`}>
            <p>The database is gone, but not yet the logins that were to go with it.</p>
            <Button variant="outline" size="sm" disabled={dropBusy} onClick={() => setDropTarget({ kind: "database", name })}>
              Finish deleting {name}
            </Button>
          </Callout>
        ))}
        {dbs.loading ? (
          <Spinner />
        ) : dbs.error ? (
          <ErrorNotice error={dbs.error} />
        ) : !dbs.data || dbs.data.length === 0 ? (
          <EmptyState title="No databases yet" hint="Create one to get started." />
        ) : (
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead>Name</TableHead>
                <TableHead>Owner</TableHead>
                <TableHead>Size</TableHead>
                <TableHead className="text-right">Actions</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {dbs.data.map((db) => (
                <TableRow key={db.name}>
                  <TableCell className="font-medium">{db.name}</TableCell>
                  <TableCell>{db.owner}</TableCell>
                  <TableCell>{bytes(db.size_bytes)}</TableCell>
                  <TableCell className="text-right">
                    <div className="flex justify-end gap-2">
                      <Button
                        variant="outline"
                        size="sm"
                        onClick={() => setFlow({ kind: "schema", database: db.name })}
                      >
                        + Schema
                      </Button>
                      <Button
                        variant="destructive"
                        size="sm"
                        disabled={dropBusy}
                        onClick={() => setDropTarget({ kind: "database", name: db.name })}
                      >
                        Delete
                      </Button>
                    </div>
                  </TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        )}
        </CardContent>
      </Card>

      {/* Roles */}
      <Card>
        <CardHeader>
          <CardTitle>Users &amp; roles</CardTitle>
          <CardAction>
          <>
            <Button variant="outline" size="sm" onClick={() => setFlow({ kind: "readonly" })}>
              + Read-only user
            </Button>
            <Button variant="outline" size="sm" onClick={() => setFlow({ kind: "user" })}>
              + Login user
            </Button>
          </>
          </CardAction>
        </CardHeader>
        <CardContent>
        {roles.loading ? (
          <Spinner />
        ) : roles.error ? (
          <ErrorNotice error={roles.error} />
        ) : !roles.data || roles.data.length === 0 ? (
          <EmptyState
            title="No roles yet"
            hint="Use the buttons above to add a login or read-only user — or “New app (one-click)” at the top of the page to set up a database and its users in one step."
          />
        ) : (
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead>Name</TableHead>
                <TableHead>Type</TableHead>
                <TableHead className="text-right">Actions</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {roles.data.map((role) => (
                <TableRow key={role.name}>
                  <TableCell className="font-medium">{role.name}</TableCell>
                  <TableCell>
                    {role.is_superuser ? (
                      <Badge tone="warn">superuser</Badge>
                    ) : role.can_login ? (
                      <Badge tone="info">login user</Badge>
                    ) : (
                      <Badge>group role</Badge>
                    )}
                  </TableCell>
                  <TableCell className="text-right">
                    <div className="flex justify-end gap-2">
                      {role.can_login && !role.is_superuser ? (
                        <Button
                          variant="outline"
                          size="sm"
                          disabled={rotateBusy}
                          onClick={() => setRotateTarget(role.name)}
                        >
                          Rotate password
                        </Button>
                      ) : null}
                      {!role.is_superuser ? (
                        <Button
                          variant="outline"
                          size="sm"
                          onClick={() => setAccessTarget(role)}
                        >
                          Configure access
                        </Button>
                      ) : null}
                      {!role.is_superuser ? (
                        <Button
                          variant="destructive"
                          size="sm"
                          disabled={dropBusy}
                          onClick={() => setDropTarget({ kind: "role", name: role.name })}
                        >
                          Delete
                        </Button>
                      ) : null}
                    </div>
                  </TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        )}
        </CardContent>
      </Card>

      {/* Create flows */}
      {flow.kind === "user" ? (
        <CreateUserModal
          onClose={() => setFlow({ kind: "none" })}
          onCreated={(creds) => onCreated("Created login user.", creds)}
        />
      ) : null}
      {flow.kind === "readonly" ? (
        <CreateReadonlyModal
          databases={dbs.data ?? []}
          roles={roles.data ?? []}
          onClose={() => setFlow({ kind: "none" })}
          onCreated={(creds) => onCreated("Created read-only user.", creds)}
        />
      ) : null}
      {flow.kind === "database" ? (
        <CreateDatabaseModal
          roles={roles.data ?? []}
          onClose={() => setFlow({ kind: "none" })}
          onCreated={() => onCreated("Created database.")}
        />
      ) : null}
      {flow.kind === "schema" ? (
        <CreateSchemaModal
          database={flow.database}
          roles={roles.data ?? []}
          onClose={() => setFlow({ kind: "none" })}
          onCreated={() => onCreated(`Created schema in ${flow.database}.`)}
        />
      ) : null}
      {accessTarget ? (
        <ConfigureAccessModal
          role={accessTarget}
          databases={dbs.data ?? []}
          roles={roles.data ?? []}
          onClose={() => setAccessTarget(null)}
          onChanged={() => {
            roles.reload();
            toast.success(`Updated access for ${accessTarget.name}.`);
          }}
        />
      ) : null}
      {flow.kind === "new-app" ? (
        <NewAppModal
          onClose={() => setFlow({ kind: "none" })}
          onCreated={(creds) => onCreated("Created app.", creds)}
        />
      ) : null}

      {/* Drop confirmation */}
      <TypedConfirmDialog
        open={dropTarget?.kind === "role"}
        title="Delete user"
        objectName={dropTarget?.kind === "role" ? dropTarget.name : ""}
        objectKind="user"
        consequence="Any application using this user will immediately lose access."
        busy={dropBusy}
        onConfirm={doDrop}
        onCancel={() => setDropTarget(null)}
      />
      {dropTarget?.kind === "database" ? (
        <DeleteDatabaseDialog
          name={dropTarget.name}
          onChanged={reloadAll}
          onDeleted={(result) => {
            toast.success(`Removed database ${dropTarget.name}.`);
            if (result) showWarning(result);
            setDropTarget(null);
            reloadAll();
          }}
          onCancel={() => setDropTarget(null)}
        />
      ) : null}

      {/* Rotate confirmation — rotating is not data loss (so no typed gate), but it
          breaks live connections, so it gets the same "are you sure?" the page
          promises for every action. */}
      <ConfirmDialog
        open={rotateTarget !== null}
        title="Rotate this user’s password?"
        tone="danger"
        confirmLabel="Rotate password"
        message={
          <>
            The current password for <strong>{rotateTarget}</strong> stops working
            immediately. Any app connecting as this user will lose access until you
            update its connection string with the new password — shown once, right
            after.
          </>
        }
        busy={rotateBusy}
        onConfirm={doRotate}
        onCancel={() => setRotateTarget(null)}
      />

      {/* One-time secrets */}
      {secrets ? <SecretsModal creds={secrets} onClose={() => setSecrets(null)} /> : null}
    </div>
  );
}

const accessLevels: Array<{ value: AccessLevel; label: string; help: string }> = [
  {
    value: "readonly",
    label: "Read-only",
    help: "Can connect and read tables/sequences in the schema.",
  },
  {
    value: "readwrite",
    label: "Read/write",
    help: "Can read plus insert, update and delete rows in the schema.",
  },
  {
    value: "create",
    label: "Create objects",
    help: "Can read/write and create tables, indexes, sequences and other objects in the schema, without owning it.",
  },
  {
    value: "owner",
    label: "Owner",
    help: "Transfers database and schema ownership to this role, plus every table, view, sequence, function and type in the database still owned by postgres (in any schema), giving it full control. Objects owned by other roles are not changed. Transfer ownership to another role to undo the database and schema part.",
  },
];

function ConnectionURLCard({
  databases,
  roles,
  connectionInfo,
  loading,
  error,
}: {
  databases: DatabaseInfo[];
  roles: RoleInfo[];
  connectionInfo: ConnectionInfo | null;
  loading: boolean;
  error?: ApiError | Error | null;
}) {
  const loginRoles = useMemo(
    () => roles.filter((item) => item.can_login && !item.is_superuser),
    [roles],
  );
  const [database, setDatabase] = useState("");
  const [role, setRole] = useState("");
  const [password, setPassword] = useState("");
  const [copied, setCopied] = useState(false);

  useEffect(() => {
    setDatabase((current) =>
      current && databases.some((db) => db.name === current) ? current : databases[0]?.name ?? "",
    );
  }, [databases]);

  useEffect(() => {
    setRole((current) =>
      current && loginRoles.some((item) => item.name === current) ? current : loginRoles[0]?.name ?? "",
    );
  }, [loginRoles]);

  const url =
    connectionInfo && database && role
      ? buildConnectionURL(connectionInfo, role, password, database)
      : "";

  const copy = async () => {
    if (!url) return;
    try {
      if (!navigator.clipboard?.writeText) {
        throw new Error("clipboard unavailable");
      }
      await navigator.clipboard.writeText(url);
      setCopied(true);
      window.setTimeout(() => setCopied(false), 1500);
    } catch {
      toast.error("Couldn't copy — select the connection URL and copy it manually.");
    }
  };

  return (
    <Card>
      <CardHeader>
        <CardTitle>Connection URL</CardTitle>
      </CardHeader>
      <CardContent>
      {loading ? (
        <Spinner />
      ) : error ? (
        <ErrorNotice error={error} />
      ) : databases.length === 0 || loginRoles.length === 0 ? (
        <EmptyState
          title="No connection URL yet"
          hint="Create a database and login user first, or use New app to create both."
        />
      ) : (
        <FieldGroup className="gap-4">
          <FieldGroup className="grid gap-3 md:grid-cols-[minmax(0,1fr)_minmax(0,1fr)_minmax(0,1fr)_auto] md:items-end">
            <Field>
              <FieldLabel htmlFor="connection-database">Database</FieldLabel>
              <Select value={database} onValueChange={setDatabase}>
                <SelectTrigger id="connection-database" className="w-full">
                  <SelectValue placeholder="Select a database" />
                </SelectTrigger>
                <SelectContent>
                  <SelectGroup>
                    {databases.map((db) => (
                      <SelectItem key={db.name} value={db.name}>
                        {db.name}
                      </SelectItem>
                    ))}
                  </SelectGroup>
                </SelectContent>
              </Select>
            </Field>
            <Field>
              <FieldLabel htmlFor="connection-role">User</FieldLabel>
              <Select value={role} onValueChange={setRole}>
                <SelectTrigger id="connection-role" className="w-full">
                  <SelectValue placeholder="Select a user" />
                </SelectTrigger>
                <SelectContent>
                  <SelectGroup>
                    {loginRoles.map((item) => (
                      <SelectItem key={item.name} value={item.name}>
                        {item.name}
                      </SelectItem>
                    ))}
                  </SelectGroup>
                </SelectContent>
              </Select>
            </Field>
            <Field>
              <FieldLabel htmlFor="connection-password">Password</FieldLabel>
              <Input
                id="connection-password"
                type="password"
                value={password}
                placeholder="<password>"
                autoComplete="current-password"
                onChange={(e) => setPassword(e.target.value)}
              />
            </Field>
            <Button type="button" variant="outline" onClick={copy} disabled={!url}>
              <CopyIcon data-icon="inline-start" />
              {copied ? "Copied" : "Copy URL"}
            </Button>
          </FieldGroup>
          <div className="flex flex-col gap-1">
            <InputGroup>
              <InputGroupInput
                readOnly
                aria-label="Connection URL"
                className="font-mono text-xs"
                value={url}
              />
            </InputGroup>
            <p className="text-sm text-muted-foreground">
              Uses loopback Postgres on {connectionInfo?.host}:{connectionInfo?.port}. Paste a
              one-time password here to copy a complete URL; otherwise the URL keeps a password placeholder.
            </p>
          </div>
        </FieldGroup>
      )}
      </CardContent>
    </Card>
  );
}

function buildConnectionURL(info: ConnectionInfo, username: string, password: string, database: string): string {
  const passwordPart = password ? `:${encodeURIComponent(password)}` : ":<password>";
  const sslMode = info.sslmode ? `?sslmode=${encodeURIComponent(info.sslmode)}` : "";
  return `${info.scheme}://${encodeURIComponent(username)}${passwordPart}@${info.host}:${info.port}/${encodeURIComponent(database)}${sslMode}`;
}

// --- Modals ----------------------------------------------------------------

function ModalFooter({
  onClose,
  busy,
  submitLabel,
  disabled,
}: {
  onClose: () => void;
  busy: boolean;
  submitLabel: string;
  disabled?: boolean;
}) {
  return (
    <>
      <Button type="button" variant="outline" onClick={onClose} disabled={busy}>
        Cancel
      </Button>
      <Button type="submit" form="create-form" disabled={busy || disabled}>
        {busy ? (
          <>
            <InlineSpinner data-icon="inline-start" />
            Working…
          </>
        ) : (
          submitLabel
        )}
      </Button>
    </>
  );
}

function ConfigureAccessModal({
  role,
  databases,
  roles,
  onClose,
  onChanged,
}: {
  role: RoleInfo;
  databases: DatabaseInfo[];
  roles: RoleInfo[];
  onClose: () => void;
  onChanged: () => void;
}) {
  const creators = useMemo(() => roles.filter((item) => !item.is_superuser), [roles]);
  const [database, setDatabase] = useState(databases[0]?.name ?? "");
  const [schema, setSchema] = useState("public");
  const [creator, setCreator] = useState(
    creators.some((item) => item.name === databases[0]?.owner)
      ? databases[0]?.owner ?? ""
      : creators[0]?.name ?? "",
  );
  const [level, setLevel] = useState<AccessLevel>("readonly");
  const [busyAction, setBusyAction] = useState<"grant" | "revoke" | null>(null);
  const [confirmOwner, setConfirmOwner] = useState(false);
  const { error, capture, clear } = useCreateError();

  useEffect(() => {
    if (!database && databases[0]) setDatabase(databases[0].name);
  }, [database, databases]);

  useEffect(() => {
    if (creator && creators.some((item) => item.name === creator)) return;
    const owner = databases.find((item) => item.name === database)?.owner;
    setCreator(
      owner && creators.some((item) => item.name === owner)
        ? owner
        : creators[0]?.name ?? "",
    );
  }, [creator, creators, database, databases]);

  const submit = async (action: "grant" | "revoke") => {
    setBusyAction(action);
    clear();
    try {
      const req = {
        level,
        role: role.name,
        database,
        schema: schema === "" ? "public" : schema,
        creator: level === "owner" ? "" : creator,
      };
      if (action === "grant") {
        showWarning(await api.grant(req));
      } else {
        await api.revoke(req);
      }
      onChanged();
      onClose();
    } catch (err) {
      capture(err);
    } finally {
      setBusyAction(null);
    }
  };

  const busy = busyAction !== null;
  const selectedLevel = accessLevels.find((item) => item.value === level);

  return (
    <Modal
      open
      title={`Configure access for ${role.name}`}
      onClose={busy ? () => {} : onClose}
      footer={
        <>
          <Button type="button" variant="outline" onClick={onClose} disabled={busy}>
            Cancel
          </Button>
          <Button
            type="button"
            variant="outline"
            disabled={busy || !database || level === "owner" || !creator}
            onClick={() => void submit("revoke")}
          >
            {busyAction === "revoke" ? (
              <>
                <InlineSpinner data-icon="inline-start" />
                Revoking…
              </>
            ) : (
              "Revoke access"
            )}
          </Button>
          <Button
            type="button"
            disabled={busy || !database || (level !== "owner" && !creator)}
            onClick={() => level === "owner" ? setConfirmOwner(true) : void submit("grant")}
          >
            {busyAction === "grant" ? (
              <>
                <InlineSpinner data-icon="inline-start" />
                Granting…
              </>
            ) : (
              "Grant access"
            )}
          </Button>
        </>
      }
    >
      <p className="text-muted-foreground">
        Change what <strong>{role.name}</strong> can do in a database schema. Grants apply to
        all existing tables and sequences; future-object defaults are scoped to the creator role you select.
      </p>
      <FieldGroup className="mt-4">
        {error ? <ErrorNotice error={error} /> : null}
        <Field>
          <FieldLabel htmlFor="access-database">Database</FieldLabel>
          <Select
            value={database}
            onValueChange={(value) => {
              setDatabase(value);
              const owner = databases.find((item) => item.name === value)?.owner;
              if (owner && creators.some((item) => item.name === owner)) setCreator(owner);
            }}
            disabled={databases.length === 0 || busy}
          >
            <SelectTrigger
              id="access-database"
              className="w-full"
              aria-describedby={databases.length === 0 ? "access-database-hint" : undefined}
            >
              <SelectValue placeholder="Select a database" />
            </SelectTrigger>
            <SelectContent>
              <SelectGroup>
                {databases.map((db) => (
                  <SelectItem key={db.name} value={db.name}>
                    {db.name}
                  </SelectItem>
                ))}
              </SelectGroup>
            </SelectContent>
          </Select>
          {databases.length === 0 ? (
            <FieldDescription id="access-database-hint">No databases — create one first.</FieldDescription>
          ) : null}
        </Field>
        <CatalogNameField
          id="access-schema"
          label="Schema"
          value={schema}
          onChange={setSchema}
          placeholder="public"
        />
        {level !== "owner" ? (
          <Field>
            <FieldLabel htmlFor="access-creator">Future object creator</FieldLabel>
            <Select value={creator} onValueChange={setCreator} disabled={creators.length === 0 || busy}>
              <SelectTrigger id="access-creator" className="w-full" aria-describedby="access-creator-hint">
                <SelectValue placeholder="Select the role that creates tables" />
              </SelectTrigger>
              <SelectContent>
                <SelectGroup>
                  {creators.map((item) => (
                    <SelectItem key={item.name} value={item.name}>{item.name}</SelectItem>
                  ))}
                </SelectGroup>
              </SelectContent>
            </Select>
            <FieldDescription id="access-creator-hint">
              PostgreSQL stores defaults per creator. Pick the app or owner role that creates tables in this schema.
            </FieldDescription>
          </Field>
        ) : null}
        <Field>
          <FieldLabel id="access-level-label">Access level</FieldLabel>
          <ToggleGroup
            type="single"
            value={level}
            onValueChange={(v) => v && setLevel(v as typeof level)}
            variant="outline"
            size="sm"
            spacing={0}
            className="flex-wrap"
            disabled={busy}
            aria-labelledby="access-level-label"
            aria-describedby="access-level-hint"
          >
            {accessLevels.map((item) => (
              <ToggleGroupItem key={item.value} value={item.value}>
                {item.label}
              </ToggleGroupItem>
            ))}
          </ToggleGroup>
          <FieldDescription id="access-level-hint">{selectedLevel?.help}</FieldDescription>
        </Field>
        {level === "owner" ? (
          <Callout tone="danger" title="Ownership is full control">
            This role can alter or drop the database schema and its objects, and can grant that control to others. Ownership cannot be revoked like ordinary access; it must be transferred to another role.
          </Callout>
        ) : null}
      </FieldGroup>
      <ConfirmDialog
        open={confirmOwner}
        title={`Transfer ownership to ${role.name}?`}
        message={
          <>
            <p><strong>{role.name}</strong> will become owner of database <strong>{database}</strong> and schema <strong>{schema === "" ? "public" : schema}</strong>.</p>
            <p>Every schema, table, view, sequence, function and type in <strong>{database}</strong> that is still owned by postgres (for example data imported or restored into it) will also be handed to <strong>{role.name}</strong>. Objects owned by other roles and extension objects keep their owner.</p>
            <p>That role receives full control, including the ability to alter and drop objects. To undo this later, transfer ownership to a different role.</p>
          </>
        }
        confirmLabel="Transfer ownership"
        tone="danger"
        busy={busy}
        onCancel={() => setConfirmOwner(false)}
        onConfirm={() => { setConfirmOwner(false); void submit("grant"); }}
      />
    </Modal>
  );
}

/**
 * The panel grants itself read access to every database it creates. If that
 * grant fails the database still exists, so the create succeeds and the server
 * returns a warning naming the repair; surface it rather than dropping it. A
 * deletion uses the same field for what it left on the server.
 */
function showWarning(res: Result) {
  const warning = res.data?.warning;
  if (typeof warning === "string" && warning) toast.warning(warning);
}

function useCreateError() {
  const [error, setError] = useState<ApiError | null>(null);
  const capture = (err: unknown) =>
    setError(err instanceof ApiError ? err : new ApiError(0, { code: "internal", message: String(err) }));
  return { error, capture, clear: () => setError(null) };
}

function CreateUserModal({
  onClose,
  onCreated,
}: {
  onClose: () => void;
  onCreated: (creds: CredentialResult) => void;
}) {
  const [username, setUsername] = useState("");
  const [busy, setBusy] = useState(false);
  const { error, capture, clear } = useCreateError();

  const submit = async (e: FormEvent) => {
    e.preventDefault();
    setBusy(true);
    clear();
    try {
      const creds = await api.createRole({
        username: username.trim(),
        can_login: true,
        generate_password: true,
      });
      onCreated(creds);
    } catch (err) {
      capture(err);
    } finally {
      setBusy(false);
    }
  };

  return (
    <Modal
      open
      title="Create a login user"
      onClose={onClose}
      footer={<ModalFooter onClose={onClose} busy={busy} submitLabel="Create user" disabled={!username.trim()} />}
    >
      <p className="text-muted-foreground">
        A login user (role) can connect to the database. We generate a strong password and show it
        once — copy it now, it can&apos;t be shown again.
      </p>
      <form id="create-form" onSubmit={submit} className="mt-4">
        {error ? <ErrorNotice error={error} /> : null}
        <NameField id="new-user-name" label="User name" value={username} onChange={setUsername} placeholder="app_user" />
      </form>
    </Modal>
  );
}

function CreateReadonlyModal({
  databases,
  roles,
  onClose,
  onCreated,
}: {
  databases: DatabaseInfo[];
  roles: RoleInfo[];
  onClose: () => void;
  onCreated: (creds: CredentialResult) => void;
}) {
  const creators = useMemo(() => roles.filter((role) => !role.is_superuser), [roles]);
  const [username, setUsername] = useState("");
  const [database, setDatabase] = useState(databases[0]?.name ?? "");
  const [schema, setSchema] = useState("");
  const [creator, setCreator] = useState(
    creators.some((role) => role.name === databases[0]?.owner)
      ? databases[0]?.owner ?? ""
      : creators[0]?.name ?? "",
  );
  const [busy, setBusy] = useState(false);
  const { error, capture, clear } = useCreateError();

  useEffect(() => {
    if (!database && databases[0]) setDatabase(databases[0].name);
  }, [database, databases]);

  useEffect(() => {
    if (creator && creators.some((role) => role.name === creator)) return;
    const owner = databases.find((item) => item.name === database)?.owner;
    setCreator(
      owner && creators.some((role) => role.name === owner)
        ? owner
        : creators[0]?.name ?? "",
    );
  }, [creator, creators, database, databases]);

  const submit = async (e: FormEvent) => {
    e.preventDefault();
    setBusy(true);
    clear();
    try {
      const creds = await api.createReadonlyUser({
        username: username.trim(),
        database,
        schema,
        creator: schema === "" ? "" : creator,
      });
      onCreated(creds);
    } catch (err) {
      capture(err);
    } finally {
      setBusy(false);
    }
  };

  return (
    <Modal
      open
      title="Create a read-only user"
      onClose={onClose}
      footer={
        <ModalFooter
          onClose={onClose}
          busy={busy}
          submitLabel="Create read-only user"
          disabled={!username.trim() || !database || (schema !== "" && !creator)}
        />
      }
    >
      <p className="text-muted-foreground">
        This creates a user that can <strong>read but not change</strong> your tables, including
        tables made later. It can still run your database&apos;s functions; the result names any
        function that runs with its owner&apos;s rights and so could write.
      </p>
      <form id="create-form" onSubmit={submit} className="mt-4">
        <FieldGroup className="gap-5">
          {error ? <ErrorNotice error={error} /> : null}
          <NameField
            id="ro-user-name"
            label="User name"
            value={username}
            onChange={setUsername}
            placeholder="readonly_user"
          />
          <Field>
            <FieldLabel htmlFor="ro-database">Database</FieldLabel>
            <Select
              value={database}
              onValueChange={(value) => {
                setDatabase(value);
                const owner = databases.find((item) => item.name === value)?.owner;
                if (owner && creators.some((role) => role.name === owner)) setCreator(owner);
              }}
              disabled={databases.length === 0}
            >
              <SelectTrigger
                id="ro-database"
                className="w-full"
                aria-describedby={databases.length === 0 ? "ro-database-hint" : undefined}
              >
                <SelectValue placeholder="Select a database" />
              </SelectTrigger>
              <SelectContent>
                <SelectGroup>
                  {databases.map((db) => (
                    <SelectItem key={db.name} value={db.name}>
                      {db.name}
                    </SelectItem>
                  ))}
                </SelectGroup>
              </SelectContent>
            </Select>
            {databases.length === 0 ? (
              <FieldDescription id="ro-database-hint">No databases — create one first.</FieldDescription>
            ) : null}
          </Field>
          <CatalogNameField
            id="ro-schema"
            label="Schema"
            value={schema}
            onChange={setSchema}
            placeholder="All schemas"
            description="Leave this empty to let the user read the whole database, or enter the exact name of one schema."
          />
          {schema === "" ? null : <Field>
            <FieldLabel htmlFor="ro-creator">Future object creator</FieldLabel>
            <Select value={creator} onValueChange={setCreator} disabled={creators.length === 0 || busy}>
              <SelectTrigger id="ro-creator" className="w-full" aria-describedby="ro-creator-hint">
                <SelectValue placeholder="Select the role that creates tables" />
              </SelectTrigger>
              <SelectContent>
                <SelectGroup>
                  {creators.map((role) => (
                    <SelectItem key={role.name} value={role.name}>{role.name}</SelectItem>
                  ))}
                </SelectGroup>
              </SelectContent>
            </Select>
            <FieldDescription id="ro-creator-hint">
              Future-table access follows this creator&apos;s PostgreSQL default privileges.
            </FieldDescription>
          </Field>}
        </FieldGroup>
      </form>
    </Modal>
  );
}

function CreateDatabaseModal({
  roles,
  onClose,
  onCreated,
}: {
  roles: RoleInfo[];
  onClose: () => void;
  onCreated: () => void;
}) {
  const [name, setName] = useState("");
  const owners = roles.filter((r) => r.can_login || !r.is_superuser);
  const [owner, setOwner] = useState(owners[0]?.name ?? "");
  const [busy, setBusy] = useState(false);
  const { error, capture, clear } = useCreateError();

  const submit = async (e: FormEvent) => {
    e.preventDefault();
    setBusy(true);
    clear();
    try {
      const res = await api.createDatabase({ name: name.trim(), owner });
      toast.success(`Created database ${name.trim()}.`);
      showWarning(res);
      onCreated();
    } catch (err) {
      capture(err);
    } finally {
      setBusy(false);
    }
  };

  return (
    <Modal
      open
      title="Create a database"
      onClose={onClose}
      footer={
        <ModalFooter
          onClose={onClose}
          busy={busy}
          submitLabel="Create database"
          disabled={!name.trim() || !owner}
        />
      }
    >
      <form id="create-form" onSubmit={submit}>
        <FieldGroup className="gap-5">
          {error ? <ErrorNotice error={error} /> : null}
          <NameField id="db-name" label="Database name" value={name} onChange={setName} placeholder="myapp" />
          <Field>
            <FieldLabel htmlFor="db-owner">Owner</FieldLabel>
            <Select value={owner} onValueChange={setOwner} disabled={owners.length === 0}>
              <SelectTrigger id="db-owner" className="w-full" aria-describedby="db-owner-hint">
                <SelectValue placeholder="Select an owner" />
              </SelectTrigger>
              <SelectContent>
                <SelectGroup>
                  {owners.map((r) => (
                    <SelectItem key={r.name} value={r.name}>
                      {r.name}
                    </SelectItem>
                  ))}
                </SelectGroup>
              </SelectContent>
            </Select>
            <FieldDescription id="db-owner-hint">
              {owners.length === 0
                ? "No suitable roles — create a user first."
                : "The owner can fully manage this database."}
            </FieldDescription>
          </Field>
        </FieldGroup>
      </form>
    </Modal>
  );
}

function CreateSchemaModal({
  database,
  roles,
  onClose,
  onCreated,
}: {
  database: string;
  roles: RoleInfo[];
  onClose: () => void;
  onCreated: () => void;
}) {
  const owners = roles.filter((role) => !role.is_superuser);
  const [name, setName] = useState("");
  const [owner, setOwner] = useState(owners[0]?.name ?? "");
  const [busy, setBusy] = useState(false);
  const { error, capture, clear } = useCreateError();

  const submit = async (event: FormEvent) => {
    event.preventDefault();
    setBusy(true);
    clear();
    try {
      const res = await api.createSchema(database, { name: name.trim(), owner });
      showWarning(res);
      onCreated();
    } catch (err) {
      capture(err);
    } finally {
      setBusy(false);
    }
  };

  return (
    <Modal
      open
      title={`Create a schema in ${database}`}
      onClose={onClose}
      footer={
        <ModalFooter
          onClose={onClose}
          busy={busy}
          submitLabel="Create schema"
          disabled={!name.trim() || !owner}
        />
      }
    >
      <p className="text-muted-foreground">
        A schema is a namespace inside a database. Its owner can create and manage objects in it;
        other users only receive access you grant explicitly.
      </p>
      <form id="create-form" onSubmit={submit} className="mt-4">
        <FieldGroup>
          {error ? <ErrorNotice error={error} /> : null}
          <NameField id="schema-name" label="Schema name" value={name} onChange={setName} placeholder="app" />
          <Field>
            <FieldLabel htmlFor="schema-owner">Owner</FieldLabel>
            <Select value={owner} onValueChange={setOwner} disabled={owners.length === 0 || busy}>
              <SelectTrigger id="schema-owner" className="w-full">
                <SelectValue placeholder="Select an owner" />
              </SelectTrigger>
              <SelectContent>
                <SelectGroup>
                  {owners.map((role) => (
                    <SelectItem key={role.name} value={role.name}>{role.name}</SelectItem>
                  ))}
                </SelectGroup>
              </SelectContent>
            </Select>
            <FieldDescription>
              {owners.length === 0 ? "Create a role first." : "Ownership is stronger than a grant and includes full schema control."}
            </FieldDescription>
          </Field>
        </FieldGroup>
      </form>
    </Modal>
  );
}

function NewAppModal({
  onClose,
  onCreated,
}: {
  onClose: () => void;
  onCreated: (creds: CredentialResult) => void;
}) {
  const [database, setDatabase] = useState("");
  const [busy, setBusy] = useState(false);
  const { error, capture, clear } = useCreateError();

  const submit = async (e: FormEvent) => {
    e.preventDefault();
    setBusy(true);
    clear();
    try {
      const creds = await api.createNewApp({ database: database.trim() });
      showWarning(creds.result);
      onCreated(creds);
    } catch (err) {
      capture(err);
    } finally {
      setBusy(false);
    }
  };

  return (
    <Modal
      open
      title="New app — one-click setup"
      onClose={onClose}
      footer={
        <ModalFooter onClose={onClose} busy={busy} submitLabel="Create app" disabled={!database.trim()} />
      }
    >
      <p className="text-muted-foreground">This creates everything a new application needs:</p>
      <ul className="mt-1 list-disc pl-5 text-muted-foreground">
        <li>A database</li>
        <li>
          An app user for your app to connect as: it can read and write data and create tables,
          indexes and sequences in the <code>public</code> schema, so your app can run its own
          migrations. It does not own the database.
        </li>
        <li>A read-only user that can only read, including tables the app creates later (for dashboards, reporting, debugging)</li>
      </ul>
      <p className="mt-3 text-muted-foreground">
        You&apos;ll get connection strings (DSNs) at the end — copy them now, the passwords are
        shown only once.
      </p>
      <form id="create-form" onSubmit={submit} className="mt-4">
        {error ? <ErrorNotice error={error} /> : null}
        <NameField id="new-app-name" label="App / database name" value={database} onChange={setDatabase} placeholder="myapp" />
      </form>
    </Modal>
  );
}

function SecretsModal({ creds, onClose }: { creds: CredentialResult; onClose: () => void }) {
  const secrets = creds.secrets ?? {};
  const connectionURLs = creds.connection_urls ?? {};
  return (
    <Modal
      open
      title="Save these now"
      tone="danger"
      // These credentials cannot be retrieved again, so only the explicit
      // "I've saved them" button may close this — never a reflexive Escape or
      // click-away before they're copied.
      dismissible={false}
      onClose={onClose}
      footer={
        <Button type="button" onClick={onClose}>
          I&apos;ve saved them
        </Button>
      }
    >
      <Callout tone="warn" title="Shown only once">
        These passwords and connection strings cannot be retrieved again. Copy them into your
        password manager before closing.
      </Callout>
      {creds.result.message ? <p className="mt-3 text-muted-foreground">{creds.result.message}</p> : null}
      <div className="mt-3.5 flex flex-col gap-3">
        {Object.entries(secrets).map(([key, value]) => (
          <SecretValue key={key} label={prettyKey(key)} value={value} />
        ))}
        {Object.entries(connectionURLs).map(([key, value]) => (
          <SecretValue key={`${key}-connection-url`} label={`${prettyKey(key)} connection URL`} value={value} />
        ))}
      </div>
    </Modal>
  );
}

function NameField({
  id,
  label,
  value,
  onChange,
  placeholder,
}: {
  id: string;
  label: string;
  value: string;
  onChange: (v: string) => void;
  placeholder?: string;
}) {
  const invalid = value.length > 0 && !/^[a-z_][a-z0-9_]*$/.test(value);
  return (
    <Field data-invalid={invalid ? "true" : undefined}>
      <FieldLabel htmlFor={id}>{label}</FieldLabel>
      <Input
        id={id}
        type="text"
        value={value}
        placeholder={placeholder}
        autoComplete="off"
        spellCheck={false}
        aria-invalid={invalid || undefined}
        aria-describedby={invalid ? `${id}-help ${id}-error` : `${id}-help`}
        onChange={(e) => onChange(e.target.value)}
      />
      <FieldDescription id={`${id}-help`}>
        Lowercase letters, numbers and underscores. Must start with a letter or underscore.
      </FieldDescription>
      {invalid ? (
        <FieldError id={`${id}-error`}>That name has characters Postgres won&apos;t accept.</FieldError>
      ) : null}
    </Field>
  );
}

function CatalogNameField({
  id,
  label,
  value,
  onChange,
  placeholder,
  description = "Enter the exact name of an existing schema; quoted names with spaces or punctuation are supported.",
}: {
  id: string;
  label: string;
  value: string;
  onChange: (v: string) => void;
  placeholder?: string;
  description?: string;
}) {
  return (
    <Field>
      <FieldLabel htmlFor={id}>{label}</FieldLabel>
      <Input
        id={id}
        type="text"
        value={value}
        placeholder={placeholder}
        autoComplete="off"
        spellCheck={false}
        onChange={(event) => onChange(event.target.value)}
      />
      <FieldDescription>
        {description}
      </FieldDescription>
    </Field>
  );
}

function prettyKey(key: string): string {
  return key
    .replace(/_/g, " ")
    .replace(/\bdsn\b/gi, "DSN")
    .replace(/^\w/, (c) => c.toUpperCase());
}
