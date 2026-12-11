import React from "react";
import {
  DndContext,
  PointerSensor,
  closestCenter,
  useSensor,
  useSensors,
  type DragEndEvent,
} from "@dnd-kit/core";
import {
  SortableContext,
  arrayMove,
  useSortable,
  verticalListSortingStrategy,
} from "@dnd-kit/sortable";
import { CSS } from "@dnd-kit/utilities";
import {
  ArrowDownIcon,
  ArrowRightIcon,
  ArrowUpDownIcon,
  ArrowUpIcon,
  CircleAlertIcon,
  FolderCodeIcon,
  GripVerticalIcon,
  InfoIcon,
  MinusIcon,
  PlusIcon,
  ServerIcon,
  SlidersHorizontalIcon,
} from "lucide-react";

import {
  Alert,
  AlertAction,
  AlertDescription,
  AlertTitle,
} from "../../components/ui/alert.tsx";
import { Badge } from "../../components/ui/badge.tsx";
import { Button } from "../../components/ui/button.tsx";
import {
  Empty,
  EmptyHeader,
  EmptyMedia,
} from "../../components/ui/empty.tsx";
import { Input } from "../../components/ui/input.tsx";
import { Label } from "../../components/ui/label.tsx";
import {
  Menu,
  MenuItem,
  MenuPopup,
  MenuTrigger,
} from "../../components/ui/menu.tsx";
import {
  Popover,
  PopoverPopup,
  PopoverTrigger,
} from "../../components/ui/popover.tsx";
import {
  Select,
  SelectItem,
  SelectPopup,
  SelectTrigger,
  SelectValue,
} from "../../components/ui/select.tsx";
import { Skeleton } from "../../components/ui/skeleton.tsx";
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "../../components/ui/table.tsx";
import { toastManager } from "../../components/ui/toast.tsx";
import {
  Tooltip,
  TooltipPopup,
  TooltipTrigger,
} from "../../components/ui/tooltip.tsx";
import { RunnerStatusDot } from "../../components/RunnerStatusDot.tsx";
import type {
  FleetResponse,
  FleetRunner,
  OrganizationProjectRank,
  ProjectSummary,
} from "../../contracts/account.ts";
import { cn } from "../../lib/utils.ts";
import { basePath } from "../../runtime/basePath.ts";
import { AccountError } from "../account/api.ts";
import { useAccountApi, useAccountBootstrap } from "../account/context.ts";
import { useResource } from "../account/useResource.ts";
import { ProjectGlyph } from "../components/ProjectGlyph.tsx";
import {
  SETTINGS_HEADER_LINK_CLASSNAME,
  SettingsPageContainer,
  SettingsSection,
} from "./settingsLayout.tsx";
import {
  assignmentsForProject,
  assignmentsForRunner,
  buildAddProjectPayload,
  buildProjectCapacityLimitPayload,
  buildProjectRankOverridePayload,
  buildRemoveProjectPayload,
  buildScopeChangePayload,
  canEditRunnerProjects,
  canEditRunnerRouting,
  orderedProjectsFromRank,
  runnerAllowsProject,
  runnerScope,
  runnerScopeSummary,
  type RunnerAssignmentRole,
  type RunnerProjectAssignment,
  type RunnerRoutingUpdatePayload,
} from "./priorityModel.ts";

const PRIORITY_HELP =
  "Work is dispatched in this order when runners serve multiple projects. Issue priority comes first, then project order (unless a runner overrides it), then oldest issue.";

const ASSIGNMENT_HELP =
  "Dedicated runners serve one project. Assigned runners serve selected projects. Failover runners serve all organization projects in priority order unless overridden.";

const ROLE_LABELS: Readonly<Record<RunnerAssignmentRole, string>> = {
  dedicated: "Dedicated",
  assigned: "Assigned",
  failover: "Failover",
};

const ROLE_BADGE_VARIANTS: Readonly<
  Record<RunnerAssignmentRole, "info" | "secondary" | "outline">
> = {
  dedicated: "info",
  assigned: "secondary",
  failover: "outline",
};

interface PriorityPageData {
  readonly projects: readonly ProjectSummary[];
  readonly rank: OrganizationProjectRank;
  readonly fleet: FleetResponse;
}

