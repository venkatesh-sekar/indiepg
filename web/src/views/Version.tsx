// Version: see the running PostgreSQL version, apply minor updates, run a gated
// major upgrade, and resolve the two-phase finalize/rollback that follows one.
//
// The flows are long-running operations that follow the same async pattern as
// backups/migration: a POST kicks the work off, then this page polls
// GET /api/pg/upgrade/status for live progress and to resume after a reload.
// While an operation is in flight — or a major upgrade is awaiting finalize —
// the panel refuses to start a second one (a single global lock, server-side).

import { useEffect, useRef, useState } from "react";
import { ApiError, api } from "@/api/client";
import { useAsync, usePolling } from "@/lib/hooks";
import { bytes } from "@/lib/format";
import { cn } from "@/lib/utils";
import { Modal } from "@/components/Modal";
import { toast } from "sonner";
import { Link } from "react-router-dom";
import { backupFreshness, RunningDuration } from "@/views/Backups";
import {
  Badge,
  Callout,
  CodeBlock,
  EmptyState,
  ErrorNotice,
  KeyValueRow,
  KeyValueTable,
  PageHeader,
  Spinner,
  StaleBanner,
} from "@/components/ui";
import { Button } from "@/components/ui/button";
import {
  Card,
  CardAction,
  CardContent,
  CardHeader,
  CardTitle,
} from "@/components/ui/card";
import { Input } from "@/components/ui/input";
import { Checkbox } from "@/components/ui/checkbox";
import { Spinner as InlineSpinner } from "@/components/ui/spinner";
import {
  Field,
  FieldDescription,
  FieldLabel,
} from "@/components/ui/field";
import type {
  BackupHistory,
  Check,
  CheckStatus,
  PendingFinalization,
  PGVersionInfo,
  PreflightResult,
  UpgradeOperation,
  UpgradeStatus,
} from "@/api/types";

const STATUS_POLL_MS = 3000;
const DISMISSED_FAILURE_KEY = "indiepg.dismissedFailedOp";

/** The short "16.2" form pulled from a full server_version string. */
function shortVersion(full: string): string {
  return full.split(" ")[0] || full;
}

