import type { ProjectIconChoice } from "../../contracts/projectIcon.ts";
import { AccessKeys, CreatedAccessKey, KeyContext, KeyPolicy, OAuthGrants, type CreateAccessKey, type PersonalKeyPolicy } from "../../contracts/accessKeys.ts";
import { CloudModelSelection, type CloudSelection, type RunnerRouting } from "../../contracts/account.ts";
import { IssueIntake, type IntakeCommand } from "../../contracts/githubIntake.ts";
// The hosted account API client.
//
// `runtime/rpc/http.ts` is the conversation client's own transport and stays
// that way: this is the same shape for the account surface of
// the Hub account API — cookie session, `X-CSRF-Token` on
// every mutation, an `idempotency_key` in every non-GET body, and the native
// `{code, message, details?}` error decoded into one typed failure. It returns
// promises rather than effects because these screens are ordinary React data
// loads with no stream behind them.
import * as Schema from "effect/Schema";
import type * as SchemaAST from "effect/SchemaAST";
import type * as SchemaIssue from "effect/SchemaIssue";

import {
  DailySummaryPreference,
  ReleaseNotesPage,
  GitHubRepositories,
  CreatedOperatorAPIKey,
  OperatorAPIKeys,
  AICredits,
  BillingReport,
  BillingUsageReport,
  CheckoutResponse,
  CreateOrganizationResponse,
  OrganizationLogo,
  FleetResponse,
  UpdatesReport,
  FleetNamesResponse,
  RunnerCapacityRead,
  RunnerHostHour,
  Member,
  MembersResponse,
  Onboarding,
  OnboardingProgress,
  PlanReport,
  PolicyApproval,
  ProjectIntegration,
  ProjectSecretStatus,
  SlackIntegrationStatus,
  SpritePool,
  ProjectSpriteAllocation,
  ProjectSpriteMetrics,
  ProjectsResponse,
  ReporterTemplates,
  OrganizationProjectRank,
  type ProjectGrant,
  RunnerEnrollment,
  type WorkflowState,
} from "../../contracts/account.ts";
import { isApiError } from "../../contracts/index.ts";
import { hubPath } from "../../runtime/basePath.ts";
import { WorkAttachment } from "../../contracts/workAttachments.ts";
import { DiagnosticsReport, HealthFindingsRead } from "../../contracts/diagnostics.ts";
import { ActivityReport, type ActivityFilters } from "../../contracts/activity.ts";
import { OrganizationReports, ReportsFacets, ReportsReport, ReportShippedSummary, type ReportsCustomRange, type ReportsFilters, type ReportsRange } from "../../contracts/reports.ts";
import { SpriteSpendReport } from "../../contracts/usage.ts";
import { clearBoardCache } from "../work/lib/boardStore.ts";

type DecodeDiagnostic = { kind: "schema decode"; path: string; expected: string };

const decodeDiagnostics = new WeakMap<AccountError, DecodeDiagnostic>();

function expectedType(ast: SchemaAST.AST): string {
  switch (ast._tag) {
    case "String": return "string";
    case "Number": return "number";
    case "Boolean": return "boolean";
    case "Null": return "null";
    case "Undefined": return "undefined";
    case "Objects": return "object";
    case "Arrays": return "array";
    case "Union": return [...new Set(ast.types.map(expectedType))].join(" | ");
    default: return "schema-defined type";
  }
}

function decodeDiagnostic(issue: SchemaIssue.Issue, path = "", parent?: SchemaAST.AST): DecodeDiagnostic {
  switch (issue._tag) {
    case "Pointer": {
      const suffix = issue.path.map((key) => {
        if (parent?._tag === "Arrays" && typeof key === "number" && Number.isSafeInteger(key) && key >= 0) return `[${key}]`;
        if (parent?._tag === "Objects" && parent.propertySignatures.some((property) => property.name === key)) return `[${JSON.stringify(key)}]`;
        return "[<key>]";
      }).join("");
      return decodeDiagnostic(issue.issue, path + suffix);
    }
    case "AnyOf": {
      const nested = issue.issues.find((child) => child._tag === "Composite" || child._tag === "Pointer");
      return nested ? decodeDiagnostic(nested, path, issue.ast) : { kind: "schema decode", path, expected: expectedType(issue.ast) };
    }
    case "Composite": return decodeDiagnostic(issue.issues[0], path, issue.ast);
    case "Encoding":
    case "Filter": return decodeDiagnostic(issue.issue, path, parent);
    default: return { kind: "schema decode", path, expected: "ast" in issue ? expectedType(issue.ast) : "schema-defined type" };
  }
}

