import type { AccountProject, FleetRunner } from "../../contracts/account.ts";

const PROBLEMS: Record<string, { summary: string; impact: string; action: string }> = {
  settings_invalid: { summary: "Project settings could not be loaded", impact: "This runner cannot prepare work with these settings.", action: "Runner operator: validate this project's detent.yaml and WORKFLOW.md in the runner's logs." },
  settings_rejected: { summary: "Runner settings could not be applied", impact: "The requested routing settings have not taken effect.", action: "Runner operator: check routing cache permissions and configured host services." },
  tier_unavailable: { summary: "Required isolation is unavailable", impact: "Work requiring this isolation cannot start on this runner.", action: "Runner operator: repair the configured sandbox tooling." },
  backend_probe_failed: { summary: "Agent backend readiness check did not complete", impact: "Work using this backend may not start on this runner until the check passes.", action: "Runner operator: check the backend's probe in the runner's logs and let its next heartbeat refresh readiness." },
  backend_missing: { summary: "Configured agent backend is unavailable", impact: "Work using this backend cannot start on this runner.", action: "Runner operator: install the configured backend and verify its command runs." },
  host_service_unreachable: { summary: "Required host service is unreachable", impact: "Work requiring this service cannot start on this runner.", action: "Runner operator: start the configured host service and check its socket or port." },
  keep_awake_failed: { summary: "Runner cannot keep the host awake", impact: "Host sleep may interrupt current work.", action: "Runner operator: repair the host sleep inhibitor and its permissions." },
  version_unsupported: { summary: "Runner version is unsupported", impact: "This runner cannot take new work from this Hub.", action: "Runner operator: upgrade Detent to the Hub's supported version." },
  platform_incompatible: { summary: "Runner platform is incompatible with this project", impact: "This runner cannot claim work for this project.", action: "Remove this project from this runner or enroll a runner matching the required OS and architecture." },
  tool_missing: { summary: "Required host tools are missing", impact: "This runner cannot claim work for this project until the tools are installed.", action: "Install the missing tools from Fleet → Manage." },
};

export interface RunnerFinding {
  readonly id: string;
  readonly runners: FleetRunner[];
  readonly project: string;
  readonly summary: string;
  readonly impact: string;
  readonly action: string | null;
  readonly fixCommand: string | null;
  readonly manageHref?: string | null;
}

function problemSummary(subject: string, message: string, fallback: string, stopped: readonly string[]): string {
  const hasSpecific = subject !== "" || message !== "";
  const detail = subject && message
    ? message.toLowerCase().startsWith(`${subject.toLowerCase()}:`) ? message : `${subject}: ${message}`
    : message || (subject ? `${subject}: ${fallback}` : fallback);
  if (stopped.length === 0) return detail;
  return hasSpecific
    ? `Not taking work because ${detail}`
    : `Not taking work because ${fallback.charAt(0).toLowerCase()}${fallback.slice(1)}`;
}

export function runnerManagePath(runnerId: string): string {
  return `/settings/runners/${encodeURIComponent(runnerId)}`;
}

export function runnerFindings(runners: readonly FleetRunner[], projects: readonly AccountProject[]): RunnerFinding[] {
  const rows = new Map<string, RunnerFinding>();
  for (const runner of runners) {
    const connection = runner.connection_health ?? runner.health;
    if (["revoked", "expired"].includes(connection)) continue;
    const stopped = [connection === "offline" || connection === "unknown" ? "offline" : "", runner.state !== "active" ? runner.state : ""].filter(Boolean);
    const runnerName = runner.display_name || runner.hostname;
    const missingToolsByProject = new Map<string, string[]>();

    for (const problem of runner.problems ?? []) {
      const projectId = problem.project_id ?? "";
      const project = projects.find((entry) => entry.id === projectId);
      const projectName = project?.name ?? (projectId ? "Project unavailable to you" : "Assigned projects");

      if (problem.code === "tool_missing") {
        const list = missingToolsByProject.get(projectId) ?? [];
        const toolName = problem.subject?.trim() || problem.message?.trim() || "required tool";
        if (!list.includes(toolName)) list.push(toolName);
        missingToolsByProject.set(projectId, list);
        continue;
      }

      if (problem.code === "platform_incompatible") {
        const message = problem.message?.trim() || "unsupported OS/architecture";
        const id = JSON.stringify(["platform_incompatible", runner.id, projectId, message]);
        if (!rows.has(id)) {
          rows.set(id, {
            id,
            runners: [runner],
            project: projectName,
            summary: `${runnerName} cannot run ${projectName} — ${message}`,
            impact: "",
            action: null,
            fixCommand: null,
            manageHref: runnerManagePath(runner.id),
          });
        }
        continue;
      }

      const subject = problem.subject?.trim() ?? "";
      const message = problem.message?.trim() ?? "";
      const fixHint = problem.fix_hint?.trim() ?? "";
      const fixCommand = problem.fix_command?.trim() ?? "";
      const id = JSON.stringify([problem.code, projectId, subject, problem.check?.trim() ?? "", message, fixHint, fixCommand, stopped]);
      const existing = rows.get(id);
      if (existing) {
        if (!existing.runners.some((entry) => entry.id === runner.id)) existing.runners.push(runner);
        continue;
      }
      const content = PROBLEMS[problem.code] ?? { summary: "Runner check needs attention", impact: "This runner may be unable to prepare work.", action: "Runner operator: inspect the failed local check in the runner's logs." };
      rows.set(id, {
        id,
        runners: [runner],
        project: projectName,
        summary: problemSummary(subject, message, content.summary, stopped),
        impact: stopped.length > 0 ? `This runner is ${stopped.join(" and ")}. ${content.impact}` : content.impact,
        action: fixHint || (fixCommand ? null : content.action),
        fixCommand: fixCommand || null,
      });
    }

    for (const [projectId, tools] of missingToolsByProject) {
      tools.sort((a, b) => a.localeCompare(b));
      const project = projects.find((entry) => entry.id === projectId);
      const projectName = project?.name ?? (projectId ? "Project unavailable to you" : "Assigned projects");
      const id = JSON.stringify(["tool_missing", runner.id, projectId, tools]);
      rows.set(id, {
        id,
        runners: [runner],
        project: projectName,
        summary: `${runnerName} cannot run ${projectName} — missing required ${tools.length === 1 ? "tool" : "tools"} (${tools.join(", ")})`,
        impact: "",
        action: null,
        fixCommand: null,
        manageHref: runnerManagePath(runner.id),
      });
    }
  }
  return [...rows.values()];
}
