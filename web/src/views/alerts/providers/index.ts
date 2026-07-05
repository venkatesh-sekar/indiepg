import type { ChannelKind } from "@/api/types";
import { discordProvider } from "./discord";
import { emailProvider } from "./email";
import { pushoverProvider } from "./pushover";
import { slackProvider } from "./slack";
import { telegramProvider } from "./telegram";
import { webhookProvider } from "./webhook";

export const CHANNEL_PROVIDERS = [
  pushoverProvider,
  telegramProvider,
  discordProvider,
  slackProvider,
  emailProvider,
  webhookProvider,
];

export const CHANNEL_PROVIDER_BY_KIND = Object.fromEntries(
  CHANNEL_PROVIDERS.map((provider) => [provider.kind, provider]),
) as Record<ChannelKind, (typeof CHANNEL_PROVIDERS)[number]>;

export function channelTitle(kind: ChannelKind) {
  return CHANNEL_PROVIDER_BY_KIND[kind]?.title ?? kind;
}
