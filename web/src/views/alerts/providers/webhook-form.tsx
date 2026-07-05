import { useState } from "react";
import type { ChannelConfig, ChannelKind } from "@/api/types";
import { Callout } from "@/components/ui";
import { Input } from "@/components/ui/input";
import { Field, FieldLabel } from "@/components/ui/field";
import { ProviderFormShell } from "./ProviderFormShell";
import type { ProviderFormProps } from "./types";

interface WebhookFormProps extends ProviderFormProps {
  kind: Extract<ChannelKind, "webhook" | "slack" | "discord">;
  title: string;
  help: string;
}

export function WebhookProviderForm({
  config,
  kind,
  title,
  help,
  onClose,
  onSaved,
}: WebhookFormProps) {
  const [enabled, setEnabled] = useState(config?.enabled ?? true);
  const [url, setUrl] = useState(config?.webhook_url ?? "");
  const requiredMissing = !url.trim();

  const buildPayload = (nextEnabled: boolean): ChannelConfig => ({
    kind,
    enabled: nextEnabled,
    webhook_url: url.trim(),
  });

  return (
    <ProviderFormShell
      config={config}
      enabled={enabled}
      title={title}
      missingTitle="Enter the webhook URL first"
      requiredMissing={requiredMissing}
      onClose={onClose}
      onSaved={onSaved}
      buildPayload={buildPayload}
      setEnabled={setEnabled}
    >
      <Callout tone="info">{help}</Callout>
      <Field>
        <FieldLabel htmlFor="channel-url">{title} URL</FieldLabel>
        <Input
          id="channel-url"
          type="url"
          value={url}
          placeholder="https://hooks.example.com/..."
          autoComplete="off"
          onChange={(e) => setUrl(e.target.value)}
        />
      </Field>
    </ProviderFormShell>
  );
}
