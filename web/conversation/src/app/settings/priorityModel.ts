import type {
  FleetResponse,
  FleetRunner,
  ProjectSummary,
  RunnerRouting,
} from "../../contracts/account.ts";

export type RunnerAssignmentRole = "dedicated" | "assigned" | "failover";

export interface RunnerProjectAssignment {
  readonly runner: FleetRunner;
  readonly project: ProjectSummary;
  readonly role: RunnerAssignmentRole;
  readonly orgRank: number;
  readonly overrideRank: number | null;
  readonly effectiveRank: number;
  readonly capacityLimit: number | null;
  readonly effectiveCapacity: number | null;
  readonly usedSlots: number | null;
}

export type RunnerScopeSummary =
  | { readonly kind: "dedicated"; readonly projectId: string }
  | { readonly kind: "assigned"; readonly count: number }
  | { readonly kind: "failover" }
  | { readonly kind: "unassigned" };

export function runnerRoutingOrDefault(runner: FleetRunner): RunnerRouting {
  return (
    runner.routing ?? {
      scope: "projects",
      display_name: runner.display_name,
      state: runner.state,
      capacity_limit: runner.capacity_limit,
      project_ids: [],
      tags: [...(runner.tags ?? [])],
      isolation_tier: runner.isolation_tier ?? "sandbox",
      host_services: [],
      availability: runner.availability ?? {
        timezone: "",
        windows: [],
        hard_deadline: "",
      },
    }
  );
}

export function runnerScope(runner: FleetRunner): "organization" | "projects" {
  return runner.routing?.scope === "organization" ? "organization" : "projects";
}

export function runnerScopeSummary(runner: FleetRunner): RunnerScopeSummary {
  if (runnerScope(runner) === "organization") {
    return { kind: "failover" };
  }
  const projectIds = runner.routing?.project_ids ?? [];
  if (projectIds.length === 0) {
    return { kind: "unassigned" };
  }
  if (projectIds.length === 1) {
    return { kind: "dedicated", projectId: projectIds[0]! };
  }
  return { kind: "assigned", count: projectIds.length };
}

export function runnerAllowsProject(
  runner: FleetRunner,
  projectId: string,
): boolean {
  if (runnerScope(runner) === "organization") return true;
  return (runner.routing?.project_ids ?? []).includes(projectId);
}

export function runnerRoleForProject(
  runner: FleetRunner,
  projectId: string,
): RunnerAssignmentRole | null {
  if (runnerScope(runner) === "organization") {
    return "failover";
  }
  const projectIds = runner.routing?.project_ids ?? [];
  if (!projectIds.includes(projectId)) return null;
  return projectIds.length === 1 ? "dedicated" : "assigned";
}

export function canEditRunnerRouting(
  runner: FleetRunner,
  fleet: FleetResponse,
  canManageRunners: boolean,
): boolean {
  return (
    runner.routing !== undefined &&
    (runner.editable ?? fleet.editable) !== false &&
    (canManageRunners || runner.editable === true)
  );
}

export function canEditRunnerProjects(
  runner: FleetRunner,
  fleet: FleetResponse,
  canManageRunners: boolean,
): boolean {
  return (
    canEditRunnerRouting(runner, fleet, canManageRunners) &&
    runner.can_edit_projects === true
  );
}

export function orderedProjectsFromRank(
  projects: readonly ProjectSummary[],
  rankProjectIds: readonly string[],
): readonly ProjectSummary[] {
  const byId = new Map(projects.map((project) => [project.id, project]));
  const seen = new Set<string>();
  const ordered: ProjectSummary[] = [];
  for (const id of rankProjectIds) {
    const project = byId.get(id);
    if (project && !seen.has(id)) {
      ordered.push(project);
      seen.add(id);
    }
  }
  for (const project of projects) {
    if (!seen.has(project.id)) {
      ordered.push(project);
      seen.add(project.id);
    }
  }
  return ordered;
}