export function Version() {
  const version = useAsync<PGVersionInfo>((s) => api.pgVersion(s), []);
  const status = usePolling<UpgradeStatus>((s) => api.upgradeStatus(s), STATUS_POLL_MS);

  const op = status.data?.operation ?? null;
  const running = op?.status === "running";
  // Prefer the live status feed for pending state; fall back to the version
  // snapshot so the banner still shows on first paint before status arrives.
  const pending = status.data
    ? status.data.pending_finalization
    : (version.data?.pending_finalization ?? null);

  const [wizardTarget, setWizardTarget] = useState<number | null>(null);
  const [minorOpen, setMinorOpen] = useState(false);
  // A failed op surfaces a dismissible banner so the stderr isn't lost in a toast.
  // The dismissal is keyed by the op's start time and remembered for the browser
  // session, so a banner you already dismissed doesn't reappear on every visit.
  const [dismissedFailure, setDismissedFailure] = useState<string | null>(
    () => sessionStorage.getItem(DISMISSED_FAILURE_KEY),
  );
  const dismissFailure = (startedAt: string) => {
    sessionStorage.setItem(DISMISSED_FAILURE_KEY, startedAt);
    setDismissedFailure(startedAt);
  };

  // When an operation finishes, refresh the version info (new running version,
  // cleared update offers) and drop the wizard. A one-shot toast confirms it.
  const prevRunning = useRef(false);
  const reloadVersion = version.reload;
  useEffect(() => {
    if (prevRunning.current && !running) {
      reloadVersion();
      setWizardTarget(null);
      if (op?.status === "success") toast.success(successMessage(op));
      else if (op?.status === "failed") toast.error(op.error || "The upgrade did not complete.");
    }
    prevRunning.current = running;
  }, [running, op, reloadVersion]);

  const refresh = () => {
    version.reload();
    status.reload();
  };

  const failedOp =
    !running && op?.status === "failed" && op.started_at !== dismissedFailure ? op : null;

  return (
    <div className="mx-auto flex max-w-[1100px] flex-col gap-5">
      <PageHeader
        title="Version"
        description="See the PostgreSQL version you're running, apply updates, and upgrade to a new major release — safely and reversibly."
      />

      {version.error && version.data ? <StaleBanner error={version.error} /> : null}

      {running && op ? (
        <UpgradeProgress op={op} />
      ) : wizardTarget !== null && version.data ? (
        <MajorUpgradeWizard
          target={wizardTarget}
          current={version.data.current.major}
          onCancel={() => setWizardTarget(null)}
          onStarted={refresh}
        />
      ) : version.loading && !version.data ? (
        <Spinner label="Reading the PostgreSQL version…" />
      ) : version.error && !version.data ? (
        <ErrorNotice error={version.error} />
      ) : version.data ? (
        <>
          {failedOp ? (
            <FailedOpBanner op={failedOp} onDismiss={() => dismissFailure(failedOp.started_at)} />
          ) : null}

          <RunningVersionCard info={version.data} />

          {pending ? (
            <PendingFinalizationBanner pending={pending} onChanged={refresh} />
          ) : (
            <>
              <MinorUpdateCard info={version.data} onUpgrade={() => setMinorOpen(true)} />
              <MajorUpgradeCard info={version.data} onUpgrade={(m) => setWizardTarget(m)} />
            </>
          )}
        </>
      ) : null}

      {minorOpen && version.data ? (
        <MinorUpgradeDialog
          info={version.data}
          onClose={() => setMinorOpen(false)}
          onStarted={() => {
            setMinorOpen(false);
            refresh();
          }}
        />
      ) : null}
    </div>
  );
}

// --- Running version --------------------------------------------------------

function RunningVersionCard({ info }: { info: PGVersionInfo }) {
  return (
    <Card>
      <CardHeader>
        <CardTitle>Running version</CardTitle>
      </CardHeader>
      <CardContent>
      <KeyValueTable label="PostgreSQL version">
        <KeyValueRow label="Status">
          {info.running ? (
            <Badge tone="ok">Running</Badge>
          ) : (
            <Badge tone="danger">Stopped</Badge>
          )}
        </KeyValueRow>
        <KeyValueRow label="Major version">{info.current.major || "—"}</KeyValueRow>
        <KeyValueRow label="Full version">
          <span className="font-mono text-sm">{info.current.full || "—"}</span>
        </KeyValueRow>
      </KeyValueTable>
      </CardContent>
    </Card>
  );
}

// --- Minor update -----------------------------------------------------------

function MinorUpdateCard({
  info,
  onUpgrade,
}: {
  info: PGVersionInfo;
  onUpgrade: () => void;
}) {
  const { minor } = info.available;
  return (
    <Card>
      <CardHeader>
        <CardTitle>Minor update</CardTitle>
      </CardHeader>
      <CardContent>
      {minor.available ? (
        <div className="flex flex-col gap-3">
          <p className="text-muted-foreground">
            A minor update is available. Minor updates are low-risk bug-and-security
            fixes — the on-disk format is unchanged, so it&apos;s an apt upgrade and a
            few-second restart.
          </p>
          <div className="flex items-center gap-3">
            <span className="font-mono text-lg font-semibold">
              {shortVersion(info.current.full)} <span aria-hidden="true">→</span>{" "}
              <span className="text-primary">{minor.target}</span>
            </span>
            <Badge tone="info">update available</Badge>
          </div>
          <Button className="self-start" onClick={onUpgrade}>
            Update to {minor.target}
          </Button>
        </div>
      ) : (
        <EmptyState
          title="Up to date"
          hint={`You're on the latest minor release for PostgreSQL ${info.current.major}.`}
        />
      )}
      </CardContent>
    </Card>
  );
}

