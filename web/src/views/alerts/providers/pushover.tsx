import { useState } from "react";
import type { ChannelConfig } from "@/api/types";
import { Callout } from "@/components/ui";
import { Input } from "@/components/ui/input";
import { Field, FieldLabel } from "@/components/ui/field";
import { ProviderFormShell } from "./ProviderFormShell";
import type { ChannelProvider, ProviderFormProps } from "./types";

function PushoverForm({ config, onClose, onSaved }: ProviderFormProps) {
  const [enabled, setEnabled] = useState(config?.enabled ?? true);
  const [token, setToken] = useState(config?.pushover_token ?? "");
  const [user, setUser] = useState(config?.pushover_user ?? "");
  const requiredMissing = !token.trim() || !user.trim();

  const buildPayload = (nextEnabled: boolean): ChannelConfig => ({
    kind: "pushover",
    enabled: nextEnabled,
    pushover_token: token.trim(),
    pushover_user: user.trim(),
  });

  return (
    <ProviderFormShell
      config={config}
      enabled={enabled}
      title="Pushover"
      missingTitle="Enter the application token and user key first"
      requiredMissing={requiredMissing}
      onClose={onClose}
      onSaved={onSaved}
      buildPayload={buildPayload}
      setEnabled={setEnabled}
    >
      <Callout tone="info">
        Find your <strong>user key</strong> on the Pushover dashboard and create an{" "}
        <strong>application token</strong> for indiepg.
      </Callout>
      <Field>
        <FieldLabel htmlFor="channel-token">Application token</FieldLabel>
        <Input
          id="channel-token"
          type="text"
          value={token}
          autoComplete="off"
          onChange={(e) => setToken(e.target.value)}
        />
      </Field>
      <Field>
        <FieldLabel htmlFor="channel-user">User key</FieldLabel>
        <Input
          id="channel-user"
          type="text"
          value={user}
          autoComplete="off"
          onChange={(e) => setUser(e.target.value)}
        />
      </Field>
    </ProviderFormShell>
  );
}

export const pushoverProvider: ChannelProvider = {
  kind: "pushover",
  title: "Pushover",
  description: "Push notifications to your phone.",
  Form: PushoverForm,
};
