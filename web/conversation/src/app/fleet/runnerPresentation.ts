import type { RunnerStatusDotTone } from "../../components/RunnerStatusDot.tsx";
import type { FleetRunner, SpritePool } from "../../contracts/account.ts";

export const RUNNER_LIST_HEADER_GRID_CLASSNAME = "hidden grid-cols-[minmax(0,1.5fr)_minmax(0,1fr)_minmax(0,1.4fr)_minmax(0,1fr)_7rem] gap-4 border-b border-border/50 px-4 py-3 text-xs text-muted-foreground @[48rem]/runner-list:grid";
export const RUNNER_LIST_ROW_GRID_CLASSNAME = "grid min-w-0 grid-cols-[minmax(0,1fr)_auto] items-center gap-3 px-4 py-3 @[48rem]/runner-list:grid-cols-[minmax(0,1.5fr)_minmax(0,1fr)_minmax(0,1.4fr)_minmax(0,1fr)_7rem] @[48rem]/runner-list:gap-4";

export type SpritePoolMember = (typeof SpritePool.Type)["members"][number];

export type SpriteStatusBadgeVariant = "success" | "warning" | "secondary" | "info" | "error" | "outline";

export interface SpriteStatusBadge {
  readonly label: string;
  readonly variant: SpriteStatusBadgeVariant;
}

export function spriteBadgeDotTone(variant: SpriteStatusBadgeVariant): RunnerStatusDotTone {
  return variant === "success" || variant === "warning" || variant === "error" || variant === "info"
    ? variant
    : "muted";
}

export function runnerUpdateFailed(runner: FleetRunner): boolean {
  return runner.update?.status === "refused" || runner.update?.status === "uncertain";
}

export function spriteMemberNeedsAttention(member: SpritePoolMember): boolean {
  return member.status === "awaiting_login" || member.status === "awaiting_setup" || member.status === "unreachable";
}

export function runnerNeedsAttention(runner: FleetRunner, spriteMember?: SpritePoolMember): boolean {
  return runner.health === "needs_attention" || Boolean(runner.problems?.length) || runnerUpdateFailed(runner) || (spriteMember !== undefined && spriteMemberNeedsAttention(spriteMember));
}

export function isProviderSignInProblem(problem: NonNullable<FleetRunner["problems"]>[number]): boolean {
  return problem.code === "backend_missing" && (problem.check === "provider sign-in" || problem.message.trim().toLowerCase() === "not signed in");
}

export function isBackendPrerequisiteProblem(problem: NonNullable<FleetRunner["problems"]>[number]): boolean {
  return problem.code === "backend_missing" && problem.message.startsWith("The backend prerequisite ");
}

export function isBackendExecutableMissingProblem(problem: NonNullable<FleetRunner["problems"]>[number]): boolean {
  return (
    problem.code === "backend_missing" &&
    !isProviderSignInProblem(problem) &&
    !isBackendPrerequisiteProblem(problem)
  );
}

export function isCommitSigningProblem(problem: NonNullable<FleetRunner["problems"]>[number]): boolean {
  return problem.code === "settings_invalid" && problem.check === "commit_signing";
}

export function spriteStatusBadge(runner?: FleetRunner, member?: SpritePoolMember): SpriteStatusBadge {
  const status = member?.status;
  if (status === "awaiting_login") return { label: "Awaiting login", variant: "warning" };
  if (status === "awaiting_setup") return { label: "Awaiting setup", variant: "warning" };
  if (status === "provisioning") return { label: "Provisioning", variant: "info" };
  if (status === "unreachable") return { label: "Unreachable", variant: "error" };
  if (status === "draining") return { label: "Draining", variant: "warning" };
  if (status === "deleting") return { label: "Deleting", variant: "secondary" };

  if (runner) {
    if (runner.problems?.some(isProviderSignInProblem)) return { label: "Awaiting login", variant: "warning" };
    if (runner.state === "draining") return { label: "Draining", variant: "warning" };
    if (runner.state === "disabled") return { label: "Disabled", variant: "secondary" };
    if (runner.state === "paused") return { label: "Paused", variant: "secondary" };
    if (runner.state === "failed" || runner.health === "failed") return { label: "Failed", variant: "error" };
    if (runner.health === "needs_attention" || Boolean(runner.problems?.length) || Boolean(runner.claim_refusal_reason) || runnerUpdateFailed(runner)) {
      return { label: "Needs attention", variant: "warning" };
    }
  }

  if (status === "sleeping") return { label: "Sleeping", variant: "secondary" };
  if (status === "ready") return { label: runner?.connection_health === "online" ? "Online" : "Ready", variant: "success" };

  if (runner) {
    if (runner.health === "asleep") return { label: "Sleeping", variant: "secondary" };
    if (["offline", "stale", "revoked", "expired"].includes(runner.connection_health ?? "") || ["offline", "stale", "revoked", "expired"].includes(runner.health)) {
      return { label: "Offline", variant: "outline" };
    }
    if (runner.connection_health === "online") return { label: "Online", variant: "success" };
    if (runner.health === "healthy" || runner.health === "online" || runner.sprite?.status === "running") {
      return { label: "Online", variant: "success" };
    }
    return { label: "Needs attention", variant: "warning" };
  }

  if (member?.state === "provisioning") return { label: "Provisioning", variant: "info" };
  if (member?.state === "draining") return { label: "Draining", variant: "warning" };
  if (member?.state === "deleting") return { label: "Deleting", variant: "secondary" };
  if (member?.state === "active" || member?.state === "enrolled") {
    return member.runner_id === "" ? { label: "Provisioning", variant: "outline" } : { label: "Offline", variant: "outline" };
  }
  return { label: "Provisioning", variant: "outline" };
}