// --- Major upgrade entry points ---------------------------------------------

function MajorUpgradeCard({
  info,
  onUpgrade,
}: {
  info: PGVersionInfo;
  onUpgrade: (major: number) => void;
}) {
  const majors = info.available.majors;
  return (
    <Card>
      <CardHeader>
        <CardTitle>Major upgrade</CardTitle>
      </CardHeader>
      <CardContent>
      {majors.length === 0 ? (
        <EmptyState
          title="On the latest major"
          hint={`PostgreSQL ${info.current.major} is the newest major the panel offers — nothing to upgrade to.`}
        />
      ) : (
        <div className="flex flex-col gap-3">
          <p className="text-muted-foreground">
            A major upgrade (e.g. {info.current.major} → {majors[0].major}) is gated behind
            pre-flight checks and a mandatory backup, and stays reversible — your old version is
            kept until you finalize (permanently delete it to free disk).
          </p>
          <div className="flex flex-wrap gap-2">
            {majors.map((m) => (
              <Button key={m.major} variant="outline" onClick={() => onUpgrade(m.major)}>
                Upgrade to {m.major}
                {m.default ? (
                  <Badge tone="ok">recommended</Badge>
                ) : null}
              </Button>
            ))}
          </div>
        </div>
      )}
      </CardContent>
    </Card>
  );
}

// --- Minor upgrade dialog ---------------------------------------------------

function MinorUpgradeDialog({
  info,
  onClose,
  onStarted,
}: {
  info: PGVersionInfo;
  onClose: () => void;
  onStarted: () => void;
}) {
  const history = useAsync<BackupHistory>(() => api.backupHistory(), []);
  const [backup, setBackup] = useState(true);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);

  const target = info.available.minor.target;

  const start = async () => {
    setBusy(true);
    setError(null);
    try {
      await api.upgradeMinor(backup);
      toast.success(backup ? "Backing up, then updating…" : "Minor update started.");
      onStarted();
    } catch (err) {
      setError(asApiError(err));
    } finally {
      setBusy(false);
    }
  };

  return (
    <Modal
      open
      title={`Update to ${target}?`}
      width="md"
      dismissible={!busy}
      onClose={onClose}
      footer={
        <>
          <Button type="button" variant="outline" onClick={onClose} disabled={busy}>
            Cancel
          </Button>
          <Button type="button" onClick={start} disabled={busy}>
            {busy ? (
              <>
                <InlineSpinner data-icon="inline-start" />
                Starting…
              </>
            ) : (
              `Update to ${target}`
            )}
          </Button>
        </>
      }
    >
      {error ? <ErrorNotice error={error} /> : null}
      <p className="text-muted-foreground">
        This upgrades PostgreSQL {info.current.major} from{" "}
        <strong>{shortVersion(info.current.full)}</strong> to <strong>{target}</strong> with
        apt, then restarts the service. The only downtime is the restart — a few seconds.
      </p>

      <BackupFreshnessNotice history={history} />

      <Field orientation="horizontal" className="mt-4">
        <Checkbox
          id="minor-backup"
          checked={backup}
          onCheckedChange={(c) => setBackup(c === true)}
          disabled={busy}
        />
        <FieldLabel htmlFor="minor-backup" className="font-normal">
          Take a fresh backup first (recommended)
        </FieldLabel>
      </Field>
    </Modal>
  );
}

/** A tailored stale-backup warning derived from the real backup history, reusing
 *  the Backups page's freshness classifier so the wording stays consistent. */
