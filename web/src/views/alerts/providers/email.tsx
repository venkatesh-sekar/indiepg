import { useState } from "react";
import type { ChannelConfig } from "@/api/types";
import { Input } from "@/components/ui/input";
import {
  Field,
  FieldDescription,
  FieldGroup,
  FieldLabel,
} from "@/components/ui/field";
import { ProviderFormShell } from "./ProviderFormShell";
import type { ChannelProvider, ProviderFormProps } from "./types";

function EmailForm({ config, onClose, onSaved }: ProviderFormProps) {
  const [enabled, setEnabled] = useState(config?.enabled ?? true);
  const [smtpHost, setSmtpHost] = useState(config?.email_smtp_host ?? "");
  const [smtpPort, setSmtpPort] = useState(String(config?.email_smtp_port ?? 587));
  const [emailUser, setEmailUser] = useState(config?.email_username ?? "");
  const [emailPassword, setEmailPassword] = useState(config?.email_password ?? "");
  const [emailFrom, setEmailFrom] = useState(config?.email_from ?? "");
  const [emailTo, setEmailTo] = useState(config?.email_to ?? "");
  const requiredMissing = !smtpHost.trim() || !emailFrom.trim() || !emailTo.trim();

  const buildPayload = (nextEnabled: boolean): ChannelConfig => ({
    kind: "email",
    enabled: nextEnabled,
    email_smtp_host: smtpHost.trim(),
    email_smtp_port: Math.max(1, Math.round(Number(smtpPort) || 587)),
    email_username: emailUser.trim(),
    email_password: emailPassword,
    email_from: emailFrom.trim(),
    email_to: emailTo.trim(),
  });

  return (
    <ProviderFormShell
      config={config}
      enabled={enabled}
      title="Email"
      missingTitle="Enter the SMTP host, from address, and recipient first"
      requiredMissing={requiredMissing}
      onClose={onClose}
      onSaved={onSaved}
      buildPayload={buildPayload}
      setEnabled={setEnabled}
    >
      <FieldGroup className="grid gap-4 sm:grid-cols-[2fr_1fr]">
        <Field>
          <FieldLabel htmlFor="channel-smtp-host">SMTP host</FieldLabel>
          <Input
            id="channel-smtp-host"
            type="text"
            value={smtpHost}
            placeholder="smtp.example.com"
            autoComplete="off"
            onChange={(e) => setSmtpHost(e.target.value)}
          />
        </Field>
        <Field>
          <FieldLabel htmlFor="channel-smtp-port">Port</FieldLabel>
          <Input
            id="channel-smtp-port"
            type="number"
            min="1"
            value={smtpPort}
            onChange={(e) => setSmtpPort(e.target.value)}
          />
        </Field>
      </FieldGroup>
      <FieldGroup className="grid gap-4 sm:grid-cols-2">
        <Field>
          <FieldLabel htmlFor="channel-email-user">Username</FieldLabel>
          <Input
            id="channel-email-user"
            type="text"
            value={emailUser}
            autoComplete="off"
            onChange={(e) => setEmailUser(e.target.value)}
          />
        </Field>
        <Field>
          <FieldLabel htmlFor="channel-email-password">Password</FieldLabel>
          <Input
            id="channel-email-password"
            type="password"
            value={emailPassword}
            autoComplete="off"
            onChange={(e) => setEmailPassword(e.target.value)}
          />
        </Field>
      </FieldGroup>
      <FieldGroup className="grid gap-4 sm:grid-cols-2">
        <Field>
          <FieldLabel htmlFor="channel-email-from">From</FieldLabel>
          <Input
            id="channel-email-from"
            type="email"
            value={emailFrom}
            autoComplete="off"
            onChange={(e) => setEmailFrom(e.target.value)}
          />
        </Field>
        <Field>
          <FieldLabel htmlFor="channel-email-to">To</FieldLabel>
          <Input
            id="channel-email-to"
            type="text"
            value={emailTo}
            autoComplete="off"
            onChange={(e) => setEmailTo(e.target.value)}
          />
          <FieldDescription>Use commas for multiple recipients.</FieldDescription>
        </Field>
      </FieldGroup>
    </ProviderFormShell>
  );
}

export const emailProvider: ChannelProvider = {
  kind: "email",
  title: "Email",
  description: "Send plain-text alerts through your SMTP server.",
  Form: EmailForm,
};
