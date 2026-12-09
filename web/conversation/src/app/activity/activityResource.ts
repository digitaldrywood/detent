import type { WorkHttp } from "../work/lib/workHttp.ts";
import { projectStreamCursor, subscribeProjectQuery } from "../work/lib/projectEvents.ts";

import type { AccountApi } from "../account/api.ts";
import type { FleetRunner } from "../../contracts/account.ts";
import type { ActivityReport } from "../../contracts/activity.ts";
import { abortQuery, fetchQuery, getQueryData, hasInFlightQuery, prefetchQuery, retainQuery, scopeOf, setQueryData } from "../lib/queryCache.ts";

export const ACTIVITY_PREFETCH_STALE_MS = 30_000;

export interface ActivityState {
  report: ActivityReport | null;
  runners: readonly FleetRunner[];
  pending: boolean;
  error: string | null;
}

interface ActivityData {
  readonly report: ActivityReport;
  readonly runners: readonly FleetRunner[];
}

/** The cache key for one Activity scope: the selected project and the projects it spans. */
export function activityKey(project: string, projects: readonly string[]): string {
  return JSON.stringify([project, projects.toSorted()]);
}

function cacheKey(api: AccountApi, key: string) {
  return ["activity", scopeOf(api), key] as const;
}

export function cachedActivity(api: AccountApi, key: string): ActivityState | undefined {
  const cached = getQueryData<ActivityData>(cacheKey(api, key));
  if (cached === undefined) return undefined;
  return { report: cached.report, runners: cached.runners, pending: false, error: null };
}

interface InFlightToken {
  invalidated: boolean;
}

const inFlightTokens = new Map<string, InFlightToken>();

function isBehind(
  next: ActivityReport,
  baseline: ActivityReport | null | undefined,
  projects: readonly string[],
): boolean {
  const prev = baseline?.change_sequences;
  const curr = next.change_sequences;
  if (prev === undefined || curr === undefined) return false;
  return projects.some((id) => {
    const prevSeq = prev[id];
    const currSeq = curr[id];
    return prevSeq !== undefined && currSeq !== undefined && currSeq < prevSeq;
  });
}

function readActivity(api: AccountApi, project: string) {
  return async (signal: AbortSignal): Promise<ActivityData> => {
    const controller = new AbortController();
    const cancel = () => controller.abort();
    signal.addEventListener("abort", cancel);
    let expiry: ReturnType<typeof setTimeout> | undefined;
    let rejectAbort: () => void = () => {};
    const aborted = new Promise<never>((_resolve, reject) => {
      rejectAbort = () => reject(new Error("Activity read cancelled"));
      controller.signal.addEventListener("abort", rejectAbort, { once: true });
    });
    if (signal.aborted) controller.abort();
    const deadline = new Promise<never>((_resolve, reject) => {
      expiry = setTimeout(() => {
        controller.abort();
        reject(new Error("Activity read timed out"));
      }, 30_000);
    });
    try {
      const [report, fleet] = await Promise.race([
        Promise.allSettled([
          api.activity(
            project ? { project_id: project, view: "issues" } : { view: "issues" },
            controller.signal,
          ),
          api.fleet(controller.signal),
        ]),
        deadline,
        aborted,
      ]);
      if (report.status === "rejected" || fleet.status === "rejected") throw new Error("Activity read failed");
      return { report: report.value, runners: fleet.value.runners };
    } catch (cause) {
      controller.abort();
      throw cause;
    } finally {
      if (expiry !== undefined) clearTimeout(expiry);
      signal.removeEventListener("abort", cancel);
      controller.signal.removeEventListener("abort", rejectAbort);
    }
  };
}

/** Starts the Activity read for a reader about to open the page. */
export function prefetchActivity(api: AccountApi, projects: readonly string[]): void {
  prefetchQuery(cacheKey(api, activityKey("", projects)), readActivity(api, ""), ACTIVITY_PREFETCH_STALE_MS);
}

