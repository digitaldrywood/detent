import { ChevronDownIcon } from "lucide-react";
import React from "react";

import { Badge } from "../../components/ui/badge.tsx";
import { Popover, PopoverPopup, PopoverTrigger } from "../../components/ui/popover.tsx";
import type { FleetRunner, SpritePool } from "../../contracts/account.ts";
import { CopyableCommand, shellArgument } from "./EnrollRunner.tsx";
import {
  isBackendExecutableMissingProblem,
  isBackendPrerequisiteProblem,
  isCommitSigningProblem,
  isProviderSignInProblem,
  runnerUpdateFailed,
  type SpritePoolMember,
  type SpriteStatusBadgeVariant,
} from "./runnerPresentation.ts";

export const SPRITE_SIGNING_ISSUE_URL =
  "https://cloud.detent.build/drywood-creek-consulting/detent/issues/2001";
export const SPRITE_GITHUB_LOGIN_COMMAND =
  "gh auth login --hostname github.com --git-protocol https";
export const SPRITE_GITHUB_SETUP_GIT_COMMAND = "gh auth setup-git";

export interface SpriteSetupCommand {
  readonly id: string;
  readonly category: "provider" | "github";
  readonly label: string;
  readonly command: string;
  readonly detail?: string;
}

export interface SpriteSetupPlan {
  readonly name: string;
  readonly organization?: string;
  readonly consoleCommand?: string;
  readonly insideSpriteCommands: readonly SpriteSetupCommand[];
  readonly needsCommitSigning: boolean;
  readonly commitSigningHint?: string;
}

export function spriteConsoleCommand(name: string, organization?: string): string | undefined {
  const trimmedOrganization = organization?.trim() ?? "";
  if (!trimmedOrganization) return undefined;
  return `sprite console -o ${shellArgument(trimmedOrganization)} -s ${shellArgument(name)}`;
}

const RECONCILED_SPRITE_MEMBER_STATUSES = new Set([
  "awaiting_login",
  "awaiting_setup",
  "ready",
  "sleeping",
]);

const READY_SPRITE_MEMBER_STATUSES = new Set(["ready", "sleeping"]);

function hasReconciledMemberReadiness(spriteMember?: SpritePoolMember): boolean {
  return Boolean(spriteMember?.status && RECONCILED_SPRITE_MEMBER_STATUSES.has(spriteMember.status));
}

function isReadyForScopedProject(
  projectId: string | undefined,
  spriteMember?: SpritePoolMember,
): boolean {
  return Boolean(
    projectId &&
      spriteMember?.status &&
      READY_SPRITE_MEMBER_STATUSES.has(spriteMember.status) &&
      spriteMember.allocation_project_id &&
      spriteMember.allocation_project_id === projectId,
  );
}

function matchesSpriteMemberScope(
  projectId: string | undefined,
  spriteMember?: SpritePoolMember,
): boolean {
  const memberProjectId = spriteMember?.allocation_project_id;
  if (!memberProjectId || !projectId) return true;
  return projectId === memberProjectId;
}

function normalizeProviderBackendKey(value: string | undefined): string | undefined {
  const trimmed = value?.trim().toLowerCase() ?? "";
  if (!trimmed) return undefined;
  const basename = trimmed.split("/").pop() ?? trimmed;
  if (basename === "codex") return "codex";
  if (basename === "claude" || basename === "claude-code" || basename === "claude_code") return "claude";
  if (basename === "agy" || basename === "antigravity") return "antigravity";
  return basename;
}

