import type { ChannelProvider, ProviderFormProps } from "./types";
import { WebhookProviderForm } from "./webhook-form";

function WebhookForm(props: ProviderFormProps) {
  return (
    <WebhookProviderForm
      {...props}
      kind="webhook"
      title="Webhook"
      help="Paste any incoming-webhook URL: n8n, Zapier, or your own endpoint. We send a small JSON payload describing the alert."
    />
  );
}

export const webhookProvider: ChannelProvider = {
  kind: "webhook",
  title: "Webhook",
  description: "Post structured JSON to n8n, Zapier, or any URL.",
  Form: WebhookForm,
};
