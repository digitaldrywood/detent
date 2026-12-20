import { BoardViewWire, decodeBoardView, type BoardView } from "./boardSchema.ts";
import type { WorkViewState } from "./viewState.ts";
import { ArchiveUnavailable } from "../../../runtime/archiveDecode.ts";
import { invalidateArchiveAccess, resolveArchivedResponse } from "../../../runtime/archive.ts";
import { SavedWorkView, type SavedView, type SavedViewInput } from "./savedViewSchema.ts";
// Same-origin HTTP for the hub's native work API.
//
// A sibling of `runtime/rpc/http.ts` rather than an extension of it: that
// client is the conversation transport the Effect supervisor owns, and the
// board's reads are ordinary request/response calls with no session, no
// cursor bookkeeping and no stream to keep alive. They are plain promises so
// a component can `await` one, and every response is decoded through the
// schemas in `contracts/work.ts` so a shape change fails here rather than
// three renders later.
//
// Authentication is the same as the conversation client's: the session cookie
// travels with `credentials: "same-origin"`, and every mutation carries the
// `X-CSRF-Token` from the bootstrap payload, which the hosted boundary
// requires of any non-GET without an `Authorization` header.
import * as Schema from "effect/Schema";
import { HealthFindingsRead, IssueExplanation } from "../../../contracts/diagnostics.ts";
import { ConversationSnapshot } from "../../../contracts/conversation.ts";

import {
  Action,
  ActionList,
  ActionRun,
  ActionRunAccepted,
  ActionRunList,
  AttemptDiff,
  AttemptPage,
  ChangeDetail,
  ChangeDiscussion,
  ChangeRequestList,
  ChangeReview,
  CommentPage,
  HistoryPage,
  NativeComment,
  NativeError,
  NativeIssue,
  NativeLabelList,
  NativeProject,
  priorityValue,
  PullRequestActionAccepted,
  RelayTicket,
  REVISION_CONFLICT,
  SourceRecovery,
  type TransitionReason,
  WorkItemPage,
  IssuePickerPage,
  WorkItemPullRequestList,

  Workspace,
  WorkspaceList,
  WorkItemDiff,
} from "../../../contracts/work.ts";
import { hubPath } from "../../../runtime/basePath.ts";
import { currentEpoch } from "../../lib/queryCache.ts";

/**
 * A failed request.
 *
 * `currentRevision` is present only where the hub sent one. In hosted mode it
 * never does — `nativeAPIError` rebuilds the body without it — so a conflict
 * handler must re-read the work item rather than trusting this field to be
 * there. `conflict` is the one distinction the board acts on.
 */
export class WorkApiError extends Error {
  authorizationConfirmed = false;
  authorizationProjects: readonly string[] | undefined;
  readonly status: number;
  readonly code: string;
  readonly currentRevision: string | null;
  readonly details: Record<string, unknown> | null;

  constructor(input: {
    status: number;
    code: string;
    message: string;
    currentRevision?: string | null;
    details?: Record<string, unknown> | null;
  }) {
    super(input.message);
    this.name = "WorkApiError";
    this.status = input.status;
    this.code = input.code;
    this.currentRevision = input.currentRevision ?? null;
    this.details = input.details ?? null;
  }

  /** A lost update: someone else moved or edited this item first. */
  get conflict(): boolean {
    return this.status === 409 && this.code === REVISION_CONFLICT;
  }
}

function messageForStatus(status: number): string {
  if (status === 401) return "Your session has expired. Sign in again.";
  if (status === 403) return "You do not have permission to do that.";
  if (status === 404) return "That work item is not available.";
  if (status === 409) return "Someone else changed this first.";
  if (status >= 500) return "The hub could not complete the request.";
  return `The request failed (${status}).`;
}

export function workApiErrorForStatus(status: number, notFoundMessage?: string): WorkApiError {
  return new WorkApiError({
    status,
    code: status === 404 ? "not_found" : "invalid",
    message: status === 404 && notFoundMessage !== undefined ? notFoundMessage : messageForStatus(status),
  });
}

const decodeError = Schema.decodeUnknownSync(NativeError);

function errorFromBody(status: number, body: unknown): WorkApiError {
  try {
    const parsed = decodeError(body);
    return new WorkApiError({
      status,
      code: parsed.code,
      message:
        parsed.code === "transition_not_allowed"
          ? "This status change is not allowed by the project's workflow."
          : parsed.message.length > 0
            ? parsed.message
            : messageForStatus(status),
      currentRevision: parsed.current_revision ?? null,
      details: (parsed.details as Record<string, unknown> | undefined) ?? null,
    });
  } catch {
    // Echo's own 404 and 405 are `{"message": "Not Found"}` with no code, and
    // the hosted event stream answers with no body at all.
    return workApiErrorForStatus(status);
  }
}

export type FetchLike = (input: string, init?: RequestInit) => Promise<Response>;

export interface WorkHttpOptions {
  /** Absolute or relative origin. Empty for same-origin. */
  readonly origin: string;
  /** `api_base` from the bootstrap payload. */
  readonly apiBase: string;
  readonly csrfToken: string;
  readonly fetch?: FetchLike;
  readonly onAuthorizationRejected?: (projectId?: string) => void;
  readonly onConfirmed?: (issue: NativeIssue) => void;
}