export function assignmentsForProject(
  project: ProjectSummary,
  orgRank: number,
  runners: readonly FleetRunner[],
): readonly RunnerProjectAssignment[] {
  const roleWeight: Record<RunnerAssignmentRole, number> = {
    dedicated: 0,
    assigned: 1,
    failover: 2,
  };
  const items: RunnerProjectAssignment[] = [];
  for (const runner of runners) {
    const role = runnerRoleForProject(runner, project.id);
    if (role === null) continue;
    const overrideRaw = runner.routing?.project_ranks?.[project.id];
    const overrideRank =
      typeof overrideRaw === "number" && Number.isInteger(overrideRaw)
        ? overrideRaw
        : null;
    const limitRaw = runner.routing?.project_capacity_limits?.[project.id];
    const capacityLimit =
      typeof limitRaw === "number" && Number.isInteger(limitRaw)
        ? limitRaw
        : null;
    const projectCap = runner.capacity_configuration?.projects?.[project.id];
    items.push({
      runner,
      project,
      role,
      orgRank,
      overrideRank,
      effectiveRank: overrideRank ?? orgRank,
      capacityLimit,
      effectiveCapacity: projectCap?.effective ?? null,
      usedSlots: projectCap?.used ?? null,
    });
  }
  return items.sort(
    (left, right) =>
      roleWeight[left.role] - roleWeight[right.role] ||
      left.effectiveRank - right.effectiveRank ||
      left.runner.display_name.localeCompare(right.runner.display_name),
  );
}

export function assignmentsForRunner(
  runner: FleetRunner,
  orderedProjects: readonly ProjectSummary[],
): readonly RunnerProjectAssignment[] {
  const items: RunnerProjectAssignment[] = [];
  orderedProjects.forEach((project, orgRank) => {
    const role = runnerRoleForProject(runner, project.id);
    if (role === null) return;
    const overrideRaw = runner.routing?.project_ranks?.[project.id];
    const overrideRank =
      typeof overrideRaw === "number" && Number.isInteger(overrideRaw)
        ? overrideRaw
        : null;
    const limitRaw = runner.routing?.project_capacity_limits?.[project.id];
    const capacityLimit =
      typeof limitRaw === "number" && Number.isInteger(limitRaw)
        ? limitRaw
        : null;
    const projectCap = runner.capacity_configuration?.projects?.[project.id];
    items.push({
      runner,
      project,
      role,
      orgRank,
      overrideRank,
      effectiveRank: overrideRank ?? orgRank,
      capacityLimit,
      effectiveCapacity: projectCap?.effective ?? null,
      usedSlots: projectCap?.used ?? null,
    });
  });
  return items.sort(
    (left, right) =>
      left.effectiveRank - right.effectiveRank ||
      left.orgRank - right.orgRank ||
      left.project.name.localeCompare(right.project.name),
  );
}

export interface RunnerRoutingUpdatePayload {
  readonly runner: string;
  readonly revision: number;
  readonly scope?: "projects" | "organization";
  readonly projectRanks?: Readonly<Record<string, number>>;
  readonly projectCapacityLimits?: Readonly<Record<string, number>> | null;
  readonly idempotencyKey?: string;
  readonly displayName: string;
  readonly tags: readonly string[];
  readonly state: string;
  readonly capacityLimit: number;
  readonly projectIds: readonly string[];
  readonly isolationTier?: string;
  readonly hostServices?: readonly string[];
  readonly availability?: RunnerRouting["availability"];
}

