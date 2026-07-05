import type { ChannelProvider, ProviderFormProps } from "./types";
import { WebhookProviderForm } from "./webhook-form";

function SlackForm(props: ProviderFormProps) {
  return (
    <WebhookProviderForm
      {...props}
      kind="slack"
      title="Slack"
      help="Paste a Slack incoming webhook URL. We send text plus structured alert fields."
    />
  );
}

export const slackProvider: ChannelProvider = {
  kind: "slack",
  title: "Slack",
  description: "Post alerts to a Slack incoming webhook.",
  Form: SlackForm,
};