export interface ListWorkItemsInput {
  readonly signal?: AbortSignal;
  readonly projectId: string;
  readonly state?: string | readonly string[] | undefined;
  readonly type?: string | readonly string[] | undefined;
  readonly label?: string | readonly string[] | undefined;
  readonly assignee?: string | readonly string[] | undefined;
  readonly priority?: string | readonly string[] | undefined;
  readonly q?: string;
  readonly cursor?: string | undefined;
  readonly limit?: number | undefined;
  /** Coordinator work items are excluded unless this is on. */
  readonly includeCoordinator?: boolean;
  readonly includeWork?: boolean;
  readonly includeBoard?: boolean;
  readonly open?: boolean | undefined;
  readonly completedWindow?: string;
  readonly completedFrom?: string;
  readonly completedTo?: string;
  readonly sort?: "closed";
  readonly archived?: boolean | "all";
  readonly createdBy?: string | undefined;
}

const BoardCountSchema = Schema.Struct({
  kind: Schema.optional(Schema.String), state: Schema.String, total: Schema.Number, running: Schema.Number,
  shipped_1h: Schema.Number, shipped_24h: Schema.Number, shipped_7d: Schema.Number,
  done_1h: Schema.optional(Schema.Number), done_24h: Schema.optional(Schema.Number), done_7d: Schema.optional(Schema.Number),
  cancelled_1h: Schema.Number, cancelled_24h: Schema.Number, cancelled_7d: Schema.Number,
  projected_at: Schema.String, sequence: Schema.Number,
});
export type BoardCount = typeof BoardCountSchema.Type;