export function PrioritySettings({
  onNavigate,
}: {
  readonly onNavigate?: (to: string) => void;
}): React.ReactElement {
  const api = useAccountApi();
  const bootstrap = useAccountBootstrap();
  const canManageRank =
    bootstrap?.actor.role === "owner" || bootstrap?.actor.role === "admin";
  const canManageRunners = bootstrap?.actor.can_manage_runners ?? false;

  const read = React.useCallback(async (): Promise<PriorityPageData> => {
    const [projects, rank, fleet] = await Promise.all([
      api.projects(),
      api.projectRank(),
      api.fleet(),
    ]);
    return { projects, rank, fleet };
  }, [api]);

  const resource = useResource(read, [read]);
  const [draftOrder, setDraftOrder] = React.useState<readonly string[] | null>(
    null,
  );
  const [liftedId, setLiftedId] = React.useState<string | null>(null);
  const [savingRank, setSavingRank] = React.useState(false);
  const [rankError, setRankError] = React.useState("");
  const [routingError, setRoutingError] = React.useState("");
  const [busyRunners, setBusyRunners] = React.useState<ReadonlySet<string>>(
    () => new Set(),
  );
  const [announcement, setAnnouncement] = React.useState("");
  const savingRankRef = React.useRef(false);

  const sensors = useSensors(
    useSensor(PointerSensor, { activationConstraint: { distance: 5 } }),
  );

  const data = resource.value;
  const order = draftOrder ?? data?.rank.project_ids ?? [];
  const projects = React.useMemo(
    () => (data ? orderedProjectsFromRank(data.projects, order) : []),
    [data, order],
  );
  const projectsById = React.useMemo(
    () => new Map(projects.map((project) => [project.id, project])),
    [projects],
  );
  const runners = data?.fleet.runners ?? [];

  function announce(
    id: string,
    ids: readonly string[],
    prefix = "",
  ): void {
    setAnnouncement(
      `${prefix}${projectsById.get(id)?.name ?? "Project"}, position ${ids.indexOf(id) + 1} of ${ids.length}`,
    );
  }

  async function saveRank(ids: readonly string[]): Promise<void> {
    if (!data || savingRankRef.current) return;
    setLiftedId(null);
    if (ids.every((id, index) => data.rank.project_ids[index] === id)) {
      setDraftOrder(null);
      return;
    }
    savingRankRef.current = true;
    setSavingRank(true);
    setDraftOrder(ids);
    setRankError("");
    try {
      const rank = await api.updateProjectRank({
        expectedRevision: data.rank.revision,
        projectIds: ids,
      });
      resource.set({ ...data, rank });
    } catch (cause) {
      if (cause instanceof AccountError && cause.isConflict) {
        try {
          resource.set(await read());
          toastManager.add({
            type: "info",
            title: "Project order changed elsewhere. Showing the latest order.",
          });
        } catch {
          setRankError("Project order could not be reloaded. Try again.");
        }
      } else {
        setRankError("Project order could not be saved. Try again.");
      }
    } finally {
      setDraftOrder(null);
      setSavingRank(false);
      savingRankRef.current = false;
    }
  }

  function moveProject(id: string, direction: -1 | 1): void {
    if (savingRankRef.current || projects.length < 2) return;
    const ids = projects.map((project) => project.id);
    const index = ids.indexOf(id);
    const target = index + direction;
    if (index < 0 || target < 0 || target >= ids.length) return;
    const next = arrayMove(ids, index, target);
    announce(id, next, "Moved. ");
    void saveRank(next);
  }

  function onHandleKeyDown(event: React.KeyboardEvent, id: string): void {
    if (savingRankRef.current || projects.length < 2) return;
    const ids = projects.map((project) => project.id);
    if (event.code === "Space" || event.key === " ") {
      event.preventDefault();
      if (event.repeat) return;
      if (liftedId === id) {
        announce(id, ids, "Dropped. ");
        void saveRank(ids);
      } else if (liftedId === null) {
        setLiftedId(id);
        setDraftOrder(ids);
        announce(id, ids, "Lifted. ");
      }
    } else if (liftedId === id && event.key === "Escape") {
      event.preventDefault();
      setLiftedId(null);
      setDraftOrder(null);
      announce(id, data?.rank.project_ids ?? [], "Cancelled. ");
    } else if (
      liftedId === id &&
      (event.key === "ArrowUp" || event.key === "ArrowDown")
    ) {
      event.preventDefault();
      const index = ids.indexOf(id);
      const target = index + (event.key === "ArrowUp" ? -1 : 1);
      if (target < 0 || target >= ids.length) return;
      const next = arrayMove(ids, index, target);
      setDraftOrder(next);
      announce(id, next);
    }
  }

  function onDragEnd({ active, over }: DragEndEvent): void {
    if (!over) return;
    const ids = projects.map((project) => project.id);
    const from = ids.indexOf(String(active.id));
    const to = ids.indexOf(String(over.id));
    if (from < 0 || to < 0 || from === to) return;
    const next = arrayMove(ids, from, to);
    announce(String(active.id), next, "Dropped. ");
    void saveRank(next);
  }

  async function applyRunnerUpdate(
    payload: RunnerRoutingUpdatePayload,
    successMessage?: string,
  ): Promise<boolean> {
    if (busyRunners.has(payload.runner)) return false;
    setRoutingError("");
    setBusyRunners((current) => new Set(current).add(payload.runner));
    try {
      await api.setRunnerRouting(payload);
      const latest = await read();
      resource.set(latest);
      if (successMessage) {
        setAnnouncement(successMessage);
      }
      return true;
    } catch (cause) {
      if (cause instanceof AccountError && cause.isConflict) {
        try {
          resource.set(await read());
          toastManager.add({
            type: "info",
            title: "Runner settings changed elsewhere. Showing the latest state.",
          });
        } catch {
          setRoutingError("Runner settings could not be reloaded. Try again.");
        }
      } else {
        setRoutingError(
          cause instanceof Error
            ? cause.message
            : "Runner assignment could not be saved. Try again.",
        );
      }
      return false;
    } finally {
      setBusyRunners((current) => {
        const next = new Set(current);
        next.delete(payload.runner);
        return next;
      });
    }
  }

  function openLink(
    event: React.MouseEvent<HTMLAnchorElement>,
    to: string,
  ): void {
    if (
      onNavigate &&
      !event.metaKey &&
      !event.ctrlKey &&
      !event.shiftKey &&
      !event.altKey &&
      event.button === 0
    ) {
      event.preventDefault();
      onNavigate(to);
    }
  }

  const priorityTitle = (
    <>
      <span>Project scheduling priority</span>
      <Tooltip>
        <TooltipTrigger
          render={
            <Button
              size="icon-micro"
              variant="ghost-muted"
              aria-label="Scheduling priority information"
            >
              <InfoIcon className="size-3.5" />
            </Button>
          }
        />
        <TooltipPopup side="bottom" className="max-w-80">
          {PRIORITY_HELP}
        </TooltipPopup>
      </Tooltip>
    </>
  );

  const assignmentsTitle = (
    <>
      <span>Runner assignments</span>
      <Badge variant="secondary" size="sm" className="tabular-nums">
        {runners.length}
      </Badge>
      <Tooltip>
        <TooltipTrigger
          render={
            <Button
              size="icon-micro"
              variant="ghost-muted"
              aria-label="Runner assignments information"
            >
              <InfoIcon className="size-3.5" />
            </Button>
          }
        />
        <TooltipPopup side="bottom" className="max-w-80">
          {ASSIGNMENT_HELP}
        </TooltipPopup>
      </Tooltip>
    </>
  );

  return (
    <SettingsPageContainer width="wide">
      <SettingsSection
        id="settings-priority-order"
        title={priorityTitle}
        icon={<ArrowUpDownIcon className="size-3.5" />}
        variant={
          resource.error || (data && projects.length === 0)
            ? "plain"
            : "grouped"
        }
      >
        {resource.error ? (
          <Alert variant="error">
            <CircleAlertIcon />
            <AlertTitle>Scheduling priority is not available</AlertTitle>
            <AlertDescription>
              {resource.error.isAccessError
                ? "You do not have access to this organization's scheduling settings."
                : "Could not load scheduling priority and runner assignments. Try again."}
            </AlertDescription>
            <AlertAction>
              <Button
                size="sm"
                variant="outline"
                onClick={() => void resource.refresh()}
              >
                Try again
              </Button>
            </AlertAction>
          </Alert>
        ) : !data ? (
          <div role="status" aria-label="Loading scheduling priority">
            <Table aria-hidden="true">
              <PriorityTableHeader canReorder={false} />
              <TableBody>
                {[0, 1, 2].map((row) => (
                  <TableRow key={row}>
                    <TableCell>
                      <Skeleton className="h-3 w-8" />
                    </TableCell>
                    <TableCell>
                      <span className="flex items-center gap-2 py-2">
                        <Skeleton className="h-4 w-4 rounded-sm" />
                        <Skeleton className="h-3 w-32" />
                      </span>
                    </TableCell>
                    <TableCell>
                      <Skeleton className="h-5 w-44" />
                    </TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          </div>
        ) : projects.length === 0 ? (
          <Empty size="entry" panel="dashed">
            <EmptyHeader>
              <EmptyMedia variant="icon">
                <FolderCodeIcon />
              </EmptyMedia>
              <h3 className="text-sm font-medium">No projects yet</h3>
            </EmptyHeader>
          </Empty>
        ) : (
          <DndContext
            sensors={sensors}
            collisionDetection={closestCenter}
            onDragStart={({ active }) =>
              announce(String(active.id), order, "Lifted. ")
            }
            onDragOver={({ active, over }) => {
              if (over) {
                const ids = projects.map((project) => project.id);
                announce(
                  String(active.id),
                  arrayMove(
                    ids,
                    ids.indexOf(String(active.id)),
                    ids.indexOf(String(over.id)),
                  ),
                );
              }
            }}
            onDragCancel={({ active }) =>
              announce(String(active.id), order, "Cancelled. ")
            }
            onDragEnd={onDragEnd}
          >
            <SortableContext
              items={projects.map((project) => project.id)}
              strategy={verticalListSortingStrategy}
            >
              <Table
                role="table"
                aria-label="Project scheduling priority order"
                aria-busy={savingRank}
              >
                <PriorityTableHeader
                  canReorder={canManageRank && projects.length > 1}
                />
                <TableBody role="rowgroup">
                  {projects.map((project, index) => {
                    const projectAssignments = assignmentsForProject(
                      project,
                      index,
                      runners,
                    );
                    const assignableRunners = runners.filter(
                      (runner) =>
                        runnerScope(runner) === "projects" &&
                        !runnerAllowsProject(runner, project.id) &&
                        canEditRunnerProjects(
                          runner,
                          data.fleet,
                          canManageRunners,
                        ),
                    );
                    return (
                      <PriorityProjectRow
                        key={project.id}
                        project={project}
                        index={index}
                        total={projects.length}
                        assignments={projectAssignments}
                        assignableRunners={assignableRunners}
                        fleet={data.fleet}
                        canManageRank={canManageRank}
                        canManageRunners={canManageRunners}
                        busyRunners={busyRunners}
                        reorderDisabled={
                          savingRank || projects.length < 2 || liftedId !== null
                        }
                        lifted={liftedId === project.id}
                        onHandleKeyDown={onHandleKeyDown}
                        onMoveUp={() => moveProject(project.id, -1)}
                        onMoveDown={() => moveProject(project.id, 1)}
                        onAssignRunner={(runner) => {
                          void applyRunnerUpdate(
                            buildAddProjectPayload(runner, project.id),
                            `Assigned ${runner.display_name} to ${project.name}.`,
                          );
                        }}
                        onRemoveRunner={(runner) => {
                          void applyRunnerUpdate(
                            buildRemoveProjectPayload(runner, project.id),
                            `Removed ${runner.display_name} from ${project.name}.`,
                          );
                        }}
                      />
                    );
                  })}
                </TableBody>
              </Table>
            </SortableContext>
          </DndContext>
        )}
      </SettingsSection>

      {rankError ? (
        <Alert variant="error">
          <AlertDescription>{rankError}</AlertDescription>
        </Alert>
      ) : null}

      {data && !resource.error ? (
        <SettingsSection
          id="settings-runner-assignments"
          title={assignmentsTitle}
          icon={<ServerIcon className="size-3.5" />}
          variant="plain"
          headerAction={
            <a
              href={`${basePath()}/settings/runners`}
              onClick={(event) => openLink(event, "/settings/runners")}
              className={SETTINGS_HEADER_LINK_CLASSNAME}
            >
              Manage runners <ArrowRightIcon aria-hidden="true" className="size-3.5" />
            </a>
          }
        >
          {routingError ? (
            <Alert variant="error" className="mb-3">
              <AlertDescription>{routingError}</AlertDescription>
            </Alert>
          ) : null}

          {runners.length === 0 ? (
            <div className="rounded-xl border border-border/60 bg-card/40 px-4 py-6 text-sm text-muted-foreground">
              No runners enrolled yet. Add a runner in Runners settings to assign projects and priority overrides.
            </div>
          ) : (
            <div className="divide-y divide-border/50 overflow-hidden rounded-xl border border-border/60 bg-card/40">
              {runners.map((runner) => (
                <RunnerAssignmentCard
                  key={runner.id}
                  runner={runner}
                  projects={projects}
                  fleet={data.fleet}
                  canManageRunners={canManageRunners}
                  busy={busyRunners.has(runner.id)}
                  onOpenRunner={(event) =>
                    openLink(
                      event,
                      `/settings/runners/${encodeURIComponent(runner.id)}`,
                    )
                  }
                  onApplyUpdate={applyRunnerUpdate}
                />
              ))}
            </div>
          )}
        </SettingsSection>
      ) : null}

      <div
        className="sr-only"
        role="status"
        aria-live="polite"
        aria-atomic="true"
      >
        {announcement}
      </div>
    </SettingsPageContainer>
  );
}

function PriorityTableHeader({
  canReorder,
}: {
  readonly canReorder: boolean;
}): React.ReactElement {
  return (
    <TableHeader role="rowgroup">
      <TableRow role="row">
        {canReorder ? (
          <TableHead role="columnheader" className="w-10">
            <span className="sr-only">Drag</span>
          </TableHead>
        ) : null}
        <TableHead role="columnheader" className="w-14">
          Rank
        </TableHead>
        <TableHead role="columnheader" className="w-2/5">
          Project
        </TableHead>
        <TableHead role="columnheader">Runners</TableHead>
        {canReorder ? (
          <TableHead role="columnheader" className="w-24 text-right">
            Order
          </TableHead>
        ) : null}
      </TableRow>
    </TableHeader>
  );
}

function PriorityProjectRow({
  project,
  index,
  total,
  assignments,
  assignableRunners,
  fleet,
  canManageRank,
  canManageRunners,
  busyRunners,
  reorderDisabled,
  lifted,
  onHandleKeyDown,
  onMoveUp,
  onMoveDown,
  onAssignRunner,
  onRemoveRunner,
}: {
  readonly project: ProjectSummary;
  readonly index: number;
  readonly total: number;
  readonly assignments: readonly RunnerProjectAssignment[];
  readonly assignableRunners: readonly FleetRunner[];
  readonly fleet: FleetResponse;
  readonly canManageRank: boolean;
  readonly canManageRunners: boolean;
  readonly busyRunners: ReadonlySet<string>;
  readonly reorderDisabled: boolean;
  readonly lifted: boolean;
  readonly onHandleKeyDown: (event: React.KeyboardEvent, id: string) => void;
  readonly onMoveUp: () => void;
  readonly onMoveDown: () => void;
  readonly onAssignRunner: (runner: FleetRunner) => void;
  readonly onRemoveRunner: (runner: FleetRunner) => void;
}): React.ReactElement {
  const canReorder = canManageRank && total > 1;
  const {
    attributes,
    listeners,
    setNodeRef,
    setActivatorNodeRef,
    transform,
    transition,
    isDragging,
  } = useSortable({
    id: project.id,
    disabled: !canReorder || reorderDisabled,
  });

  return (
    <TableRow
      ref={setNodeRef}
      role="row"
      style={{ transform: CSS.Transform.toString(transform), transition }}
      data-state={isDragging || lifted ? "selected" : undefined}
      className={cn((isDragging || lifted) && "relative z-10")}
    >
      {canReorder ? (
        <TableCell role="cell" className="w-10">
          <Button
            ref={setActivatorNodeRef}
            {...attributes}
            {...listeners}
            onKeyDown={(event) => onHandleKeyDown(event, project.id)}
            size="icon-sm"
            variant="ghost-muted"
            aria-label={`Reorder ${project.name}`}
            aria-pressed={lifted || isDragging}
            aria-describedby={`priority-reorder-${project.id}`}
            disabled={reorderDisabled && !lifted}
            style={{ touchAction: "none" }}
          >
            <GripVerticalIcon className="size-3.5" />
          </Button>
          <span id={`priority-reorder-${project.id}`} className="sr-only">
            Press Space to lift, use arrow keys to move, Space to drop, or Escape to cancel.
          </span>
        </TableCell>
      ) : null}

      <TableCell role="cell" className="w-14 tabular-nums font-medium text-muted-foreground">
        #{index + 1}
      </TableCell>

      <TableCell role="cell" className="min-w-0 py-3">
        <span className="flex min-w-0 items-center gap-2">
          <ProjectGlyph projectId={project.id} projectName={project.name} />
          <span className="truncate text-sm font-medium">{project.name}</span>
        </span>
      </TableCell>

      <TableCell role="cell" className="py-3">
        <div className="flex flex-wrap items-center gap-1.5">
          {assignments.length === 0 ? (
            <span className="text-xs text-muted-foreground">No runners</span>
          ) : (
            assignments.map((assignment) => {
              const canRemove =
                assignment.role !== "failover" &&
                canEditRunnerProjects(
                  assignment.runner,
                  fleet,
                  canManageRunners,
                );
              const isBusy = busyRunners.has(assignment.runner.id);
              return (
                <span
                  key={assignment.runner.id}
                  className="inline-flex max-w-full items-center gap-1 rounded-md border border-border/60 bg-muted/40 px-2 py-0.5 text-xs"
                >
                  <RunnerStatusDot runner={assignment.runner} />
                  <span className="max-w-36 truncate font-medium text-foreground">
                    {assignment.runner.display_name}
                  </span>
                  <Badge
                    variant={ROLE_BADGE_VARIANTS[assignment.role]}
                    size="sm"
                  >
                    {ROLE_LABELS[assignment.role]}
                  </Badge>
                  {assignment.overrideRank !== null ? (
                    <Badge variant="outline" size="sm" className="tabular-nums">
                      P{assignment.overrideRank}
                    </Badge>
                  ) : null}
                  {assignment.capacityLimit !== null ? (
                    <Badge variant="outline" size="sm" className="tabular-nums">
                      max {assignment.capacityLimit}
                    </Badge>
                  ) : null}
                  {canRemove ? (
                    <Button
                      type="button"
                      size="icon-tiny"
                      variant="ghost-muted"
                      disabled={isBusy}
                      aria-label={`Remove ${assignment.runner.display_name} from ${project.name}`}
                      onClick={() => onRemoveRunner(assignment.runner)}
                    >
                      <MinusIcon className="size-3" />
                    </Button>
                  ) : null}
                </span>
              );
            })
          )}
          {assignableRunners.length > 0 ? (
            <Menu>
              <MenuTrigger
                render={
                  <Button
                    type="button"
                    size="icon-xs"
                    variant="outline"
                    aria-label={`Add runner to ${project.name}`}
                  >
                    <PlusIcon className="size-3.5" />
                  </Button>
                }
              />
              <MenuPopup align="start">
                {assignableRunners.map((runner) => (
                  <MenuItem
                    key={runner.id}
                    disabled={busyRunners.has(runner.id)}
                    onClick={() => onAssignRunner(runner)}
                  >
                    <RunnerStatusDot runner={runner} />
                    <span className="truncate">{runner.display_name}</span>
                  </MenuItem>
                ))}
              </MenuPopup>
            </Menu>
          ) : null}
        </div>
      </TableCell>

      {canReorder ? (
        <TableCell role="cell" className="w-24 text-right">
          <div className="inline-flex items-center gap-1">
            <Button
              type="button"
              size="icon-xs"
              variant="outline"
              aria-label={`Move ${project.name} up`}
              disabled={reorderDisabled || index === 0}
              onClick={onMoveUp}
            >
              <ArrowUpIcon className="size-3.5" />
            </Button>
            <Button
              type="button"
              size="icon-xs"
              variant="outline"
              aria-label={`Move ${project.name} down`}
              disabled={reorderDisabled || index === total - 1}
              onClick={onMoveDown}
            >
              <ArrowDownIcon className="size-3.5" />
            </Button>
          </div>
        </TableCell>
      ) : null}
    </TableRow>
  );
}

function RunnerAssignmentCard({
  runner,
  projects,
  fleet,
  canManageRunners,
  busy,
  onOpenRunner,
  onApplyUpdate,
}: {
  readonly runner: FleetRunner;
  readonly projects: readonly ProjectSummary[];
  readonly fleet: FleetResponse;
  readonly canManageRunners: boolean;
  readonly busy: boolean;
  readonly onOpenRunner: (event: React.MouseEvent<HTMLAnchorElement>) => void;
  readonly onApplyUpdate: (
    payload: RunnerRoutingUpdatePayload,
    successMessage?: string,
  ) => Promise<boolean>;
}): React.ReactElement {
  const scope = runnerScope(runner);
  const summary = runnerScopeSummary(runner);
  const canEdit = canEditRunnerRouting(runner, fleet, canManageRunners);
  const canEditProjects = canEditRunnerProjects(runner, fleet, canManageRunners);
  const canSwitchScope =
    canEdit &&
    (runner.can_edit_projects === true ||
      (runner.can_convert_scope === true && scope !== "organization"));
  const served = React.useMemo(
    () => assignmentsForRunner(runner, projects),
    [runner, projects],
  );
  const unassignedProjects = React.useMemo(
    () =>
      scope === "projects"
        ? projects.filter((project) => !runnerAllowsProject(runner, project.id))
        : [],
    [projects, runner, scope],
  );

  const scopeBadge =
    summary.kind === "dedicated" ? (
      <Badge variant="info" size="sm">
        Dedicated
      </Badge>
    ) : summary.kind === "assigned" ? (
      <Badge variant="secondary" size="sm">
        Assigned ({summary.count})
      </Badge>
    ) : summary.kind === "failover" ? (
      <Badge variant="outline" size="sm">
        All projects (failover)
      </Badge>
    ) : (
      <Badge variant="warning" size="sm">
        Unassigned
      </Badge>
    );

  return (
    <article
      aria-label={`Runner ${runner.display_name}`}
      data-testid={`runner-assignment-${runner.id}`}
      className="min-w-0 p-4"
    >
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div className="flex min-w-0 flex-wrap items-center gap-2">
          <RunnerStatusDot runner={runner} />
          <a
            href={`${basePath()}/settings/runners/${encodeURIComponent(runner.id)}`}
            onClick={onOpenRunner}
            className="truncate text-sm font-medium text-foreground hover:underline focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring rounded-sm"
          >
            {runner.display_name}
          </a>
          {scopeBadge}
          <span className="text-xs tabular-nums text-muted-foreground">
            {runner.leases.length}/{runner.capacity_limit} slots
          </span>
        </div>

        <div className="flex flex-wrap items-center gap-2">
          {canSwitchScope ? (
            <Select
              value={scope}
              disabled={busy}
              items={[
                { value: "projects", label: "Selected projects" },
                { value: "organization", label: "All projects" },
              ]}
              onValueChange={(nextScope) => {
                if (nextScope !== "projects" && nextScope !== "organization") {
                  return;
                }
                if (nextScope === scope) return;
                void onApplyUpdate(
                  buildScopeChangePayload(runner, nextScope),
                  `Updated ${runner.display_name} scope.`,
                );
              }}
            >
              <SelectTrigger
                size="xs"
                aria-label={`Scope for ${runner.display_name}`}
                className="w-auto min-w-32"
              >
                <SelectValue />
              </SelectTrigger>
              <SelectPopup>
                <SelectItem value="projects">Selected projects</SelectItem>
                <SelectItem value="organization">All projects</SelectItem>
              </SelectPopup>
            </Select>
          ) : null}

          {scope === "projects" &&
          canEditProjects &&
          unassignedProjects.length > 0 ? (
            <Menu>
              <MenuTrigger
                render={
                  <Button
                    type="button"
                    size="xs"
                    variant="outline"
                    disabled={busy}
                    aria-label={`Add project to ${runner.display_name}`}
                  >
                    <PlusIcon className="size-3.5" />
                    Add project
                  </Button>
                }
              />
              <MenuPopup align="end">
                {unassignedProjects.map((project) => (
                  <MenuItem
                    key={project.id}
                    disabled={busy}
                    onClick={() => {
                      void onApplyUpdate(
                        buildAddProjectPayload(runner, project.id),
                        `Assigned ${project.name} to ${runner.display_name}.`,
                      );
                    }}
                  >
                    <ProjectGlyph
                      projectId={project.id}
                      projectName={project.name}
                    />
                    <span className="truncate">{project.name}</span>
                  </MenuItem>
                ))}
              </MenuPopup>
            </Menu>
          ) : null}
        </div>
      </div>

      {served.length === 0 ? (
        <p className="mt-3 text-xs text-muted-foreground">
          No projects assigned to this runner.
        </p>
      ) : (
        <div className="mt-3 divide-y divide-border/50 rounded-lg border border-border/60 bg-background/60">
          {served.map((assignment) => (
            <RunnerProjectRow
              key={assignment.project.id}
              assignment={assignment}
              canEdit={canEdit}
              canRemove={scope === "projects" && canEditProjects}
              busy={busy}
              onRemove={() => {
                void onApplyUpdate(
                  buildRemoveProjectPayload(runner, assignment.project.id),
                  `Removed ${assignment.project.name} from ${runner.display_name}.`,
                );
              }}
              onSaveRankOverride={(rank) =>
                onApplyUpdate(
                  buildProjectRankOverridePayload(
                    runner,
                    assignment.project.id,
                    rank,
                  ),
                  rank === null
                    ? `Cleared priority override for ${assignment.project.name} on ${runner.display_name}.`
                    : `Set priority override ${rank} for ${assignment.project.name} on ${runner.display_name}.`,
                )
              }
              onSaveCapacityLimit={(limit) =>
                onApplyUpdate(
                  buildProjectCapacityLimitPayload(
                    runner,
                    assignment.project.id,
                    limit,
                  ),
                  limit === null
                    ? `Cleared slot limit for ${assignment.project.name} on ${runner.display_name}.`
                    : `Set max ${limit} slots for ${assignment.project.name} on ${runner.display_name}.`,
                )
              }
            />
          ))}
        </div>
      )}
    </article>
  );
}

function RunnerProjectRow({
  assignment,
  canEdit,
  canRemove,
  busy,
  onRemove,
  onSaveRankOverride,
  onSaveCapacityLimit,
}: {
  readonly assignment: RunnerProjectAssignment;
  readonly canEdit: boolean;
  readonly canRemove: boolean;
  readonly busy: boolean;
  readonly onRemove: () => void;
  readonly onSaveRankOverride: (rank: number | null) => Promise<boolean>;
  readonly onSaveCapacityLimit: (limit: number | null) => Promise<boolean>;
}): React.ReactElement {
  const { runner, project, role, orgRank, overrideRank, capacityLimit } =
    assignment;

  return (
    <div className="flex min-w-0 flex-wrap items-center justify-between gap-2 px-3 py-2 text-sm">
      <div className="flex min-w-0 items-center gap-2">
        <ProjectGlyph projectId={project.id} projectName={project.name} />
        <span className="truncate font-medium">{project.name}</span>
        <Badge variant={ROLE_BADGE_VARIANTS[role]} size="sm">
          {ROLE_LABELS[role]}
        </Badge>
      </div>

      <div className="flex flex-wrap items-center gap-1.5">
        <RankOverrideControl
          runnerName={runner.display_name}
          projectName={project.name}
          fieldId={`rank-override-${runner.id}-${project.id}`}
          orgRank={orgRank}
          overrideRank={overrideRank}
          editable={canEdit}
          busy={busy}
          onSave={onSaveRankOverride}
        />

        <CapacityLimitControl
          runnerName={runner.display_name}
          projectName={project.name}
          fieldId={`capacity-limit-${runner.id}-${project.id}`}
          runnerCapacity={runner.capacity_limit}
          capacityLimit={capacityLimit}
          editable={canEdit}
          busy={busy}
          onSave={onSaveCapacityLimit}
        />

        {canRemove ? (
          <Button
            type="button"
            size="icon-xs"
            variant="ghost-muted"
            disabled={busy}
            aria-label={`Remove ${project.name} from ${runner.display_name}`}
            onClick={onRemove}
          >
            <MinusIcon className="size-3.5" />
          </Button>
        ) : null}
      </div>
    </div>
  );
}

function RankOverrideControl({
  runnerName,
  projectName,
  fieldId,
  orgRank,
  overrideRank,
  editable,
  busy,
  onSave,
}: {
  readonly runnerName: string;
  readonly projectName: string;
  readonly fieldId: string;
  readonly orgRank: number;
  readonly overrideRank: number | null;
  readonly editable: boolean;
  readonly busy: boolean;
  readonly onSave: (rank: number | null) => Promise<boolean>;
}): React.ReactElement {
  const [open, setOpen] = React.useState(false);
  const [value, setValue] = React.useState(
    overrideRank === null ? "" : String(overrideRank),
  );
  const [validationError, setValidationError] = React.useState("");

  React.useEffect(() => {
    if (open) {
      setValue(overrideRank === null ? "" : String(overrideRank));
      setValidationError("");
    }
  }, [open, overrideRank]);

  const label =
    overrideRank !== null ? `Override: ${overrideRank}` : `Org #${orgRank + 1}`;

  if (!editable) {
    return (
      <Badge
        variant={overrideRank !== null ? "info" : "outline"}
        size="sm"
        className="tabular-nums"
      >
        {label}
      </Badge>
    );
  }

  async function handleSubmit(event: React.FormEvent): Promise<void> {
    event.preventDefault();
    const trimmed = value.trim();
    if (trimmed === "") {
      if (await onSave(null)) setOpen(false);
      return;
    }
    if (!/^\d+$/.test(trimmed) || Number(trimmed) > 2147483647) {
      setValidationError("Enter a whole number 0 or higher.");
      return;
    }
    if (await onSave(Number(trimmed))) setOpen(false);
  }

  return (
    <Popover open={open} onOpenChange={setOpen}>
      <PopoverTrigger
        render={
          <Button
            type="button"
            size="xs"
            variant={overrideRank !== null ? "secondary" : "outline"}
            disabled={busy}
            aria-label={`Priority override for ${projectName} on ${runnerName}: ${label}`}
            className="tabular-nums"
          >
            <SlidersHorizontalIcon className="size-3" />
            {label}
          </Button>
        }
      />
      <PopoverPopup width="sm" align="end">
        <form className="space-y-3" onSubmit={(event) => void handleSubmit(event)}>
          <div className="space-y-1.5">
            <Label htmlFor={fieldId}>Runner priority rank</Label>
            <Input
              id={fieldId}
              size="compact"
              type="number"
              min={0}
              max={2147483647}
              step={1}
              placeholder={`Org default (${orgRank})`}
              value={value}
              onChange={(event) => {
                setValue(event.target.value);
                setValidationError("");
              }}
              aria-invalid={Boolean(validationError)}
            />
            {validationError ? (
              <p role="alert" className="text-xs text-destructive-foreground">
                {validationError}
              </p>
            ) : (
              <p className="text-xs text-muted-foreground">
                Lower numbers run first on {runnerName}. Leave empty to inherit organization order.
              </p>
            )}
          </div>
          <div className="flex items-center justify-end gap-2">
            {overrideRank !== null ? (
              <Button
                type="button"
                size="xs"
                variant="ghost"
                disabled={busy}
                onClick={() => {
                  void onSave(null).then((ok) => {
                    if (ok) setOpen(false);
                  });
                }}
              >
                Reset
              </Button>
            ) : null}
            <Button type="submit" size="xs" disabled={busy}>
              Save
            </Button>
          </div>
        </form>
      </PopoverPopup>
    </Popover>
  );
}

function CapacityLimitControl({
  runnerName,
  projectName,
  fieldId,
  runnerCapacity,
  capacityLimit,
  editable,
  busy,
  onSave,
}: {
  readonly runnerName: string;
  readonly projectName: string;
  readonly fieldId: string;
  readonly runnerCapacity: number;
  readonly capacityLimit: number | null;
  readonly editable: boolean;
  readonly busy: boolean;
  readonly onSave: (limit: number | null) => Promise<boolean>;
}): React.ReactElement {
  const [open, setOpen] = React.useState(false);
  const [value, setValue] = React.useState(
    capacityLimit === null ? "" : String(capacityLimit),
  );
  const [validationError, setValidationError] = React.useState("");

  React.useEffect(() => {
    if (open) {
      setValue(capacityLimit === null ? "" : String(capacityLimit));
      setValidationError("");
    }
  }, [open, capacityLimit]);

  const label =
    capacityLimit === null
      ? `Inherits ${runnerCapacity}`
      : capacityLimit === 0
        ? "Paused (0)"
        : `Max ${capacityLimit} slots`;

  if (!editable) {
    return (
      <Badge
        variant={capacityLimit === 0 ? "warning" : "outline"}
        size="sm"
        className="tabular-nums"
      >
        {label}
      </Badge>
    );
  }

  async function handleSubmit(event: React.FormEvent): Promise<void> {
    event.preventDefault();
    const trimmed = value.trim();
    if (trimmed === "") {
      if (await onSave(null)) setOpen(false);
      return;
    }
    if (!/^\d+$/.test(trimmed) || Number(trimmed) > 10000) {
      setValidationError("Enter a whole number from 0 to 10000.");
      return;
    }
    if (await onSave(Number(trimmed))) setOpen(false);
  }

  return (
    <Popover open={open} onOpenChange={setOpen}>
      <PopoverTrigger
        render={
          <Button
            type="button"
            size="xs"
            variant={capacityLimit !== null ? "secondary" : "outline"}
            disabled={busy}
            aria-label={`Slot limit for ${projectName} on ${runnerName}: ${label}`}
            className="tabular-nums"
          >
            {label}
          </Button>
        }
      />
      <PopoverPopup width="sm" align="end">
        <form className="space-y-3" onSubmit={(event) => void handleSubmit(event)}>
          <div className="space-y-1.5">
            <Label htmlFor={fieldId}>Project slot limit</Label>
            <Input
              id={fieldId}
              size="compact"
              type="number"
              min={0}
              max={10000}
              step={1}
              placeholder={`Inherit runner total (${runnerCapacity})`}
              value={value}
              onChange={(event) => {
                setValue(event.target.value);
                setValidationError("");
              }}
              aria-invalid={Boolean(validationError)}
            />
            {validationError ? (
              <p role="alert" className="text-xs text-destructive-foreground">
                {validationError}
              </p>
            ) : (
              <p className="text-xs text-muted-foreground">
                0 stops new work for {projectName} on {runnerName}. Leave empty to inherit {runnerCapacity} total slots.
              </p>
            )}
          </div>
          <div className="flex items-center justify-end gap-2">
            {capacityLimit !== null ? (
              <Button
                type="button"
                size="xs"
                variant="ghost"
                disabled={busy}
                onClick={() => {
                  void onSave(null).then((ok) => {
                    if (ok) setOpen(false);
                  });
                }}
              >
                Inherit
              </Button>
            ) : null}
            <Button type="submit" size="xs" disabled={busy}>
              Save
            </Button>
          </div>
        </form>
      </PopoverPopup>
    </Popover>
  );
}