function BackupFreshnessNotice({
  history,
}: {
  history: { data: BackupHistory | null; loading: boolean };
}) {
  if (history.loading || !history.data) return null;
  const state = backupFreshness(history.data.backups);

  if (state.kind === "good") {
    return (
      <Callout tone="ok" title="You have a recent backup" className="mt-3">
        Your most recent backup succeeded. A minor update is low-risk, but keeping the
        box below ticked makes it bulletproof.
      </Callout>
    );
  }
  if (state.kind === "none") {
    return (
      <Callout tone="warn" title="No backup yet" className="mt-3">
        You haven&apos;t made a backup. Even though a minor update is low-risk, take one
        first — leave the box below ticked.
      </Callout>
    );
  }
  return (
    <Callout tone="warn" title="Your backup is stale" className="mt-3">
      Your most recent backup attempt failed or none has ever succeeded. Take a fresh
      one before updating — leave the box below ticked.
    </Callout>
  );
}

// --- Major upgrade wizard ---------------------------------------------------

function MajorUpgradeWizard({
  target,
  current,
  onCancel,
  onStarted,
}: {
  target: number;
  current: number;
  onCancel: () => void;
  onStarted: () => void;
}) {
  const pre = useAsync<PreflightResult>(() => api.preflightMajorUpgrade(target), [target]);
  const [ack, setAck] = useState(false);
  const [busy, setBusy] = useState(false);
  const [startErr, setStartErr] = useState<ApiError | null>(null);

  const blocked =
    !pre.data || pre.data.preview.blocking || pre.data.checks.some((c) => c.status === "fail");
  const failingChecks = (pre.data?.checks ?? [])
    .filter((c) => c.status === "fail")
    .map((c) => c.title);

  const start = async () => {
    setBusy(true);
    setStartErr(null);
    try {
      await api.startMajorUpgrade(target);
      toast.success(`Upgrading to PostgreSQL ${target}…`);
      onStarted();
    } catch (err) {
      setStartErr(asApiError(err));
    } finally {
      setBusy(false);
    }
  };

  return (
    <Card>
      <CardHeader>
        <CardTitle>Upgrade to PostgreSQL {target}</CardTitle>
        <CardAction>
          <Button variant="ghost" size="sm" onClick={onCancel} disabled={busy}>
            Cancel
          </Button>
        </CardAction>
      </CardHeader>
      <CardContent>
      <p className="text-muted-foreground">
        Moving from major <strong>{current}</strong> to <strong>{target}</strong>. The panel
        installs PostgreSQL {target} alongside your current version (safe and reversible) and runs
        the checks below. Your database itself hasn&apos;t been touched yet.
      </p>

      {pre.loading ? (
        <div className="mt-4">
          <Spinner label="Installing target packages and running pre-flight checks…" />
        </div>
      ) : pre.error ? (
        <div className="mt-4">
          <ErrorNotice error={pre.error} />
        </div>
      ) : pre.data ? (
        <div className="mt-4 flex flex-col gap-5">
          <CheckList checks={pre.data.checks} />
          <UpgradePreviewView result={pre.data} />

          {blocked ? (
            <Callout tone="danger" title="This upgrade is blocked">
              {failingChecks.length > 0
                ? `${failingChecks.length} ${
                    failingChecks.length === 1 ? "check needs" : "checks need"
                  } attention: ${failingChecks.join(", ")}. `
                : "One or more checks didn't pass. "}
              Fix the red items above, then re-open this upgrade to run the checks again.
            </Callout>
          ) : (
            <Callout tone="ok" title="A fresh backup is taken automatically">
              When you start, the panel first takes a mandatory backup before touching anything —
              you&apos;ll find it on the{" "}
              <Link to="/backups" className="underline">
                Backups page
              </Link>
              . Your old PostgreSQL {current} files are then kept (stopped, moved aside) so you can
              roll back during a verification window.
            </Callout>
          )}

          {startErr ? <ErrorNotice error={startErr} /> : null}

          {!blocked ? (
            <Field orientation="horizontal">
              <Checkbox
                id="major-ack"
                checked={ack}
                onCheckedChange={(c) => setAck(c === true)}
                disabled={busy}
              />
              <FieldLabel htmlFor="major-ack" className="font-normal">
                I understand: a backup is taken first, my database is offline while it upgrades
                (usually a few minutes — longer for large databases), and my old PostgreSQL{" "}
                {current} files are kept so I can roll back until I finalize.
              </FieldLabel>
            </Field>
          ) : null}

          <div className="flex gap-2">
            <Button variant="outline" onClick={onCancel} disabled={busy}>
              Cancel
            </Button>
            <Button onClick={start} disabled={blocked || !ack || busy}>
              {busy ? (
                <>
                  <InlineSpinner data-icon="inline-start" />
                  Starting…
                </>
              ) : (
                `Start upgrade to ${target}`
              )}
            </Button>
          </div>
        </div>
      ) : null}
      </CardContent>
    </Card>
  );
}

