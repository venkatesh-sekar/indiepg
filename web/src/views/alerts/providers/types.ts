import type { ComponentType } from "react";
import type { ChannelConfig, ChannelKind } from "@/api/types";

export interface ProviderFormProps {
  config?: ChannelConfig;
  onClose: () => void;
  onSaved: () => void;
}

export interface ChannelProvider {
  kind: ChannelKind;
  title: string;
  description: string;
  Form: ComponentType<ProviderFormProps>;
}