export interface WorkHttp {
  readonly getBoardCounts: (input: Pick<ListWorkItemsInput, "projectId" | "archived" | "includeCoordinator" | "signal">) => Promise<readonly BoardCount[]>;
  readonly readBoard: (input: { readonly projectIds: readonly string[]; readonly state: WorkViewState; readonly items?: readonly string[]; readonly lane?: string; readonly cursor?: string; readonly signal?: AbortSignal }) => Promise<BoardView>;
  readonly getSourceRecovery: (projectId: string, itemId: string) => Promise<SourceRecovery>;
  readonly transferSource: (input: { projectId: string; itemId: string; key: string; expectedRevision: string; versionId: string; destinationRunnerId: string }) => Promise<SourceRecovery>;
  readonly listSavedViews: (signal?: AbortSignal) => Promise<{ readonly views: readonly SavedView[] }>;
  readonly getSavedView: (id: string, signal?: AbortSignal) => Promise<SavedView>;
  readonly saveView: (input: SavedViewInput, id?: string) => Promise<SavedView>;
  readonly favoriteView: (id: string, favorite: boolean) => Promise<SavedView>;
  readonly deleteView: (id: string) => Promise<void>;
  readonly getViewPreference: (projectId: string | null, signal?: AbortSignal) => Promise<{ readonly query: string | null }>;
  readonly setViewPreference: (projectId: string | null, query: string | null) => Promise<{ readonly query: string | null }>;
  readonly origin: string;
  readonly apiBase: string;
  /**
   * The hosted activity stream. It is a page route, not an API route, and it
   * emits `event: activity` with a sequence or a requested board delta frame as its data.
   */
  readonly eventsUrl: (projectId: string, workspaceId?: string, workItemId?: string, board?: { readonly since: number; readonly filters: ListWorkItemsInput }) => string;
  readonly listHealthFindings: (projectId: string, cursor?: string, signal?: AbortSignal, options?: { state: "all"; since: string }) => Promise<HealthFindingsRead>;
  readonly getProject: (projectId: string, signal?: AbortSignal) => Promise<NativeProject>;
  readonly listWorkItems: (input: ListWorkItemsInput) => Promise<WorkItemPage>;
  /** The compact issue-picker projection, searched and paged by the hub. */
  readonly listIssuePicker: (input: { readonly projectId: string; readonly q?: string; readonly cursor?: string; readonly limit?: number; readonly signal?: AbortSignal }) => Promise<IssuePickerPage>;
  readonly getWorkItem: (projectId: string, itemId: string, signal?: AbortSignal) => Promise<NativeIssue>;
  readonly getWorkItemById: (itemId: string, signal?: AbortSignal) => Promise<NativeIssue>;
  readonly getWorkItemConversation: (projectId: string, itemId: string, metadata?: boolean) => Promise<ConversationSnapshot>;
  readonly patchWorkItem: (input: {
    projectId: string;
    itemId: string;
    key: string;
    expectedRevision: string;
    title?: string;
    body?: string;
    /** A number sets the level; `"none"` removes the priority entirely. */
    priority?: number | "none";
    labels?: readonly string[];
    assignees?: readonly string[];
  }) => Promise<NativeIssue>;
  /**
   * The project's label catalogue. The hub has no label table, so this is the
   * union of what the project's work items carry, each with a colour derived
   * from its name — which is why a label the picker offers is always one the
   * project already uses, and why creating one is just attaching a name.
   */
  readonly listLabels: (projectId: string) => Promise<NativeLabelList>;
  readonly transition: (input: {
    projectId: string;
    itemId: string;
    key: string;
    expectedRevision: string;
    state: string;
    reason?: TransitionReason;
    reasonDetail?: string;
  }) => Promise<NativeIssue>;
  readonly verifyFix: (input: {
    projectId: string;
    itemId: string;
    key: string;
    expectedRevision: string;
    result: "verified" | "not_fixed";
    comment?: string;
  }) => Promise<NativeIssue>;
  readonly setArchived: (input: {
    projectId: string;
    itemId: string;
    key: string;
    expectedRevision: string;
    archived: boolean;
  }) => Promise<NativeIssue>;
  readonly setDependency: (input: {
    projectId: string;
    itemId: string;
    key: string;
    expectedRevision: string;
    relatedWorkItemId: string;
    operation: "add" | "remove";
  }) => Promise<NativeIssue>;
  readonly listAttempts: (
    projectId: string,
    itemId: string,
    limit?: number,
    signal?: AbortSignal,
    cursor?: string,
    direction?: "newest",
    view?: "detail",
  ) => Promise<AttemptPage>;
  readonly getExplanation: (projectId: string, itemId: string) => Promise<IssueExplanation>;
  /**
   * The latest stored diff on one issue, or `{diff: null}`
   * where no attempt has posted one. Issue-addressed rather than
   * attempt-addressed so that "this issue has no diff" is an answer rather
   * than a 404 per attempt.
   */
  readonly getWorkItemDiff: (projectId: string, itemId: string) => Promise<WorkItemDiff>;
  readonly listHistory: (input: {
    projectId: string;
    itemId: string;
    cursor?: string;
    limit?: number;
    direction?: "newest";
    signal?: AbortSignal;
    view?: "timeline";
  }) => Promise<HistoryPage>;
  readonly listComments: (input: {
    projectId: string;
    itemId: string;
    cursor?: string;
    limit?: number;
    direction?: "newest";
    signal?: AbortSignal;
  }) => Promise<CommentPage>;
  /**
   * Posts one work item comment. `POST .../work-items/:item/comments` carries
   * only the idempotency key and the body — a comment has no revision to be
   * composed against, so there is no `expected_revision` here and a concurrent
   * comment is not a conflict.
   */
  readonly createComment: (input: {
    projectId: string;
    itemId: string;
    key: string;
    body: string;
  }) => Promise<NativeComment>;
  readonly updateComment: (input: {
    projectId: string;
    itemId: string;
    commentId: string;
    key: string;
    expectedRevision: string;
    body: string;
    deleted?: boolean;
  }) => Promise<NativeComment>;
  readonly listChanges: (projectId: string, itemId: string, signal?: AbortSignal) => Promise<ChangeRequestList>;
  readonly getChange: (
    projectId: string,
    itemId: string,
    changeId: string,
    signal?: AbortSignal,
  ) => Promise<ChangeDetail>;
  /**
   * One attempt's stored diff, attempt-addressed. A
   * change version names the attempt that published it, so this is how the
   * review page shows the patch behind a round rather than whatever the
   * latest attempt on the issue posted. A 404 means that attempt never
   * checkpointed a diff.
   */
  readonly getAttemptDiff: (projectId: string, attemptId: string) => Promise<AttemptDiff>;
  /**
   * Records a review decision on one version. `approved` binds to the
   * current version: the hub refuses it with a 409 when a newer version was
   * published since the reviewer read this one, and `expectedVersionId` makes
   * the same pin explicit for the other decisions. The body is the review
   * text a `changes_requested` hands the next run.
   */
  readonly reviewChange: (input: {
    projectId: string;
    itemId: string;
    changeId: string;
    versionId: string;
    key: string;
    decision: "approved" | "changes_requested" | "commented";
    body: string;
    expectedVersionId?: string;
  }) => Promise<ChangeReview>;
  /** Appends change-level discussion, optionally attached to a version. */
  readonly discussChange: (input: {
    projectId: string;
    itemId: string;
    changeId: string;
    key: string;
    body: string;
    versionId?: string;
  }) => Promise<ChangeDiscussion>;
  /**
   * The issue's pull requests. A bare array like
   * `listChanges`, and served from a 60-second cache, so a caller that wants
   * the connector re-fetched has to ask for it — which this client does not.
   */
  readonly listPullRequests: (
    projectId: string,
    itemId: string,
  ) => Promise<WorkItemPullRequestList>;
  /**
   * Opens the issue's pull request.
   *
   * Addressed by the issue rather than by a number, because a pull request
   * that does not exist yet has none. `expectedHeadSha` is what the merge
   * queue checks before it acts: a head that moved since it was read comes
   * back 409 `head_moved` with both shas in `details`, and the caller re-reads
   * rather than forcing.
   */
  readonly openPullRequest: (input: {
    projectId: string;
    itemId: string;
    key: string;
    expectedHeadSha: string;
  }) => Promise<PullRequestActionAccepted>;

  // --- Workspace sessions -----------------------
  //
  // These live here rather than in their own client for one reason: minting a
  // relay ticket is a mutation, and `send` is the only place the `X-CSRF-Token`
  // the hosted boundary requires is attached. A second client would have to
  // copy that rule, and a copy of a security rule is a place for it to rot.

  readonly listWorkspaces: (input: {
    projectId: string;
    workItemId?: string;
    state?: string;
  }) => Promise<WorkspaceList>;
  readonly getWorkspace: (projectId: string, workspaceId: string) => Promise<Workspace>;
  readonly createWorkspace: (input: {
    projectId: string;
    key: string;
    workItemId?: string;
    attemptId?: string;
    ref?: string;
    requires?: readonly string[];
  }) => Promise<Workspace>;
  readonly closeWorkspace: (projectId: string, workspaceId: string) => Promise<void>;
  /**
   * One relay ticket. Single use and 30 seconds long, so this is
   * called immediately before each socket is opened and never cached.
   */
  readonly mintRelayTicket: (input: {
    projectId: string;
    workspaceId: string;
    key: string;
  }) => Promise<RelayTicket>;
  /** The person-side relay socket, as an absolute same-origin `ws(s):` URL. */
  readonly relayUrl: (projectId: string, workspaceId: string, ticket: string) => string;

