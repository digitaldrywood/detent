import { ArrowRightIcon, ChevronDownIcon, CloudIcon, ServerIcon } from "lucide-react";
import React from "react";
import { useNavigate } from "@tanstack/react-router";
import { CopyButton } from "../../components/CopyButton.tsx";
import { Badge } from "../../components/ui/badge.tsx";
import { Menu, MenuTrigger, MenuPopup, MenuItem } from "../../components/ui/menu.tsx";
import { basePath } from "../../runtime/basePath.ts";
import { useOptionalShell } from "../App.tsx";
import { accountKey, readLastChatProject, useClient } from "../client.ts";
import { SpritePoolCard } from "../account/SpritePoolCard.tsx";

import { Button } from "../../components/ui/button.tsx";
import { Dialog, DialogDescription, DialogFooter, DialogHeader, DialogPanel, DialogPopup, DialogTitle } from "../../components/ui/dialog.tsx";
import type { FleetResponse, FleetRunner, RunnerRouting } from "../../contracts/account.ts";
import type { LoadHostHistory } from "./HostLoad.tsx";
import { useRunnerSuggestions } from "./runnerSuggestions.ts";
import { cn } from "../../lib/utils.ts";
import { useAccountApi, useAccountBootstrap } from "../account/context.ts";
import { useResource } from "../account/useResource.ts";
import { SETTINGS_HEADER_LINK_CLASSNAME, SettingsPageContainer, SettingsRow, SettingsSearchTarget, SettingsSection } from "../settings/settingsLayout.tsx";
import {
  EnrollRunnerDialog,
  PendingEnrollments,
  runnerAssistPrompt,
  runnerMachinePrompt,
  RunnerSetupSteps,
  runnerHubUrl,
  type PendingEnrollment,
} from "./EnrollRunner.tsx";
import { HostCard } from "./HostCard.tsx";
import { RunnerDetailPage, type RunnerProject } from "./RunnerDetailPage.tsx";
import { NativeSelect } from "../account/controls.tsx";
import { RunnerStatusDot } from "../../components/RunnerStatusDot.tsx";
import { RUNNER_LIST_HEADER_GRID_CLASSNAME, RUNNER_LIST_ROW_GRID_CLASSNAME, runnerNeedsAttention, spriteBadgeDotTone, spriteMemberNeedsAttention, spriteStatusBadge, type SpritePoolMember } from "./runnerPresentation.ts";
import { refreshRunnerNames } from "../work/lib/runnerNames.ts";
import { RunnerRemoval } from "./RunnerRemoval.tsx";

function SpritePoolMemberRow({ member, projects }: {
  readonly member: SpritePoolMember;
  readonly projects: readonly RunnerProject[];
}): React.ReactElement {
  const badge = spriteStatusBadge(undefined, member);
  const dotTone = spriteBadgeDotTone(badge.variant);
  const projectLabel = member.allocation_project_id
    ? projects.find((project) => project.id === member.allocation_project_id)?.name ?? "Unavailable project"
    : "Organization pool";
  const detail = member.status === "awaiting_login"
    ? "Sign-in required in Sprite console"
    : member.status === "awaiting_setup"
      ? "Project setup required"
      : member.status === "unreachable"
        ? "Unreachable · recovery needed"
        : member.runner_id === ""
          ? "Not enrolled yet"
          : "Pool member";
  return <article data-testid="sprite-member-row" className={RUNNER_LIST_ROW_GRID_CLASSNAME}>
    <div className="flex min-w-0 items-start gap-2.5">
      <RunnerStatusDot status={{ label: badge.label, tone: dotTone }} className="mt-1.5" />
      <div className="min-w-0 space-y-1">
        <div className="flex flex-wrap items-center gap-1.5">
          <h3 className="truncate text-sm font-medium" title={member.name}>{member.name}</h3>
          <Badge variant={badge.variant} size="sm">{badge.label}</Badge>
        </div>
        <p className="truncate text-xs text-muted-foreground" title={detail}>{detail}</p>
      </div>
    </div>
    <div className="col-start-1 flex flex-wrap items-center gap-1.5 @[48rem]/runner-list:col-auto">
      <Badge variant="outline" size="sm">Pool member</Badge>
    </div>
    <div className="col-start-1 min-w-0 text-xs text-muted-foreground @[48rem]/runner-list:col-auto">
      {member.runner_id === "" ? "Pending enrollment" : "Managed by pool"}
    </div>
    <div className="col-start-1 min-w-0 break-words text-xs text-muted-foreground @[48rem]/runner-list:col-auto">
      <p>{projectLabel}</p>
    </div>
    <div className="col-start-2 row-start-1 flex items-center justify-end gap-1 @[48rem]/runner-list:col-auto @[48rem]/runner-list:row-auto" />
  </article>;
}

