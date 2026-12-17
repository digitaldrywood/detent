import { hubPath } from "../../../runtime/basePath.ts";

export type TriageSourceKind = "local_ai" | "luna" | "manual";
export type TriageSessionStatus = "waiting" | "active" | "completed" | "archived";
export type TriageAction = "none" | "todo" | "backlog" | "cancel" | "transfer";
export type TriageDecisionOrigin = "none" | "ai_proposed" | "user_edited";

export interface TriageSession {
  readonly organization_id: string;
  readonly project_id: string;
  readonly id: string;
  readonly title: string;
  readonly source_kind: TriageSourceKind;
  readonly status: TriageSessionStatus;
  readonly created_by_principal_id?: string;
  readonly created_at: string;
  readonly updated_at: string;
  readonly total_items: number;
  readonly pending_items: number;
  readonly applied_items: number;
  readonly decided_items: number;
  readonly edited_items: number;
  readonly failed_items: number;
  readonly moved_items?: number;
}

export interface TriageIssueSummary {
  readonly work_item_id: string;
  readonly number: number;
  readonly identifier: string;
  readonly title: string;
  readonly body?: string;
  readonly state: string;
  readonly priority?: number | null;
  readonly labels: readonly string[];
  readonly assignees: readonly string[];
  readonly revision: string;
  readonly created_at: string;
  readonly updated_at: string;
}

export interface TriageSessionItemView {
  readonly organization_id: string;
  readonly project_id: string;
  readonly session_id: string;
  readonly work_item_id: string;
  readonly bucket_key: string;
  readonly bucket_label: string;
  readonly bucket_order: number;
  readonly item_order: number;
  readonly ai_summary?: string;
  readonly ai_recommendation: TriageAction;
  readonly ai_rationale?: string;
  readonly ai_target_project_id?: string;
  readonly staged_action: TriageAction;
  readonly staged_target_project_id?: string;
  readonly staged_priority?: number | null;
  readonly staged_note?: string;
  readonly decision_origin: TriageDecisionOrigin;
  readonly applied_at?: string | null;
  readonly last_error_code?: string;
  readonly last_error_message?: string;
  readonly updated_at: string;
  readonly left_backlog?: boolean;
  readonly issue?: TriageIssueSummary;
}

export interface TriageSessionResponse {
  readonly session: TriageSession;
  readonly items: readonly TriageSessionItemView[];
}

export interface TriageSessionListResponse {
  readonly sessions: readonly TriageSession[];
}

export interface TriageApplyItemResult {
  readonly work_item_id: string;
  readonly action: TriageAction;
  readonly status: "ok" | "error";
  readonly revision?: string;
  readonly state?: string;
  readonly error?: {
    readonly code: string;
    readonly message: string;
    readonly current_revision?: number;
  };
}

export const TRIAGE_APPLY_BATCH_SIZE = 25;

export interface TriageApplyResponse {
  readonly session: TriageSession;
  readonly succeeded_count: number;
  readonly failed_count: number;
  readonly remaining_count?: number;
  readonly has_more?: boolean;
  readonly results: readonly TriageApplyItemResult[];
}

export interface CreateTriageSessionInput {
  readonly request_id: string;
  readonly title?: string;
  readonly source_kind: TriageSourceKind;
  readonly manual_group_by?: "priority" | "label" | "age";
  readonly luna_scope?: "all" | "p0_p1" | "oldest" | "newest";
  readonly luna_limit?: number;
  readonly luna_focus?: string;
}

export interface StageEditInput {
  readonly staged_action: TriageAction;
  readonly staged_target_project_id?: string;
  readonly staged_priority?: number | null;
  readonly staged_note?: string;
  readonly decision_origin?: TriageDecisionOrigin;
}

export interface ApplyTriageInput {
  readonly request_id: string;
  readonly bucket_key?: string;
  readonly work_item_ids?: readonly string[];
  readonly retry_failed_only?: boolean;
  readonly revisions?: Readonly<Record<string, number>>;
  readonly expected_actions?: Readonly<Record<string, TriageAction>>;
}

export interface TriageHttpClient {
  listSessions(projectId: string, status?: TriageSessionStatus): Promise<TriageSessionListResponse>;
  createSession(projectId: string, input: CreateTriageSessionInput): Promise<TriageSessionResponse>;
  getSession(projectId: string, sessionId: string): Promise<TriageSessionResponse>;
  updateSession(projectId: string, sessionId: string, patch: { title?: string; status?: TriageSessionStatus }): Promise<{ session: TriageSession }>;
  updateItemStage(projectId: string, sessionId: string, workItemId: string, input: StageEditInput): Promise<{ item: TriageSessionItemView }>;
  clearBucket(projectId: string, sessionId: string, bucketKey: string): Promise<TriageSessionResponse>;
  applySession(projectId: string, sessionId: string, input: ApplyTriageInput): Promise<TriageApplyResponse>;
  analyzeWithLuna(projectId: string, sessionId: string, input: { scope?: string; limit?: number; focus?: string }): Promise<TriageSessionResponse>;
}

export class TriageApiError extends Error {
  readonly status: number;
  readonly code: string;

  constructor(status: number, code: string, message: string) {
    super(message);
    this.name = "TriageApiError";
    this.status = status;
    this.code = code;
  }
}