  // --- Project actions and their runs -----------------
  //
  // Here for the same reason the workspace calls are: every one of the four
  // mutations is a mutation, and `send` is the only place the `X-CSRF-Token`
  // the hosted boundary requires is attached.

  readonly listActions: (projectId: string) => Promise<ActionList>;
  readonly createAction: (input: {
    projectId: string;
    key: string;
    name: string;
    command: string;
    keybinding?: string | null;
    icon?: string;
    previewUrl?: string | null;
    openPreview?: boolean;
    runOnWorktreeCreation?: boolean;
  }) => Promise<Action>;
  /**
   * `expected_revision` is not optional: the project actions contract writes it into the contract,
   * and an edit that did not carry it would silently overwrite a colleague's.
   */
  readonly updateAction: (input: {
    projectId: string;
    actionId: string;
    key: string;
    expectedRevision: number | string;
    name?: string;
    command?: string;
    keybinding?: string | null;
    icon?: string;
    previewUrl?: string | null;
    openPreview?: boolean;
    runOnWorktreeCreation?: boolean;
  }) => Promise<Action>;
  readonly deleteAction: (projectId: string, actionId: string) => Promise<void>;
  /** 202, and the run row is already `queued` when it answers. */
  readonly startActionRun: (input: {
    projectId: string;
    actionId: string;
    key: string;
    workspaceId: string;
  }) => Promise<ActionRunAccepted>;
  readonly getActionRun: (
    projectId: string,
    actionId: string,
    runId: string,
  ) => Promise<ActionRun>;
  readonly listActionRuns: (projectId: string, actionId: string) => Promise<ActionRunList>;
  /** `text/plain`, not JSON: the run's own bytes, capped at 1 MiB. */
  readonly readActionRunOutput: (
    projectId: string,
    actionId: string,
    runId: string,
  ) => Promise<string>;
}

const MUTATIONS = new Set(["POST", "PATCH", "PUT", "DELETE"]);

/**
 * The six action fields a create and a patch share.
 *
 * Absent means "leave alone" on a patch, so an undefined field is omitted
 * rather than sent as null. `keybinding` and `previewUrl` are the exception
 * and are sent when they are explicitly `null`: clearing a chord is a real
 * edit, and omitting it would be indistinguishable from not touching it.
 */
function actionFields(input: {
  keybinding?: string | null;
  icon?: string;
  previewUrl?: string | null;
  openPreview?: boolean;
  runOnWorktreeCreation?: boolean;
}): Record<string, unknown> {
  return {
    ...(input.keybinding === undefined ? {} : { keybinding: input.keybinding ?? "" }),
    ...(input.icon === undefined ? {} : { icon: input.icon }),
    ...(input.previewUrl === undefined ? {} : { preview_url: input.previewUrl ?? "" }),
    ...(input.openPreview === undefined ? {} : { open_preview: input.openPreview }),
    ...(input.runOnWorktreeCreation === undefined
      ? {}
      : { run_on_worktree_creation: input.runOnWorktreeCreation }),
  };
}

