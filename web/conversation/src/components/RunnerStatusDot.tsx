import type { FleetRunner } from "../contracts/account.ts";
import { cn } from "../lib/utils.ts";

export type RunnerStatusDotTone = "success" | "warning" | "error" | "info" | "muted";

const TONE_CLASS: Record<RunnerStatusDotTone, string> = {
  success: "bg-success",
  warning: "bg-warning",
  error: "bg-error",
  info: "bg-info",
  muted: "bg-muted-foreground",
};

export function RunnerStatusDot({
  runner,
  status,
  label: labelOverride,
  className,
}: {
  readonly runner?: Pick<
    FleetRunner,
    "state" | "health" | "claim_refusal_reason"
  > & Partial<Pick<FleetRunner, "connection_health" | "update" | "problems">>;
  readonly status?: { readonly label: string; readonly tone: RunnerStatusDotTone };
  readonly label?: string;
  readonly className?: string;
}) {
  if (status) {
    return (
      <span
        role="img"
        aria-label={status.label}
        title={status.label}
        className={cn("inline-flex shrink-0 items-center", className)}
      >
        <span aria-hidden="true" className={cn("size-2 shrink-0 rounded-full", TONE_CLASS[status.tone])} />
      </span>
    );
  }
  const asleep = runner?.health === "asleep";
  const offline = !asleep && ["offline", "stale", "revoked", "expired"].includes(runner?.connection_health ?? runner?.health ?? "");
  const draining = runner?.state === "draining" || runner?.update?.status === "draining";
  const updating = runner?.update?.status === "applying";
  const failed =
    runner?.state === "failed" ||
    (runner?.state === "active" && runner.health === "failed");
  const attention =
    runner?.state === "active" &&
    (runner.health === "needs_attention" || !!runner.claim_refusal_reason || !!runner.problems?.length || runner.update?.status === "refused" || runner.update?.status === "uncertain");
  const healthy =
    runner?.state === "active" &&
    !attention &&
    !updating &&
    (runner.health === "healthy" || runner.health === "online");
  const computedLabel = asleep ? "Asleep" : offline ? "Offline" : draining ? "Draining" : failed
    ? "Failed"
    : runner?.state === "paused"
      ? "Paused"
      : updating
        ? "Updating"
        : attention
          ? "Needs attention"
          : healthy
            ? "Healthy"
            : "Offline";
  const label = labelOverride ?? computedLabel;
  return (
    <span
      role="img"
      aria-label={label}
      title={label}
      className={cn("inline-flex shrink-0 items-center", className)}
    >
      <span
        aria-hidden="true"
        className={cn(
          "size-2 shrink-0 rounded-full",
          asleep || offline ? "bg-muted-foreground" : draining ? "border-2 border-primary" : failed
            ? "bg-error"
            : attention || updating
              ? "bg-warning"
              : healthy
                ? "bg-success motion-safe:animate-status-pulse"
                : "bg-muted-foreground",
        )}
      />
    </span>
  );
}
