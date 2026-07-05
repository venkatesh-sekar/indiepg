// Small presentational primitives reused across views. Kept in one file to keep
// the component tree shallow and the bundle lean.

import { useState, type ComponentProps, type ReactNode } from "react";
import {
  AlertCircleIcon,
  CheckCircle2Icon,
  InfoIcon,
  TriangleAlertIcon,
} from "lucide-react";
import { toast } from "sonner";
import { ApiError } from "@/api/client";
import { Badge as ShadcnBadge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import {
  InputGroup,
  InputGroupAddon,
  InputGroupButton,
  InputGroupInput,
} from "@/components/ui/input-group";
import { ScrollArea } from "@/components/ui/scroll-area";
import { Spinner as ShadcnSpinner } from "@/components/ui/spinner";
import {
  Alert,
  AlertDescription,
  AlertTitle,
} from "@/components/ui/alert";
import {
  Empty,
  EmptyContent,
  EmptyDescription,
  EmptyHeader,
  EmptyTitle,
} from "@/components/ui/empty";
import {
  Table,
  TableBody,
  TableCell,
  TableRow,
} from "@/components/ui/table";
import { cn } from "@/lib/utils";

// --- Badges ----------------------------------------------------------------

type BadgeTone = "neutral" | "ok" | "warn" | "danger" | "info" | "readonly";

/** Maps the panel's semantic tones onto the shadcn Badge variants. */
const toneVariant: Record<
  BadgeTone,
  "secondary" | "success" | "warning" | "destructive" | "info"
> = {
  neutral: "secondary",
  ok: "success",
  warn: "warning",
  danger: "destructive",
  info: "info",
  readonly: "info",
};

export function Badge({
  children,
  tone = "neutral",
}: {
  children: ReactNode;
  tone?: BadgeTone;
}) {
  return <ShadcnBadge variant={toneVariant[tone]}>{children}</ShadcnBadge>;
}

/** Prominent "read-only" affordance for the query box and read paths. */
export function ReadOnlyBadge() {
  return (
    <ShadcnBadge variant="info" title="This connection cannot modify data.">
      Read-only
    </ShadcnBadge>
  );
}

/** Maps a backup/result string to a colored badge. */
export function ResultBadge({ result }: { result: string }) {
  const r = result.toLowerCase();
  if (r === "ok" || r === "success" || r === "completed" || r === "pass") {
    return <Badge tone="ok">{result}</Badge>;
  }
  if (r === "running" || r === "pending" || r.includes("ing")) {
    return <Badge tone="info">{result}</Badge>;
  }
  if (r === "fail" || r === "failed" || r === "error") {
    return <Badge tone="danger">{result}</Badge>;
  }
  return <Badge>{result}</Badge>;
}

// --- Callouts --------------------------------------------------------------

/** Maps the panel's callout tones onto the shadcn Alert variants. */
const calloutVariant = {
  info: "info",
  warn: "warning",
  danger: "destructive",
  ok: "success",
} as const;

const calloutIcon = {
  info: InfoIcon,
  warn: TriangleAlertIcon,
  danger: AlertCircleIcon,
  ok: CheckCircle2Icon,
} as const;

export function Callout({
  tone = "info",
  title,
  children,
  ...props
}: {
  tone?: "info" | "warn" | "danger" | "ok";
  title?: ReactNode;
  children: ReactNode;
} & ComponentProps<typeof Alert>) {
  const Icon = calloutIcon[tone];
  return (
    <Alert variant={calloutVariant[tone]} {...props}>
      <Icon aria-hidden="true" />
      {title ? <AlertTitle>{title}</AlertTitle> : null}
      <AlertDescription>{children}</AlertDescription>
    </Alert>
  );
}

// --- States ----------------------------------------------------------------

export function Spinner({ label }: { label?: string }) {
  return (
    <div
      className="flex items-center gap-2.5 px-1 py-6 text-muted-foreground"
      role="status"
      aria-live="polite"
      aria-atomic="true"
    >
      {/* Decorative — the row's status role owns the announcement, so the
          icon's own role="status"/aria-label are suppressed to avoid a nested
          live region. (props spread last in the primitive, so this wins.) */}
      <ShadcnSpinner role="presentation" aria-hidden="true" />
      <span>{label ?? "Loading…"}</span>
    </div>
  );
}

export function EmptyState({
  title,
  hint,
  children,
}: {
  title: string;
  hint?: ReactNode;
  children?: ReactNode;
}) {
  return (
    <Empty>
      <EmptyHeader>
        <EmptyTitle>{title}</EmptyTitle>
        {hint ? <EmptyDescription>{hint}</EmptyDescription> : null}
      </EmptyHeader>
      {children ? <EmptyContent>{children}</EmptyContent> : null}
    </Empty>
  );
}

/**
 * Surfaced by a polling view when it still shows cached data but the most
 * recent background refresh FAILED. Without it, a poll that starts erroring
 * after the first successful load silently freezes the screen on stale data
 * (views gate ErrorNotice on `!data`), so a "Healthy" badge or live stats could
 * keep showing while the box is actually unreachable. Non-disruptive (warn,
 * keeps the data visible) but honest about the stall.
 */
export function StaleBanner({ error }: { error: ApiError | Error }) {
  const isApi = error instanceof ApiError;
  return (
    <Alert variant="warning">
      <TriangleAlertIcon aria-hidden="true" />
      <AlertTitle>Live updates paused</AlertTitle>
      <AlertDescription>
        Showing the last values received — the latest refresh failed: {error.message}
        {isApi && error.hint ? (
          <div className="mt-1.5 text-[13px] opacity-80">{error.hint}</div>
        ) : null}
      </AlertDescription>
    </Alert>
  );
}

/** Renders an ApiError in a friendly way, including its hint when present. */
export function ErrorNotice({ error }: { error: ApiError | Error }) {
  const isApi = error instanceof ApiError;
  return (
    <Alert variant="destructive">
      <AlertCircleIcon aria-hidden="true" />
      <AlertTitle>
        {isApi ? labelForCode(error.code) : "Something went wrong"}
      </AlertTitle>
      <AlertDescription>
        {error.message}
        {isApi && error.hint ? (
          <div className="mt-1.5 text-[13px] opacity-80">{error.hint}</div>
        ) : null}
      </AlertDescription>
    </Alert>
  );
}

function labelForCode(code: string): string {
  switch (code) {
    case "validation":
      return "Please check your input";
    case "safety":
      // Covers both a missing/mismatched typed confirmation and a rolled-back
      // restart, so "Operation blocked" reads correctly for both rather than
      // implying the user must type something more.
      return "Operation blocked";
    case "ownership":
      return "This resource is owned by another panel";
    case "not_found":
      return "Not found";
    case "conflict":
      return "Already exists";
    case "auth":
      return "Authentication required";
    case "locked":
      return "Temporarily locked";
    case "exec":
      return "A command failed";
    default:
      return "Something went wrong";
  }
}

// --- Page header -----------------------------------------------------------

export function PageHeader({
  title,
  description,
  actions,
}: {
  title: string;
  description?: ReactNode;
  actions?: ReactNode;
}) {
  return (
    <div className="flex items-start justify-between gap-4">
      <div>
        <h1 className="text-2xl font-semibold text-foreground">{title}</h1>
        {description ? (
          <p className="mt-1 max-w-[60ch] text-muted-foreground">{description}</p>
        ) : null}
      </div>
      {actions ? (
        <div className="flex shrink-0 flex-wrap justify-end gap-2">{actions}</div>
      ) : null}
    </div>
  );
}

// --- Key/value data --------------------------------------------------------

export function KeyValueTable({
  children,
  label,
}: {
  children: ReactNode;
  label: string;
}) {
  return (
    <Table aria-label={label}>
      <TableBody>{children}</TableBody>
    </Table>
  );
}

export function KeyValueRow({
  label,
  children,
}: {
  label: string;
  children: ReactNode;
}) {
  return (
    <TableRow>
      <TableCell className="text-muted-foreground">{label}</TableCell>
      <TableCell className="text-right font-medium">{children}</TableCell>
    </TableRow>
  );
}

// --- Code/output blocks ----------------------------------------------------

export function CodeBlock({
  value,
  copyValue = value,
  copyLabel = "Copy",
  copiedLabel = "Copied",
  className,
  preClassName,
  wrap = false,
}: {
  value: string;
  copyValue?: string;
  copyLabel?: string;
  copiedLabel?: string;
  className?: string;
  preClassName?: string;
  wrap?: boolean;
}) {
  const [copied, setCopied] = useState(false);

  const copy = async () => {
    try {
      if (!navigator.clipboard?.writeText) {
        throw new Error("clipboard unavailable");
      }
      await navigator.clipboard.writeText(copyValue);
      setCopied(true);
      window.setTimeout(() => setCopied(false), 1500);
    } catch {
      toast.error("Couldn't copy to the clipboard.");
    }
  };

  return (
    <div className={cn("relative", className)}>
      <Button
        type="button"
        variant="outline"
        size="sm"
        className="absolute right-2 top-2 h-7"
        onClick={copy}
      >
        {copied ? copiedLabel : copyLabel}
      </Button>
      <ScrollArea className="max-h-64 rounded-md border bg-muted/40">
        <pre
          className={cn(
            "p-3 pr-20 text-[13px] leading-relaxed text-foreground",
            wrap ? "whitespace-pre-wrap break-all" : "overflow-x-auto",
            preClassName,
          )}
        >
          {value}
        </pre>
      </ScrollArea>
    </div>
  );
}

// --- Secret reveal ---------------------------------------------------------

/**
 * Shows a generated secret once, hidden by default with reveal + copy. Used for
 * passwords and DSNs that the server returns a single time.
 */
export function SecretValue({ label, value }: { label: string; value: string }) {
  const [revealed, setRevealed] = useState(false);
  const [copied, setCopied] = useState(false);

  const copy = async () => {
    try {
      // navigator.clipboard is only defined in a secure context (HTTPS or
      // localhost). A self-hosted panel reached over plain http://<vps-ip> has
      // no clipboard API, so writeText throws. This SecretValue shows one-time,
      // shown-only-once credentials, so a silent failure could lose the secret
      // for good — surface it loudly and reveal the value so the operator can
      // still select and copy it by hand.
      if (!navigator.clipboard?.writeText) {
        throw new Error("clipboard unavailable");
      }
      await navigator.clipboard.writeText(value);
      setCopied(true);
      window.setTimeout(() => setCopied(false), 1500);
    } catch {
      setCopied(false);
      setRevealed(true);
      toast.error("Couldn't copy — the value is now revealed; select and copy it manually.");
    }
  };

  return (
    <div className="flex flex-col gap-1">
      <div className="text-sm font-medium">{label}</div>
      <InputGroup>
        <InputGroupInput
          readOnly
          aria-label={label}
          className="font-mono text-xs"
          value={revealed ? value : "•".repeat(Math.min(value.length, 24))}
        />
        <InputGroupAddon align="inline-end">
          <InputGroupButton
            type="button"
            variant="ghost"
            aria-pressed={revealed}
            onClick={() => setRevealed((r) => !r)}
          >
            {revealed ? "Hide" : "Reveal"}
          </InputGroupButton>
          <InputGroupButton type="button" variant="ghost" onClick={copy}>
            {copied ? "Copied" : "Copy"}
          </InputGroupButton>
        </InputGroupAddon>
      </InputGroup>
    </div>
  );
}