export function observeActivity(
  api: AccountApi,
  key: string,
  project: string,
  update: (state: ActivityState) => void,
  http: WorkHttp,
  projects: readonly string[],
  live: (value: boolean) => void,
) {
  const entry = cacheKey(api, key);
  const tokenKey = JSON.stringify(entry);
  const release = retainQuery(entry);
  let current = true;
  let inFlight = false;
  let pendingRefresh = false;
  let scheduledMicrotask = false;
  let activeToken: InFlightToken | undefined;
  let activeSnapshots: { current: () => boolean }[] = [];
  const connected = new Set<string>();
  const cached = getQueryData<ActivityData>(entry);
  let state: ActivityState = cached === undefined
    ? { report: null, runners: [], pending: true, error: null }
    : { report: cached.report, runners: cached.runners, pending: false, error: null };
  update(state);
  const refresh = () => {
    if (!current) return;
    if (inFlight) {
      pendingRefresh = true;
      return;
    }
    if (scheduledMicrotask) return;
    scheduledMicrotask = true;
    queueMicrotask(() => {
      scheduledMicrotask = false;
      if (!current) return;
      if (inFlight) {
        pendingRefresh = true;
        return;
      }
      void load();
    });
  };
  const restart = () => {
    const token = inFlightTokens.get(tokenKey);
    if (token !== undefined) token.invalidated = true;
    refresh();
  };
  const queries = projects.map((id) => subscribeProjectQuery(http, id, {
    topics: ["activity", "work_item", "board", "lane"], apply: refresh, refresh, restart,
    connection: {
      open: () => { connected.add(id); live(connected.size === projects.length); },
      error: () => { connected.delete(id); live(false); },
    },
  }));
  const load = async () => {
    if (!current || inFlight) return;
    inFlight = true;
    pendingRefresh = false;
    let shouldFollowUp = false;
    let token: InFlightToken | undefined;
    try {
      const snapshots = queries.map((query) => query.beginSnapshot());
      const adopted = hasInFlightQuery(entry);
      token = adopted ? inFlightTokens.get(tokenKey) : undefined;
      if (token === undefined) {
        token = { invalidated: false };
        inFlightTokens.set(tokenKey, token);
      }
      activeToken = token;
      activeSnapshots = snapshots;
      const previousCached = getQueryData<ActivityData>(entry);
      const data = await fetchQuery(entry, readActivity(api, project), { force: true, join: true });
      if (!current) return;
      if (snapshots.some((snapshot) => !snapshot.current())) token.invalidated = true;
      const invalidated = token.invalidated;
      const regressed =
        data !== undefined &&
        (isBehind(data.report, state.report, projects) ||
          isBehind(data.report, previousCached?.report, projects));
      if (invalidated) {
        pendingRefresh = true;
        if (state.report === null && !regressed && data !== undefined) {
          state = { report: data.report, runners: data.runners, pending: false, error: null };
          update(state);
        } else if (previousCached !== undefined) {
          setQueryData(entry, previousCached);
        }
      } else if (regressed) {
        if (previousCached !== undefined) setQueryData(entry, previousCached);
      } else {
        state = data === undefined
          ? { ...state, pending: false, error: "Activity is temporarily unavailable." }
          : { report: data.report, runners: data.runners, pending: false, error: null };
        update(state);
      }
      snapshots.forEach((snapshot, index) => {
        const projectId = projects[index]!;
        const seq = invalidated || regressed ? undefined : data?.report.change_sequences?.[projectId];
        if (adopted) {
          const cursor = projectStreamCursor(http, projectId);
          if (cursor !== null && (seq === undefined || BigInt(seq) < cursor)) {
            pendingRefresh = true;
          }
        }
        if (snapshot.current()) snapshot.complete(seq);
      });
      shouldFollowUp = pendingRefresh;
    } finally {
      if (token !== undefined && inFlightTokens.get(tokenKey) === token && !hasInFlightQuery(entry)) {
        inFlightTokens.delete(tokenKey);
      }
      activeToken = undefined;
      activeSnapshots = [];
      pendingRefresh = false;
      inFlight = false;
    }
    if (shouldFollowUp && current) refresh();
  };
  void load();
  return {
    refresh,
    close: () => {
      current = false;
      if (activeToken !== undefined && activeSnapshots.some((snapshot) => !snapshot.current())) {
        activeToken.invalidated = true;
      }
      activeToken = undefined;
      activeSnapshots = [];
      release();
      if (inFlight) {
        inFlight = false;
        abortQuery(entry);
        if (!hasInFlightQuery(entry)) inFlightTokens.delete(tokenKey);
      }
      queries.forEach((query) => query.close());
    },
  };
}
