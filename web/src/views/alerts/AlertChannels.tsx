import { useState } from "react";
import { PlusIcon, SendIcon, SettingsIcon } from "lucide-react";
import { toast } from "sonner";
import { ApiError, api } from "@/api/client";
import type { ChannelConfig, ChannelKind } from "@/api/types";
import { Badge, EmptyState } from "@/components/ui";
import { Button } from "@/components/ui/button";
import {
  Card,
  CardAction,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
} from "@/components/ui/card";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuGroup,
  DropdownMenuItem,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";
import { Spinner as InlineSpinner } from "@/components/ui/spinner";
import {
  CHANNEL_PROVIDER_BY_KIND,
  CHANNEL_PROVIDERS,
} from "./providers";

interface AlertChannelsProps {
  channels: ChannelConfig[];
  onChanged: () => void;
}

export function AlertChannels({ channels, onChanged }: AlertChannelsProps) {
  const [editing, setEditing] = useState<ChannelKind | null>(null);
  const [testBusy, setTestBusy] = useState<ChannelKind | null>(null);
  const savedChannels = CHANNEL_PROVIDERS
    .map((provider) => channels.find((channel) => channel.kind === provider.kind))
    .filter((channel): channel is ChannelConfig => Boolean(channel));

  const channel = (kind: ChannelKind): ChannelConfig | undefined =>
    channels.find((candidate) => candidate.kind === kind);

  const sendTest = async (kind: ChannelKind) => {
    setTestBusy(kind);
    try {
      const res = await api.testChannel({ kind });
      toast.success(res.message || "Test notification sent. Check your device.");
    } catch (err) {
      toast.error(err instanceof ApiError ? err.message : "Test failed.");
    } finally {
      setTestBusy(null);
    }
  };

  const editingKind = editing;
  const ProviderForm = editingKind ? CHANNEL_PROVIDER_BY_KIND[editingKind].Form : null;

  return (
    <Card>
      <CardHeader>
        <CardTitle>Where alerts go</CardTitle>
        <CardDescription>
          Set up at least one channel so problems reach you. Send a test before relying on it.
        </CardDescription>
        <CardAction>
          <AddChannelMenu onSelect={setEditing} />
        </CardAction>
      </CardHeader>
      <CardContent>
        {savedChannels.length === 0 ? (
          <EmptyState
            title="No channels yet"
            hint="Use Add channel to choose how indiepg should notify you."
          />
        ) : (
          <div className="divide-y rounded-lg border" role="list">
            {savedChannels.map((config) => {
              const provider = CHANNEL_PROVIDER_BY_KIND[config.kind];
              const testing = testBusy === config.kind;
              return (
                <div
                  key={config.kind}
                  role="listitem"
                  aria-label={`${provider.title} channel`}
                  className="grid gap-3 p-3 sm:grid-cols-[minmax(0,1fr)_auto] sm:items-center"
                >
                  <div className="min-w-0">
                    <div className="flex flex-wrap items-center gap-2">
                      <span className="font-medium">{provider.title}</span>
                      {config.enabled ? (
                        <Badge tone="ok">Enabled</Badge>
                      ) : (
                        <Badge>Disabled</Badge>
                      )}
                    </div>
                    <p className="mt-1 text-sm text-muted-foreground">
                      {provider.description}
                    </p>
                  </div>
                  <div className="flex flex-wrap items-center gap-2 sm:justify-end">
                    <Button
                      variant="outline"
                      size="sm"
                      onClick={() => setEditing(config.kind)}
                    >
                      <SettingsIcon data-icon="inline-start" />
                      Edit
                    </Button>
                    <Button
                      size="sm"
                      onClick={() => sendTest(config.kind)}
                      disabled={!config.enabled || testing}
                      title={
                        config.enabled
                          ? "Send a test notification"
                          : "Enable this channel first"
                      }
                    >
                      {testing ? (
                        <>
                          <InlineSpinner data-icon="inline-start" />
                          Sending...
                        </>
                      ) : (
                        <>
                          <SendIcon data-icon="inline-start" />
                          Send test
                        </>
                      )}
                    </Button>
                  </div>
                </div>
              );
            })}
          </div>
        )}
      </CardContent>

      {ProviderForm ? (
        <ProviderForm
          config={editingKind ? channel(editingKind) : undefined}
          onClose={() => setEditing(null)}
          onSaved={() => {
            setEditing(null);
            onChanged();
          }}
        />
      ) : null}
    </Card>
  );
}

function AddChannelMenu({ onSelect }: { onSelect: (kind: ChannelKind) => void }) {
  return (
    <DropdownMenu>
      <DropdownMenuTrigger asChild>
        <Button>
          <PlusIcon data-icon="inline-start" />
          Add channel
        </Button>
      </DropdownMenuTrigger>
      <DropdownMenuContent align="end" className="w-56">
        <DropdownMenuGroup>
          {CHANNEL_PROVIDERS.map((provider) => (
            <DropdownMenuItem
              key={provider.kind}
              onSelect={() => onSelect(provider.kind)}
            >
              {provider.title}
            </DropdownMenuItem>
          ))}
        </DropdownMenuGroup>
      </DropdownMenuContent>
    </DropdownMenu>
  );
}