export function accountErrorDiagnostic(error: unknown): DecodeDiagnostic | { kind: "http"; status: number } | { kind: "network" } {
  if (error instanceof AccountError) {
    const decode = decodeDiagnostics.get(error);
    if (decode) return decode;
    if (Number.isInteger(error.status) && error.status >= 100 && error.status <= 599) return { kind: "http", status: error.status };
  }
  return { kind: "network" };
}

/** A decoded failure from the hosted API, or the network under it. */
export class AccountError extends Error {
  readonly status: number;
  readonly code: string;
  readonly details: unknown;

  constructor(input: { status: number; code: string; message: string; details?: unknown }) {
    super(input.message);
    this.name = "AccountError";
    this.status = input.status;
    this.code = input.code;
    this.details = input.details ?? null;
  }

  /** True for the two statuses every screen turns into a friendly state. */
  get isAccessError(): boolean {
    return this.status === 403 || this.status === 404;
  }

  get isConflict(): boolean {
    return this.status === 409;
  }
}

export type FetchLike = (input: string, init?: RequestInit) => Promise<Response>;

export interface AccountApiOptions {
  /** Origin the API is served from. Empty string for same-origin. */
  readonly origin: string;
  /** `api_base` from the bootstrap payload, e.g. `/api/v2/organizations/org_1`. */
  readonly apiBase: string;
  readonly csrfToken: string;
  readonly fetch?: FetchLike;
}

const MUTATION_METHODS = new Set(["POST", "PATCH", "PUT", "DELETE"]);

function messageForStatus(status: number): string {
  if (status === 401) return "Your session has expired. Sign in again.";
  if (status === 403) return "You do not have permission to do that.";
  if (status === 404) return "That is not available on this organization.";
  if (status === 409) return "Somebody else changed this first.";
  if (status >= 500) return "The hub could not complete the request.";
  return `The request failed (${status}).`;
}

function failure(status: number, body: unknown): AccountError {
  if (isApiError(body)) {
    const error = body as { code: string; message: string; details?: unknown };
    return new AccountError({
      status,
      code: error.code,
      message: error.message.length > 0 ? error.message : messageForStatus(status),
      details: error.details ?? null,
    });
  }
  return new AccountError({
    status,
    code: status === 404 ? "not_found" : status === 403 ? "forbidden" : "invalid",
    message: typeof body === "object" && body !== null && "message" in body && typeof body.message === "string" && body.message.length > 0
      ? body.message
      : messageForStatus(status),
  });
}

const REPORT_FILTER_PARAMS = [
  ["labels", "labels"],
  ["priorities", "priorities"],
  ["types", "types"],
  ["filedBy", "filed_by"],
  ["runners", "runners"],
  ["models", "models"],
  ["stages", "stages"],
] as const satisfies readonly (readonly [keyof ReportsFilters, string])[];

/** The Reports query string: a project or `all`, a preset or custom range, and each filter value as its own parameter. */
export function reportsQuery(project: string, range: ReportsRange | ReportsCustomRange, filters?: ReportsFilters): string {
  const pairs: [string, string][] = [["project", project]];
  if (typeof range === "string") pairs.push(["range", range]);
  else pairs.push(["from", range.from], ["to", range.to]);
  for (const [key, param] of REPORT_FILTER_PARAMS) {
    for (const value of filters?.[key] ?? []) pairs.push([param, value]);
  }
  return pairs.map(([key, value]) => `${key}=${encodeURIComponent(value)}`).join("&");
}

/** A decoder that accepts a 204 with no body. */
const Empty = Schema.Struct({});