function baseRoutingPayload(
  runner: FleetRunner,
  overrides: {
    readonly scope?: "projects" | "organization";
    readonly projectIds?: readonly string[];
    readonly projectRanks?: Readonly<Record<string, number>>;
    readonly projectCapacityLimits?: Readonly<Record<string, number>>;
    readonly capacityLimitsChanged?: boolean;
  },
): RunnerRoutingUpdatePayload {
  const routing = runnerRoutingOrDefault(runner);
  const nextScope = overrides.scope ?? routing.scope ?? "projects";
  const nextProjectIds =
    nextScope === "organization"
      ? []
      : [...(overrides.projectIds ?? routing.project_ids)];
  return {
    runner: runner.id,
    revision: runner.revision ?? 0,
    scope: nextScope,
    displayName: routing.display_name,
    tags: [...routing.tags],
    state: routing.state,
    capacityLimit: routing.capacity_limit,
    projectIds: nextProjectIds,
    ...(overrides.projectRanks !== undefined
      ? { projectRanks: overrides.projectRanks }
      : {}),
    ...(overrides.capacityLimitsChanged &&
    overrides.projectCapacityLimits !== undefined
      ? {
          projectCapacityLimits: overrides.projectCapacityLimits,
          idempotencyKey: crypto.randomUUID(),
        }
      : {}),
    isolationTier: routing.isolation_tier,
    hostServices: [...routing.host_services],
    availability: routing.availability,
  };
}

export function buildAddProjectPayload(
  runner: FleetRunner,
  projectId: string,
): RunnerRoutingUpdatePayload {
  const routing = runnerRoutingOrDefault(runner);
  const projectIds = [...new Set([...routing.project_ids, projectId])];
  return baseRoutingPayload(runner, { scope: "projects", projectIds });
}

export function buildRemoveProjectPayload(
  runner: FleetRunner,
  projectId: string,
): RunnerRoutingUpdatePayload {
  const routing = runnerRoutingOrDefault(runner);
  const projectIds = routing.project_ids.filter((id) => id !== projectId);
  const currentLimits = routing.project_capacity_limits ?? {};
  const hadLimit = Object.prototype.hasOwnProperty.call(
    currentLimits,
    projectId,
  );
  const nextLimits: Record<string, number> = { ...currentLimits };
  delete nextLimits[projectId];
  return baseRoutingPayload(runner, {
    scope: "projects",
    projectIds,
    ...(hadLimit
      ? { projectCapacityLimits: nextLimits, capacityLimitsChanged: true }
      : {}),
  });
}

export function buildScopeChangePayload(
  runner: FleetRunner,
  scope: "projects" | "organization",
  fallbackProjectIds: readonly string[] = [],
): RunnerRoutingUpdatePayload {
  const routing = runnerRoutingOrDefault(runner);
  const projectIds =
    scope === "organization"
      ? []
      : routing.project_ids.length > 0
        ? routing.project_ids
        : fallbackProjectIds;
  const currentLimits = routing.project_capacity_limits ?? {};
  if (scope === "projects") {
    const allowed = new Set(projectIds);
    const filteredLimits: Record<string, number> = {};
    let changed = false;
    for (const [id, limit] of Object.entries(currentLimits)) {
      if (allowed.has(id)) {
        filteredLimits[id] = limit;
      } else {
        changed = true;
      }
    }
    return baseRoutingPayload(runner, {
      scope,
      projectIds,
      ...(changed
        ? { projectCapacityLimits: filteredLimits, capacityLimitsChanged: true }
        : {}),
    });
  }
  return baseRoutingPayload(runner, { scope, projectIds: [] });
}

export function buildProjectRankOverridePayload(
  runner: FleetRunner,
  projectId: string,
  rank: number | null,
): RunnerRoutingUpdatePayload {
  const routing = runnerRoutingOrDefault(runner);
  const nextRanks: Record<string, number> = { ...(routing.project_ranks ?? {}) };
  if (rank === null) {
    delete nextRanks[projectId];
  } else {
    nextRanks[projectId] = rank;
  }
  return baseRoutingPayload(runner, { projectRanks: nextRanks });
}

export function buildProjectCapacityLimitPayload(
  runner: FleetRunner,
  projectId: string,
  limit: number | null,
): RunnerRoutingUpdatePayload {
  const routing = runnerRoutingOrDefault(runner);
  const nextLimits: Record<string, number> = {
    ...(routing.project_capacity_limits ?? {}),
  };
  if (limit === null) {
    delete nextLimits[projectId];
  } else {
    nextLimits[projectId] = limit;
  }
  return baseRoutingPayload(runner, {
    projectCapacityLimits: nextLimits,
    capacityLimitsChanged: true,
  });
}
