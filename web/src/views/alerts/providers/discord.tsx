import type { ChannelProvider, ProviderFormProps } from "./types";
import { WebhookProviderForm } from "./webhook-form";

function DiscordForm(props: ProviderFormProps) {
  return (
    <WebhookProviderForm
      {...props}
      kind="discord"
      title="Discord"
      help="Paste a Discord channel webhook URL. We send content plus structured alert fields."
    />
  );
}

export const discordProvider: ChannelProvider = {
  kind: "discord",
  title: "Discord",
  description: "Post alerts to a Discord channel webhook.",
  Form: DiscordForm,
};
