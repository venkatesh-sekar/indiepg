import { useState, type FormEvent, type ReactNode } from "react";
import { toast } from "sonner";
import { ApiError, api } from "@/api/client";
import type { ChannelConfig } from "@/api/types";
import { Modal } from "@/components/Modal";
import { Callout, ErrorNotice } from "@/components/ui";
import { Button } from "@/components/ui/button";
import { Checkbox } from "@/components/ui/checkbox";
import {
  Field,
  FieldGroup,
  FieldLabel,
} from "@/components/ui/field";
import { Spinner as InlineSpinner } from "@/components/ui/spinner";

interface ProviderFormShellProps {
  children: ReactNode;
  config?: ChannelConfig;
  enabled: boolean;
  title: string;
  missingTitle: string;
  requiredMissing: boolean;
  onClose: () => void;
  onSaved: () => void;
  buildPayload: (enabled: boolean) => ChannelConfig;
  setEnabled: (enabled: boolean) => void;
}

export function ProviderFormShell({
  children,
  config,
  enabled,
  title,
  missingTitle,
  requiredMissing,
  onClose,
  onSaved,
  buildPayload,
  setEnabled,
}: ProviderFormShellProps) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const blockEmptyNew = !config && enabled && requiredMissing;

  const submit = async (e: FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setError(null);
    try {
      await api.saveChannel(buildPayload(enabled));
      toast.success("Channel saved.");
      onSaved();
    } catch (err) {
      setError(
        err instanceof ApiError
          ? err
          : new ApiError(0, { code: "internal", message: String(err) }),
      );
    } finally {
      setBusy(false);
    }
  };

  return (
    <Modal
      open
      title={`${title} notifications`}
      onClose={onClose}
      footer={
        <>
          <Button type="button" variant="outline" onClick={onClose} disabled={busy}>
            Cancel
          </Button>
          <Button
            type="submit"
            form="channel-form"
            disabled={busy || blockEmptyNew}
            title={blockEmptyNew ? missingTitle : undefined}
          >
            {busy ? (
              <>
                <InlineSpinner data-icon="inline-start" />
                Saving...
              </>
            ) : (
              "Save channel"
            )}
          </Button>
        </>
      }
    >
      <form id="channel-form" onSubmit={submit}>
        <FieldGroup className="gap-5">
          {error ? <ErrorNotice error={error} /> : null}
          {config && enabled && requiredMissing ? (
            <Callout tone="info">
              Stored secrets are hidden. Leave secret fields blank to keep the saved values.
            </Callout>
          ) : null}
          {children}
          <Field orientation="horizontal">
            <Checkbox
              id="channel-enabled"
              checked={enabled}
              onCheckedChange={(c) => setEnabled(c === true)}
            />
            <FieldLabel htmlFor="channel-enabled" className="font-normal">
              Enabled
            </FieldLabel>
          </Field>
        </FieldGroup>
      </form>
    </Modal>
  );
}