function canEditRunner(runner: FleetRunner, fleetEditable: boolean | undefined, canManageRunners: boolean): boolean {
  return (runner.editable ?? fleetEditable) !== false && (canManageRunners || runner.editable === true);
}

export function RunnersSectionView({
  fleet, now, canManageRunners = false, organizationName = "this organization", onEnroll, enrollments = [], projects = [], onOpenRunner, onSaveRouting, onReloadRunner, onRemoveRunner, onAssist, spritePools, spritePoolAttentionCount = 0, spritePoolMembers = [], spritesTokenHref, onOpenSpritesToken,
}: {
  readonly fleet: FleetResponse;
  readonly canManageRunners?: boolean;
  readonly onAssist?: () => void;
  readonly spritePools?: (attentionOnly: boolean) => React.ReactNode;
  readonly spritePoolAttentionCount?: number;
  readonly spritePoolMembers?: readonly SpritePoolMember[];
  readonly spritesTokenHref?: string;
  readonly onOpenSpritesToken?: () => void;
  readonly projects?: readonly RunnerProject[];
  readonly now?: number;
  readonly organizationName?: string;
  readonly onEnroll?: (name?: string) => void;
  readonly enrollments?: readonly PendingEnrollment[];
  readonly onOpenRunner?: (runner: FleetRunner) => void;
  readonly onSaveRouting?: (runner: FleetRunner, routing: Partial<RunnerRouting>) => Promise<void>;
  readonly onReloadRunner?: () => Promise<void>;
  readonly onRemoveRunner?: (runner: FleetRunner) => Promise<void>;
}): React.ReactElement {
  const [attentionOnly, setAttentionOnly] = React.useState(() => new URLSearchParams(window.location.search).get("health") === "needs_attention");
  const activePoolMembers = spritePoolMembers.filter((member) => member.state !== "deleted");
  const memberByRunnerId = new Map<string, SpritePoolMember>();
  for (const member of activePoolMembers) {
    if (member.runner_id) memberByRunnerId.set(member.runner_id, member);
  }
  const matchedPoolMembers = new Set<SpritePoolMember>();
  const localRunners: FleetRunner[] = [];
  const spriteEntries: { readonly runner: FleetRunner; readonly member: SpritePoolMember | undefined }[] = [];
  for (const runner of fleet.runners) {
    const member = memberByRunnerId.get(runner.id);
    if (member) {
      matchedPoolMembers.add(member);
      spriteEntries.push({ runner, member });
    } else if (runner.sprite) {
      spriteEntries.push({ runner, member: undefined });
    } else {
      localRunners.push(runner);
    }
  }
  const unenrolledSpriteMembers = activePoolMembers.filter((member) => !matchedPoolMembers.has(member));
  const totalSpriteCount = spriteEntries.length + unenrolledSpriteMembers.length;
  const totalRunnerCount = localRunners.length + totalSpriteCount;

  const localAttention = localRunners.filter((runner) => runnerNeedsAttention(runner));
  const spriteAttentionEntries = spriteEntries.filter(({ runner, member }) => runnerNeedsAttention(runner, member));
  const unenrolledAttentionMembers = unenrolledSpriteMembers.filter((member) => spriteMemberNeedsAttention(member));
  const attentionCount = localAttention.length + spriteAttentionEntries.length + unenrolledAttentionMembers.length + spritePoolAttentionCount;

  const visibleLocalRunners = attentionOnly ? localAttention : localRunners;
  const visibleSpriteEntries = attentionOnly ? spriteAttentionEntries : spriteEntries;
  const visibleUnenrolledSprites = attentionOnly ? unenrolledAttentionMembers : unenrolledSpriteMembers;
  const visibleSpriteCount = visibleSpriteEntries.length + visibleUnenrolledSprites.length;

  const tokenHref = spritesTokenHref ?? `${basePath()}/settings/integrations#sprites`;
  function openSpritesToken(event: React.MouseEvent<HTMLAnchorElement>): void {
    if (!onOpenSpritesToken || event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return;
    event.preventDefault();
    onOpenSpritesToken();
  }
  const spritesHeaderAction = (
    <a
      href={tokenHref}
      onClick={openSpritesToken}
      className={SETTINGS_HEADER_LINK_CLASSNAME}
    >
      Sprites token <ArrowRightIcon aria-hidden="true" className="size-3.5" />
    </a>
  );

  function filterUrl(only: boolean): string {
    const url = new URL(window.location.href);
    if (only) url.searchParams.set("health", "needs_attention");
    else url.searchParams.delete("health");
    return url.pathname + url.search + url.hash;
  }
  function selectAttentionFilter(event: React.MouseEvent<HTMLAnchorElement>, only: boolean): void {
    if (event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return;
    event.preventDefault();
    window.history.replaceState(window.history.state, "", filterUrl(only));
    setAttentionOnly(only);
  }
  React.useEffect(() => {
    const update = () => setAttentionOnly(new URLSearchParams(window.location.search).get("health") === "needs_attention");
    window.addEventListener("popstate", update);
    return () => window.removeEventListener("popstate", update);
  }, []);
  const [runnerToRemove, setRunnerToRemove] = React.useState<FleetRunner | null>(null);
  return (
    <>
      {runnerToRemove && onRemoveRunner ? <RunnerRemoval runner={runnerToRemove} onRemove={onRemoveRunner} onClose={() => setRunnerToRemove(null)} /> : null}
      <header className="flex flex-col items-start justify-between gap-4 sm:flex-row">
        <div className="min-w-0 space-y-2">
          <h2 className="text-xl font-semibold tracking-tight">Runners</h2>
          <p className="text-[13px] text-muted-foreground">Runners take work for {organizationName}. Add capacity manually, or get walked through setup in chat.</p>
        </div>
        {onEnroll === undefined ? null : <Menu>
          <MenuTrigger render={<Button size="sm">Add runner <ChevronDownIcon aria-hidden="true" /></Button>} />
          <MenuPopup align="end">
            <MenuItem onClick={() => onEnroll()}>Manual</MenuItem>
            <MenuItem disabled={onAssist === undefined} onClick={onAssist}>AI assisted</MenuItem>
          </MenuPopup>
        </Menu>}
      </header>
      <SettingsSearchTarget id="settings-runners" className="space-y-6">
        {totalRunnerCount === 0 ? (
          <div className="flex flex-col items-start gap-4 rounded-xl border border-border/60 bg-card/40 p-6">
            <p className="text-sm">No runners yet. Add a runner manually or get help setting one up in chat.</p>
          </div>
        ) : (
          <>
            <nav aria-label="Filter runners" className="flex w-fit max-w-full rounded-lg border border-border/60 bg-muted/40 p-1 text-xs">
              {([[false, "All " + totalRunnerCount], [true, "Needs attention " + attentionCount]] as const).map(([only, label]) => (
                <a key={label} href={filterUrl(only)} aria-current={attentionOnly === only ? "true" : undefined} onClick={(event) => selectAttentionFilter(event, only)} className={cn("rounded-md px-3 py-1.5 outline-none focus-visible:ring-2 focus-visible:ring-ring", attentionOnly === only ? "bg-background text-foreground shadow-xs" : "text-muted-foreground hover:text-foreground")}>{label}</a>
              ))}
            </nav>
            <SettingsSection
              id="settings-local-runners"
              data-testid="local-runners-section"
              title={<><span>Local runners</span><Badge variant="secondary" size="sm" className="tabular-nums">{attentionOnly ? visibleLocalRunners.length : localRunners.length}</Badge></>}
              icon={<ServerIcon className="size-3.5" />}
              variant="plain"
            >
              <div className="@container/runner-list overflow-hidden rounded-xl border border-border/60 bg-card/40">
                {visibleLocalRunners.length > 0 ? (
                  <div aria-hidden="true" className={RUNNER_LIST_HEADER_GRID_CLASSNAME}><span>Runner</span><span>Version</span><span>Total slots</span><span>Projects</span><span /></div>
                ) : null}
                <div className="divide-y divide-border/50">
                  {visibleLocalRunners.map((runner) => <HostCard key={runner.id} runner={runner} now={now} projects={projects} onOpen={() => onOpenRunner?.(runner)} onSaveRouting={canEditRunner(runner, fleet.editable, canManageRunners) ? onSaveRouting : undefined} onReloadRunner={onReloadRunner} {...(fleet.editable !== false && onRemoveRunner ? { onRemove: () => { setRunnerToRemove(runner); } } : {})} />)}
                  {visibleLocalRunners.length === 0 ? <p className="px-4 py-6 text-[13px] text-muted-foreground">{attentionOnly ? "No local runners need attention." : "No local runners enrolled. Add a runner manually or with help in chat."}</p> : null}
                </div>
              </div>
            </SettingsSection>
          </>
        )}
        <SettingsSection
          id="settings-sprites"
          data-testid="fly-sprites-section"
          title={<><span>Fly Sprites</span><Badge variant="secondary" size="sm" className="tabular-nums">{totalRunnerCount === 0 ? 0 : attentionOnly ? visibleSpriteCount : totalSpriteCount}</Badge></>}
          icon={<CloudIcon className="size-3.5" />}
          headerAction={spritesHeaderAction}
          variant="plain"
        >
          <div className="@container/runner-list overflow-hidden rounded-xl border border-border/60 bg-card/40">
            {totalRunnerCount > 0 && visibleSpriteCount > 0 ? (
              <div aria-hidden="true" className={RUNNER_LIST_HEADER_GRID_CLASSNAME}><span>Sprite</span><span>Version</span><span>Total slots</span><span>Projects</span><span /></div>
            ) : null}
            <div className="divide-y divide-border/50">
              {visibleSpriteEntries.map(({ runner, member }) => <HostCard key={runner.id} runner={runner} now={now} projects={projects} spriteMember={member} onOpen={() => onOpenRunner?.(runner)} onSaveRouting={canEditRunner(runner, fleet.editable, canManageRunners) ? onSaveRouting : undefined} onReloadRunner={onReloadRunner} {...(fleet.editable !== false && onRemoveRunner ? { onRemove: () => { setRunnerToRemove(runner); } } : {})} />)}
              {visibleUnenrolledSprites.map((member) => <SpritePoolMemberRow key={member.name} member={member} projects={projects} />)}
              {totalRunnerCount === 0 ? (
                <p className="px-4 py-4 text-[13px] text-muted-foreground">No Fly Sprites running yet.</p>
              ) : visibleSpriteCount === 0 && (!attentionOnly || spritePoolAttentionCount === 0) ? (
                <p className="px-4 py-6 text-[13px] text-muted-foreground">{attentionOnly ? "No Fly Sprites need attention." : "No Fly Sprites running yet."}</p>
              ) : null}
              {spritePools?.(totalRunnerCount === 0 ? false : attentionOnly)}
            </div>
          </div>
        </SettingsSection>
      </SettingsSearchTarget>
      {enrollments.length === 0 ? null : (
        <SettingsSection id="settings-enrollments" title="Waiting to connect" icon={<ServerIcon className="size-3.5" />} headerAction={<span className="text-xs text-muted-foreground">Created in this session</span>}>
          <PendingEnrollments enrollments={enrollments} onRenew={onEnroll} />
        </SettingsSection>
      )}
      {fleet.runners.length > 0 ? <div aria-label="Runner status legend" className="flex flex-wrap gap-4 text-xs text-muted-foreground">
        {[["healthy", "active", "Healthy"], ["needs_attention", "active", "Needs attention"], ["healthy", "draining", "Draining"], ["offline", "active", "Offline"]].map(([health, state, label]) => <span key={label} className="inline-flex items-center gap-1.5"><RunnerStatusDot runner={{ health: health!, state: state! }} />{label}</span>)}
      </div> : null}
    </>
  );
}

/** The section as the settings page mounts it: it owns the one read. */
export function RunnersSettings({ runnerId, onNavigate, onRunnerName }: { readonly runnerId?: string; readonly onNavigate?: (to: string) => void; readonly onRunnerName?: (name: string) => void }): React.ReactElement {
  const shell = useOptionalShell();
  const api = useAccountApi();
  const bootstrap = useAccountBootstrap();
  const client = useClient();
  const navigate = useNavigate();
  const [assistOpen, setAssistOpen] = React.useState(false);
  const [poolAttention, setPoolAttention] = React.useState<Readonly<Record<string, boolean>>>({});
  const [spritePoolMembers, setSpritePoolMembers] = React.useState<readonly SpritePoolMember[]>([]);
  const onPoolAttentionChange = React.useCallback((projectId: string, needsAttention: boolean) => {
    setPoolAttention((current) => current[projectId] === needsAttention ? current : { ...current, [projectId]: needsAttention });
  }, []);
  const writableProjects = bootstrap?.projects.filter((project) => project.can_write) ?? [];
  const [assistProject, setAssistProject] = React.useState("");
  function assistInput(projectId: string): { projectOnly: boolean; projectName: string; hubUrl: string; minimumVersion: string } {
    return {
      projectOnly: projectId !== "",
      projectName: writableProjects.find((project) => project.id === projectId)?.name ?? "",
      hubUrl: runnerHubUrl(bootstrap?.organizations.find((entry) => entry.current)?.public_url ?? globalThis.location?.origin ?? "", bootstrap?.base_path ?? ""),
      minimumVersion: fleet.value?.minimum_runner_version ?? "",
    };
  }
  function assist(projectId: string): void {
    const chatProjectId = projectId || writableProjects.find((project) => project.id === (shell?.projectId || readLastChatProject()))?.id || writableProjects[0]?.id || "";
    const scope = { accountKey: accountKey(client), projectId: chatProjectId, conversationId: "new" };
    shell?.setProjectId(chatProjectId);
    const request = runnerAssistPrompt(assistInput(projectId));
    const existing = client.drafts.readDraft(scope);
    client.drafts.writeDraft(scope, existing.trim() ? `${existing}\n\n${request}` : request);
    setAssistOpen(false);
    if (projectId) void navigate({ to: "/chat/p/$projectId", params: { projectId } });
    else void navigate({ to: "/chat" });
  }
  const fleet = useResource(() => api.fleet(), [api]);
  const setupInput = assistOpen ? assistInput(assistProject) : null;
  const loadHostHistory = React.useCallback<LoadHostHistory>((runner, from, to) => api.runnerHostHistory(runner, from, to), [api]);
  const [open, setOpen] = React.useState(false);
  const [enrollmentName, setEnrollmentName] = React.useState("");
  const [enrollments, setEnrollments] = React.useState<readonly PendingEnrollment[]>([]);
  const canEnroll = bootstrap?.actor.can_manage_runners ?? false;
  const runnerRevisions = React.useMemo(() => fleet.value?.runners.filter((runner) => runner.id === runnerId).map((runner) => ({ id: runner.id, revision: runner.revision ?? 0 })) ?? [], [fleet.value, runnerId]);
  const suggestions = useRunnerSuggestions(api.runnerCapacity, runnerRevisions, canEnroll);
  async function reloadRunner(): Promise<void> {
    fleet.set(await api.fleet());
  }

  const selected = fleet.value?.runners.find((runner) => runner.id === runnerId);
  const selectedSpriteMember = selected
    ? spritePoolMembers.find((member) => member.state !== "deleted" && member.runner_id === selected.id)
    : undefined;
  React.useEffect(() => {
    if (!runnerId || !selected?.sprite) return;
    let active = true;
    void api.spritePool().then((pool) => {
      if (active) setSpritePoolMembers(pool.members.filter((member) => member.state !== "deleted"));
    }, () => {});
    return () => { active = false; };
  }, [api, runnerId, selected?.id, selected?.sprite?.name, selected?.revision]);
  React.useEffect(() => { onRunnerName?.(selected?.display_name ?? "Runner"); }, [selected?.display_name, onRunnerName]);
  async function saveRouting(runner: FleetRunner, routing: Partial<RunnerRouting>): Promise<void> {
    const displayName = routing.display_name === runner.display_name && !routing.display_name.trim() ? undefined : routing.display_name;
    await api.setRunnerRouting({ runner: runner.id, revision: runner.revision ?? 0, displayName,
      tags: routing.tags, state: routing.state, capacityLimit: routing.capacity_limit, projectIds: routing.project_ids, scope: routing.scope,
      projectCapacityLimits: routing.project_capacity_limits,
      isolationTier: routing.isolation_tier, hostServices: routing.host_services, availability: routing.availability });
    if (displayName !== undefined && displayName !== runner.display_name) refreshRunnerNames(client);
    await reloadRunner();
  }
  async function removeRunner(runner: FleetRunner): Promise<void> {
    await api.removeRunner(runner.id);
    if (fleet.value) fleet.set({ ...fleet.value, runners: fleet.value.runners.filter((entry) => entry.id !== runner.id) });
    if (runnerId) onNavigate?.("/settings/runners");
    void fleet.refresh();
  }

  return (
    <SettingsPageContainer width="wide">
      {fleet.value === undefined ? (
        fleet.error !== null ? (
          <SettingsSection
            title="Runners"
            icon={<ServerIcon className="size-3.5" />}
          >
            <SettingsRow
              title="The fleet is not available"
              description={
                fleet.error.isAccessError
                  ? "You do not have access to this organization's fleet."
                  : fleet.error.message
              }
              control={
                <Button size="sm" variant="outline" onClick={() => void fleet.refresh()}>
                  Try again
                </Button>
              }
            />
          </SettingsSection>
        ) : (
          <SettingsSection
            title="Runners"
            icon={<ServerIcon className="size-3.5" />}
          >
            <SettingsRow title="Loading the fleet" />
          </SettingsSection>
        )
      ) : runnerId ? (
        selected ? <RunnerDetailPage
          key={selected.id}
          runner={selected}
          spriteMember={selectedSpriteMember}
          projects={bootstrap?.projects ?? []}
          editable={canEditRunner(selected, fleet.value.editable, canEnroll)}
          currentVersion={fleet.value.current}
          onClose={() => onNavigate?.("/settings/runners")}
          onSave={saveRouting}
          onReload={reloadRunner}
          suggestion={suggestions[selected.id]}
          loadHostHistory={loadHostHistory}
          {...(canEnroll && fleet.value.editable ? { onRemove: removeRunner } : {})}
        /> : <SettingsSection title="Runner unavailable">
          <SettingsRow title="This runner was removed or is not accessible." control={<Button variant="outline" onClick={() => onNavigate?.("/settings/runners")}>Back to Runners</Button>} />
        </SettingsSection>
      ) : (
        <RunnersSectionView
          fleet={fleet.value}
          organizationName={bootstrap?.organization.name}
          projects={bootstrap?.projects ?? []}
          canManageRunners={canEnroll}
          onSaveRouting={saveRouting}
          onReloadRunner={reloadRunner}
          onOpenRunner={(runner) => onNavigate?.(`/settings/runners/${encodeURIComponent(runner.id)}`)}
          spritePoolAttentionCount={poolAttention[""] ? 1 : 0}
          spritePoolMembers={spritePoolMembers}
          spritesTokenHref={`${bootstrap?.base_path ?? basePath()}/settings/integrations#sprites`}
          onOpenSpritesToken={() => {
            void navigate({ to: "/settings/integrations", hash: "sprites" });
          }}
          spritePools={(attentionOnly) => bootstrap ? <SpritePoolCard compact projectId="" canManage={bootstrap.actor.can_manage} attentionOnly={attentionOnly} onAttentionChange={onPoolAttentionChange} onMembersChange={setSpritePoolMembers} onReload={fleet.refresh} /> : null}
          {...(canEnroll ? { onAssist: () => {
            setAssistProject("");
            setAssistOpen(true);
          } } : {})}
          {...(canEnroll && fleet.value.editable ? { onRemoveRunner: removeRunner } : {})}
          enrollments={enrollments}
          {...(canEnroll ? { onEnroll: (name = "") => { setEnrollmentName(name); setOpen(true); } } : {})}

        />
      )}
      <Dialog open={assistOpen} onOpenChange={setAssistOpen}>
        <DialogPopup>
          <DialogHeader>
            <DialogTitle>Add a runner</DialogTitle>
            <DialogDescription>Run these steps on the machine yourself, copy a prompt for the AI agent on that machine, or open chat to be walked through it, including Fly Sprites.</DialogDescription>
          </DialogHeader>
          <DialogPanel className="grid gap-5">
            <label className="grid gap-2 text-sm">Project
              <NativeSelect aria-label="Project" value={assistProject} onValueChange={setAssistProject} options={[{ value: "", label: "All projects" }, ...writableProjects.map((project) => ({ value: project.id, label: project.name }))]} />
            </label>
            {setupInput ? <RunnerSetupSteps {...setupInput} /> : null}
          </DialogPanel>
          <DialogFooter>
            <Button variant="outline" onClick={() => setAssistOpen(false)}>Cancel</Button>
            <Button disabled={assistProject !== "" && !writableProjects.some((project) => project.id === assistProject)} variant="outline" onClick={() => assist(assistProject)}>Open chat</Button>
            <CopyButton
              key={assistProject}
              value={setupInput ? runnerMachinePrompt(setupInput) : ""}
              label="Copy AI prompt"
              buttonText="Copy AI prompt"
            />
          </DialogFooter>
        </DialogPopup>
      </Dialog>
      {canEnroll ? (
        <EnrollRunnerDialog
          open={open}
          initialName={enrollmentName}
          onOpenChange={setOpen}
          fleet={fleet}
          onConnected={(entry) => setEnrollments((current) => current.filter((old) => old.id !== entry.id))}
          onEnrolled={(entry) => {
            setEnrollments((current) => [entry, ...current.filter((old) => old.id !== entry.id)]);
            // A redeemed enrollment shows up as a runner, not as an
            // enrollment, so the fleet is re-read rather than guessed at.
            void fleet.refresh();
          }}
        />
      ) : null}
    </SettingsPageContainer>
  );
}