function CheckList({ checks }: { checks: Check[] }) {
  if (checks.length === 0) return null;
  return (
    <div className="flex flex-col gap-2">
      <h3 className="text-sm font-semibold text-muted-foreground">Pre-flight checks</h3>
      <ul className="flex flex-col gap-2">
        {checks.map((c) => (
          <li
            key={c.id}
            className="flex items-start gap-3 rounded-md border p-3"
          >
            <CheckBadge status={c.status} />
            <div className="flex flex-col gap-0.5">
              <span className="font-medium">{c.title}</span>
              <span className="text-sm text-muted-foreground">{c.message}</span>
              {c.remediation ? (
                <span className="text-sm text-foreground">
                  <strong>Fix:</strong> {c.remediation}
                </span>
              ) : null}
            </div>
          </li>
        ))}
      </ul>
    </div>
  );
}

function CheckBadge({ status }: { status: CheckStatus }) {
  switch (status) {
    case "pass":
      return <Badge tone="ok">✓ pass</Badge>;
    case "warn":
      return <Badge tone="warn">! warn</Badge>;
    case "fail":
      return <Badge tone="danger">✕ fail</Badge>;
  }
}

function UpgradePreviewView({ result }: { result: PreflightResult }) {
  const p = result.preview;
  const diskTight = p.disk_required_bytes > 0 && p.disk_required_bytes > p.disk_free_bytes;
  return (
    <div className="flex flex-col gap-2">
      <h3 className="text-sm font-semibold text-muted-foreground">What will happen</h3>
      <KeyValueTable label="Major upgrade preview">
        <KeyValueRow label="Upgrade">
          PostgreSQL {p.from_major} <span aria-hidden="true">→</span> {p.to_major}
        </KeyValueRow>
        <KeyValueRow label="Disk required">
          <span className={cn(diskTight && "text-destructive")}>
            {bytes(p.disk_required_bytes)}
          </span>
        </KeyValueRow>
        <KeyValueRow label="Disk free">{bytes(p.disk_free_bytes)}</KeyValueRow>
        <KeyValueRow label="Extensions carried over">
          {p.extensions.length > 0 ? (
            <span className="flex flex-wrap justify-end gap-1">
              {p.extensions.map((e) => (
                <Badge key={e} tone="neutral">
                  {e}
                </Badge>
              ))}
            </span>
          ) : (
            "none"
          )}
        </KeyValueRow>
      </KeyValueTable>
      <ul className="flex list-disc flex-col gap-1.5 pl-5 text-sm text-muted-foreground">
        <li>
          <strong>Downtime:</strong> your database is offline only while it upgrades — usually a
          few minutes for small databases, longer for large ones. During that window your app&apos;s
          connections are refused, so consider pausing it or showing a maintenance page.
        </li>
        <li>
          <strong>No app changes:</strong> your connection details don&apos;t change — same host,
          same port 5432, same passwords. Your app needs no edits.
        </li>
        <li>
          <strong>Reversible:</strong> your old PostgreSQL {p.from_major} files are kept (stopped,
          moved aside) so you can roll back until you finalize.
        </li>
        <li>
          <strong>Briefly slower at first:</strong> right after upgrading, the database may be a
          little slow while it rebuilds its query statistics — this is normal and clears on its own.
        </li>
      </ul>
    </div>
  );
}

