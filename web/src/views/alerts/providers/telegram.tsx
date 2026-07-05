import { useState } from "react";
import type { ChannelConfig } from "@/api/types";
import { Callout } from "@/components/ui";
import { Input } from "@/components/ui/input";
import { Field, FieldLabel } from "@/components/ui/field";
import { ProviderFormShell } from "./ProviderFormShell";
import type { ChannelProvider, ProviderFormProps } from "./types";

function TelegramForm({ config, onClose, onSaved }: ProviderFormProps) {
  const [enabled, setEnabled] = useState(config?.enabled ?? true);
  const [token, setToken] = useState(config?.telegram_bot_token ?? "");
  const [chatID, setChatID] = useState(config?.telegram_chat_id ?? "");
  const requiredMissing = !token.trim() || !chatID.trim();

  const buildPayload = (nextEnabled: boolean): ChannelConfig => ({
    kind: "telegram",
    enabled: nextEnabled,
    telegram_bot_token: token.trim(),
    telegram_chat_id: chatID.trim(),
  });

  return (
    <ProviderFormShell
      config={config}
      enabled={enabled}
      title="Telegram"
      missingTitle="Enter the bot token and chat ID first"
      requiredMissing={requiredMissing}
      onClose={onClose}
      onSaved={onSaved}
      buildPayload={buildPayload}
      setEnabled={setEnabled}
    >
      <Callout tone="info">
        Create a Telegram bot with BotFather, add it to the chat, and paste the bot token
        plus the chat ID here.
      </Callout>
      <Field>
        <FieldLabel htmlFor="channel-telegram-token">Bot token</FieldLabel>
        <Input
          id="channel-telegram-token"
          type="text"
          value={token}
          autoComplete="off"
          onChange={(e) => setToken(e.target.value)}
        />
      </Field>
      <Field>
        <FieldLabel htmlFor="channel-telegram-chat">Chat ID</FieldLabel>
        <Input
          id="channel-telegram-chat"
          type="text"
          value={chatID}
          autoComplete="off"
          onChange={(e) => setChatID(e.target.value)}
        />
      </Field>
    </ProviderFormShell>
  );
}

export const telegramProvider: ChannelProvider = {
  kind: "telegram",
  title: "Telegram",
  description: "Send alerts through a bot to a chat or group.",
  Form: TelegramForm,
};