export function makeWorkHttp(options: WorkHttpOptions): WorkHttp {
  const doFetch: FetchLike = options.fetch ?? ((input, init) => globalThis.fetch(input, init));
  const requestAuthorization = (path: string) => doFetch(`${options.origin}${path}`, {
    credentials: "same-origin", cache: "no-store", headers: { Accept: "application/json" },
  });
  const checkAuthorization = async () => {
    const owner = currentEpoch();
    let denied = false;
    let projects: readonly { readonly id: string }[] | undefined;
    try {
      let response = await requestAuthorization(hubPath("/app/bootstrap"));
      if (response.status === 404) response = await requestAuthorization(hubPath("/chat/bootstrap"));
      denied = [401, 403].includes(response.status);
      if (response.ok) projects = Schema.decodeUnknownSync(Schema.Struct({ projects: Schema.Array(Schema.Struct({ id: Schema.String })) }))(await response.json()).projects;
    } catch { projects = undefined; }
    return { owner, denied, projects, checks: new Map<string, Promise<number>>(), notified: new Set<string>() };
  };
  let authorizationCheck: ReturnType<typeof checkAuthorization> | undefined;
  let authorizationWaiters = 0;
  const confirmDenial = async (target: string, requestedProjects?: readonly string[]) => {
    authorizationWaiters++;
    try {
      const confirmation = await (authorizationCheck ??= checkAuthorization());
      let denied = confirmation.denied;
      let projectIds: string[] | undefined;
      const match = new URL(target, globalThis.location?.origin ?? "http://localhost").pathname.match(/\/projects\/([^/]+)/);
      const scope = requestedProjects ?? (match === null ? [] : [decodeURIComponent(match[1]!)]);
      if (!denied && confirmation.projects !== undefined) {
        const authorized = new Set(confirmation.projects.map((project) => project.id));
        const statuses = await Promise.all([...new Set(scope)].map(async (projectId) => {
          if (!authorized.has(projectId)) return { projectId, status: 403 };
          let check = confirmation.checks.get(projectId);
          if (check === undefined) {
            check = requestAuthorization(projectBase(projectId)).then((response) => response.status, () => 0);
            confirmation.checks.set(projectId, check);
          }
          return { projectId, status: await check };
        }));
        if (statuses.some(({ status }) => status === 401)) denied = true;
        else {
          projectIds = statuses.filter(({ status }) => status === 403).map(({ projectId }) => projectId);
          denied = projectIds.length > 0;
        }
      }
      if (confirmation.owner !== currentEpoch()) return { denied: false, projectIds: undefined };
      for (const projectId of denied ? projectIds ?? [undefined] : []) {
        if (confirmation.notified.has(projectId ?? "")) continue;
        confirmation.notified.add(projectId ?? "");
        invalidateArchiveAccess(target, 403);
        options.onAuthorizationRejected?.(projectId);
      }
      return { denied, projectIds };
    } finally {
      if (--authorizationWaiters === 0) authorizationCheck = undefined;
    }
  };
  const projectBase = (projectId: string) =>
    `${options.apiBase}/projects/${encodeURIComponent(projectId)}`;
  const viewPreferenceUrl = (projectId: string | null) =>
    `${options.origin}${projectId === null ? options.apiBase : projectBase(projectId)}/work-view-preference`;
  const viewPreferenceSchema = Schema.Struct({ query: Schema.NullOr(Schema.String) });
  const itemBase = (projectId: string, itemId: string) =>
    `${projectBase(projectId)}/work-items/${encodeURIComponent(itemId)}`;
  const workspaceBase = (projectId: string, workspaceId: string) =>
    `${projectBase(projectId)}/workspaces/${encodeURIComponent(workspaceId)}`;
  const actionBase = (projectId: string, actionId: string) =>
    `${projectBase(projectId)}/actions/${encodeURIComponent(actionId)}`;

  const url = (path: string, query?: Record<string, string | readonly string[] | number | boolean | undefined>) => {
    const search = new URLSearchParams();
    for (const [key, value] of Object.entries(query ?? {})) {
      if (value === undefined) continue;
      for (const entry of Array.isArray(value) ? value : [value]) search.append(key, String(entry));
    }
    const suffix = search.size > 0 ? `?${search.toString()}` : "";
    return `${options.origin}${path}${suffix}`;
  };

  async function send<A>(
    schema: Schema.Codec<A, any, never, never>,
    method: string,
    target: string,
    body?: unknown,
    signal?: AbortSignal,
    keepalive = false,
    requestedProjects?: readonly string[],
  ): Promise<A> {
    const owner = currentEpoch();
    const headers: Record<string, string> = { Accept: "application/json", "X-Detent-Archive-Read": "1" };
    if (body !== undefined) headers["Content-Type"] = "application/json";
    if (MUTATIONS.has(method)) headers["X-CSRF-Token"] = options.csrfToken;
    let response: Response;
    try {
      response = await doFetch(target, {
        method,
        credentials: "same-origin",
        headers,
        ...(signal === undefined ? {} : { signal }),
        ...(body === undefined ? {} : { body: JSON.stringify(body) }),
        ...(keepalive ? { keepalive } : {}),
      });
    } catch (cause) {
      throw new WorkApiError({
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
    if (!response.ok) {
      const failure = errorFromBody(response.status, parsed);
      if (!signal?.aborted && owner === currentEpoch() && [401, 403].includes(response.status)) {
        const confirmation = await confirmDenial(target, requestedProjects);
        failure.authorizationConfirmed = confirmation.denied;
        failure.authorizationProjects = confirmation.projectIds;
      } else if (!signal?.aborted && owner === currentEpoch()) invalidateArchiveAccess(target, response.status);
      if (failure.code === "archive_unavailable") throw new ArchiveUnavailable("missing section");
      throw failure;
    }
    const archived = typeof parsed === "object" && parsed !== null && "archive" in parsed;
    parsed = await resolveArchivedResponse(parsed, target, doFetch, options, signal);
    try {
      const decoded = Schema.decodeUnknownSync(schema)(parsed);
      if (MUTATIONS.has(method) && schema.ast === NativeIssue.ast) {
        options.onConfirmed?.(Schema.decodeUnknownSync(NativeIssue)(decoded));
      }
      return decoded;
    } catch (cause) {
      if (archived) throw new ArchiveUnavailable("schema mismatch");
      throw new WorkApiError({
        status: response.status,
        code: "invalid",
        message: `The hub returned an unexpected payload: ${
          cause instanceof Error ? cause.message : String(cause)
        }`,
      });
    }
  }

  /**
   * The one read whose body is not JSON: a run's output is `text/plain`.
   * The failure path is still `send`'s, because a refusal is a
   * native error body like every other.
   */
  async function sendText(target: string): Promise<string> {
    let response: Response;
    try {
      response = await doFetch(target, {
        method: "GET",
        credentials: "same-origin",
        headers: { Accept: "text/plain" },
      });
    } catch (cause) {
      throw new WorkApiError({
        status: 0,
        code: "network",
        message: cause instanceof Error ? cause.message : String(cause),
      });
    }
    const text = await response.text();
    if (response.ok) return text;
    let parsed: unknown = undefined;
    if (text.length > 0) {
      try {
        parsed = JSON.parse(text);
      } catch {
        parsed = undefined;
      }
    }
    throw errorFromBody(response.status, parsed);
  }

  async function sourceRecoveryPages(projectId: string, itemId: string, first: SourceRecovery): Promise<SourceRecovery> {
    const destinations = [...first.destinations];
    const seen = new Set<string>();
    let cursor = first.destinations_next;
    while (cursor !== undefined && cursor !== "") {
      if (seen.has(cursor)) throw new WorkApiError({ status: 502, code: "invalid_response", message: "Source recovery destination cursor did not advance" });
      seen.add(cursor);
      const page = await send(SourceRecovery, "GET", url(`${itemBase(projectId, itemId)}/source-recovery`, { destinations_after: cursor }));
      if (page.work_item_id !== first.work_item_id || page.revision !== first.revision || page.version_id !== first.version_id || page.head_sha !== first.head_sha || page.destination_runner_id !== first.destination_runner_id) {
        throw new WorkApiError({ status: 409, code: "revision_conflict", message: "Source recovery changed while reading destinations" });
      }
      destinations.push(...page.destinations);
      cursor = page.destinations_next;
    }
    return { ...first, destinations, destinations_next: "" };
  }

  return {
    origin: options.origin,
    apiBase: options.apiBase,
    readBoard: async (input) => decodeBoardView(await send(BoardViewWire, "GET", url(`${options.apiBase}/work-board`, { project: input.projectIds, item: input.items, lane: input.lane, cursor: input.cursor,
      state: JSON.stringify({ ...input.state, priority: input.state.priority.map((name) => String(priorityValue(name) ?? name)) }) }), undefined, input.signal, false, input.projectIds), { partial: (input.items?.length ?? 0) > 0 }),
    listSavedViews: async (signal) => {
      const schema = Schema.Struct({ views: Schema.Array(SavedWorkView), next_cursor: Schema.optional(Schema.String) });
      const views: SavedView[] = [];
      let cursor: string | undefined;
      do {
        const page = await send(schema, "GET", url(`${options.apiBase}/work-views`, { cursor }), undefined, signal);
        views.push(...page.views);
        cursor = page.next_cursor;
      } while (cursor !== undefined);
      return { views: views.toSorted((a, b) => a.name.localeCompare(b.name) || a.id.localeCompare(b.id)) };
    },
    getSavedView: (id, signal) => send(SavedWorkView, "GET", `${options.origin}${options.apiBase}/work-views/${encodeURIComponent(id)}`, undefined, signal),
    saveView: (input, id) => send(SavedWorkView, id === undefined ? "POST" : "PUT", `${options.origin}${options.apiBase}/work-views${id === undefined ? "" : `/${encodeURIComponent(id)}`}`, input, undefined, true),
    favoriteView: (id, favorite) => send(SavedWorkView, "PUT", `${options.origin}${options.apiBase}/work-views/${encodeURIComponent(id)}/favorite`, { favorite }, undefined, true),
    deleteView: async (id) => { await send(Schema.Void, "DELETE", `${options.origin}${options.apiBase}/work-views/${encodeURIComponent(id)}`, undefined, undefined, true); },
    getViewPreference: (projectId, signal) => send(viewPreferenceSchema, "GET", viewPreferenceUrl(projectId), undefined, signal),
    setViewPreference: (projectId, query) => send(viewPreferenceSchema, query === null ? "DELETE" : "PUT", viewPreferenceUrl(projectId), query === null ? undefined : { query }, undefined, true),
    eventsUrl: (projectId, workspaceId, workItemId, board) =>
      url(hubPath(`/projects/${encodeURIComponent(projectId)}/events`), { workspace: workspaceId, work_item: workItemId,
        board: board === undefined ? undefined : "true", since: board?.since,
        created_by: board?.filters.createdBy, q: board?.filters.q || undefined, type: board?.filters.type, label: board?.filters.label, assignee: board?.filters.assignee,
        priority: board?.filters.priority, archived: board?.filters.archived === true ? "true" : undefined,
        completed_from: board?.filters.completedFrom, completed_to: board?.filters.completedTo,
        completed_window: board?.filters.completedWindow }),
    listHealthFindings: (projectId, cursor, signal, options) => send(HealthFindingsRead, "GET", url(`${projectBase(projectId)}/health/findings`, { cursor, ...options }), undefined, signal),
    getProject: (projectId, signal) => send(NativeProject, "GET", url(projectBase(projectId)), undefined, signal),
    getBoardCounts: (input) => send(Schema.Union([Schema.Array(BoardCountSchema), Schema.Struct({ projection_pending: Schema.Boolean, rows: Schema.Array(BoardCountSchema) })]), "GET", url(`${projectBase(input.projectId)}/board/counts`, {
      archived: input.archived === "all" ? "all" : input.archived === true ? "true" : undefined,
      include: input.includeCoordinator === true ? "workspace" : undefined,
    }), undefined, input.signal).then((response) => {
      if ("rows" in response) {
        if (response.projection_pending) throw new WorkApiError({ status: 503, code: "not_ready", message: "Board projection is pending" });
        return response.rows;
      }
      return response;
    }),
    listWorkItems: (input) =>
      send(
        WorkItemPage,
        "GET",
        url(`${projectBase(input.projectId)}/work-items`, {
          created_by: input.createdBy,
          q: input.q?.trim() || undefined,
          state: input.state,
          open: input.open === undefined ? undefined : String(input.open),
          sort: input.sort,
          archived: input.archived === "all" ? "all" : input.archived === true ? "true" : undefined,
          type: input.type,
          label: input.label,
          assignee: input.assignee,
          priority: input.priority,
          cursor: input.cursor,
          limit: input.limit,
          completed_window: input.completedWindow,
          completed_from: input.completedFrom, completed_to: input.completedTo,
          include: input.includeBoard === true ? "board" : input.includeWork === true ? "work" : input.includeCoordinator === true ? "coordinator" : undefined,
        }),
        undefined,
        input.signal,
      ),
    listIssuePicker: (input) =>
      send(IssuePickerPage, "GET", url(`${projectBase(input.projectId)}/work-items`, {
        fields: "picker", q: input.q?.trim() || undefined, cursor: input.cursor, limit: input.limit,
      }), undefined, input.signal),
    getWorkItem: (projectId, itemId, signal) =>
      send(NativeIssue, "GET", url(itemBase(projectId, itemId)), undefined, signal),
    getWorkItemById: (itemId, signal) =>
      send(NativeIssue, "GET", url(`${options.apiBase}/work-items/${encodeURIComponent(itemId)}`), undefined, signal),
    getWorkItemConversation: (projectId, itemId, metadata) =>
      send(ConversationSnapshot, "GET", url(`${itemBase(projectId, itemId)}/conversation`, metadata === true ? { metadata: "true" } : undefined)),
    listLabels: (projectId) =>
      send(NativeLabelList, "GET", url(`${projectBase(projectId)}/labels`)),
    patchWorkItem: (input) =>
      send(NativeIssue, "PATCH", url(itemBase(input.projectId, input.itemId)), {
        idempotency_key: input.key,
        expected_revision: input.expectedRevision,
        ...(input.title === undefined ? {} : { title: input.title }),
        ...(input.body === undefined ? {} : { body: input.body }),
        ...(input.priority === undefined ? {} : { priority: input.priority }),
        ...(input.labels === undefined ? {} : { labels: [...input.labels] }),
        ...(input.assignees === undefined ? {} : { assignees: [...input.assignees] }),
      }),
    transition: (input) =>
      send(NativeIssue, "POST", url(`${itemBase(input.projectId, input.itemId)}/workflow`), {
        idempotency_key: input.key,
        expected_revision: input.expectedRevision,
        state: input.state,
        // A person moving a card is `user_requested` and nothing else: the
        // other two reasons belong to the scheduler and claiming one here
        // would put a lie in the history.
        reason: input.reason ?? "user_requested",
        ...(input.reasonDetail === undefined ? {} : { reason_detail: input.reasonDetail }),
      }),
    verifyFix: (input) =>
      send(NativeIssue, "POST", url(`${itemBase(input.projectId, input.itemId)}/verification`), {
        idempotency_key: input.key,
        expected_revision: input.expectedRevision,
        result: input.result,
        ...(input.comment === undefined ? {} : { comment: input.comment }),
      }),
    setArchived: (input) =>
      send(NativeIssue, "POST", url(`${itemBase(input.projectId, input.itemId)}/${input.archived ? "archive" : "restore"}`), {
        idempotency_key: input.key,
        expected_revision: input.expectedRevision,
      }),
    setDependency: (input) =>
      send(NativeIssue, "POST", url(`${itemBase(input.projectId, input.itemId)}/dependencies`), {
        idempotency_key: input.key,
        expected_revision: input.expectedRevision,
        related_work_item_id: input.relatedWorkItemId,
        operation: input.operation,
      }),
    listAttempts: (projectId, itemId, limit, signal, cursor, direction, view) =>
      send(AttemptPage, "GET", url(`${itemBase(projectId, itemId)}/attempts`, { limit, cursor, direction, view }), undefined, signal),
    getExplanation: (projectId, itemId) =>
      send(IssueExplanation, "GET", url(`${itemBase(projectId, itemId)}/explanation`)),
    getSourceRecovery: async (projectId, itemId) =>
      sourceRecoveryPages(projectId, itemId, await send(SourceRecovery, "GET", url(`${itemBase(projectId, itemId)}/source-recovery`))),
    transferSource: async (input) =>
      sourceRecoveryPages(input.projectId, input.itemId, await send(SourceRecovery, "POST", url(`${itemBase(input.projectId, input.itemId)}/source-recovery`), {
        idempotency_key: input.key, expected_revision: input.expectedRevision,
        version_id: input.versionId, destination_runner_id: input.destinationRunnerId,
      })),
    getWorkItemDiff: (projectId, itemId) =>
      send(WorkItemDiff, "GET", url(`${itemBase(projectId, itemId)}/diff`)),
    listHistory: (input) =>
      send(HistoryPage, "GET", url(`${itemBase(input.projectId, input.itemId)}/history`, {
        view: input.view,
        cursor: input.cursor,
        limit: input.limit,
        direction: input.direction,
      }), undefined, input.signal),
    listComments: (input) =>
      send(CommentPage, "GET", url(`${itemBase(input.projectId, input.itemId)}/comments`, {
        cursor: input.cursor,
        limit: input.limit,
        direction: input.direction,
      }), undefined, input.signal),
    createComment: (input) =>
      send(NativeComment, "POST", url(`${itemBase(input.projectId, input.itemId)}/comments`), {
        idempotency_key: input.key,
        body: input.body,
      }),
    updateComment: (input) =>
      send(NativeComment, "PATCH", url(`${itemBase(input.projectId, input.itemId)}/comments/${encodeURIComponent(input.commentId)}`), {
        idempotency_key: input.key,
        expected_revision: input.expectedRevision,
        body: input.body,
        deleted: input.deleted ?? false,
      }),
    // The one native list with no envelope: a bare array, no cursor.
    listChanges: (projectId, itemId, signal) =>
      send(ChangeRequestList, "GET", url(`${itemBase(projectId, itemId)}/changes`), undefined, signal),
    getChange: (projectId, itemId, changeId, signal) =>
      send(
        ChangeDetail,
        "GET",
        url(`${itemBase(projectId, itemId)}/changes/${encodeURIComponent(changeId)}`),
        undefined,
        signal,
      ),
    getAttemptDiff: (projectId, attemptId) =>
      send(
        AttemptDiff,
        "GET",
        url(`${projectBase(projectId)}/attempts/${encodeURIComponent(attemptId)}/diff`),
      ),
    reviewChange: (input) =>
      send(
        ChangeReview,
        "POST",
        url(
          `${itemBase(input.projectId, input.itemId)}/changes/${encodeURIComponent(input.changeId)}/versions/${encodeURIComponent(input.versionId)}/reviews`,
        ),
        {
          idempotency_key: input.key,
          decision: input.decision,
          body: input.body,
          ...(input.expectedVersionId === undefined
            ? {}
            : { expected_version_id: input.expectedVersionId }),
        },
      ),
    discussChange: (input) =>
      send(
        ChangeDiscussion,
        "POST",
        url(
          `${itemBase(input.projectId, input.itemId)}/changes/${encodeURIComponent(input.changeId)}/discussion`,
        ),
        {
          idempotency_key: input.key,
          body: input.body,
          ...(input.versionId === undefined ? {} : { version_id: input.versionId }),
        },
      ),
    listPullRequests: (projectId, itemId) =>
      send(WorkItemPullRequestList, "GET", url(`${itemBase(projectId, itemId)}/pull-requests`)),
    openPullRequest: (input) =>
      send(
        PullRequestActionAccepted,
        "POST",
        url(`${itemBase(input.projectId, input.itemId)}/pull-requests/actions`),
        {
          idempotency_key: input.key,
          action: "open",
          expected_head_sha: input.expectedHeadSha,
        },
      ),

    listWorkspaces: (input) =>
      send(
        WorkspaceList,
        "GET",
        url(`${projectBase(input.projectId)}/workspaces`, {
          work_item: input.workItemId,
          state: input.state,
        }),
      ),
    getWorkspace: (projectId, workspaceId) =>
      send(Workspace, "GET", url(workspaceBase(projectId, workspaceId))),
    createWorkspace: (input) =>
      send(Workspace, "POST", url(`${projectBase(input.projectId)}/workspaces`), {
        idempotency_key: input.key,
        ...(input.workItemId === undefined ? {} : { work_item_id: input.workItemId }),
        ...(input.attemptId === undefined ? {} : { attempt_id: input.attemptId }),
        ...(input.ref === undefined ? {} : { ref: input.ref }),
        ...(input.requires === undefined ? {} : { requires: [...input.requires] }),
      }),
    // 204, no body: `Schema.Unknown` is what accepts the `undefined` that
    // parses out of an empty response without loosening any other decode.
    closeWorkspace: async (projectId, workspaceId) => {
      await send(Schema.Unknown, "DELETE", url(workspaceBase(projectId, workspaceId)));
    },
    mintRelayTicket: (input) =>
      send(
        RelayTicket,
        "POST",
        url(`${workspaceBase(input.projectId, input.workspaceId)}/relay-tickets`),
        { idempotency_key: input.key },
      ),
    listActions: (projectId) =>
      send(ActionList, "GET", url(`${projectBase(projectId)}/actions`)),
    createAction: (input) =>
      send(Action, "POST", url(`${projectBase(input.projectId)}/actions`), {
        idempotency_key: input.key,
        name: input.name,
        command: input.command,
        ...actionFields(input),
      }),
    updateAction: (input) =>
      send(Action, "PATCH", url(actionBase(input.projectId, input.actionId)), {
        idempotency_key: input.key,
        expected_revision: input.expectedRevision,
        ...(input.name === undefined ? {} : { name: input.name }),
        ...(input.command === undefined ? {} : { command: input.command }),
        ...actionFields(input),
      }),
    // 204, no body: `Schema.Unknown` accepts the `undefined` an empty response
    // parses to, exactly as `closeWorkspace` above does.
    deleteAction: async (projectId, actionId) => {
      await send(Schema.Unknown, "DELETE", url(actionBase(projectId, actionId)));
    },
    startActionRun: (input) =>
      send(
        ActionRunAccepted,
        "POST",
        url(`${actionBase(input.projectId, input.actionId)}/runs`),
        { idempotency_key: input.key, workspace_id: input.workspaceId },
      ),
    getActionRun: (projectId, actionId, runId) =>
      send(
        ActionRun,
        "GET",
        url(`${actionBase(projectId, actionId)}/runs/${encodeURIComponent(runId)}`),
      ),
    listActionRuns: (projectId, actionId) =>
      send(ActionRunList, "GET", url(`${actionBase(projectId, actionId)}/runs`)),
    readActionRunOutput: (projectId, actionId, runId) =>
      sendText(
        url(`${actionBase(projectId, actionId)}/runs/${encodeURIComponent(runId)}/output`),
      ),
    // A WebSocket needs an absolute URL with a `ws` scheme, and the ticket is
    // the CSRF answer for an upgrade a browser cannot put a header on.
    relayUrl: (projectId, workspaceId, ticket) => {
      const path = `${workspaceBase(projectId, workspaceId)}/relay?ticket=${encodeURIComponent(
        ticket,
      )}`;
      const base =
        options.origin === ""
          ? (globalThis.location?.href ?? "http://localhost")
          : options.origin;
      const absolute = new URL(path, base);
      absolute.protocol = absolute.protocol === "https:" ? "wss:" : "ws:";
      return absolute.toString();
    },
  };
}

/** An idempotency key: one per intent, reused by every retry of that intent. */
export function newWorkKey(prefix = "work"): string {
  const random = globalThis.crypto?.randomUUID?.();
  return `${prefix}_${random ?? `${Date.now()}_${Math.random().toString(16).slice(2)}`}`.slice(
    0,
    128,
  );
}