// --- Live operation progress ------------------------------------------------

const KIND_TITLES: Record<UpgradeOperation["kind"], string> = {
  minor: "Applying minor update",
  major: "Major upgrade in progress",
  finalize: "Finalizing upgrade",
  rollback: "Rolling back",
};

function UpgradeProgress({ op }: { op: UpgradeOperation }) {
  return (
    <Card>
      <CardHeader>
        <CardTitle>{KIND_TITLES[op.kind] ?? "Upgrade in progress"}</CardTitle>
      </CardHeader>
      <CardContent>
      <div className="flex flex-col gap-3">
        <div className="flex items-center justify-between gap-3">
          <Spinner label={op.phase || "Working…"} />
          <RunningDuration startedAt={op.started_at} />
        </div>
        <p className="text-sm text-muted-foreground">
          This continues even if you leave the page — come back here any time to check on it.
          {op.kind === "major"
            ? " Large databases can take several minutes. Don't stop PostgreSQL or reboot the server while this runs."
            : null}
        </p>
        {(op.log?.length ?? 0) > 0 ? <OpLog log={op.log ?? []} /> : null}
      </div>
      </CardContent>
    </Card>
  );
}

function FailedOpBanner({ op, onDismiss }: { op: UpgradeOperation; onDismiss: () => void }) {
  return (
    <Callout tone="danger" title={`${KIND_TITLES[op.kind] ?? "Upgrade"} failed`}>
      <p>{op.error || "The operation did not complete."}</p>
      <p className="mt-1 text-sm">
        Nothing was deleted — your data and your old PostgreSQL version are intact. Review the
        output below, resolve the cause, and try again. If a major upgrade left the new version in
        a bad state, a rollback option appears below the failure once the old version is ready.
      </p>
      {(op.log?.length ?? 0) > 0 ? <OpLog log={op.log ?? []} /> : null}
      <Button variant="outline" size="sm" className="mt-2" onClick={onDismiss}>
        Dismiss
      </Button>
    </Callout>
  );
}

function OpLog({ log }: { log: string[] }) {
  return <CodeBlock value={log.join("\n")} className="mt-2" copyLabel="Copy log" />;
}

// --- Pending finalization (shared with the dashboard) -----------------------

/**
 * The persistent banner shown after a major upgrade lands: live on the new
 * major, the old cluster stopped and ready as a rollback. Offers Finalize
 * (reclaim the old cluster's disk, behind a type-the-old-version guard) and
 * Roll back (loudly warned: it discards any writes made since the upgrade).
 * Used on both the Version panel and the dashboard.
 */
export function PendingFinalizationBanner({
  pending,
  onChanged,
}: {
  pending: PendingFinalization;
  onChanged: () => void;
}) {
  const [finalizeOpen, setFinalizeOpen] = useState(false);
  const [rollbackOpen, setRollbackOpen] = useState(false);

  return (
    <Callout
      tone="info"
      title={`Upgraded to PostgreSQL ${pending.to_major} — verify your app, then reclaim space`}
    >
      <p>
        You&apos;re now running PostgreSQL {pending.to_major}, and your connection details are
        unchanged (same host, port 5432, and passwords). Your old PostgreSQL {pending.from_major}{" "}
        files are kept (stopped) as a one-click rollback for now, using{" "}
        <strong>{bytes(pending.reclaimable_bytes)}</strong> of disk. There&apos;s no deadline —
        take your time. Once you&apos;ve confirmed your app works, finalize (permanently delete the
        old version to free that space) — or roll back if something&apos;s wrong.
      </p>
      <p className="mt-1 text-sm text-muted-foreground">
        If the database feels a little slow right now, that&apos;s normal while it rebuilds its
        query statistics — it clears on its own.
      </p>
      <div className="mt-3 flex flex-wrap gap-2">
        <Button variant="destructive" onClick={() => setFinalizeOpen(true)}>
          Finalize (reclaim {bytes(pending.reclaimable_bytes)})
        </Button>
        <Button
          variant="outline"
          className="text-destructive hover:text-destructive"
          onClick={() => setRollbackOpen(true)}
        >
          Roll back to {pending.from_major}
        </Button>
      </div>

      {finalizeOpen ? (
        <FinalizeDialog
          pending={pending}
          onClose={() => setFinalizeOpen(false)}
          onDone={() => {
            setFinalizeOpen(false);
            onChanged();
          }}
        />
      ) : null}
      {rollbackOpen ? (
        <RollbackDialog
          pending={pending}
          onClose={() => setRollbackOpen(false)}
          onDone={() => {
            setRollbackOpen(false);
            onChanged();
          }}
        />
      ) : null}
    </Callout>
  );
}