function providerBackendKeyFromCommand(command: string | undefined): string | undefined {
  const trimmed = command?.trim() ?? "";
  if (!trimmed) return undefined;
  const tokens = trimmed.match(/(?:'[^']*'|"[^"]*"|\S)+/g) ?? [];
  for (const token of tokens) {
    if (/^[A-Za-z_][A-Za-z0-9_]*=/.test(token)) continue;
    const unquoted = token.replace(/^['"]|['"]$/g, "");
    return normalizeProviderBackendKey(unquoted);
  }
  return undefined;
}

function providerBackendKeyFromProblem(
  problem: NonNullable<FleetRunner["problems"]>[number],
): string | undefined {
  const check = problem.check?.trim() ?? "";
  if (check.endsWith(" --version")) {
    const command = check.slice(0, -(" --version".length)).trim();
    const fromCheck = providerBackendKeyFromCommand(command);
    if (fromCheck) return fromCheck;
  }
  return normalizeProviderBackendKey(problem.subject);
}

export function filterReconciledSpriteProblems(
  problems: FleetRunner["problems"],
  spriteMember?: SpritePoolMember,
): NonNullable<FleetRunner["problems"]> {
  if (!problems?.length) return [];
  if (!hasReconciledMemberReadiness(spriteMember)) return [...problems];
  const waitingFor = spriteMember?.waiting_for ?? [];
  const activeProviderCommands = new Set(
    waitingFor
      .filter((step) => step.check === "provider" && step.command)
      .map((step) => step.command),
  );
  const presentProviderBackends = new Set(
    waitingFor
      .filter((step) => step.check === "provider" && step.command)
      .map((step) => providerBackendKeyFromCommand(step.command))
      .filter((key): key is string => Boolean(key)),
  );
  const needsCommitSigning = waitingFor.some((step) => step.check === "commit_signing");
  return problems.filter((problem) => {
    if (!matchesSpriteMemberScope(problem.project_id, spriteMember)) return true;
    if (isProviderSignInProblem(problem)) {
      return Boolean(problem.fix_command && activeProviderCommands.has(problem.fix_command));
    }
    if (isBackendExecutableMissingProblem(problem)) {
      if (isReadyForScopedProject(problem.project_id, spriteMember)) return false;
      const backendKey = providerBackendKeyFromProblem(problem);
      return !(backendKey && presentProviderBackends.has(backendKey));
    }
    if (isCommitSigningProblem(problem)) {
      return needsCommitSigning;
    }
    return true;
  });
}

function isClearedScopedGitHubCheckout(
  projectId: string,
  checkout: NonNullable<FleetRunner["project_checkouts"]>[string],
  spriteMember?: SpritePoolMember,
): boolean {
  if (!hasReconciledMemberReadiness(spriteMember)) return false;
  if ((spriteMember?.waiting_for ?? []).some((step) => step.check === "github")) return false;
  return (
    (checkout.status === "missing" || checkout.status === "setup_failed") &&
    Boolean(checkout.fix_command?.includes("gh auth")) &&
    matchesSpriteMemberScope(projectId, spriteMember)
  );
}

export function reconcileSpriteProjectCheckouts(
  projectCheckouts: FleetRunner["project_checkouts"],
  spriteMember?: SpritePoolMember,
): { readonly projectCheckouts: FleetRunner["project_checkouts"]; readonly changed: boolean } {
  if (!projectCheckouts || !hasReconciledMemberReadiness(spriteMember)) {
    return { projectCheckouts, changed: false };
  }
  let changed = false;
  const next: Record<string, NonNullable<FleetRunner["project_checkouts"]>[string]> = {};
  for (const [projectId, checkout] of Object.entries(projectCheckouts)) {
    if (isClearedScopedGitHubCheckout(projectId, checkout, spriteMember)) {
      next[projectId] = isReadyForScopedProject(projectId, spriteMember)
        ? { status: "ready" }
        : {
            status: checkout.status,
            ...(checkout.message !== undefined ? { message: checkout.message } : {}),
          };
      changed = true;
    } else {
      next[projectId] = checkout;
    }
  }
  return { projectCheckouts: changed ? next : projectCheckouts, changed };
}

export function reconcileSpriteRunner(
  runner: FleetRunner,
  spriteMember?: SpritePoolMember,
): FleetRunner {
  if (!hasReconciledMemberReadiness(spriteMember)) return runner;
  const reconciledProblems = filterReconciledSpriteProblems(runner.problems, spriteMember);
  const droppedProblems = (runner.problems?.length ?? 0) > reconciledProblems.length;
  const { projectCheckouts: reconciledProjectCheckouts, changed: clearedCheckouts } =
    reconcileSpriteProjectCheckouts(runner.project_checkouts, spriteMember);
  const droppedSetupState = droppedProblems || clearedCheckouts;
  const hasWaitingSteps = (spriteMember?.waiting_for?.length ?? 0) > 0;
  const remainingSetupPlan = spriteSetupPlanFromRunner(runner, spriteMember);
  const shouldClearNeedsAttentionHealth =
    droppedSetupState &&
    runner.health === "needs_attention" &&
    spriteMember?.status === "ready" &&
    !hasWaitingSteps &&
    reconciledProblems.length === 0 &&
    !remainingSetupPlan &&
    !runner.claim_refusal_reason &&
    !runnerUpdateFailed(runner) &&
    !runner.sprite?.wake_failed &&
    runner.sprite?.can_wake !== false;

  if (!droppedProblems && !clearedCheckouts && !shouldClearNeedsAttentionHealth) return runner;

  return {
    ...runner,
    problems: reconciledProblems,
    ...(clearedCheckouts ? { project_checkouts: reconciledProjectCheckouts } : {}),
    ...(shouldClearNeedsAttentionHealth
      ? {
          health: runner.connection_health === "online" ? "online" : "healthy",
        }
      : {}),
  };
}

function spriteSetupCommandFromWaitingStep(
  step: { readonly check: string; readonly command: string },
  idPrefix = "",
): SpriteSetupCommand {
  const id = idPrefix ? `${idPrefix}:${step.check}:${step.command}` : `${step.check}:${step.command}`;
  if (step.check === "github") {
    return {
      id,
      category: "github",
      label: "GitHub",
      command: step.command,
    };
  }
  if (step.check === "provider_cli") {
    return {
      id,
      category: "provider",
      label: "Provider CLI missing",
      command: step.command,
      detail: "Executable missing on this Sprite — install the CLI instead of signing in.",
    };
  }
  return {
    id,
    category: "provider",
    label: "Provider sign-in",
    command: step.command,
  };
}

export function spriteSetupPlanFromRunner(
  runner: FleetRunner,
  spriteMember?: SpritePoolMember,
): SpriteSetupPlan | null {
  const name = runner.sprite?.name || spriteMember?.name;
  if (!name) return null;
  const commands: SpriteSetupCommand[] = [];
  const seen = new Set<string>();
  const addCommand = (entry: SpriteSetupCommand): void => {
    if (!entry.command || seen.has(entry.command)) return;
    seen.add(entry.command);
    commands.push(entry);
  };

  let needsGitHub = false;
  let needsCommitSigning = false;
  let commitSigningHint: string | undefined;

  for (const problem of filterReconciledSpriteProblems(runner.problems, spriteMember)) {
    if (isProviderSignInProblem(problem) && problem.fix_command) {
      addCommand({
        id: `provider:${problem.subject ?? ""}:${problem.fix_command}`,
        category: "provider",
        label: problem.subject ? `Provider sign-in (${problem.subject})` : "Provider sign-in",
        command: problem.fix_command,
      });
      continue;
    }
    if (isBackendPrerequisiteProblem(problem) && problem.fix_command) {
      addCommand({
        id: `prerequisite:${problem.subject ?? ""}:${problem.fix_command}`,
        category: "provider",
        label: problem.subject ? `Backend prerequisite missing (${problem.subject})` : "Backend prerequisite missing",
        command: problem.fix_command,
        detail: problem.message,
      });
      continue;
    }
    if (problem.code === "backend_missing" && problem.fix_command) {
      addCommand({
        id: `provider-cli:${problem.subject ?? ""}:${problem.fix_command}`,
        category: "provider",
        label: problem.subject ? `Provider CLI missing (${problem.subject})` : "Provider CLI missing",
        command: problem.fix_command,
        detail: "Executable missing on this Sprite — install the CLI instead of signing in.",
      });
      continue;
    }
    if (isCommitSigningProblem(problem)) {
      needsCommitSigning = true;
      commitSigningHint = problem.fix_hint || commitSigningHint;
    }
  }

  const reconciled = hasReconciledMemberReadiness(spriteMember);
  for (const [projectId, checkout] of Object.entries(runner.project_checkouts ?? {})) {
    if ((checkout.status === "missing" || checkout.status === "setup_failed") && checkout.fix_command?.includes("gh auth")) {
      if (reconciled && matchesSpriteMemberScope(projectId, spriteMember)) {
        continue;
      }
      needsGitHub = true;
    }
  }

  if (needsGitHub) {
    addCommand({
      id: "github:login",
      category: "github",
      label: "GitHub authentication",
      command: SPRITE_GITHUB_LOGIN_COMMAND,
    });
    addCommand({
      id: "github:setup-git",
      category: "github",
      label: "GitHub Git credential helper",
      command: SPRITE_GITHUB_SETUP_GIT_COMMAND,
    });
  }

  for (const step of spriteMember?.waiting_for ?? []) {
    if (step.check === "commit_signing") {
      needsCommitSigning = true;
      continue;
    }
    addCommand(spriteSetupCommandFromWaitingStep(step, "member"));
  }

  if (commands.length === 0 && !needsCommitSigning) return null;

  const organization = runner.sprite?.organization || spriteMember?.organization || undefined;
  const consoleCommand = spriteConsoleCommand(name, organization);
  return {
    name,
    ...(organization ? { organization } : {}),
    ...(consoleCommand ? { consoleCommand } : {}),
    insideSpriteCommands: commands,
    needsCommitSigning,
    ...(commitSigningHint ? { commitSigningHint } : {}),
  };
}

export function spriteSetupPlanFromPoolMember(
  member: typeof SpritePool.Type["members"][number],
  fallbackOrganization?: string,
): SpriteSetupPlan | null {
  if (!member.waiting_for?.length) return null;
  const organization = member.organization || fallbackOrganization;
  const commands: SpriteSetupCommand[] = [];
  const seen = new Set<string>();
  let needsCommitSigning = false;

  for (const step of member.waiting_for) {
    if (step.check === "commit_signing") {
      needsCommitSigning = true;
      continue;
    }
    if (!step.command || seen.has(step.command)) continue;
    seen.add(step.command);
    commands.push(spriteSetupCommandFromWaitingStep(step));
  }

  if (commands.length === 0 && !needsCommitSigning) return null;

  const consoleCommand = spriteConsoleCommand(member.name, organization);
  return {
    name: member.name,
    ...(organization ? { organization } : {}),
    ...(consoleCommand ? { consoleCommand } : {}),
    insideSpriteCommands: commands,
    needsCommitSigning,
  };
}

export function SpriteSetupActions({
  plan,
  compact = false,
}: {
  readonly plan: SpriteSetupPlan;
  readonly compact?: boolean;
}): React.ReactElement {
  return (
    <div data-testid="sprite-setup-actions" className={compact ? "space-y-3 text-xs" : "space-y-3 rounded-lg border border-border/60 bg-card/40 p-3 text-xs"}>
      <div className="space-y-1.5">
        <p className="font-medium text-foreground">Run on your Mac</p>
        {plan.consoleCommand ? (
          <>
            <p className="text-muted-foreground">Open this Sprite’s console:</p>
            <CopyableCommand value={plan.consoleCommand} label={`console command for ${plan.name}`} />
          </>
        ) : (
          <p data-testid="sprite-console-org-unresolved" className="text-muted-foreground">
            Fly organization is not resolved yet for {plan.name}; set or verify the Sprites organization token before opening its console.
          </p>
        )}
      </div>
      <div className="space-y-2">
        <p className="font-medium text-foreground">Run inside the Sprite</p>
        {plan.insideSpriteCommands.map((step) => (
          <div key={step.id} className="space-y-1">
            <p className="text-muted-foreground">{step.label}</p>
            {step.detail ? <p className="text-muted-foreground">{step.detail}</p> : null}
            <CopyableCommand value={step.command} label={`${step.label} for ${plan.name}`} />
          </div>
        ))}
        {plan.needsCommitSigning ? (
          <div data-testid="sprite-commit-signing-guidance" className="space-y-1.5 rounded-md border border-warning/30 bg-warning/8 p-2.5">
            <p className="font-medium text-foreground">Commit signing unavailable</p>
            {plan.commitSigningHint ? (
              <p className="text-muted-foreground">{plan.commitSigningHint}</p>
            ) : null}
            <p className="text-muted-foreground">
              Managed signing setup is not yet available. Keep a dedicated signing identity for this Sprite.{" "}
              <a
                className="text-primary underline underline-offset-2"
                href={SPRITE_SIGNING_ISSUE_URL}
                rel="noreferrer"
                target="_blank"
              >
                Track signing setup (#2001)
              </a>
            </p>
          </div>
        ) : null}
      </div>
    </div>
  );
}

export function SpriteAttentionBadge({
  runner,
  spriteMember,
  label = "Needs attention",
  variant = "warning",
}: {
  readonly runner: FleetRunner;
  readonly spriteMember?: SpritePoolMember;
  readonly label?: string;
  readonly variant?: SpriteStatusBadgeVariant;
}): React.ReactElement | null {
  const plan = spriteSetupPlanFromRunner(runner, spriteMember);
  if (!plan) return null;
  return (
    <Popover>
      <PopoverTrigger
        render={
          <button
            type="button"
            aria-label={`Needs attention commands for ${runner.display_name}`}
            className="inline-flex cursor-pointer items-center rounded-sm outline-none focus-visible:ring-2 focus-visible:ring-ring"
          >
            <Badge variant={variant} size="sm">
              {label}
              <ChevronDownIcon aria-hidden="true" className="size-3" />
            </Badge>
          </button>
        }
      />
      <PopoverPopup width="lg" align="start" padding="compact">
        <SpriteSetupActions plan={plan} compact />
      </PopoverPopup>
    </Popover>
  );
}
