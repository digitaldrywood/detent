import { useNavigate, useRouter } from "@tanstack/react-router";
import React from "react";

import { routerBasePath, withoutBasePath } from "../../../runtime/basePath.ts";
import { useAccountBootstrap } from "../../account/context.ts";
import { useClient } from "../../client.ts";
import { newIssueProjects, useNewIssue } from "../NewIssue.tsx";
import { canAccessBacklogTriage, createTriageHttpClient, type TriageHttpClient, type TriageSession } from "./triageHttp.ts";

interface TriageBoardLocation {
  readonly path: string;
  readonly search: Record<string, unknown>;
}

declare module "@tanstack/react-router" {
  interface HistoryState {
    triageBoard?: TriageBoardLocation;
  }
}

export interface TriageAccess {
  readonly api: TriageHttpClient;
  readonly organizationId: string;
  readonly projectId: string;
}

export function useTriageAccess(projectId: string | null): TriageAccess | null {
  const client = useClient();
  const account = useAccountBootstrap();
  const newIssue = useNewIssue();
  const organizationId = account?.organization.id ?? client.bootstrap.organization?.id ?? null;
  const role = account?.actor.role;
  const writable = newIssueProjects((account?.projects ?? []).filter((project) => project.id === projectId), null, role);
  const allowed = canAccessBacklogTriage({
    projectId,
    canCreate: newIssue.canCreate && writable.length > 0,
    actorRole: role,
    organizationId,
  });
  const csrfToken = client.http.csrfToken;
  return React.useMemo(() => {
    if (!allowed || organizationId === null || projectId === null) return null;
    return { api: createTriageHttpClient({ organizationId, csrfToken }), organizationId, projectId };
  }, [allowed, organizationId, projectId, csrfToken]);
}

export function useOpenTriageSessions(access: TriageAccess | null, backlogCount?: number): readonly [readonly TriageSession[], () => void] {
  const [sessions, setSessions] = React.useState<readonly TriageSession[]>([]);
  const request = React.useRef(0);
  const reload = React.useCallback(() => {
    const current = ++request.current;
    const publish = (next: readonly TriageSession[]) => {
      if (current === request.current) setSessions(next);
    };
    if (access === null) {
      publish([]);
      return;
    }
    access.api.listSessions(access.projectId).then(
      (response) => publish(response.sessions.filter((session) =>
        session.status === "waiting" || session.status === "active" && (session.total_items === 0 || session.pending_items > 0))),
      () => publish([]),
    );
  }, [access]);
  React.useEffect(reload, [reload, backlogCount]);
  return [sessions, reload];
}

export function useTriageNavigation(projectId: string | null) {
  const navigate = useNavigate();
  const router = useRouter();
  const slug = useAccountBootstrap()?.projects.find((project) => project.id === projectId)?.slug;

  const openSession = React.useCallback((sessionId: string) => {
    if (projectId === null) return;
    const { pathname, search, state } = router.state.location;
    const triageBoard = state.triageBoard ?? { path: withoutBasePath(pathname, routerBasePath()), search };
    const readable = slug && document.querySelector('meta[name="detent-router-base"]') !== null;
    void navigate({
      to: readable ? "/$projectSlug/triage/$sessionId" : "/work/p/$projectId/triage/$sessionId",
      params: { projectSlug: slug, projectId, sessionId },
      search: {},
      state: { triageBoard },
    } as never);
  }, [navigate, projectId, router, slug]);

  const openBoard = React.useCallback(() => {
    const board = router.state.location.state.triageBoard;
    void navigate({ to: board?.path ?? "/work", search: board?.search ?? {} } as never);
  }, [navigate, router]);

  return { openSession, openBoard };
}