function FinalizeDialog({
  pending,
  onClose,
  onDone,
}: {
  pending: PendingFinalization;
  onClose: () => void;
  onDone: () => void;
}) {
  const [typed, setTyped] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);

  const expected = String(pending.from_major);
  const matches = typed.trim() === expected;

  const finalize = async () => {
    setBusy(true);
    setError(null);
    try {
      await api.finalizeUpgrade(pending.from_major);
      toast.success("Finalizing — reclaiming the old cluster's disk.");
      onDone();
    } catch (err) {
      setError(asApiError(err));
    } finally {
      setBusy(false);
    }
  };

  return (
    <Modal
      open
      title="Finalize the upgrade?"
      tone="danger"
      width="md"
      dismissible={!busy}
      onClose={onClose}
      footer={
        <>
          <Button type="button" variant="outline" onClick={onClose} disabled={busy}>
            Cancel
          </Button>
          <Button
            type="button"
            variant="destructive"
            onClick={finalize}
            disabled={busy || !matches}
          >
            {busy ? (
              <>
                <InlineSpinner data-icon="inline-start" />
                Finalizing…
              </>
            ) : (
              "Finalize & reclaim space"
            )}
          </Button>
        </>
      }
    >
      {error ? <ErrorNotice error={error} /> : null}
      <Callout tone="danger" title="This is the point of no return">
        Finalizing permanently deletes your old PostgreSQL {pending.from_major} files and frees{" "}
        <strong>{bytes(pending.reclaimable_bytes)}</strong>. After this you{" "}
        <strong>cannot roll back</strong>. Only finalize once you&apos;ve verified your app on
        PostgreSQL {pending.to_major}. Your pgBackRest backups are unaffected — this only removes
        the instant one-click rollback.
      </Callout>
      <Field className="mt-4" data-invalid={typed.length > 0 && !matches}>
        <FieldLabel htmlFor="finalize-confirm">
          Type <code>{expected}</code> (the old major) to confirm
        </FieldLabel>
        <Input
          id="finalize-confirm"
          type="text"
          autoComplete="off"
          autoCorrect="off"
          spellCheck={false}
          inputMode="numeric"
          value={typed}
          placeholder={expected}
          aria-invalid={typed.length > 0 && !matches}
          onChange={(e) => setTyped(e.target.value)}
        />
        <FieldDescription>This guards against an accidental, irreversible drop.</FieldDescription>
      </Field>
    </Modal>
  );
}