export function createTriageHttpClient(options: {
  readonly organizationId: string;
  readonly csrfToken?: string;
  readonly fetchImpl?: typeof fetch;
}): TriageHttpClient {
  const fetcher = options.fetchImpl ?? globalThis.fetch;

  async function request<T>(method: string, path: string, body?: unknown): Promise<T> {
    const headers: Record<string, string> = { Accept: "application/json" };
    if (body !== undefined) {
      headers["Content-Type"] = "application/json";
    }
    if (method !== "GET" && options.csrfToken) {
      headers["X-CSRF-Token"] = options.csrfToken;
    }
    const response = await fetcher(hubPath(path), {
      method,
      credentials: "same-origin",
      headers,
      body: body === undefined ? undefined : JSON.stringify(body),
    });
    const text = await response.text();
    let parsed: unknown = null;
    if (text.length > 0) {
      try {
        parsed = JSON.parse(text);
      } catch {
        parsed = null;
      }
    }
    if (!response.ok) {
      const errObj = parsed && typeof parsed === "object" ? (parsed as Record<string, unknown>) : null;
      const code = typeof errObj?.code === "string" ? errObj.code : "request_failed";
      const message = typeof errObj?.message === "string" ? errObj.message : `Request failed (${response.status})`;
      throw new TriageApiError(response.status, code, message);
    }
    return parsed as T;
  }

  const base = (projectId: string) =>
    `/api/v2/organizations/${encodeURIComponent(options.organizationId)}/projects/${encodeURIComponent(projectId)}/triage-sessions`;

  return {
    listSessions: (projectId, status) => {
      const qs = status ? `?status=${encodeURIComponent(status)}` : "";
      return request<TriageSessionListResponse>("GET", `${base(projectId)}${qs}`);
    },
    createSession: (projectId, input) =>
      request<TriageSessionResponse>("POST", base(projectId), input),
    getSession: (projectId, sessionId) =>
      request<TriageSessionResponse>("GET", `${base(projectId)}/${encodeURIComponent(sessionId)}`),
    updateSession: (projectId, sessionId, patch) =>
      request<{ session: TriageSession }>("PATCH", `${base(projectId)}/${encodeURIComponent(sessionId)}`, patch),
    updateItemStage: (projectId, sessionId, workItemId, input) =>
      request<{ item: TriageSessionItemView }>(
        "PATCH",
        `${base(projectId)}/${encodeURIComponent(sessionId)}/items/${encodeURIComponent(workItemId)}`,
        input,
      ),
    clearBucket: (projectId, sessionId, bucketKey) =>
      request<TriageSessionResponse>("POST", `${base(projectId)}/${encodeURIComponent(sessionId)}/clear-bucket`, {
        bucket_key: bucketKey,
      }),
    applySession: (projectId, sessionId, input) =>
      request<TriageApplyResponse>("POST", `${base(projectId)}/${encodeURIComponent(sessionId)}/apply`, input),
    analyzeWithLuna: (projectId, sessionId, input) =>
      request<TriageSessionResponse>("POST", `${base(projectId)}/${encodeURIComponent(sessionId)}/analyze`, input),
  };
}

export function canAccessBacklogTriage(input: {
  readonly projectId: string | null;
  readonly canCreate: boolean;
  readonly actorRole: string | undefined;
  readonly organizationId: string | null;
}): boolean {
  if (input.projectId === null || input.organizationId === null) return false;
  if (!input.canCreate) return false;
  if (input.actorRole === "reporter") return false;
  return true;
}

export function buildLocalAITriagePrompt(input: {
  readonly organizationId: string;
  readonly projectId: string;
  readonly sessionId: string;
  readonly projectName?: string;
}): string {
  const label = input.projectName ? `${input.projectName} (${input.projectId})` : input.projectId;
  return [
    `Audit the Backlog issues for project ${label} in organization ${input.organizationId} and populate Backlog Triage Session ${input.sessionId}.`,
    "",
    `Note: Include \`organization_id: "${input.organizationId}"\` only if your connected Detent MCP tool schema requires it (global \`/mcp\` endpoint); omit \`organization_id\` on an org-scoped \`/organizations/.../mcp\` connection.`,
    "",
    "1. Call `work_bulk_export` with `project_id: \"" + input.projectId + "\"` and `states: [\"Backlog\"]` (plus `organization_id: \"" + input.organizationId + "\"` if the tool schema requires it) to read all open Backlog issues.",
    "2. Inspect the codebase where helpful to verify whether issues are already fixed, obsolete, duplicates, or ready to execute.",
    "3. Group issues into 2–6 clear buckets and call `upsert_triage_items` in batches of up to 50 with:",
    `   - organization_id: "${input.organizationId}" (only if required by your MCP tool schema)`,
    `   - project_id: "${input.projectId}"`,
    `   - session_id: "${input.sessionId}"`,
    "   - a unique `request_id` per batch",
    "   - each item's `work_item_id`, `bucket_key`, `bucket_label`, `bucket_order`, `item_order`, `ai_summary`, `ai_recommendation` (`todo` | `backlog` | `cancel` | `transfer` | `none`), `ai_rationale`, and optional `staged_priority` (0=P0 .. 3=P3).",
    "4. Do not move or cancel issues directly — staging them in the triage session lets the operator review and batch-apply.",
  ].join("\n");
}
