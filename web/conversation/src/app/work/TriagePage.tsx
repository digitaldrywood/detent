import { useNavigate, useParams, useRouteContext } from "@tanstack/react-router";
import React from "react";

import { useShell } from "../App.tsx";
import { useClient } from "../client.ts";
import { usePageTitle } from "../pageTitle.ts";
import { TriageLauncherDialog } from "./components/TriageLauncherDialog.tsx";
import { TriageSessionRoute, TriageUnavailable } from "./components/TriageSessionRoute.tsx";
import { useOpenTriageSessions, useTriageAccess, useTriageNavigation } from "./lib/triageRoute.ts";
import { useWorkHttp } from "./lib/useWork.ts";

export function TriagePage(): React.ReactElement | null {
  const navigate = useNavigate();
  const client = useClient();
  const events = useWorkHttp();
  const { projectId: focusedProjectId } = useShell();
  const params = useParams({ strict: false }) as { sessionId: string; projectId?: string };
  const context = useRouteContext({ strict: false }) as { resolvedProjectId?: string };
  const projectId = context.resolvedProjectId ?? params.projectId ?? "";
  const projectName = client.bootstrap.projects.find((project) => project.id === projectId)?.name ?? projectId;
  usePageTitle("Triage", projectName);
  const access = useTriageAccess(projectId);
  const [sessions, reloadSessions] = useOpenTriageSessions(access);
  const { openSession, openBoard } = useTriageNavigation(projectId);
  const [launcherOpen, setLauncherOpen] = React.useState(false);

  const initialFocusedRef = React.useRef(focusedProjectId);
  const leftProject =
    (focusedProjectId !== null && focusedProjectId !== projectId) ||
    (initialFocusedRef.current !== null && focusedProjectId === null);
  React.useEffect(() => {
    if (leftProject) void navigate({ to: "/work", replace: true });
  }, [leftProject, navigate]);

  if (leftProject) return null;
  if (access === null) {
    return <TriageUnavailable message="You don't have permission to triage this project." onBack={openBoard} />;
  }
  return (
    <>
      <TriageSessionRoute
        sessionId={params.sessionId}
        organizationId={access.organizationId}
        projectId={projectId}
        projectName={projectName}
        projects={client.bootstrap.projects}
        sessions={sessions}
        api={access.api}
        events={events}
        onBack={openBoard}
        onSwitchSession={openSession}
        onNewSession={() => setLauncherOpen(true)}
        onApplied={reloadSessions}
      />
      <TriageLauncherDialog
        open={launcherOpen}
        organizationId={access.organizationId}
        projectId={projectId}
        projectName={projectName}
        api={access.api}
        onClose={() => setLauncherOpen(false)}
        onSessionReady={(created) => {
          setLauncherOpen(false);
          reloadSessions();
          openSession(created.session.id);
        }}
      />
    </>
  );
}
