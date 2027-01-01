// Deleting a database: shows who is connected and what happens to its logins
// before the operator types the name. Nobody is disconnected without a tick, and
// a deletion that stopped halfway is finished with the same button.

import { useEffect, useState } from "react";
import { ApiError, api } from "@/api/client";
import type { Result } from "@/api/types";
import { useAsync } from "@/lib/hooks";
import { TypedConfirmDialog } from "@/components/ConfirmDialog";
import { Callout, ErrorNotice, Spinner } from "@/components/ui";
import { Checkbox } from "@/components/ui/checkbox";
import { Field, FieldLabel } from "@/components/ui/field";

interface DeleteDatabaseDialogProps {
  name: string;
  /** Something was deleted, maybe not all of it: the lists are out of date. */
  onChanged: () => void;
  onDeleted: (result?: Result) => void;
  onCancel: () => void;
}

export function DeleteDatabaseDialog({ name, onChanged, onDeleted, onCancel }: DeleteDatabaseDialogProps) {
  const { data: plan, error: planError, loading, reload } = useAsync((signal) => api.getDeletion(name, signal), [name]);
  const [endConnections, setEndConnections] = useState(false);
  const [deleteLogins, setDeleteLogins] = useState(true);
  const [busy, setBusy] = useState(false);
  const [failure, setFailure] = useState<ApiError | Error | null>(null);

  // The dialog is for the database it was opened for. One that got the name since
  // is another one, and nobody agreed to delete it.
  const [oid, setOid] = useState<number | null>(null);
  useEffect(() => {
    if (plan) setOid((first) => first ?? plan.oid);
  }, [plan]);
  const madeAgain = plan !== null && plan.exists && oid !== null && plan.oid !== oid;

  // Nothing is left although the last answer was an error: it got lost on the way.
  const nothingLeft = failure !== null && planError?.status === 404;
  useEffect(() => {
    if (nothingLeft) onDeleted();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [nothingLeft]);

  const connections = plan?.connections ?? [];
  const total = connections.reduce((sum, c) => sum + c.count, 0);

  const doDelete = async (typed: string) => {
    if (!plan || oid === null) return;
    setBusy(true);
    try {
      const result = await api.dropDatabase(name, {
        confirm: typed,
        end_connections: endConnections ? connections.map((c) => c.login) : [],
        delete_logins: deleteLogins ? plan.delete_logins : [],
        oid,
      });
      onDeleted(result);
    } catch (err) {
      setFailure(err instanceof Error ? err : new Error("Could not delete."));
      setEndConnections(false); // agreed to for the connections that were shown
      reload();
      onChanged();
    } finally {
      setBusy(false);
    }
  };

  return (
    <TypedConfirmDialog
      open
      title="Delete database"
      objectName={name}
      objectKind="database"
      consequence={
        plan && !plan.exists
          ? "The database is already deleted. This removes what is left of it."
          : "Every table and row in this database will be permanently deleted."
      }
      busy={busy}
      blocked={loading || planError !== null || !plan || madeAgain || (total > 0 && !endConnections)}
      onConfirm={doDelete}
      onCancel={onCancel}
    >
      {failure ? (
        <Callout tone="danger" title="The deletion did not finish">
          <p>{failure.message}</p>
          {failure instanceof ApiError && failure.hint ? <p>{failure.hint}</p> : null}
        </Callout>
      ) : null}
      {planError ? <ErrorNotice error={planError} /> : null}
      {!plan && loading ? <Spinner label="Looking at connections and logins…" /> : null}
      {madeAgain ? (
        <Callout tone="danger" title={`There is a new database named ${name}`}>
          <p>The one you were deleting is gone. This one was made since and was not touched. To delete it too, close this and start again.</p>
        </Callout>
      ) : null}
      {plan && !madeAgain && total > 0 ? (
        <Callout tone="warn" title={`In use: ${total} open ${total === 1 ? "connection" : "connections"}`}>
          <p>From {connections.map((c) => `${c.login} (${c.count})`).join(", ")}. Stop the apps first, or end their connections.</p>
          {plan.pooled ? <p>The connection pooler keeps a few open even when no app uses them.</p> : null}
          <Field orientation="horizontal" className="mt-2">
            <Checkbox
              id="end-connections"
              checked={endConnections}
              disabled={busy}
              onCheckedChange={(on) => setEndConnections(on === true)}
            />
            <FieldLabel htmlFor="end-connections">End these connections</FieldLabel>
          </Field>
        </Callout>
      ) : null}
      {plan && !madeAgain && plan.delete_logins.length > 0 ? (
        <Field orientation="horizontal">
          <Checkbox
            id="delete-logins"
            checked={deleteLogins}
            disabled={busy}
            onCheckedChange={(on) => setDeleteLogins(on === true)}
          />
          <FieldLabel htmlFor="delete-logins" className="block">
            Also delete the logins made for this database: <strong>{plan.delete_logins.join(", ")}</strong>
          </FieldLabel>
        </Field>
      ) : null}
      {plan && !madeAgain && plan.keep_logins.length > 0 ? (
        <div className="text-sm text-muted-foreground">
          <p>These logins stay:</p>
          <ul className="list-disc pl-5">
            {plan.keep_logins.map((l) => (
              <li key={l.name}>
                <strong>{l.name}</strong> {l.reason}
              </li>
            ))}
          </ul>
        </div>
      ) : null}
    </TypedConfirmDialog>
  );
}