export function runnerProblemLabel(problem: NonNullable<FleetRunner["problems"]>[number]): string {
  if (isCommitSigningProblem(problem)) {
    return "Commit signing unavailable";
  }
  if (problem.code === "backend_missing") {
    if (isProviderSignInProblem(problem)) {
      return "Provider sign-in needed";
    }
    if (isBackendPrerequisiteProblem(problem)) {
      return "Backend prerequisite missing";
    }
    if (problem.check?.endsWith(" --version") || problem.message.toLowerCase().includes("missing from path")) {
      return "Provider CLI missing";
    }
    return "Provider sign-in or setup needed";
  }
  const labels: Record<string, string> = {
    backend_probe_failed: "Backend probe failed",
    host_service_unreachable: "Host service unavailable",
    keep_awake_failed: "Could not keep this runner awake",
    settings_rejected: "Runner settings rejected",
    version_unsupported: "Runner update needed",
    backend_probe_timeout: "Backend probe timed out",
    hub_connectivity_degraded: "Hub connectivity degraded",
    tier_unavailable: "Agent access unavailable",
    policy_mismatch: "Project policy needs approval",
    settings_invalid: "Runner configuration needs attention",
    checkout_missing: "Project checkout unavailable",
    platform_incompatible: "Incompatible OS or architecture",
    tool_missing: "Missing required tool",
  };
  return labels[problem.code] ?? "Runner needs attention";
}

export function runnerReason(runner: FleetRunner): string | undefined {
  if (runnerUpdateFailed(runner)) return "Update failed · reinstall needed";
  if (runner.claim_refusal_reason) return "Runner update needed";
  if (runner.problems?.length) return runnerProblemLabel(runner.problems[0]!);
  if (runner.state === "draining") return "Finishing running work";
  if (runner.state === "disabled") return "Disabled";
  if (runner.state === "paused") return "Paused";
  if (runner.health === "asleep") return "Asleep, wakes on new work";
  if (runner.health === "outside_hours") return "Outside hours";
  if (runner.connection_health === "offline" || ["offline", "stale", "revoked", "expired"].includes(runner.health)) return "Offline";
  if (runner.health !== "healthy" && runner.health !== "online") return "Needs attention";
  return undefined;
}

const SAFE_SHELL_TOKEN = /^[A-Za-z0-9_./:@%+=,-]+$/;
const RUNNER_LOGIN_MIN_VERSION = [0, 225, 0] as const;

function shellQuoteArg(value: string): string {
  return SAFE_SHELL_TOKEN.test(value) ? value : `'${value.replace(/'/g, "'\\''")}'`;
}

export function runnerSupportsLoginCommand(version?: string): boolean {
  const trimmed = version?.trim() ?? "";
  if (trimmed === "") return true;
  const match = /^v?(\d+)\.(\d+)\.(\d+)(?:[-+].*)?$/.exec(trimmed);
  if (!match) return true;
  const parts = [Number(match[1]), Number(match[2]), Number(match[3])] as const;
  for (let i = 0; i < 3; i++) {
    if (parts[i]! !== RUNNER_LOGIN_MIN_VERSION[i]!) {
      return parts[i]! > RUNNER_LOGIN_MIN_VERSION[i]!;
    }
  }
  return true;
}

export function antigravitySwitchAccountCommand(
  home?: string,
  options?: { readonly backendId?: string; readonly version?: string },
): string {
  const trimmed = home?.trim() ?? "";
  if (trimmed === "") return "";
  if (!runnerSupportsLoginCommand(options?.version)) {
    return `AGY_CLI_FORCE_FILE_TOKEN_STORAGE=1 HOME=${shellQuoteArg(trimmed)} agy`;
  }
  const backendId = options?.backendId?.trim() || "antigravity";
  return `detent hub runner login ${shellQuoteArg(backendId)} --switch`;
}