export function makeAccountApi(options: AccountApiOptions) {
  const doFetch: FetchLike = options.fetch ?? ((input, init) => globalThis.fetch(input, init));
  const base = options.apiBase;

  async function send<A>(
    schema: Schema.Codec<A, any, never, never> | null,
    method: string,
    path: string,
    body?: unknown,
    signal?: AbortSignal,
    responseHeaders?: (headers: Headers) => void,
  ): Promise<A> {
    const headers: Record<string, string> = { Accept: "application/json" };
    if (body !== undefined && !(body instanceof FormData)) headers["Content-Type"] = "application/json";
    if (MUTATION_METHODS.has(method)) headers["X-CSRF-Token"] = options.csrfToken;
    let response: Response;
    try {
      response = await doFetch(`${options.origin}${path}`, {
        method,
        credentials: "same-origin",
        headers,
        signal,
        ...(body === undefined ? {} : { body: body instanceof FormData ? body : JSON.stringify(body) }),
      });
    } catch (cause) {
      throw new AccountError({
        status: 0,
        code: "network",
        message: cause instanceof Error ? cause.message : String(cause),
      });
    }
    const text = await response.text();
    let parsed: unknown = undefined;
    if (text.length > 0) {
      try {
        parsed = JSON.parse(text);
      } catch {
        parsed = undefined;
      }
    }
    if (!response.ok) throw failure(response.status, parsed);
    responseHeaders?.(response.headers);
    if (schema === null) return undefined as A;
    try {
      return Schema.decodeUnknownSync(schema)(parsed ?? {});
    } catch (cause) {
      const error = new AccountError({
        status: response.status,
        code: "invalid",
        message: `The hub returned an unexpected payload: ${
          cause instanceof Error ? cause.message : String(cause)
        }`,
      });
      if (Schema.isSchemaError(cause)) decodeDiagnostics.set(error, decodeDiagnostic(cause.issue));
      throw error;
    }
  }

  const project = (projectId: string) => `${base}/projects/${encodeURIComponent(projectId)}`;

  const organizationId = base.split("/organizations/")[1]?.split("/")[0] ?? "";
  const cloudOrganization = `/api/cloud/organizations/${organizationId}`;
  return {
    githubRepositories: () => send(GitHubRepositories, "GET", "/api/cloud/account/github/repositories"),
    connectGitHub: (returnTo: string) => send(Schema.Struct({ url: Schema.String }), "POST", "/api/cloud/account/github/connect", { return_to: returnTo }),
    releaseNotes: (cursor?: string) => send(ReleaseNotesPage, "GET", `${base}/release-notes${cursor ? `?cursor=${encodeURIComponent(cursor)}` : ""}`),
    markReleaseNotesSeen: () => send(ReleaseNotesPage, "PUT", `${base}/release-notes/seen`, {}),
    widgetToken: () => send(Schema.Struct({ token: Schema.String }), "POST", `${base}/widget-token`, {}),
    dailySummaryPreference: () => send(DailySummaryPreference, "GET", `${base}/daily-summary-preference`),
    saveDailySummaryPreference: (value: Pick<typeof DailySummaryPreference.Type, "enabled" | "send_time" | "time_zone" | "days">) => send(DailySummaryPreference, "PUT", `${base}/daily-summary-preference`, value),
    issueNotificationPreference: () => send(Schema.Struct({ enabled: Schema.Boolean }), "GET", `${base}/issue-notification-preference`),
    saveIssueNotificationPreference: (enabled: boolean) => send(Schema.Struct({ enabled: Schema.Boolean }), "PUT", `${base}/issue-notification-preference`, { enabled }),
    personalKeys: (cursor?: string) => send(AccessKeys, "GET", `/api/cloud/account/api-keys${cursor ? `?cursor=${encodeURIComponent(cursor)}` : ""}`),
    oauthGrants: (cursor?: string) => send(OAuthGrants, "GET", `/api/cloud/account/oauth-grants${cursor ? `?cursor=${encodeURIComponent(cursor)}` : ""}`),
    revokeOAuthGrant: (id: string) => send(null, "DELETE", `/api/cloud/account/oauth-grants/${encodeURIComponent(id)}`),
    keyContext: () => send(KeyContext, "GET", "/api/cloud/account/key-context"),
    createPersonalKey: (input: CreateAccessKey) => send(CreatedAccessKey, "POST", "/api/cloud/account/api-keys", input),
    rotatePersonalKey: (id: string) => send(CreatedAccessKey, "POST", `/api/cloud/account/api-keys/${encodeURIComponent(id)}/rotate`, {}),
    revokePersonalKey: (id: string) => send(null, "DELETE", `/api/cloud/account/api-keys/${encodeURIComponent(id)}`),
    serviceKeys: () => send(AccessKeys, "GET", `${cloudOrganization}/service-keys`),
    createServiceKey: (input: CreateAccessKey) => send(CreatedAccessKey, "POST", `${cloudOrganization}/service-keys`, input),
    revokeServiceKey: (id: string) => send(null, "DELETE", `${cloudOrganization}/service-keys/${encodeURIComponent(id)}`),
    memberKeys: (cursor = "") => send(AccessKeys, "GET", `${cloudOrganization}/external-keys${cursor ? `?cursor=${encodeURIComponent(cursor)}` : ""}`),
    keyPolicy: () => send(KeyPolicy, "GET", `${cloudOrganization}/key-policy`),
    saveKeyPolicy: (policy: PersonalKeyPolicy) => send(KeyPolicy, "PUT", `${cloudOrganization}/key-policy`, { personal_keys: policy }),
    blockMemberKey: (id: string) => send(null, "PUT", `${cloudOrganization}/external-keys/${encodeURIComponent(id)}/block`, {}),
    approveMemberKey: (id: string) => send(null, "PUT", `${cloudOrganization}/external-keys/${encodeURIComponent(id)}/approve`, {}),
    slug: (projectId?: string, shared = false) => send(Schema.Struct({ slug: Schema.String }), "GET", projectId === undefined ? (shared ? `/api/cloud/organizations/${encodeURIComponent(base.split("/").at(-1) ?? "")}/slug` : `${base}/slug`) : `${project(projectId)}/slug`),
    saveSlug: (slug: string, expectedSlug: string, projectId?: string, shared = false) => send(Schema.Struct({ slug: Schema.String }), "PUT", projectId === undefined ? (shared ? `/api/cloud/organizations/${encodeURIComponent(base.split("/").at(-1) ?? "")}/slug` : `${base}/slug`) : `${project(projectId)}/slug`, { slug, expected_slug: expectedSlug }),
    apiKeys: () => send(OperatorAPIKeys, "GET", `${base}/api-keys`),
    createAPIKey: (input: { name: string; scope: string; expires_days: number; never_expires?: boolean; project_access?: "all" | "selected"; project_ids?: readonly string[] }) =>
      send(CreatedOperatorAPIKey, "POST", `${base}/api-keys`, input),
    revokeAPIKey: (id: string) => send(null, "DELETE", `${base}/api-keys/${encodeURIComponent(id)}`),
    origin: options.origin,
    apiBase: base,
    csrfToken: options.csrfToken,
    attachmentUrl: (projectId: string, id: string) => `${project(projectId)}/attachments/${encodeURIComponent(id)}`,
    attachment: (projectId: string, id: string) =>
      send(WorkAttachment, "GET", `${project(projectId)}/attachments/${encodeURIComponent(id)}/metadata`),
    uploadWorkAttachment: (projectId: string, file: File) => {
      const body = new FormData();
      body.append("file", file);
      return send(WorkAttachment, "POST", `${project(projectId)}/attachments`, body);
    },

    // --- Organization -------------------------------------------------------
    modelSelection: (projectId?: string) => send(CloudModelSelection, "GET", `${projectId === undefined ? base : project(projectId)}/model-selection`),
    saveModelSelection: (input: { projectId?: string; revision: string; selection: CloudSelection | null; key: string }) =>
      send(CloudModelSelection, "PUT", `${input.projectId === undefined ? base : project(input.projectId)}/model-selection`, {
        expected_revision: input.revision, selection: input.selection, idempotency_key: input.key,
      }),
    slackIntegration: () => send(SlackIntegrationStatus, "GET", `${base}/integrations/slack`),
    saveSlackIntegration: (input: { webhook?: string; channel_name: string }) => send(SlackIntegrationStatus, "PUT", `${base}/integrations/slack`, input),
    testSlackIntegration: () => send(SlackIntegrationStatus, "POST", `${base}/integrations/slack/test`, {}),
    organizationLogo: () => send(OrganizationLogo, "GET", `${base}/logo`),
    setOrganizationLogo: (input: { content?: string; remove: boolean; revision: string; key: string }) => send(OrganizationLogo, "PUT", `${base}/logo`, { ...(input.content ? { content_base64: input.content } : {}), remove: input.remove, expected_revision: input.revision, idempotency_key: input.key }),
    renameOrganization: (input: { name: string; key: string }) => send(Schema.Struct({ name: Schema.String }), "PUT", `${base}/name`, { name: input.name, idempotency_key: input.key }),
    members: () => send(MembersResponse, "GET", `${base}/members`),
    invite: (input: { email: string; role: string; key: string; grants?: readonly ProjectGrant[] }) =>
      send(Schema.Unknown, "POST", `${base}/members/invitations`, {
        email: input.email,
        role: input.role,
        grants: input.grants ?? [],
        idempotency_key: input.key,
      }),
    setInvitationGrants: (input: { invitation: string; grants: readonly ProjectGrant[]; key: string }) =>
      send(null, "PUT", `${base}/members/invitations/${encodeURIComponent(input.invitation)}`, {
        grants: input.grants,
        idempotency_key: input.key,
      }),
    revokeInvitation: (input: { invitation: string; key: string }) =>
      send(
        null,
        "DELETE",
        `${base}/members/invitations/${encodeURIComponent(input.invitation)}`,
        { idempotency_key: input.key },
      ),
    resendInvitation: (input: { invitation: string; key: string }) =>
      send(
        null,
        "POST",
        `${base}/members/invitations/${encodeURIComponent(input.invitation)}/resend`,
        { idempotency_key: input.key },
      ),
    removeMember: (input: { member: string; key: string }) =>
      send(null, "DELETE", `${base}/members/${encodeURIComponent(input.member)}`, {
        idempotency_key: input.key,
      }),
    setMemberRole: (input: { member: string; role: string; key: string }) =>
      send(Member, "PUT", `${base}/members/${encodeURIComponent(input.member)}/role`, {
        role: input.role,
        idempotency_key: input.key,
      }),
    setMemberGrant: (input: {
      member: string;
      projectId: string;
      write: boolean;
      runner: boolean;
      revoke?: boolean;
      key: string;
    }) =>
      send(Member, "PUT", `${base}/members/${encodeURIComponent(input.member)}/grants`, {
        project_id: input.projectId,
        write: input.write,
        runner: input.runner,
        revoke: input.revoke ?? false,
        idempotency_key: input.key,
      }),
    createOrganization: (input: { name: string; key: string }) =>
      send(CreateOrganizationResponse, "POST", `/api/v2/organizations`, {
        name: input.name,
        idempotency_key: input.key,
      }),
    switchOrganization: async (input: { organization: string; key: string }) => {
      clearBoardCache();
      return { next: `/auth/oidc/start?organization=${encodeURIComponent(input.organization)}` };
    },
    /** `POST /logout` answers 204 for a JSON caller. */
    logout: async () => {
      await send(null, "POST", hubPath("/logout"), {});
      clearBoardCache();
    },

    // --- Projects -----------------------------------------------------------
    projectRank: () => send(OrganizationProjectRank, "GET", `${base}/project-rank`),
    updateProjectRank: (input: { expectedRevision: number; projectIds: readonly string[] }) => send(OrganizationProjectRank, "PUT", `${base}/project-rank`, { expected_revision: input.expectedRevision, project_ids: input.projectIds }),
    projects: () => send(ProjectsResponse, "GET", `${base}/projects`),
    createProject: (input: { name: string; grantAccess: boolean; key: string }) =>
      send(Schema.Unknown, "POST", `${base}/projects`, {
        name: input.name,
        grant_access: input.grantAccess,
        idempotency_key: input.key,
      }),

    // --- Project settings ---------------------------------------------------
    spritesSecret: (projectId: string) =>
      send(ProjectSecretStatus, "GET", `${projectId ? project(projectId) : base}/secrets/fly_sprites_token`),
    spritePool: (projectId?: string) =>
      send(SpritePool, "GET", `${projectId ? project(projectId) : base}/sprite-pool`),
    projectSpriteAllocation: (projectId: string) =>
      send(ProjectSpriteAllocation, "GET", `${project(projectId)}/sprite-pool/allocation`),
    projectSpriteMetrics: (projectId: string, window: "1h" | "6h" | "24h" | "7d" = "24h") =>
      send(ProjectSpriteMetrics, "GET", `${project(projectId)}/sprite-pool/metrics?window=${encodeURIComponent(window)}`),
    setProjectSpriteAllocation: (input: { projectId: string; desiredCount: number; revision: string; key: string }) =>
      send(ProjectSpriteAllocation, "PUT", `${project(input.projectId)}/sprite-pool/allocation`, {
        desired_count: input.desiredCount,
        expected_revision: input.revision,
        idempotency_key: input.key,
      }),
    setSpritePool: (settings: { min_runners: number; max_runners: number; idle_seconds: number; bootstrap: string; share_idle_capacity: boolean; idempotency_key: string; revision: number }) =>
      send(SpritePool, "PUT", `${base}/sprite-pool`, settings),
    setSpritesSecret: (projectId: string, token: string) =>
      send(ProjectSecretStatus, "PUT", `${projectId ? project(projectId) : base}/secrets/fly_sprites_token`, { token }),
    removeSpritesSecret: (projectId: string) =>
      send(ProjectSecretStatus, "DELETE", `${projectId ? project(projectId) : base}/secrets/fly_sprites_token`),
    integration: (projectId: string) =>
      send(ProjectIntegration, "GET", `${project(projectId)}/integration`),
    setProjectIcon: (input: { projectId: string; icon: ProjectIconChoice; content?: string; revision: string; key: string }) =>
      send(ProjectIntegration, "PUT", `${project(input.projectId)}/icon`, { icon: input.icon, content_base64: input.content, expected_revision: input.revision, idempotency_key: input.key }),
    renameProject: (input: { projectId: string; name: string; revision: string; key: string }) =>
      send(ProjectIntegration, "PATCH", project(input.projectId), { name: input.name, expected_revision: input.revision, idempotency_key: input.key }),
    deleteProject: (input: { projectId: string; name: string; key: string }) =>
      send(null, "DELETE", project(input.projectId), { idempotency_key: input.key, confirm_name: input.name }),
    /**
     * `expected_revision` is the revision the screen was showing, sent back as
     * the string the hub marshalled. In hosted mode a `409` carries no current
     * revision (`nativeAPIError` redacts it), so the caller re-reads rather
     * than retrying with a guess.
     */
    saveIntegration: (input: {
      projectId: string;
      key: string;
      revision: string;
      intake?: string;
      projection: string;
      repositoryEnabled: boolean;
      duplicateChallenge?: boolean;
      agingEnabled?: boolean;
      archiveCompletedAfterDays?: number | null;
      archiveCancelledAfterDays?: number | null;
      states?: readonly WorkflowState[];
      workflowMarkdown?: string;
    }) =>
      send(ProjectIntegration, "PUT", `${project(input.projectId)}/onboarding/integration`, {
        expected_revision: input.revision,
        ...(input.intake !== undefined ? { intake: input.intake } : {}),
        projection: input.projection,
        repository_enabled: input.repositoryEnabled,
        ...(input.agingEnabled !== undefined ? { aging_enabled: input.agingEnabled } : {}),
        ...(input.duplicateChallenge !== undefined ? { duplicate_challenge: input.duplicateChallenge } : {}),
        ...(input.archiveCompletedAfterDays !== undefined ? { archive_completed_after_days: input.archiveCompletedAfterDays } : {}),
        ...(input.archiveCancelledAfterDays !== undefined ? { archive_cancelled_after_days: input.archiveCancelledAfterDays } : {}),
        ...(input.states !== undefined ? { states: input.states } : {}),
        ...(input.workflowMarkdown !== undefined ? { workflow_markdown: input.workflowMarkdown } : {}),
        idempotency_key: input.key,
      }),
    policy: (projectId: string, after?: string) => send(PolicyApproval, "GET", `${project(projectId)}/policy${after ? `?after=${encodeURIComponent(after)}` : ""}`),
    /**
     * Approval is by identity: the descriptor the reader was shown goes back
     * verbatim, and `expected_policy_id` is the approval it replaces (empty on
     * the first one). No idempotency key: the handler is not a native
     * mutation and `DisallowUnknownFields` would refuse the field.
     */
    approvePolicy: (input: {
      projectId: string;
      expectedPolicyId: string;
      policy: unknown;
      onboarding?: boolean;
    }) =>
      send(
        PolicyApproval,
        "PUT",
        `${project(input.projectId)}${input.onboarding === true ? "/onboarding" : ""}/policy`,
        { expected_policy_id: input.expectedPolicyId, policy: input.policy },
      ),

    // --- Onboarding (the first-run wizard) ----------------------------------
    issueIntake: (projectId: string) => send(IssueIntake, "GET", `${project(projectId)}/onboarding/issue-intake`),
    commandIssueIntake: (projectId: string, command: IntakeCommand, key: string) => send(IssueIntake, "POST", `${project(projectId)}/onboarding/issue-intake`, { ...command, idempotency_key: key }),
    onboarding: (projectId: string) => send(Onboarding, "GET", `${project(projectId)}/onboarding`),
    /**
     * The progress save. The response is the stored `Progress` alone, with the
     * revision already incremented, which is what the wizard carries into the
     * next step rather than re-reading the whole project.
     */
    saveProgress: (input: {
      projectId: string;
      key: string;
      revision: string;
      repository: string;
      doctor: boolean;
      provider: boolean;
      artifacts: string;
    }) =>
      send(OnboardingProgress, "PUT", `${project(input.projectId)}/onboarding`, {
        progress: {
          revision: input.revision,
          repository: input.repository,
          doctor: input.doctor,
          provider: input.provider,
          artifacts: input.artifacts,
        },
        idempotency_key: input.key,
      }),
    reporterTemplates: (projectId: string) =>
      send(Schema.Struct({ reporter_templates: ReporterTemplates }), "GET", project(projectId)),
    createFirstIssue: (input: {
      projectId: string;
      type?: "bug" | "change_request";
	  githubIssueUrl?: string;
      title: string;
      body: string;
      state: string;
      key: string;
    }) =>
      send(Schema.Unknown, "POST", `${project(input.projectId)}/work-items`, {
	    github_issue_url: input.githubIssueUrl,
        type: input.type,
        title: input.title,
        body: input.body,
        state: input.state,
        labels: [],
        assignees: [],
        idempotency_key: input.key,
      }),
    /**
     * 201, and the only response the caller has to keep on screen: the token
     * is shown once and the hub stores only its hash.
     *
     * No idempotency key, because `POST /runner-enrollments` is not a native
     * mutation and would refuse the field. Without runner and machine IDs the
     * token binds to whatever fresh IDs the host presents when it redeems it
     * (`detent hub runner register`); with them, a retry of the same
     * identifiers is made safe by the hub's identity collision (409).
     */
    enrollRunner: (input: {
      scope?: "projects" | "organization";
      projectIds: readonly string[];
      runnerId?: string;
      machineId?: string;
      operations?: readonly string[];
      ttlSeconds?: number;
    }) =>
      send(RunnerEnrollment, "POST", `${base}/runner-enrollments`, {
        ...(input.runnerId === undefined ? {} : { runner_id: input.runnerId }),
        ...(input.machineId === undefined ? {} : { machine_id: input.machineId }),
        scope: input.scope ?? "projects",
        project_ids: [...input.projectIds],
        operations: [
          ...(input.operations ?? ["read", "collaborate", "claim", "heartbeat", "events"]),
        ],
        ttl_seconds: input.ttlSeconds ?? 900,
      }),
    removeRunner: (runner: string) => send(Empty, "DELETE", `${base}/runners/${encodeURIComponent(runner)}`),
    runners: async () => {
      const runners: unknown[] = [];
      for (let offset = 0; ;) {
        let next = "";
        const page = await send(Schema.Array(Schema.Unknown), "GET", `${base}/runners?limit=50&offset=${offset}`, undefined, undefined, (headers) => { next = headers.get("X-Next-Offset") ?? ""; });
        if (page.length > 50) throw new AccountError({ status: 502, code: "invalid", message: "Hub fleet page exceeds requested limit" });
        runners.push(...page);
        if (next === "") return runners;
        const value = Number(next);
        if (!Number.isSafeInteger(value) || value <= offset || value !== offset + page.length || value > 100000) {
          throw new AccountError({ status: 502, code: "invalid", message: "Hub fleet pagination is invalid" });
        }
        offset = value;
      }
    },
    runnerRouting: (runner: string) => send(Schema.Record(Schema.String, Schema.Unknown), "GET", `${base}/runners/${encodeURIComponent(runner)}/routing`),
    /**
     * Routing is a read-modify-write: only the tags come from the form, and
     * the revision is re-read immediately before the write because a hosted
     * conflict cannot be recovered from its own response.
     */
    setRunnerRouting: (input: {
      scope?: "projects" | "organization";
      projectRanks?: Readonly<Record<string, number>>;
      projectCapacityLimits?: Readonly<Record<string, number>> | null;
      idempotencyKey?: string;
      runner: string;
      revision: number;
      displayName: string;
      tags: readonly string[];
      state: string;
      capacityLimit: number;
      projectIds: readonly string[];
      isolationTier?: string;
      hostServices?: readonly string[];
      availability?: RunnerRouting["availability"];
    }) =>
      send(Schema.Unknown, "PUT", `${base}/runners/${encodeURIComponent(input.runner)}/routing`, {
        expected_revision: input.revision,
        display_name: input.displayName,
        tags: input.tags,
        state: input.state,
        capacity_limit: input.capacityLimit,
        project_ids: input.projectIds,
        ...(input.scope !== undefined ? { scope: input.scope } : {}),
        ...(input.projectRanks !== undefined ? { project_ranks: input.projectRanks } : {}),
        ...(input.projectCapacityLimits != null ? { project_capacity_limits: input.projectCapacityLimits } : {}),
        ...(input.idempotencyKey !== undefined ? { idempotency_key: input.idempotencyKey } : input.projectCapacityLimits != null ? { idempotency_key: crypto.randomUUID() } : {}),
        ...(input.isolationTier !== undefined ? { isolation_tier: input.isolationTier } : {}),
        ...(input.hostServices !== undefined ? { host_services: input.hostServices } : {}),
        ...(input.availability !== undefined ? { availability: input.availability } : {}),
      }),
    requestRunnerRepositories: (projectId: string, runner: string, key: string) =>
      send(Schema.Struct({ request_id: Schema.String }), "POST", `${project(projectId)}/onboarding/repositories`, { runner_id: runner, idempotency_key: key }),
    bindRepository: (input: {
      projectId: string;
      repository: string;
      revision: string;
      key: string;
    }) =>
      send(ProjectIntegration, "POST", `${project(input.projectId)}/onboarding/repository`, {
        expected_revision: input.revision,
        repository: input.repository,
        source: "runner_checkout",
        idempotency_key: input.key,
      }),
    bindArtifactService: (input: {
      projectId: string;
      serviceId: string;
      origin: string;
      publisherTokenId: string;
    }) =>
      send(
        Schema.Unknown,
        "PUT",
        `${project(input.projectId)}/onboarding/artifact-services/${encodeURIComponent(input.serviceId)}`,
        {
          service_id: input.serviceId,
          origin: input.origin,
          mode: "customer",
          publisher_token_id: input.publisherTokenId,
        },
      ),

    // --- Fleet, plan and billing --------------------------------------------
    activity: (filters: ActivityFilters = {}, signal?: AbortSignal) => {
      const params = new URLSearchParams();
      for (const [key, value] of Object.entries(filters)) {
        if (value !== undefined) params.set(key, String(value));
      }
      return send(ActivityReport, "GET", `${base}/activity?${params.toString()}`, undefined, signal);
    },
    appUpdates: () => send(UpdatesReport, "GET", hubPath("/app/updates")),
    fleet: (signal?: AbortSignal) => send(FleetResponse, "GET", `${base}/fleet`, undefined, signal),
    diagnostics: (range: string) => send(DiagnosticsReport, "GET", `${base}/diagnostics?range=${encodeURIComponent(range)}`),
    reports: (project: string, range: ReportsRange | ReportsCustomRange, filters?: ReportsFilters) =>
      send(ReportsReport, "GET", `${base}/reports?${reportsQuery(project, range, filters)}`),
    organizationReports: (range: ReportsRange | ReportsCustomRange, filters: ReportsFilters, projects: readonly string[], compare: boolean) => {
      const query = new URLSearchParams(reportsQuery("all", range, filters));
      query.set("scope", "organization");
      query.set("compare", compare ? "prior" : "off");
      for (const project of projects) query.append("projects", project);
      return send(OrganizationReports, "GET", `${base}/reports?${query.toString()}`);
    },
    reportOptions: (project: string, range: ReportsRange | ReportsCustomRange) =>
      send(ReportsFacets, "GET", `${base}/reports/options?${reportsQuery(project, range)}`),
    reportShipped: () =>
      send(ReportShippedSummary, "GET", `${base}/reports/shipped`),
    reportSpriteSpend: (project?: string | null, window?: string) => {
      const params = new URLSearchParams();
      if (project !== undefined && project !== null && project !== "") params.set("project", project);
      if (window !== undefined && window !== "") params.set("window", window);
      const query = params.toString();
      return send(SpriteSpendReport, "GET", `${base}/reports/sprite-spend${query ? `?${query}` : ""}`);
    },
    healthFindings: async (projects: readonly string[], options: { state?: "open" | "resolved"; since?: string } = {}): Promise<HealthFindingsRead> => {
      const reads = await Promise.all(projects.map(async (project) => {
        const items: HealthFindingsRead["items"][number][] = [];
        let cursor = "";
        let lastTick: string | null = null;
        do {
          const page = await send(HealthFindingsRead, "GET", `${base}/projects/${encodeURIComponent(project)}/health/findings?state=${options.state ?? "open"}${options.since ? `&since=${encodeURIComponent(options.since)}` : ""}${cursor ? `&cursor=${encodeURIComponent(cursor)}` : ""}`);
          items.push(...page.items.map((finding) => ({
            ...finding,
            subject: { ...finding.subject, project_id: finding.subject.project_id ?? project },
          })));
          lastTick = page.last_tick_at;
          cursor = page.next_cursor ?? "";
        } while (cursor);
        return { items, last_tick_at: lastTick };
      }));
      const ticked = reads.filter((read) => read.last_tick_at !== null);
      const ticks = ticked.map((read) => read.last_tick_at!);
      return {
        items: [...new Map(ticked.flatMap((read) => read.items).map((finding) => [finding.id, finding])).values()],
        last_tick_at: ticks.length > 0
          ? ticks.toSorted((left, right) => Date.parse(left) - Date.parse(right))[0]!
          : null,
      };
    },
    fleetNames: () => send(FleetNamesResponse, "GET", `${base}/fleet?include=names`),
    runnerCapacity: (runner: string) => send(RunnerCapacityRead, "GET", `${base}/runners/${encodeURIComponent(runner)}/capacity`),
    runnerHostHistory: (runner: string, from: string, to: string) =>
      send(Schema.Array(RunnerHostHour), "GET", `${base}/fleet?include=host_metrics&runner_id=${encodeURIComponent(runner)}&from=${encodeURIComponent(from)}&to=${encodeURIComponent(to)}`),
    plan: () => send(PlanReport, "GET", `${base}/plan`),
    billing: () => send(BillingReport, "GET", `${base}/billing`),
    creditTransactions: (input: { cursor?: string; from: string; to: string }) =>
      send(AICredits, "GET", `${base}/billing/credits/transactions?${new URLSearchParams({ limit: "10", ...input })}`),
    creditExportURL: (from: string, to: string) => `${base}/billing/credits/transactions?${new URLSearchParams({ format: "csv", from, to })}`,
    billingUsage: () => send(BillingUsageReport, "GET", `${base}/billing?view=usage`),
    checkout: (input: { price: string; key: string }) =>
      send(CheckoutResponse, "POST", `${base}/billing/checkout`, {
        price: input.price,
        idempotency_key: input.key,
      }),
    creditCheckout: (input: { price: string; key: string }) =>
      send(CheckoutResponse, "POST", `${base}/billing/credits/checkout`, {
        price: input.price, idempotency_key: input.key,
      }),
    creditAutoFund: (input: { enabled: boolean; threshold_cents: number; price: string }) =>
      send(Empty, "PUT", `${base}/billing/credits/auto-fund`, input),
    portal: (input: { key: string }) =>
      send(CheckoutResponse, "POST", `${base}/billing/portal`, { idempotency_key: input.key }),
  };
}

export type AccountApi = ReturnType<typeof makeAccountApi>;
export { Empty };
