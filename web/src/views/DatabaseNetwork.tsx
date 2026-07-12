import { useEffect, useState } from "react";
import { toast } from "sonner";
import { ApiError, api } from "@/api/client";
import { ConfirmDialog, PhraseConfirmDialog } from "@/components/ConfirmDialog";
import { Callout, ErrorNotice, Spinner } from "@/components/ui";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card";
import { Field, FieldDescription, FieldGroup, FieldLabel } from "@/components/ui/field";
import { ToggleGroup, ToggleGroupItem } from "@/components/ui/toggle-group";
import { useAsync } from "@/lib/hooks";
import type { DatabaseNetworkMode } from "@/api/types";

type EditableMode = Exclude<DatabaseNetworkMode, "custom">;

const modeHelp: Record<EditableMode, string> = {
  local: "Safest default. PostgreSQL listens only on this machine and remote authentication rules are removed.",
  private: "Accepts SCRAM password authentication from RFC1918 IPv4 and unique-local IPv6 networks. The server restarts.",
  public: "Accepts SCRAM password attempts from any IPv4 or IPv6 address. The server restarts. This is rarely the right choice.",
};

export function DatabaseNetwork() {
  const status = useAsync(() => api.databaseNetwork(), []);
  const [mode, setMode] = useState<EditableMode>("local");
  const [confirming, setConfirming] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);

  useEffect(() => {
    if (status.data?.mode && status.data.mode !== "custom") setMode(status.data.mode);
  }, [status.data]);

  const apply = async (confirm = "") => {
    setBusy(true);
    setError(null);
    try {
      const result = await api.updateDatabaseNetwork({ mode, confirm });
      toast.success(result.changed ? `PostgreSQL network access changed to ${mode}.` : "PostgreSQL network access was already up to date.");
      setConfirming(false);
      status.reload();
    } catch (err) {
      setError(err instanceof ApiError ? err : new ApiError(0, { code: "internal", message: String(err) }));
    } finally {
      setBusy(false);
    }
  };

  const message = (
    <>
      <p>
        PostgreSQL will set <code>listen_addresses</code> for <strong>{mode}</strong> access and replace only indiepg&apos;s managed remote <code>pg_hba.conf</code> block.
      </p>
      <p>The current HBA file is backed up first. PostgreSQL then restarts, dropping open direct and pooled database connections for a few seconds. If it cannot start, the previous configuration is restored automatically.</p>
      {mode !== "local" ? <p>Passwords remain SCRAM-SHA-256; <code>trust</code> and plain authentication are never enabled. PostgreSQL TLS is not configured by this control.</p> : null}
      {error ? <ErrorNotice error={error} /> : null}
    </>
  );

  return (
    <Card>
      <CardHeader>
        <CardTitle>Direct PostgreSQL network access</CardTitle>
        <CardDescription>Choose who can reach port 5432 directly. Local-only remains the default.</CardDescription>
      </CardHeader>
      <CardContent>
        {status.loading ? <Spinner label="Loading network access…" /> : status.error ? <ErrorNotice error={status.error} /> : (
          <div className="flex flex-col gap-4">
            {status.data?.mode === "custom" ? (
              <Callout tone="warn" title="PostgreSQL network settings were changed outside indiepg">
                The live listener is <code>{status.data.listen_addresses}</code>. Choosing a mode below replaces only indiepg&apos;s managed HBA block and records the requested listener through PostgreSQL.
              </Callout>
            ) : null}
            <FieldGroup>
              <Field>
                <FieldLabel id="database-network-mode">Access scope</FieldLabel>
                <ToggleGroup
                  type="single"
                  value={mode}
                  onValueChange={(value) => value && setMode(value as EditableMode)}
                  variant="outline"
                  aria-labelledby="database-network-mode"
                  disabled={busy}
                >
                  <ToggleGroupItem value="local">This server only</ToggleGroupItem>
                  <ToggleGroupItem value="private">Private networks</ToggleGroupItem>
                  <ToggleGroupItem value="public">Any network</ToggleGroupItem>
                </ToggleGroup>
                <FieldDescription>{modeHelp[mode]}</FieldDescription>
              </Field>
            </FieldGroup>
            {mode === "private" ? (
              <Callout tone="warn" title="Private address ranges are broad">
                This permits 10/8, 172.16/12, 192.168/16 and fc00::/7. Use a host firewall or private overlay to narrow which machines can reach port 5432.
              </Callout>
            ) : null}
            {mode === "public" ? (
              <Callout tone="danger" title="Public PostgreSQL without TLS is dangerous">
                Any internet host can attempt authentication, and database traffic is not encrypted. Prefer a VPN/private overlay. If unavoidable, firewall port 5432 to exact source IPs and configure PostgreSQL TLS outside this control first.
              </Callout>
            ) : null}
            <div className="flex">
              <Button onClick={() => { setError(null); setConfirming(true); }} disabled={busy || status.data?.mode === mode}>
                Apply network access
              </Button>
            </div>
            {mode === "local" ? (
              <ConfirmDialog
                open={confirming}
                title="Return PostgreSQL to local-only access?"
                message={message}
                confirmLabel="Apply and restart"
                busy={busy}
                onCancel={() => setConfirming(false)}
                onConfirm={() => void apply()}
              />
            ) : (
              <PhraseConfirmDialog
                open={confirming}
                title={mode === "public" ? "Open PostgreSQL to any network?" : "Open PostgreSQL to private networks?"}
                phrase={mode === "public" ? "EXPOSE" : "NETWORK"}
                message={message}
                confirmLabel="Apply and restart"
                busy={busy}
                onCancel={() => setConfirming(false)}
                onConfirm={(typed) => void apply(typed)}
              />
            )}
          </div>
        )}
      </CardContent>
    </Card>
  );
}
