import { MoreHorizontalIcon } from "lucide-react";
import React from "react";

import { Badge } from "../../components/ui/badge.tsx";
import { Button } from "../../components/ui/button.tsx";
import { Menu, MenuTrigger, MenuPopup, MenuItem } from "../../components/ui/menu.tsx";
import type { FleetRunner, RunnerRouting } from "../../contracts/account.ts";
import { RunnerStatusDot } from "../../components/RunnerStatusDot.tsx";
import type { RunnerProject } from "./RunnerDetailPage.tsx";
import { RUNNER_LIST_ROW_GRID_CLASSNAME, runnerReason, runnerUpdateFailed, spriteBadgeDotTone, spriteMemberNeedsAttention, spriteStatusBadge, type SpritePoolMember } from "./runnerPresentation.ts";
import { RunnerCapacity } from "./RunnerCapacity.tsx";
import { RunnerRename } from "./RunnerRename.tsx";
import { reconcileSpriteRunner, SpriteAttentionBadge, spriteSetupPlanFromRunner } from "./SpriteSetupActions.tsx";
import { formatRelativeTime } from "./format.ts";

export function HostCard({ runner, now, projects = [], spriteMember, onOpen, onSaveRouting, onReloadRunner, onRemove }: {
  readonly runner: FleetRunner;
  readonly now?: number;
  readonly projects?: readonly RunnerProject[];
  readonly spriteMember?: SpritePoolMember;
  readonly onOpen: () => void;
  readonly onSaveRouting?: (runner: FleetRunner, routing: Pick<RunnerRouting, "display_name">) => Promise<void>;
  readonly onReloadRunner?: () => Promise<void>;
  readonly onRemove?: () => void;
}): React.ReactElement {
  const [renaming, setRenaming] = React.useState(false);
  const rename = runner.routing !== undefined ? onSaveRouting : undefined;
  const isSprite = Boolean(runner.sprite || spriteMember);
  const reconciledRunner = isSprite ? reconcileSpriteRunner(runner, spriteMember) : runner;
  const reason = runnerReason(reconciledRunner);
  const version = runner.has_heartbeat === false ? undefined : runner.version?.trim();
  const spriteBadge = isSprite ? spriteStatusBadge(reconciledRunner, spriteMember) : null;
  const spriteSetupPlan = isSprite ? spriteSetupPlanFromRunner(runner, spriteMember) : null;
  const inlineSpriteAttention = Boolean((spriteBadge?.label === "Needs attention" || spriteBadge?.label === "Awaiting login" || spriteBadge?.label === "Awaiting setup") && spriteSetupPlan);
  const runnerHasWarning =
    reconciledRunner.state === "draining" ||
    reconciledRunner.state === "failed" ||
    reconciledRunner.state === "paused" ||
    reconciledRunner.health === "failed" ||
    reconciledRunner.health === "needs_attention" ||
    Boolean(reconciledRunner.claim_refusal_reason) ||
    Boolean(reconciledRunner.problems?.length) ||
    runnerUpdateFailed(reconciledRunner);
  const spriteDot = spriteBadge && (
    (spriteMember && spriteMemberNeedsAttention(spriteMember)) ||
    spriteBadge.label === "Needs attention" ||
    spriteBadge.label === "Awaiting login" ||
    spriteBadge.variant === "error" ||
    !runnerHasWarning
  )
    ? { label: spriteBadge.label, tone: spriteBadgeDotTone(spriteBadge.variant) }
    : undefined;
  const allocatedProject = spriteMember?.allocation_project_id
    ? projects.find((project) => project.id === spriteMember.allocation_project_id) ?? { id: spriteMember.allocation_project_id, name: "Unavailable project" }
    : null;
  const runnerProjects = runner.routing?.scope === "organization" ? projects
    : runner.routing?.project_ids.map((id) => projects.find((project) => project.id === id) ?? { id, name: "Unavailable project" }) ?? [];
  const projectNames = runner.routing?.scope === "organization"
    ? "All projects"
    : runner.routing?.project_ids.map((id) => projects.find((project) => project.id === id)?.name ?? "Unavailable project").join(", ")
      || allocatedProject?.name
      || (isSprite ? "Organization pool" : "No projects reported");
  return <article id={`runner-${runner.id}`} data-testid="host-card" className={RUNNER_LIST_ROW_GRID_CLASSNAME}>
    <div className="flex min-w-0 items-start gap-2.5">
      <RunnerStatusDot runner={reconciledRunner} status={spriteDot} className="mt-1.5" />
      <div className="min-w-0 space-y-1">
        <div className="flex flex-wrap items-center gap-1.5">
          <h3 className="truncate text-sm font-medium" title={runner.display_name}>{runner.display_name}</h3>
          {inlineSpriteAttention && spriteBadge
            ? <SpriteAttentionBadge runner={runner} spriteMember={spriteMember} label={spriteBadge.label} variant={spriteBadge.variant} />
            : spriteBadge ? <Badge variant={spriteBadge.variant} size="sm">{spriteBadge.label}</Badge> : null}
        </div>
        {reason ? <p className="truncate text-xs text-muted-foreground" title={reason}>{reason}</p> : null}
      </div>
    </div>
    <div className="col-start-1 flex flex-wrap items-center gap-1.5 @[48rem]/runner-list:col-auto" title={`Last check-in ${formatRelativeTime(runner.last_heartbeat_at, now)}`}>
      <Badge variant="outline" size="sm">{version || "Version unknown"}</Badge>
      {runnerUpdateFailed(runner) ? <Badge variant="warning" size="sm">Update failed</Badge> : null}
      {!inlineSpriteAttention ? <SpriteAttentionBadge runner={runner} spriteMember={spriteMember} /> : null}
    </div>
    <div className="col-start-1 min-w-0 text-xs @[48rem]/runner-list:col-auto">
      <RunnerCapacity runner={runner} />
    </div>
    <div className="col-start-1 min-w-0 space-y-1 break-words text-xs text-muted-foreground @[48rem]/runner-list:col-auto">
      {allocatedProject ? <p className="font-medium text-foreground">Allocated to {allocatedProject.name}</p> : null}
      {runnerProjects.map((project) => {
        const capacity = runner.capacity_configuration?.projects?.[project.id];
        const maximum = runner.routing?.project_capacity_limits?.[project.id];
        return <p key={project.id}>{project.name}: {capacity?.used ?? "Unknown"} in use · maximum {maximum ?? "inherited"}{capacity ? ` · effective ${capacity.effective ?? "unknown"}` : ""}</p>;
      })}
      {runnerProjects.length === 0 && (!allocatedProject || runner.routing?.scope === "organization") ? <p>{projectNames}</p> : null}
    </div>
    <div className="col-start-2 row-start-1 flex items-center justify-end gap-1 @[48rem]/runner-list:col-auto @[48rem]/runner-list:row-auto">
      <Button size="xs" variant="outline" aria-label={`Manage ${runner.display_name}`} onClick={onOpen}>Manage</Button>
      {rename || onRemove ? <Menu>
        <MenuTrigger render={<Button size="icon-xs" variant="ghost" aria-label={`More actions for ${runner.display_name}`}><MoreHorizontalIcon aria-hidden="true" /></Button>} />
        <MenuPopup align="end">
          {rename ? <MenuItem onClick={() => setRenaming(true)}>Rename</MenuItem> : null}
          {onRemove ? <MenuItem variant="destructive" onClick={onRemove}>Remove runner</MenuItem> : null}
        </MenuPopup>
      </Menu> : null}
      {renaming && rename ? <RunnerRename runner={runner} onSave={rename} onReload={onReloadRunner} onClose={() => setRenaming(false)} /> : null}
    </div>
  </article>;
}
