import { describe, it, expect, vi, beforeEach } from "vitest";
import { render, screen, fireEvent, within, waitFor } from "@testing-library/react";
import { Alerts } from "./Alerts";
import { api } from "@/api/client";
import type { AlertRule, AlertsConfig, ChannelConfig } from "@/api/types";

vi.mock("sonner", () => ({
  toast: { success: vi.fn(), error: vi.fn(), info: vi.fn() },
}));

function rule(over: Partial<AlertRule> = {}): AlertRule {
  return {
    id: "r1",
    name: "Disk almost full",
    metric: "host.disk_percent",
    op: ">",
    threshold: 90,
    severity: "warning",
    for_seconds: 0,
    cooldown_seconds: 600,
    enabled: true,
    state: "ok",
    ...over,
  };
}

function channel(over: Partial<ChannelConfig> = {}): ChannelConfig {
  return { kind: "pushover", enabled: true, ...over };
}

function stub(cfg: Partial<AlertsConfig> = {}) {
  vi.spyOn(api, "alerts").mockResolvedValue({ channels: [], rules: [], history: [], ...cfg });
}

beforeEach(() => {
  vi.restoreAllMocks();
});

describe("Alerts", () => {
  it("shows each channel with a configured/not-set-up badge and gates Send test on configuration", async () => {
    stub({ channels: [channel({ kind: "pushover", enabled: true })] });
    render(<Alerts />);

    const pushover = (await screen.findByText("Pushover")).closest("[data-slot=card]")!;
    expect(within(pushover as HTMLElement).getByText("Configured")).toBeInTheDocument();
    // Pushover is configured → its Send test is enabled.
    expect(within(pushover as HTMLElement).getByRole("button", { name: "Send test" })).toBeEnabled();

    // Telegram has no config → not set up, Send test disabled.
    const telegram = screen.getByText("Telegram").closest("[data-slot=card]")!;
    expect(within(telegram as HTMLElement).getByText("Not set up")).toBeInTheDocument();
    expect(within(telegram as HTMLElement).getByRole("button", { name: "Send test" })).toBeDisabled();
  });

  it("blocks saving a new enabled channel with no credentials, then allows it once filled", async () => {
    const saveChannel = vi.spyOn(api, "saveChannel").mockResolvedValue({ ok: true } as never);
    stub({ channels: [] }); // both channels brand-new (not set up)
    render(<Alerts />);

    // Open the Pushover setup modal (new channel, enabled by default).
    const pushover = (await screen.findByText("Pushover")).closest("[data-slot=card]")!;
    fireEvent.click(within(pushover as HTMLElement).getByRole("button", { name: "Set up" }));

    const dialog = await screen.findByRole("dialog");
    const save = within(dialog).getByRole("button", { name: "Save channel" });
    // Empty token + user → a save would create a green "Configured" channel that
    // can never notify. The button is disabled until the credentials are entered.
    expect(save).toBeDisabled();

    fireEvent.change(within(dialog).getByLabelText("Application token"), {
      target: { value: "tok123" },
    });
    fireEvent.change(within(dialog).getByLabelText("User key"), {
      target: { value: "usr456" },
    });
    expect(save).toBeEnabled();

    fireEvent.click(save);
    await waitFor(() =>
      expect(saveChannel).toHaveBeenCalledWith(
        expect.objectContaining({ kind: "pushover", enabled: true, pushover_token: "tok123", pushover_user: "usr456" }),
      ),
    );
  });

  it("renders a rule row with its condition, severity and an enable toggle", async () => {
    stub({ rules: [rule({ name: "CPU high", metric: "host.cpu_percent", op: ">", threshold: 80 })] });
    render(<Alerts />);

    const row = (await screen.findByText("CPU high")).closest("tr")!;
    expect(within(row).getByText(/CPU usage \(%\) > 80/)).toBeInTheDocument();
    expect(within(row).getByText("Warning")).toBeInTheDocument();
    // Enabled rule → switch is the "Disable …" affordance, in checked state.
    expect(within(row).getByRole("switch", { name: "Disable CPU high" })).toBeChecked();
  });

  it("toggling a rule's switch saves it with the flipped enabled flag", async () => {
    const saveRule = vi.spyOn(api, "saveRule").mockResolvedValue({ ok: true } as never);
    stub({ rules: [rule({ id: "r9", name: "CPU high", enabled: true })] });
    render(<Alerts />);

    const sw = await screen.findByRole("switch", { name: "Disable CPU high" });
    fireEvent.click(sw);
    await waitFor(() =>
      expect(saveRule).toHaveBeenCalledWith(expect.objectContaining({ id: "r9", enabled: false })),
    );
  });

  it("warns when an enabled rule exists but no channel is enabled (silent failure)", async () => {
    stub({ channels: [], rules: [rule({ enabled: true })] });
    render(<Alerts />);
    expect(await screen.findByText("Your rules won't fire")).toBeInTheDocument();
  });

  it("does not warn once a channel is enabled", async () => {
    stub({
      channels: [channel({ kind: "pushover", enabled: true })],
      rules: [rule({ enabled: true })],
    });
    render(<Alerts />);
    await screen.findByText("Alert rules");
    expect(screen.queryByText("Your rules won't fire")).not.toBeInTheDocument();
  });

  it("does not warn when no rule is enabled, even with no channel", async () => {
    stub({ channels: [], rules: [rule({ enabled: false })] });
    render(<Alerts />);
    await screen.findByText("Alert rules");
    expect(screen.queryByText("Your rules won't fire")).not.toBeInTheDocument();
  });

  it("labels the for_seconds column 'Hold for' (self-documenting, matches the editor wording)", async () => {
    stub({ rules: [rule({ name: "CPU high" })] });
    render(<Alerts />);
    await screen.findByText("CPU high");
    expect(screen.getByRole("columnheader", { name: "Hold for" })).toBeInTheDocument();
  });

  it("shows an empty state when there are no rules", async () => {
    stub({ rules: [] });
    render(<Alerts />);
    expect(await screen.findByText("No rules yet")).toBeInTheDocument();
  });

  it("opens the rule editor when Add rule is clicked", async () => {
    stub();
    render(<Alerts />);
    fireEvent.click(await screen.findByRole("button", { name: "+ Add rule" }));
    expect(await screen.findByRole("dialog")).toHaveTextContent("Add alert rule");
  });

  it("renders recent alert history with delivery outcome", async () => {
    stub({
      history: [
        {
          id: 7,
          ts: "2026-06-25T12:00:00Z",
          rule_id: "r1",
          rule_name: "Disk almost full",
          state: "firing",
          severity: "warning",
          metric: "host.disk_percent",
          value: 92,
          threshold: 90,
          message: "Disk almost full: host.disk_percent > 92 (threshold 90)",
          channel: "telegram",
          result: "sent",
          error: "",
        },
      ],
    });
    render(<Alerts />);

    await screen.findByText("Recent alert history");
    const history = screen.getByText("Recent alert history").closest("[data-slot=card]")!;
    expect(within(history as HTMLElement).getByText("Disk almost full")).toBeInTheDocument();
    expect(within(history as HTMLElement).getByText("Telegram")).toBeInTheDocument();
    expect(within(history as HTMLElement).getByText("Sent")).toBeInTheDocument();
  });

  it("saves Telegram as a first-class channel", async () => {
    const saveChannel = vi.spyOn(api, "saveChannel").mockResolvedValue({ ok: true } as never);
    stub();
    render(<Alerts />);

    const telegram = (await screen.findByText("Telegram")).closest("[data-slot=card]")!;
    fireEvent.click(within(telegram as HTMLElement).getByRole("button", { name: "Set up" }));

    const dialog = await screen.findByRole("dialog");
    const save = within(dialog).getByRole("button", { name: "Save channel" });
    expect(save).toBeDisabled();

    fireEvent.change(within(dialog).getByLabelText("Bot token"), { target: { value: "bot123" } });
    fireEvent.change(within(dialog).getByLabelText("Chat ID"), { target: { value: "-10042" } });
    fireEvent.click(save);

    await waitFor(() =>
      expect(saveChannel).toHaveBeenCalledWith(
        expect.objectContaining({
          kind: "telegram",
          enabled: true,
          telegram_bot_token: "bot123",
          telegram_chat_id: "-10042",
        }),
      ),
    );
  });
});