function RollbackDialog({
  pending,
  onClose,
  onDone,
}: {
  pending: PendingFinalization;
  onClose: () => void;
  onDone: () => void;
}) {
  const [typed, setTyped] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);

  // Rollback permanently discards writes, so it gets the same type-to-confirm
  // guard as finalize: type the version you're abandoning (the new major).
  const expected = String(pending.to_major);
  const matches = typed.trim() === expected;

  const rollback = async () => {
    setBusy(true);
    setError(null);
    try {
      await api.rollbackUpgrade(pending.to_major);
      toast.success(`Rolling back to PostgreSQL ${pending.from_major}…`);
      onDone();
    } catch (err) {
      setError(asApiError(err));
    } finally {
      setBusy(false);
    }
  };

  return (
    <Modal
      open
      title={`Roll back to PostgreSQL ${pending.from_major}?`}
      tone="danger"
      width="md"
      dismissible={!busy}
      onClose={onClose}
      footer={
        <>
          <Button type="button" variant="outline" onClick={onClose} disabled={busy}>
            Cancel
          </Button>
          <Button
            type="button"
            variant="destructive"
            onClick={rollback}
            disabled={busy || !matches}
          >
            {busy ? (
              <>
                <InlineSpinner data-icon="inline-start" />
                Rolling back…
              </>
            ) : (
              `Roll back to ${pending.from_major}`
            )}
          </Button>
        </>
      }
    >
      {error ? <ErrorNotice error={error} /> : null}
      <Callout tone="danger" title="Any writes since the upgrade will be LOST">
        Rolling back returns you to your old PostgreSQL {pending.from_major} exactly as it was at
        the moment of the upgrade. <strong>Every change written to PostgreSQL {pending.to_major}{" "}
        since then — new rows, edits, deletes — is discarded and cannot be recovered.</strong> If
        your app has been live on the new version, do not roll back without understanding this.
      </Callout>
      <Field className="mt-4" data-invalid={typed.length > 0 && !matches}>
        <FieldLabel htmlFor="rollback-confirm">
          Type <code>{expected}</code> (the version you&apos;re abandoning) to confirm you accept
          losing those writes
        </FieldLabel>
        <Input
          id="rollback-confirm"
          type="text"
          autoComplete="off"
          autoCorrect="off"
          spellCheck={false}
          inputMode="numeric"
          value={typed}
          placeholder={expected}
          aria-invalid={typed.length > 0 && !matches}
          onChange={(e) => setTyped(e.target.value)}
        />
        <FieldDescription>
          This is permanent data loss — the typed confirmation guards against an accidental
          rollback.
        </FieldDescription>
      </Field>
    </Modal>
  );
}

// --- Dashboard wrapper ------------------------------------------------------

/**
 * Self-fetching upgrade banner for the dashboard. Polls the upgrade status so it
 * updates live without a page reload: while an upgrade runs it shows a compact
 * in-flight pointer (so a user on any page knows a critical operation is active),
 * and once one awaits finalize it shows the shared pending-finalization banner.
 */
export function DashboardUpgradeBanner() {
  const status = usePolling<UpgradeStatus>((s) => api.upgradeStatus(s), STATUS_POLL_MS);
  const op = status.data?.operation ?? null;
  const pending = status.data?.pending_finalization ?? null;

  if (op?.status === "running") {
    return (
      <Callout tone="info" title="A PostgreSQL upgrade is in progress">
        {KIND_TITLES[op.kind] ?? "An upgrade"} is running ({op.phase || "working…"}).{" "}
        <Link to="/version" className="underline">
          Watch it on the Version page
        </Link>
        .
      </Callout>
    );
  }
  if (pending) {
    return <PendingFinalizationBanner pending={pending} onChanged={status.reload} />;
  }
  return null;
}

// --- helpers ----------------------------------------------------------------

function successMessage(op: UpgradeOperation): string {
  switch (op.kind) {
    case "minor":
      return "PostgreSQL updated.";
    case "major":
      return `Upgraded to PostgreSQL ${op.target_major}. Verify your app, then finalize.`;
    case "finalize":
      return "Finalized — the old cluster's disk has been reclaimed.";
    case "rollback":
      return `Rolled back to PostgreSQL ${op.from_major ?? "the previous major"}.`;
  }
}

function asApiError(err: unknown): ApiError {
  return err instanceof ApiError ? err : new ApiError(0, { code: "internal", message: String(err) });
}
