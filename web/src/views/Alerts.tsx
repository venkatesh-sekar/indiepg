// Alerts: notification channels, rules with thresholds and anti-spam controls,
// and recent delivery/state history.

import { useEffect, useState, type FormEvent } from "react";
import { ApiError, api } from "@/api/client";
import { duration, dateTime } from "@/lib/format";
import { useAsync } from "@/lib/hooks";
import { cn } from "@/lib/utils";
import { Modal } from "@/components/Modal";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import { toast } from "sonner";
import { AlertChannels } from "@/views/alerts/AlertChannels";
import { channelTitle } from "@/views/alerts/providers";
import {
  Badge,
  Callout,
  EmptyState,
  ErrorNotice,
  PageHeader,
  Spinner,
} from "@/components/ui";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Switch } from "@/components/ui/switch";
import { Spinner as InlineSpinner } from "@/components/ui/spinner";
import { ToggleGroup, ToggleGroupItem } from "@/components/ui/toggle-group";
import {
  Card,
  CardContent,
  CardHeader,
  CardTitle,
} from "@/components/ui/card";
import {
  Field,
  FieldDescription,
  FieldGroup,
  FieldLabel,
} from "@/components/ui/field";
import {
  Select,
  SelectContent,
  SelectGroup,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table";
import type {
  AlertHistoryEntry,
  AlertOp,
  AlertRule,
  AlertsConfig,
  Severity,
} from "@/api/types";

// Keys MUST match the engine's metric keys exactly (internal/alert/metrics.go).
// A rule whose metric the engine doesn't recognize is silently skipped and never
// fires, so a mismatch here is a dead alert — the save API now rejects unknown
// metrics to catch any drift loudly.
const METRIC_LABELS: Record<string, string> = {
  "host.cpu_percent": "CPU usage (%)",
  "host.mem_percent": "Memory usage (%)",
  "host.disk_percent": "Disk usage (%)",
  "host.load1": "Load average (1m)",
  "pg.up": "Postgres up (1 = up)",
  "pg.connections": "Active connections",
  "pg.connections_percent": "Connections (% of max)",
  "pg.cache_hit_ratio": "Cache hit ratio",
  "pg.replication_lag_seconds": "Replication lag (seconds)",
  "pg.deadlocks": "Deadlocks",
  "backup.last_age_seconds": "Time since last backup (seconds)",
  "backup.last_failed": "Most recent backup failed (1 = failed)",
};

const METRIC_OPTIONS = Object.keys(METRIC_LABELS);

export function Alerts() {
  const cfg = useAsync<AlertsConfig>(() => api.alerts(), []);
  const [editRule, setEditRule] = useState<AlertRule | "new" | null>(null);
  const [deleteRule, setDeleteRule] = useState<AlertRule | null>(null);
  const [delBusy, setDelBusy] = useState(false);

  // Silent-failure guard: an enabled rule with no enabled channel will never
  // actually notify anyone. Warn the user so they don't trust a dead pipeline.
  const noChannelEnabled = !cfg.data?.channels.some((c) => c.enabled);
  const hasEnabledRule = Boolean(cfg.data?.rules.some((r) => r.enabled));
  const rulesWontFire = hasEnabledRule && noChannelEnabled;

  const doDeleteRule = async () => {
    if (!deleteRule) return;
    setDelBusy(true);
    try {
      await api.deleteRule(deleteRule.id);
      toast.success("Rule deleted.");
      setDeleteRule(null);
      cfg.reload();
    } catch (err) {
      toast.error(err instanceof ApiError ? err.message : "Could not delete rule.");
    } finally {
      setDelBusy(false);
    }
  };

  const toggleRule = async (rule: AlertRule) => {
    try {
      await api.saveRule({ ...rule, enabled: !rule.enabled });
      cfg.reload();
    } catch (err) {
      toast.error(err instanceof ApiError ? err.message : "Could not update rule.");
    }
  };

  return (
    <div className="mx-auto flex max-w-[1100px] flex-col gap-5">
      <PageHeader
        title="Alerts"
        description="Get notified when something needs attention — and confirm it works with a test."
        actions={<Button onClick={() => setEditRule("new")}>+ Add rule</Button>}
      />

      {cfg.loading ? (
        <Spinner label="Loading alerts…" />
      ) : cfg.error ? (
        <ErrorNotice error={cfg.error} />
      ) : cfg.data ? (
        <>
          <AlertChannels channels={cfg.data.channels} onChanged={cfg.reload} />

          {rulesWontFire ? (
            <Callout tone="warn" title="Your rules won't fire">
              No notification channel is enabled, so these alert rules can't reach you.
              Set up and enable at least one channel above first.
            </Callout>
          ) : null}

          {/* Rules */}
          <Card>
            <CardHeader>
              <CardTitle>Alert rules</CardTitle>
            </CardHeader>
            <CardContent>
            {cfg.data.rules.length === 0 ? (
              <EmptyState
                title="No rules yet"
                hint="Add a rule to be notified when a metric crosses a threshold."
              />
            ) : (
              <Table>
                <TableHeader>
                  <TableRow>
                    <TableHead>Name</TableHead>
                    <TableHead>Condition</TableHead>
                    <TableHead>Severity</TableHead>
                    <TableHead>Hold for</TableHead>
                    <TableHead>Cooldown</TableHead>
                    <TableHead>State</TableHead>
                    <TableHead className="text-right">Actions</TableHead>
                  </TableRow>
                </TableHeader>
                <TableBody>
                  {cfg.data.rules.map((rule) => (
                    <TableRow key={rule.id} className={cn(!rule.enabled && "opacity-60")}>
                      <TableCell>
                        <span className="font-medium">{rule.name}</span>
                        {rule.last_fired_at ? (
                          <div className="text-xs text-muted-foreground">
                            last fired {dateTime(rule.last_fired_at)}
                          </div>
                        ) : null}
                      </TableCell>
                      <TableCell className="font-mono text-sm">
                        {METRIC_LABELS[rule.metric] ?? rule.metric} {rule.op} {rule.threshold}
                      </TableCell>
                      <TableCell>
                        <SeverityBadge severity={rule.severity} />
                      </TableCell>
                      <TableCell>
                        {rule.for_seconds > 0 ? duration(rule.for_seconds) : "instant"}
                      </TableCell>
                      <TableCell>{duration(rule.cooldown_seconds)}</TableCell>
                      <TableCell>
                        <StateBadge state={rule.state} enabled={rule.enabled} />
                      </TableCell>
                      <TableCell className="text-right">
                        <div className="flex items-center justify-end gap-2">
                          <Switch
                            checked={rule.enabled}
                            onCheckedChange={() => toggleRule(rule)}
                            aria-label={
                              rule.enabled ? `Disable ${rule.name}` : `Enable ${rule.name}`
                            }
                          />
                          <Button variant="outline" size="sm" onClick={() => setEditRule(rule)}>
                            Edit
                          </Button>
                          <Button
                            variant="ghost"
                            size="sm"
                            className="text-destructive"
                            onClick={() => setDeleteRule(rule)}
                          >
                            Delete
                          </Button>
                        </div>
                      </TableCell>
                    </TableRow>
                  ))}
                </TableBody>
              </Table>
            )}
            </CardContent>
          </Card>

          <Card>
            <CardHeader>
              <CardTitle>Recent alert history</CardTitle>
            </CardHeader>
            <CardContent>
              <AlertHistoryTable history={cfg.data.history ?? []} />
            </CardContent>
          </Card>
        </>
      ) : null}

      {editRule ? (
        <RuleModal
          rule={editRule === "new" ? null : editRule}
          onClose={() => setEditRule(null)}
          onSaved={() => {
            setEditRule(null);
            cfg.reload();
          }}
        />
      ) : null}

      <ConfirmDialog
        open={deleteRule !== null}
        title="Delete this alert rule?"
        message={`You'll no longer be notified when "${deleteRule?.name}" condition is met.`}
        confirmLabel="Delete rule"
        tone="danger"
        busy={delBusy}
        onConfirm={doDeleteRule}
        onCancel={() => setDeleteRule(null)}
      />
    </div>
  );
}

function RuleModal({
  rule,
  onClose,
  onSaved,
}: {
  rule: AlertRule | null;
  onClose: () => void;
  onSaved: () => void;
}) {
  const [name, setName] = useState(rule?.name ?? "");
  const [metric, setMetric] = useState(rule?.metric ?? METRIC_OPTIONS[0]);
  const [op, setOp] = useState<AlertOp>(rule?.op ?? ">");
  const [threshold, setThreshold] = useState(String(rule?.threshold ?? 0));
  const [severity, setSeverity] = useState<Severity>(rule?.severity ?? "warning");
  const [forMin, setForMin] = useState(String((rule?.for_seconds ?? 0) / 60));
  const [cooldownMin, setCooldownMin] = useState(String((rule?.cooldown_seconds ?? 600) / 60));
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);

  useEffect(() => {
    if (!name && rule == null) setName(METRIC_LABELS[metric] ?? metric);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [metric]);

  const submit = async (e: FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setError(null);
    const payload: AlertRule = {
      id: rule?.id ?? "",
      name: name.trim() || (METRIC_LABELS[metric] ?? metric),
      metric,
      op,
      threshold: Number(threshold) || 0,
      severity,
      for_seconds: Math.max(0, Math.round(Number(forMin) * 60)),
      cooldown_seconds: Math.max(0, Math.round(Number(cooldownMin) * 60)),
      enabled: rule?.enabled ?? true,
    };
    try {
      await api.saveRule(payload);
      toast.success("Rule saved.");
      onSaved();
    } catch (err) {
      setError(err instanceof ApiError ? err : new ApiError(0, { code: "internal", message: String(err) }));
    } finally {
      setBusy(false);
    }
  };

  return (
    <Modal
      open
      title={rule ? "Edit alert rule" : "Add alert rule"}
      width="md"
      onClose={onClose}
      footer={
        <>
          <Button type="button" variant="outline" onClick={onClose} disabled={busy}>
            Cancel
          </Button>
          <Button type="submit" form="rule-form" disabled={busy}>
            {busy ? (
              <>
                <InlineSpinner data-icon="inline-start" />
                Saving…
              </>
            ) : (
              "Save rule"
            )}
          </Button>
        </>
      }
    >
      <form id="rule-form" onSubmit={submit}>
        <FieldGroup className="gap-5">
        {error ? <ErrorNotice error={error} /> : null}
        <Field>
          <FieldLabel htmlFor="rule-name">Rule name</FieldLabel>
          <Input
            id="rule-name"
            type="text"
            value={name}
            onChange={(e) => setName(e.target.value)}
            placeholder="Disk almost full"
          />
        </Field>

        <FieldGroup className="grid gap-4 sm:grid-cols-[2fr_1fr_1fr]">
          <Field>
            <FieldLabel htmlFor="rule-metric" id="rule-metric-label">
              When this metric
            </FieldLabel>
            <Select value={metric} onValueChange={setMetric}>
              <SelectTrigger id="rule-metric" aria-labelledby="rule-metric-label" className="w-full">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectGroup>
                  {METRIC_OPTIONS.map((m) => (
                    <SelectItem key={m} value={m}>
                      {METRIC_LABELS[m]}
                    </SelectItem>
                  ))}
                </SelectGroup>
              </SelectContent>
            </Select>
          </Field>
          <Field>
            <FieldLabel id="rule-op-label">
              is
            </FieldLabel>
            <ToggleGroup
              type="single"
              value={op}
              onValueChange={(v) => v && setOp(v as AlertOp)}
              variant="outline"
              size="sm"
              spacing={0}
              aria-labelledby="rule-op-label"
            >
              <ToggleGroupItem value=">">above</ToggleGroupItem>
              <ToggleGroupItem value=">=">at or above</ToggleGroupItem>
              <ToggleGroupItem value="<">below</ToggleGroupItem>
              <ToggleGroupItem value="<=">at or below</ToggleGroupItem>
            </ToggleGroup>
          </Field>
          <Field>
            <FieldLabel htmlFor="rule-threshold">value</FieldLabel>
            <Input
              id="rule-threshold"
              type="number"
              step="any"
              value={threshold}
              onChange={(e) => setThreshold(e.target.value)}
            />
          </Field>
        </FieldGroup>

        <FieldGroup className="grid gap-4 sm:grid-cols-3">
          <Field>
            <FieldLabel id="rule-severity-label">
              Severity
            </FieldLabel>
            <ToggleGroup
              type="single"
              value={severity}
              onValueChange={(v) => v && setSeverity(v as Severity)}
              variant="outline"
              size="sm"
              spacing={0}
              aria-labelledby="rule-severity-label"
            >
              <ToggleGroupItem value="info">Info</ToggleGroupItem>
              <ToggleGroupItem value="warning">Warning</ToggleGroupItem>
              <ToggleGroupItem value="critical">Critical</ToggleGroupItem>
            </ToggleGroup>
          </Field>
          <Field>
            <FieldLabel htmlFor="rule-for">Must hold for (minutes)</FieldLabel>
            <Input
              id="rule-for"
              type="number"
              min="0"
              value={forMin}
              aria-describedby="rule-for-help"
              onChange={(e) => setForMin(e.target.value)}
            />
            <FieldDescription id="rule-for-help">
              Avoids alerting on brief spikes. 0 = alert immediately.
            </FieldDescription>
          </Field>
          <Field>
            <FieldLabel htmlFor="rule-cooldown">Re-notify after (minutes)</FieldLabel>
            <Input
              id="rule-cooldown"
              type="number"
              min="0"
              value={cooldownMin}
              aria-describedby="rule-cooldown-help"
              onChange={(e) => setCooldownMin(e.target.value)}
            />
            <FieldDescription id="rule-cooldown-help">
              Quiet period before repeating the same alert.
            </FieldDescription>
          </Field>
        </FieldGroup>
        </FieldGroup>
      </form>
    </Modal>
  );
}

function SeverityBadge({ severity }: { severity: Severity }) {
  if (severity === "critical") return <Badge tone="danger">Critical</Badge>;
  if (severity === "warning") return <Badge tone="warn">Warning</Badge>;
  return <Badge tone="info">Info</Badge>;
}

function AlertHistoryTable({ history }: { history: AlertHistoryEntry[] }) {
  if (history.length === 0) {
    return (
      <EmptyState
        title="No alert history yet"
        hint="Rule evaluations and notification delivery attempts appear here after an alert fires or a test is sent."
      />
    );
  }

  return (
    <Table>
      <TableHeader>
        <TableRow>
          <TableHead>When</TableHead>
          <TableHead>What happened</TableHead>
          <TableHead>Channel</TableHead>
          <TableHead>Result</TableHead>
        </TableRow>
      </TableHeader>
      <TableBody>
        {history.map((entry) => (
          <TableRow key={entry.id}>
            <TableCell className="whitespace-nowrap">{dateTime(entry.ts)}</TableCell>
            <TableCell>
              <span className="font-medium">{entry.rule_name || "Test notification"}</span>
              <div className="text-sm text-muted-foreground">{entry.message}</div>
            </TableCell>
            <TableCell>{entry.channel ? channelTitle(entry.channel) : "No channel"}</TableCell>
            <TableCell>
              <div className="flex flex-col gap-1">
                <HistoryResultBadge result={entry.result} />
                {entry.error ? <span className="text-xs text-muted-foreground">{entry.error}</span> : null}
              </div>
            </TableCell>
          </TableRow>
        ))}
      </TableBody>
    </Table>
  );
}

function HistoryResultBadge({ result }: { result: AlertHistoryEntry["result"] }) {
  if (result === "sent") return <Badge tone="ok">Sent</Badge>;
  if (result === "failed") return <Badge tone="danger">Failed</Badge>;
  return <Badge tone="warn">Skipped</Badge>;
}

function StateBadge({ state, enabled }: { state?: AlertRule["state"]; enabled: boolean }) {
  if (!enabled) return <Badge>Disabled</Badge>;
  if (state === "firing") return <Badge tone="danger">● Firing</Badge>;
  if (state === "resolved") return <Badge tone="ok">Resolved</Badge>;
  return <Badge tone="ok">OK</Badge>;
}
