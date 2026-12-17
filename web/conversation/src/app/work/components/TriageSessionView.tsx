import React from "react";
import {
  AlertTriangleIcon,
  ArrowLeftIcon,
  ArrowRightLeftIcon,
  CheckCircle2Icon,
  CheckIcon,
  ChevronDownIcon,
  CopyIcon,
  FolderInputIcon,
  LoaderCircleIcon,
  PlusIcon,
  RotateCcwIcon,
  SparklesIcon,
  XCircleIcon,
} from "lucide-react";

import { Badge } from "../../../components/ui/badge.tsx";
import { Button } from "../../../components/ui/button.tsx";
import { Input } from "../../../components/ui/input.tsx";
import { Kbd } from "../../../components/ui/kbd.tsx";
import { Menu, MenuItem, MenuPopup, MenuSeparator, MenuTrigger } from "../../../components/ui/menu.tsx";
import { RefreshIcon } from "../../../components/ui/refresh-icon.tsx";
import { Popover, PopoverPopup, PopoverTrigger } from "../../../components/ui/popover.tsx";
import {
  Sheet,
  SheetDescription,
  SheetHeader,
  SheetPanel,
  SheetPopup,
  SheetTitle,
} from "../../../components/ui/sheet.tsx";
import { Tabs, TabsPanel } from "../../../components/ui/tabs.tsx";
import { WorkspacePageContainer } from "../../../components/WorkspacePageContainer.tsx";
import { cn } from "../../../lib/utils.ts";
import { COLLAPSED_SIDEBAR_TITLEBAR_INSET_CLASS } from "../../../workspaceTitlebar.ts";
import {
  buildLocalAITriagePrompt,
  TRIAGE_APPLY_BATCH_SIZE,
  type StageEditInput,
  type TriageAction,
  type TriageHttpClient,
  type TriageSession,
  type TriageSessionItemView,
  type TriageSessionResponse,
} from "../lib/triageHttp.ts";
import { mergeTriageRefresh, stagedFields } from "../lib/triageMerge.ts";
import { LIVE_DELTA_WINDOW_MS } from "../lib/liveBoard.ts";
import { eventNamesItem, subscribeProjectEvents, type EventHttp } from "../lib/projectEvents.ts";
import { TriageBucketRail, type BucketGroup } from "./TriageBucketRail.tsx";

export interface TriageProjectOption {
  readonly id: string;
  readonly name: string;
}

export interface TriageSessionViewProps {
  readonly organizationId: string;
  readonly projectId: string;
  readonly projectName: string;
  readonly projects: readonly TriageProjectOption[];
  readonly sessions: readonly TriageSession[];
  readonly initialData: TriageSessionResponse;
  readonly api: TriageHttpClient;
  readonly events?: EventHttp;
  readonly onBack: () => void;
  readonly onSwitchSession: (sessionId: string) => void;
  readonly onNewSession: () => void;
  readonly onApplied?: () => void;
}

const REFRESH_MS = 3_000;
const QUIET_REFRESH_MS = 15_000;
const QUIET_AFTER_REFRESHES = 20;
const MOVED_ISSUES_NAMED = 5;

const PRIORITY_LABELS = ["P0", "P1", "P2", "P3"] as const;

function priorityLabel(priority: number | null | undefined): string {
  if (priority === null || priority === undefined) return "None";
  return PRIORITY_LABELS[priority] ?? "None";
}

function nextPriority(current: number | null | undefined): number | null {
  if (current === null || current === undefined) return 0;
  if (current >= 3) return null;
  return current + 1;
}

function movedSummary(moved: readonly TriageSessionItemView[]): string {
  return `${moved.length} ${moved.length === 1 ? "issue" : "issues"} left Backlog outside this session`;
}

function movedNames(moved: readonly TriageSessionItemView[]): string {
  const names = moved.slice(0, MOVED_ISSUES_NAMED).map((item) =>
    item.issue ? `#${item.issue.number} (${item.issue.state})` : item.work_item_id);
  const rest = moved.length - names.length;
  return rest > 0 ? `${names.join(", ")} and ${rest} more` : names.join(", ");
}

function actionLabel(action: TriageAction): string {
  switch (action) {
    case "todo":
      return "Promote to Todo";
    case "backlog":
      return "Keep in Backlog";
    case "cancel":
      return "Cancel";
    case "transfer":
      return "Transfer";
    default:
      return "Undecided";
  }
}

function actionBadgeVariant(action: TriageAction): "success" | "secondary" | "error" | "info" | "outline" {
  switch (action) {
    case "todo":
      return "success";
    case "backlog":
      return "secondary";
    case "cancel":
      return "error";
    case "transfer":
      return "info";
    default:
      return "outline";
  }
}

function isTypingTarget(target: EventTarget | null): boolean {
  if (!(target instanceof HTMLElement)) return false;
  const tag = target.tagName;
  return tag === "INPUT" || tag === "TEXTAREA" || tag === "SELECT" || target.isContentEditable;
}

function isButtonTarget(target: EventTarget | null): boolean {
  return target instanceof Element && target.closest("a, button:not([role=tab])") !== null;
}

function ActionKey({ filled, children }: { readonly filled: boolean; readonly children: string }): React.ReactElement {
  return (
    <Kbd tone={filled ? "inherit" : "default"} className="hidden sm:inline-flex sm:h-4 sm:min-w-4">
      {children}
    </Kbd>
  );
}

function withoutKeys(drafts: Readonly<Record<string, string>>, ids: readonly string[]): Readonly<Record<string, string>> {
  if (!ids.some((id) => id in drafts)) return drafts;
  return Object.fromEntries(Object.entries(drafts).filter(([id]) => !ids.includes(id)));
}

export function TriageSessionView({
  organizationId,
  projectId,
  projectName,
  projects,
  sessions,
  initialData,
  api,
  events,
  onBack,
  onSwitchSession,
  onNewSession,
  onApplied,
}: TriageSessionViewProps): React.ReactElement {
  const [data, setData] = React.useState<TriageSessionResponse>(initialData);
  const [activeBucketKey, setActiveBucketKey] = React.useState<string>("");
  const [focus, setFocus] = React.useState<{ readonly id: string | null; readonly index: number }>({ id: null, index: 0 });
  const [drawerItemId, setDrawerItemId] = React.useState<string | null>(null);
  const [transferPopoverItemId, setTransferPopoverItemId] = React.useState<string | null>(null);
  const [noteDrafts, setNoteDrafts] = React.useState<Readonly<Record<string, string>>>({});
  const [applying, setApplying] = React.useState(false);
  const [applyProgress, setApplyProgress] = React.useState<{
    readonly completed: number;
    readonly total: number;
    readonly chunkIndex: number;
    readonly totalChunks: number;
    readonly succeeded: number;
    readonly failed: number;
  } | null>(null);
  const [clearing, setClearing] = React.useState(false);
  const [refreshing, setRefreshing] = React.useState(false);
  const [bannerError, setBannerError] = React.useState<string | null>(null);
  const [copiedPrompt, setCopiedPrompt] = React.useState(false);
  const pendingStagesRef = React.useRef<Set<Promise<boolean>>>(new Set());
  const failedStageIdsRef = React.useRef<Set<string>>(new Set());

  const savingRef = React.useRef<Map<string, number>>(new Map());
  const editedAtRef = React.useRef<Map<string, number>>(new Map());
  const editSeqRef = React.useRef(0);
  const batchSeqRef = React.useRef(0);
  const batchRunningRef = React.useRef(false);
  const seenRef = React.useRef("");
  const sessionId = data.session.id;
  const itemsRef = React.useRef(data.items);
  itemsRef.current = data.items;
  const items = React.useMemo(() => data.items.filter((item) => !item.left_backlog), [data.items]);
  const movedItems = React.useMemo(() => data.items.filter((item) => item.left_backlog), [data.items]);

  const load = React.useCallback(async (): Promise<TriageSessionResponse> => {
    const startedAt = editSeqRef.current;
    const batch = batchSeqRef.current;
    const fresh = await api.getSession(projectId, sessionId);
    if (batch === batchSeqRef.current) {
      setData((prev) => mergeTriageRefresh(prev, fresh, (id) =>
        savingRef.current.has(id) || (editedAtRef.current.get(id) ?? 0) > startedAt));
    }
    return fresh;
  }, [api, projectId, sessionId]);

  const receiving = data.session.status === "waiting" || data.session.status === "active";
  React.useEffect(() => {
    if (!receiving) return;
    let cancelled = false;
    let running = false;
    let quiet = 0;
    let woken = false;
    let timer: ReturnType<typeof setTimeout> | undefined;
    const schedule = () => {
      clearTimeout(timer);
      if (cancelled || document.visibilityState === "hidden") return;
      const delay = quiet >= QUIET_AFTER_REFRESHES ? QUIET_REFRESH_MS : REFRESH_MS;
      timer = setTimeout(() => void run(), woken ? LIVE_DELTA_WINDOW_MS : delay);
    };
    const wake = () => {
      if (woken) return;
      woken = true;
      quiet = 0;
      if (!running) schedule();
    };
    const run = async () => {
      if (running || cancelled) return;
      running = true;
      woken = false;
      try {
        if (!batchRunningRef.current) {
          const fresh = await load();
          const seen = `${fresh.session.updated_at}:${fresh.items.length}`;
          quiet = seen === seenRef.current ? quiet + 1 : 0;
          seenRef.current = seen;
        }
      } catch {
        quiet += 1;
      } finally {
        running = false;
        schedule();
      }
    };
    const onVisibility = () => {
      clearTimeout(timer);
      if (document.visibilityState === "hidden") return;
      quiet = 0;
      void run();
    };
    schedule();
    document.addEventListener("visibilitychange", onVisibility);
    const unsubscribe = events === undefined ? undefined : subscribeProjectEvents(events, projectId, {
      work_item: (event) => {
        if (itemsRef.current.some((item) => !item.applied_at && eventNamesItem(event, item.work_item_id))) wake();
      },
      reset: wake,
    });
    return () => {
      unsubscribe?.();
      cancelled = true;
      clearTimeout(timer);
      document.removeEventListener("visibilitychange", onVisibility);
    };
  }, [load, receiving, events, projectId]);

  const handleRefresh = async () => {
    setRefreshing(true);
    setBannerError(null);
    try {
      await load();
    } catch (err) {
      setBannerError(err instanceof Error ? err.message : "Could not refresh this triage session");
    } finally {
      setRefreshing(false);
    }
  };

  const buckets = React.useMemo<readonly BucketGroup[]>(() => {
    const byKey = new Map<string, { label: string; order: number; all: TriageSessionItemView[]; pending: TriageSessionItemView[] }>();
    for (const item of items) {
      let group = byKey.get(item.bucket_key);
      if (!group) {
        group = { label: item.bucket_label, order: item.bucket_order, all: [], pending: [] };
        byKey.set(item.bucket_key, group);
      }
      group.all.push(item);
      if (!item.applied_at) {
        group.pending.push(item);
      }
    }
    return [...byKey.entries()]
      .sort((a, b) => a[1].order - b[1].order || a[0].localeCompare(b[0]))
      .map(([key, group]) => ({
        key,
        label: group.label,
        order: group.order,
        allItems: group.all,
        pendingItems: group.pending,
      }));
  }, [items]);

  const currentBucket = React.useMemo(() => {
    if (buckets.length === 0) return null;
    return buckets.find((b) => b.key === activeBucketKey) ?? buckets[0]!;
  }, [buckets, activeBucketKey]);

  React.useEffect(() => {
    if (currentBucket && currentBucket.key !== activeBucketKey) {
      setActiveBucketKey(currentBucket.key);
    }
  }, [currentBucket, activeBucketKey]);

  const visibleItems = React.useMemo(() => currentBucket?.pendingItems ?? [], [currentBucket]);

  const heldIndex = visibleItems.findIndex((item) => item.work_item_id === focus.id);
  const focusedIndex = heldIndex >= 0 ? heldIndex : Math.max(0, Math.min(focus.index, visibleItems.length - 1));
  const focusedId = visibleItems[focusedIndex]?.work_item_id ?? null;

  React.useEffect(() => {
    if (focus.id !== focusedId || focus.index !== focusedIndex) setFocus({ id: focusedId, index: focusedIndex });
  }, [focus, focusedId, focusedIndex]);

  const focusRow = React.useCallback((index: number) => {
    const item = visibleItems[Math.max(0, Math.min(index, visibleItems.length - 1))];
    if (!item) return;
    setFocus({ id: item.work_item_id, index });
    document.getElementById(`triage-row-${item.work_item_id}`)?.scrollIntoView?.({ block: "nearest" });
  }, [visibleItems]);

  const selectBucket = React.useCallback((key: string) => {
    setActiveBucketKey(key);
    setFocus({ id: null, index: 0 });
  }, []);

  const otherProjects = React.useMemo(
    () => projects.filter((p) => p.id !== projectId),
    [projects, projectId],
  );

  const bucketDecidedCount = React.useMemo(
    () => visibleItems.filter((item) => item.staged_action !== "none").length,
    [visibleItems],
  );
  const allDecidedCount = React.useMemo(
    () => items.filter((item) => !item.applied_at && item.staged_action !== "none").length,
    [items],
  );
  const failedItems = React.useMemo(
    () => items.filter((item) => !item.applied_at && Boolean(item.last_error_code)),
    [items],
  );
  const editedCount = React.useMemo(
    () => items.filter((item) => !item.applied_at && item.decision_origin === "user_edited").length,
    [items],
  );
  const pendingCount = React.useMemo(
    () => items.filter((item) => !item.applied_at).length,
    [items],
  );

  const drawerItem = React.useMemo(
    () => (drawerItemId ? items.find((i) => i.work_item_id === drawerItemId) ?? null : null),
    [items, drawerItemId],
  );

  const stageItem = React.useCallback(
    async (item: TriageSessionItemView, patch: Partial<StageEditInput>) => {
      const nextAction = patch.staged_action ?? item.staged_action;
      const nextTarget = patch.staged_target_project_id !== undefined
        ? patch.staged_target_project_id
        : (nextAction === "transfer" ? (item.staged_target_project_id ?? "") : "");
      const nextPrio = patch.staged_priority !== undefined ? patch.staged_priority : (item.staged_priority ?? null);
      const nextNote = patch.staged_note !== undefined ? patch.staged_note : (noteDrafts[item.work_item_id] ?? item.staged_note ?? "");
      const nextOrigin = patch.decision_origin ?? (
        nextAction === "none" && nextPrio === null && nextNote.trim() === "" ? "none" : "user_edited"
      );

      const id = item.work_item_id;
      const edit = ++editSeqRef.current;
      savingRef.current.set(id, edit);
      editedAtRef.current.set(id, edit);
      if (patch.staged_note !== undefined) {
        setNoteDrafts((prev) => (prev[id] === patch.staged_note ? prev : withoutKeys(prev, [id])));
      }

      // Optimistic update for snappy keyboard triage.
      setData((prev) => ({
        ...prev,
        items: prev.items.map((candidate) =>
          candidate.work_item_id === item.work_item_id
            ? {
                ...candidate,
                staged_action: nextAction,
                staged_target_project_id: nextTarget,
                staged_priority: nextPrio,
                staged_note: nextNote,
                decision_origin: nextOrigin,
                last_error_code: "",
                last_error_message: "",
              }
            : candidate,
        ),
      }));

      const settle = (): boolean => {
        if (savingRef.current.get(id) !== edit) return false;
        savingRef.current.delete(id);
        editedAtRef.current.set(id, ++editSeqRef.current);
        return true;
      };
      const task = (async (): Promise<boolean> => {
        try {
          const res = await api.updateItemStage(projectId, data.session.id, item.work_item_id, {
            staged_action: nextAction,
            staged_target_project_id: nextTarget,
            staged_priority: nextPrio,
            staged_note: nextNote,
            decision_origin: nextOrigin,
          });
          if (!settle()) return true;
          failedStageIdsRef.current.delete(item.work_item_id);
          setNoteDrafts((prev) => (prev[id] === nextNote ? withoutKeys(prev, [id]) : prev));
          setData((prev) => ({
            ...prev,
            items: prev.items.map((candidate) =>
              candidate.work_item_id === item.work_item_id
                ? { ...candidate, ...res.item, issue: candidate.issue }
                : candidate,
            ),
          }));
          return true;
        } catch (err) {
          if (!settle()) return false;
          failedStageIdsRef.current.add(item.work_item_id);
          setData((prev) => ({
            ...prev,
            items: prev.items.map((candidate) =>
              candidate.work_item_id === id ? { ...candidate, ...stagedFields(item) } : candidate,
            ),
          }));
          setBannerError(err instanceof Error ? err.message : "Could not save decision");
          return false;
        }
      })();
      pendingStagesRef.current.add(task);
      try {
        await task;
      } finally {
        pendingStagesRef.current.delete(task);
      }
    },
    [api, projectId, data.session.id, noteDrafts],
  );

  const handleClearBucketMarks = async () => {
    if (!currentBucket) return;
    setClearing(true);
    setBannerError(null);
    batchRunningRef.current = true;
    try {
      await Promise.all([...pendingStagesRef.current]);
      batchSeqRef.current += 1;
      const fresh = await api.clearBucket(projectId, sessionId, currentBucket.key);
      setNoteDrafts((prev) => withoutKeys(prev, currentBucket.pendingItems.map((item) => item.work_item_id)));
      setData(fresh);
    } catch (err) {
      setBannerError(err instanceof Error ? err.message : "Could not clear bucket marks");
    } finally {
      batchRunningRef.current = false;
      setClearing(false);
    }
  };

  const runApply = async (opts: { bucketKey?: string; retryFailedOnly?: boolean }) => {
    setApplying(true);
    setApplyProgress(null);
    setBannerError(null);
    batchRunningRef.current = true;
    batchSeqRef.current += 1;
    let totalSucceeded = 0;
    let totalFailed = 0;
    let processedCount = 0;
    let totalItems = 0;
    let reviewedIdSet = new Set<string>();
    const appliedIds = new Set<string>();
    const failedById = new Map<string, { code: string; message: string }>();
    let lastSession: TriageSessionResponse["session"] | null = null;
    try {
      // Wait for any in-flight stage edits before committing, and abort if any save failed.
      if (pendingStagesRef.current.size > 0) {
        const outcomes = await Promise.all([...pendingStagesRef.current]);
        if (outcomes.some((ok) => !ok)) {
          setApplying(false);
          return;
        }
      }
      const reviewedItems = items.filter((item) => {
        if (item.applied_at) return false;
        if (item.staged_action === "none") return false;
        if (opts.bucketKey && item.bucket_key !== opts.bucketKey) return false;
        if (opts.retryFailedOnly && !item.last_error_code) return false;
        return true;
      });
      if (reviewedItems.some((item) => failedStageIdsRef.current.has(item.work_item_id))) {
        setBannerError("One or more staged edits failed to save; retry saving before applying.");
        setApplying(false);
        return;
      }
      const reviewedIds = reviewedItems.map((item) => item.work_item_id);
      if (reviewedIds.length === 0) {
        setApplying(false);
        return;
      }
      totalItems = reviewedIds.length;
      reviewedIdSet = new Set(reviewedIds);
      const expectedActions: Record<string, TriageAction> = {};
      for (const item of reviewedItems) {
        expectedActions[item.work_item_id] = item.staged_action;
      }
      let currentData = data;
      if (opts.retryFailedOnly) {
        // Refresh from Hub first so retries pick up latest issue revisions.
        currentData = await load();
      }
      const revisions: Record<string, number> = {};
      for (const item of currentData.items) {
        if (item.issue?.revision) {
          const parsed = Number(item.issue.revision);
          if (Number.isFinite(parsed) && parsed > 0) {
            revisions[item.work_item_id] = parsed;
          }
        }
      }

      const chunks: string[][] = [];
      for (let i = 0; i < reviewedIds.length; i += TRIAGE_APPLY_BATCH_SIZE) {
        chunks.push(reviewedIds.slice(i, i + TRIAGE_APPLY_BATCH_SIZE));
      }
      const batchRequestId = `apply_${Date.now()}`;
      setApplyProgress({
        completed: 0,
        total: totalItems,
        chunkIndex: 1,
        totalChunks: chunks.length,
        succeeded: 0,
        failed: 0,
      });

      for (let idx = 0; idx < chunks.length; idx++) {
        const chunk = chunks[idx]!;
        const chunkRevisions: Record<string, number> = {};
        const chunkExpectedActions: Record<string, TriageAction> = {};
        for (const id of chunk) {
          const rev = revisions[id];
          if (rev !== undefined) {
            chunkRevisions[id] = rev;
          }
          const action = expectedActions[id];
          if (action !== undefined) {
            chunkExpectedActions[id] = action;
          }
        }
        setApplyProgress({
          completed: processedCount,
          total: totalItems,
          chunkIndex: idx + 1,
          totalChunks: chunks.length,
          succeeded: totalSucceeded,
          failed: totalFailed,
        });
        const chunkRequestId = chunks.length === 1 ? batchRequestId : `${batchRequestId}_c${idx + 1}`;
        const res = await api.applySession(projectId, data.session.id, {
          request_id: chunkRequestId,
          bucket_key: opts.bucketKey,
          work_item_ids: chunk,
          retry_failed_only: opts.retryFailedOnly,
          revisions: chunkRevisions,
          expected_actions: chunkExpectedActions,
        });
        lastSession = res.session;
        if (res.results.length > 0) {
          for (const itemRes of res.results) {
            if (itemRes.status === "ok") {
              appliedIds.add(itemRes.work_item_id);
              failedById.delete(itemRes.work_item_id);
            } else {
              failedById.set(itemRes.work_item_id, {
                code: itemRes.error?.code ?? "apply_failed",
                message: itemRes.error?.message ?? "Apply failed",
              });
            }
          }
        } else if (res.failed_count === 0 && res.succeeded_count === chunk.length) {
          for (const id of chunk) {
            appliedIds.add(id);
            failedById.delete(id);
          }
        }
        totalSucceeded += res.succeeded_count;
        totalFailed += res.failed_count;
        processedCount += chunk.length;
        setApplyProgress({
          completed: processedCount,
          total: totalItems,
          chunkIndex: Math.min(idx + 2, chunks.length),
          totalChunks: chunks.length,
          succeeded: totalSucceeded,
          failed: totalFailed,
        });
      }

      await load();
      onApplied?.();
    } catch (err) {
      const message = err instanceof Error ? err.message : "Batch apply failed";
      let appliedCount = totalSucceeded;
      let remaining = Math.max(0, totalItems - totalSucceeded);
      if (totalItems > 0) {
        try {
          const fresh = await load();
          const matched = fresh.items.filter((item) => reviewedIdSet.has(item.work_item_id));
          if (matched.length > 0) {
            appliedCount = Math.max(
              totalSucceeded,
              matched.filter((item) => Boolean(item.applied_at)).length,
            );
            remaining = matched.filter((item) => !item.applied_at && !item.left_backlog).length;
          }
        } catch {
          // Preserve primary apply error if session refresh fails, and reconcile acknowledged chunk outcomes locally.
          if (appliedIds.size > 0 || failedById.size > 0 || lastSession !== null) {
            const appliedAt = new Date().toISOString();
            setData((prev) => ({
              session: lastSession ?? prev.session,
              items: prev.items.map((item) => {
                if (appliedIds.has(item.work_item_id)) {
                  return {
                    ...item,
                    applied_at: item.applied_at ?? appliedAt,
                    last_error_code: undefined,
                    last_error_message: undefined,
                  };
                }
                const failure = failedById.get(item.work_item_id);
                if (failure) {
                  return {
                    ...item,
                    last_error_code: failure.code,
                    last_error_message: failure.message,
                  };
                }
                return item;
              }),
            }));
          }
        }
        if (appliedCount > 0) {
          onApplied?.();
        }
      }
      if (appliedCount > 0 && remaining > 0) {
        setBannerError(`Applied ${appliedCount} of ${totalItems} items (${remaining} remaining): ${message}`);
      } else if (remaining > 0 && totalItems > TRIAGE_APPLY_BATCH_SIZE) {
        setBannerError(`${message} (${remaining} remaining)`);
      } else {
        setBannerError(message);
      }
    } finally {
      batchRunningRef.current = false;
      setApplyProgress(null);
      setApplying(false);
    }
  };

  // Keyboard shortcuts for active triage list.
  React.useEffect(() => {
    if (currentBucket === null) return;
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.defaultPrevented || event.metaKey || event.ctrlKey || event.altKey) return;
      if (isTypingTarget(event.target)) {
        if (event.key === "Escape" && event.target instanceof HTMLElement) {
          event.target.blur();
        }
        return;
      }
      if (drawerItemId === null && event.target instanceof Element && event.target.closest('[role="dialog"]')) return;
      if (event.key === "[" || event.key === "]") {
        const index = buckets.findIndex((bucket) => bucket.key === currentBucket.key);
        const next = buckets[index + (event.key === "]" ? 1 : -1)];
        event.preventDefault();
        if (next) selectBucket(next.key);
        return;
      }
      const focused = visibleItems[focusedIndex];
      if (!focused) return;

      switch (event.key) {
        case "j":
        case "ArrowDown":
          event.preventDefault();
          focusRow(focusedIndex + 1);
          break;
        case "k":
        case "ArrowUp":
          event.preventDefault();
          focusRow(focusedIndex - 1);
          break;
        case "t":
          event.preventDefault();
          void stageItem(focused, { staged_action: "todo", decision_origin: "user_edited" });
          break;
        case "b":
          event.preventDefault();
          void stageItem(focused, { staged_action: "backlog", decision_origin: "user_edited" });
          break;
        case "x":
          event.preventDefault();
          void stageItem(focused, { staged_action: "cancel", decision_origin: "user_edited" });
          break;
        case "m":
          event.preventDefault();
          setTransferPopoverItemId((prev) => (prev === focused.work_item_id ? null : focused.work_item_id));
          break;
        case "p":
          event.preventDefault();
          void stageItem(focused, {
            staged_priority: nextPriority(focused.staged_priority),
            decision_origin: "user_edited",
          });
          break;
        case "u":
          event.preventDefault();
          void stageItem(focused, {
            staged_action: "none",
            staged_target_project_id: "",
            staged_priority: null,
            staged_note: "",
            decision_origin: "none",
          });
          break;
        case "Enter":
          if (isButtonTarget(event.target)) return;
          event.preventDefault();
          setDrawerItemId(focused.work_item_id);
          break;
        case "Escape":
          if (drawerItemId !== null) {
            event.preventDefault();
            setDrawerItemId(null);
          }
          break;
      }
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [buckets, currentBucket, visibleItems, focusedIndex, focusRow, selectBucket, stageItem, drawerItemId]);

  const waitingPrompt = React.useMemo(
    () =>
      buildLocalAITriagePrompt({
        organizationId,
        projectId,
        sessionId: data.session.id,
        projectName,
      }),
    [organizationId, projectId, data.session.id, projectName],
  );

  const handleCopyWaitingPrompt = async () => {
    try {
      await navigator.clipboard.writeText(waitingPrompt);
      setCopiedPrompt(true);
      globalThis.setTimeout(() => setCopiedPrompt(false), 2000);
    } catch {
      setBannerError("Could not copy prompt to clipboard");
    }
  };

  const isSessionComplete =
    data.session.status === "completed" ||
    (data.items.length > 0 && pendingCount === 0);

  return (
    <div className="@container/triage flex h-full min-h-0 flex-col bg-background" data-testid="triage-session-view">
      {/* Header */}
      <header className="flex min-h-[var(--workspace-topbar-height)] shrink-0 flex-wrap items-stretch border-b border-border">
        <div
          className={cn(
            "flex shrink-0 items-center pl-3 @4xl/triage:w-64 @4xl/triage:border-r @4xl/triage:border-border",
            COLLAPSED_SIDEBAR_TITLEBAR_INSET_CLASS,
          )}
        >
          <Button type="button" size="sm" variant="ghost" aria-label="Back to Board" onClick={onBack} data-testid="triage-back-to-board">
            <ArrowLeftIcon />
            <span className="hidden sm:inline">Back to Board</span>
          </Button>
        </div>
        <div className="flex min-w-0 flex-1 items-center px-3 py-2 sm:px-6">
          <div className="min-w-0">
            <div className="flex items-center gap-2">
              <h1 className="truncate font-semibold text-foreground text-sm" data-testid="triage-session-title">
                {data.session.title}
              </h1>
              {sessions.length > 1 ? (
                <Menu>
                  <MenuTrigger
                    render={<Button type="button" size="xs" variant="outline" data-testid="triage-session-switcher" />}
                  >
                    Switch
                    <ChevronDownIcon className="size-3" />
                  </MenuTrigger>
                  <MenuPopup align="start" className="w-64">
                    {sessions.map((s) => (
                      <MenuItem
                        key={s.id}
                        data-testid={`triage-switch-${s.id}`}
                        onClick={() => onSwitchSession(s.id)}
                      >
                        <div className="flex w-full items-center justify-between gap-2">
                          <span className="truncate">{s.title}</span>
                          <Badge size="sm" variant={s.id === data.session.id ? "default" : "secondary"}>
                            {s.pending_items} left
                          </Badge>
                        </div>
                      </MenuItem>
                    ))}
                    <MenuSeparator />
                    <MenuItem onClick={onNewSession}>
                      <PlusIcon className="size-3.5" />
                      New Triage Session
                    </MenuItem>
                  </MenuPopup>
                </Menu>
              ) : null}
            </div>
            <div className="flex flex-wrap items-center gap-2 text-muted-foreground text-xs tabular-nums" data-testid="triage-header-stats">
              <span>{pendingCount} pending</span>
              <span>·</span>
              <span>{allDecidedCount} decided</span>
              <span className="flex gap-2 @4xl/triage:hidden @5xl/triage:flex">
                <span>·</span>
                <span data-testid="triage-edited-count">{editedCount} edited by you</span>
              </span>
              {failedItems.length > 0 ? (
                <>
                  <span>·</span>
                  <span className="font-medium text-destructive-foreground">{failedItems.length} failed</span>
                </>
              ) : null}
            </div>
          </div>
        </div>

        <div className="flex basis-full flex-wrap items-center gap-2 px-3 pb-2 sm:px-6 @4xl/triage:basis-auto @4xl/triage:py-2 @4xl/triage:pl-0">
          <Button
            type="button"
            size="icon-xs"
            variant="ghost"
            aria-label="Refresh triage session"
            title="Refresh"
            data-testid="triage-refresh"
            disabled={refreshing || applying || clearing}
            onClick={() => void handleRefresh()}
          >
            <RefreshIcon refreshing={refreshing} />
          </Button>
          {currentBucket && visibleItems.length > 0 ? (
            <Button
              type="button"
              size="xs"
              variant="outline"
              data-testid="triage-clear-bucket-marks"
              disabled={clearing || applying || bucketDecidedCount === 0}
              onClick={() => void handleClearBucketMarks()}
            >
              <RotateCcwIcon className="size-3.5" />
              Clear Bucket Marks
            </Button>
          ) : null}
          {currentBucket ? (
            <Button
              type="button"
              size="xs"
              variant="outline"
              data-testid="triage-apply-bucket"
              disabled={applying || bucketDecidedCount === 0}
              onClick={() => void runApply({ bucketKey: currentBucket.key })}
            >
              {applying ? <LoaderCircleIcon className="size-3.5 animate-spin" /> : null}
              Apply Bucket ({bucketDecidedCount})
            </Button>
          ) : null}
          <Button
            type="button"
            size="xs"
            data-testid="triage-apply-all"
            disabled={applying || allDecidedCount === 0}
            onClick={() => void runApply({})}
          >
            {applying ? <LoaderCircleIcon className="size-3.5 animate-spin" /> : null}
            Apply All Decided ({allDecidedCount})
          </Button>
        </div>
      </header>

      {/* Partial error recovery banner */}
      {failedItems.length > 0 ? (
        <div
          role="alert"
          data-testid="triage-partial-error-banner"
          className="flex shrink-0 flex-wrap items-center justify-between gap-2 border-b border-destructive/30 bg-destructive/8 px-3 py-2 text-destructive-foreground text-xs sm:px-5"
        >
          <div className="flex items-center gap-2">
            <AlertTriangleIcon className="size-4 shrink-0" aria-hidden="true" />
            <span>
              {failedItems.length} {failedItems.length === 1 ? "item" : "items"} failed to apply. Refresh revisions and retry.
            </span>
          </div>
          <Button
            type="button"
            size="xs"
            variant="outline"
            data-testid="triage-retry-failed"
            disabled={applying}
            onClick={() => void runApply({ retryFailedOnly: true })}
          >
            <RefreshIcon />
            Refresh &amp; Retry Failed
          </Button>
        </div>
      ) : null}

      {bannerError ? (
        <div role="alert" className="shrink-0 border-b border-destructive/30 bg-destructive/8 px-3 py-2 text-destructive-foreground text-xs sm:px-5">
          {bannerError}
        </div>
      ) : null}

      {movedItems.length > 0 && !isSessionComplete ? (
        <div
          role="status"
          data-testid="triage-moved-notice"
          className="shrink-0 border-b border-border bg-muted/40 px-3 py-2 text-foreground text-xs sm:px-5"
        >
          {movedSummary(movedItems)} and {movedItems.length === 1 ? "is" : "are"} no longer listed: {movedNames(movedItems)}.
        </div>
      ) : null}

      {/* Applying batch state */}
      {applying ? (
        <div
          role="status"
          data-testid="triage-applying-banner"
          className="flex shrink-0 items-center gap-2 border-b border-border bg-muted/40 px-3 py-2 text-foreground text-xs sm:px-5"
        >
          <LoaderCircleIcon className="size-3.5 animate-spin" aria-hidden="true" />
          <span>
            {applyProgress && applyProgress.totalChunks > 1
              ? applyProgress.failed > 0
                ? `Applying staged decisions (${applyProgress.completed} of ${applyProgress.total} · batch ${applyProgress.chunkIndex} of ${applyProgress.totalChunks} · ${applyProgress.succeeded} applied, ${applyProgress.failed} failed)…`
                : `Applying staged decisions (${applyProgress.completed} of ${applyProgress.total} · batch ${applyProgress.chunkIndex} of ${applyProgress.totalChunks})…`
              : "Applying staged decisions item by item…"}
          </span>
        </div>
      ) : null}

      {/* Main Content */}
      {data.session.status === "waiting" && data.items.length === 0 ? (
        <div className="flex flex-1 flex-col items-center justify-center p-6" data-testid="triage-waiting-state">
          <div className="w-full max-w-xl space-y-4 rounded-xl border border-border bg-card p-5">
            <div className="flex items-center gap-2">
              <LoaderCircleIcon className="size-4 animate-spin text-muted-foreground" aria-hidden="true" />
              <h2 className="font-semibold text-foreground text-sm">Waiting for Local AI (MCP)</h2>
            </div>
            <p className="text-muted-foreground text-xs">
              Paste this prompt into your local AI assistant. Items will appear automatically as batches arrive via{" "}
              <code className="font-mono text-foreground">upsert_triage_items</code>.
            </p>
            <div className="flex items-center justify-between gap-2">
              <span className="whitespace-nowrap font-medium text-foreground text-xs">AI prompt</span>
              <Button type="button" size="xs" variant="outline" onClick={() => void handleCopyWaitingPrompt()}>
                {copiedPrompt ? <CheckIcon className="size-3.5" /> : <CopyIcon className="size-3.5" />}
                {copiedPrompt ? "Copied" : "Copy AI Prompt"}
              </Button>
            </div>
            <pre className="max-h-48 overflow-auto whitespace-pre-wrap break-words rounded-md border border-border bg-background p-3 font-mono text-muted-foreground text-xs">
              {waitingPrompt}
            </pre>
            <div className="flex items-center justify-between text-muted-foreground text-xs">
              <span className="font-mono">Session: {data.session.id}</span>
              <Button
                type="button"
                size="xs"
                variant="ghost"
                disabled={refreshing}
                onClick={() => void handleRefresh()}
              >
                <RefreshIcon />
                Refresh
              </Button>
            </div>
          </div>
        </div>
      ) : isSessionComplete ? (
        <div className="flex flex-1 flex-col items-center justify-center gap-3 p-6 text-center" data-testid="triage-session-complete">
          <CheckCircle2Icon className="size-10 text-success-foreground" aria-hidden="true" />
          <h2 className="font-semibold text-foreground text-base">Session Complete</h2>
          <p className="max-w-md text-muted-foreground text-sm">
            {items.length > 0
              ? `All ${items.length} triaged ${items.length === 1 ? "issue has" : "issues have"} been applied to ${projectName}. `
              : null}
            {movedItems.length > 0 ? `${movedSummary(movedItems)}: ${movedNames(movedItems)}.` : null}
          </p>
          <Button type="button" size="sm" onClick={onBack}>
            Back to Work Board
          </Button>
        </div>
      ) : currentBucket === null ? (
        <p className="flex flex-1 items-center justify-center p-6 text-muted-foreground text-sm">
          No issues in this session yet.
        </p>
      ) : (
        <>
          <Tabs
            variant="rail"
            value={currentBucket.key}
            onValueChange={(key) => selectBucket(String(key))}
            className="min-h-0 flex-1 @4xl/triage:flex-row"
          >
            <TriageBucketRail buckets={buckets} current={currentBucket} />

            {/* Bucket Item List */}
            <TabsPanel value={currentBucket.key} className="min-h-0 flex-1 overflow-auto">
              <WorkspacePageContainer className="mx-0 gap-0 px-3 pt-3 pb-6 sm:pt-4">
                {visibleItems.length === 0 ? (
                  <div className="flex flex-col items-center justify-center gap-2 rounded-xl border border-border bg-card p-8 text-center" data-testid="triage-bucket-complete">
                    <CheckCircle2Icon className="size-8 text-success-foreground" aria-hidden="true" />
                    <h3 className="font-semibold text-foreground text-sm">Bucket Complete</h3>
                    <p className="text-muted-foreground text-xs">
                      Every item in {currentBucket.label} has been applied.
                    </p>
                    {buckets.some((b) => b.pendingItems.length > 0) ? (
                      <Button
                        type="button"
                        size="xs"
                        variant="outline"
                        onClick={() => {
                          const next = buckets.find((b) => b.pendingItems.length > 0);
                          if (next) selectBucket(next.key);
                        }}
                      >
                        Next pending bucket
                      </Button>
                    ) : null}
                  </div>
                ) : (
                  <ul className="space-y-2" role="listbox" aria-label="Triage items">
                    {visibleItems.map((item, idx) => {
                      const focused = idx === focusedIndex;
                      const noteValue = noteDrafts[item.work_item_id] ?? item.staged_note ?? "";
                      return (
                        <li
                          key={item.work_item_id}
                          id={`triage-row-${item.work_item_id}`}
                          role="option"
                          aria-selected={focused}
                          data-testid={`triage-row-${item.work_item_id}`}
                          data-focused={focused ? "true" : "false"}
                          onClick={() => setFocus({ id: item.work_item_id, index: idx })}
                          className={`rounded-lg border p-3 transition-colors ${
                            focused
                              ? "border-primary bg-accent/35 ring-1 ring-primary/30"
                              : "border-border bg-card hover:bg-accent/20"
                          }`}
                        >
                          <div className="space-y-3">
                            <div className="min-w-0 space-y-1">
                              <div className="flex flex-wrap items-center gap-1.5">
                                <span className="font-mono text-muted-foreground text-xs">
                                  #{item.issue?.number ?? item.work_item_id}
                                </span>
                                <button
                                  type="button"
                                  className="min-w-0 text-left font-medium text-foreground text-sm hover:underline"
                                  data-testid={`triage-open-drawer-${item.work_item_id}`}
                                  onClick={(e) => {
                                    e.stopPropagation();
                                    setFocus({ id: item.work_item_id, index: idx });
                                    setDrawerItemId(item.work_item_id);
                                  }}
                                >
                                  {item.issue?.title ?? item.work_item_id}
                                </button>
                                {item.decision_origin === "ai_proposed" ? (
                                  <Badge size="sm" variant="info" data-testid={`triage-origin-${item.work_item_id}`}>
                                    <SparklesIcon className="size-3" />
                                    AI-proposed
                                  </Badge>
                                ) : null}
                                {item.decision_origin === "user_edited" ? (
                                  <Badge size="sm" variant="warning" data-testid={`triage-origin-${item.work_item_id}`}>
                                    Edited by you
                                  </Badge>
                                ) : null}
                                {item.staged_action !== "none" ? (
                                  <Badge size="sm" variant={actionBadgeVariant(item.staged_action)} data-testid={`triage-action-badge-${item.work_item_id}`}>
                                    {actionLabel(item.staged_action)}
                                    {item.staged_action === "transfer" && item.staged_target_project_id
                                      ? ` → ${projects.find((p) => p.id === item.staged_target_project_id)?.name ?? item.staged_target_project_id}`
                                      : ""}
                                  </Badge>
                                ) : null}
                                {item.staged_priority !== null && item.staged_priority !== undefined ? (
                                  <Badge size="sm" variant="outline" data-testid={`triage-priority-badge-${item.work_item_id}`}>
                                    {priorityLabel(item.staged_priority)}
                                  </Badge>
                                ) : null}
                                {item.last_error_code ? (
                                  <Badge size="sm" variant="error" data-testid={`triage-error-pill-${item.work_item_id}`}>
                                    <AlertTriangleIcon className="size-3" />
                                    {item.last_error_code}: {item.last_error_message}
                                  </Badge>
                                ) : null}
                              </div>

                              {item.ai_summary ? (
                                <p className="text-foreground text-xs">{item.ai_summary}</p>
                              ) : null}
                              {item.ai_rationale ? (
                                <p className="text-muted-foreground text-xs italic">{item.ai_rationale}</p>
                              ) : null}
                            </div>

                            {/* Action Controls */}
                            <div className="flex flex-wrap items-center gap-1.5" onClick={(e) => e.stopPropagation()}>
                              <Button
                                type="button"
                                size="xs"
                                variant={item.staged_action === "todo" ? "default" : "outline"}
                                aria-pressed={item.staged_action === "todo"}
                                data-testid={`triage-btn-todo-${item.work_item_id}`}
                                onClick={() => void stageItem(item, { staged_action: "todo", decision_origin: "user_edited" })}
                              >
                                Todo <ActionKey filled={item.staged_action === "todo"}>t</ActionKey>
                              </Button>
                              <Button
                                type="button"
                                size="xs"
                                variant={item.staged_action === "backlog" ? "default" : "outline"}
                                aria-pressed={item.staged_action === "backlog"}
                                data-testid={`triage-btn-backlog-${item.work_item_id}`}
                                onClick={() => void stageItem(item, { staged_action: "backlog", decision_origin: "user_edited" })}
                              >
                                Backlog <ActionKey filled={item.staged_action === "backlog"}>b</ActionKey>
                              </Button>
                              <Button
                                type="button"
                                size="xs"
                                variant={item.staged_action === "cancel" ? "destructive" : "outline"}
                                aria-pressed={item.staged_action === "cancel"}
                                data-testid={`triage-btn-cancel-${item.work_item_id}`}
                                onClick={() => void stageItem(item, { staged_action: "cancel", decision_origin: "user_edited" })}
                              >
                                <XCircleIcon className="size-3.5" />
                                Cancel <ActionKey filled={item.staged_action === "cancel"}>x</ActionKey>
                              </Button>

                              <Popover
                                open={transferPopoverItemId === item.work_item_id}
                                onOpenChange={(open) => setTransferPopoverItemId(open ? item.work_item_id : null)}
                              >
                                <PopoverTrigger
                                  render={
                                    <Button
                                      type="button"
                                      size="xs"
                                      variant={item.staged_action === "transfer" ? "default" : "outline"}
                                      aria-pressed={item.staged_action === "transfer"}
                                      data-testid={`triage-btn-transfer-${item.work_item_id}`}
                                    />
                                  }
                                >
                                  <ArrowRightLeftIcon className="size-3.5" />
                                  Transfer <ActionKey filled={item.staged_action === "transfer"}>m</ActionKey>
                                </PopoverTrigger>
                                <PopoverPopup align="end" className="w-56 p-2">
                                  <p className="mb-1.5 font-medium text-foreground text-xs">Transfer to project</p>
                                  {otherProjects.length === 0 ? (
                                    <p className="text-muted-foreground text-xs">No other projects available.</p>
                                  ) : (
                                    <div className="flex flex-col gap-1">
                                      {otherProjects.map((target) => (
                                        <Button
                                          key={target.id}
                                          type="button"
                                          size="xs"
                                          variant="ghost"
                                          className="justify-start"
                                          data-testid={`triage-transfer-target-${target.id}`}
                                          onClick={() => {
                                            setTransferPopoverItemId(null);
                                            void stageItem(item, {
                                              staged_action: "transfer",
                                              staged_target_project_id: target.id,
                                              decision_origin: "user_edited",
                                            });
                                          }}
                                        >
                                          <FolderInputIcon className="size-3.5" />
                                          <span className="truncate">{target.name}</span>
                                        </Button>
                                      ))}
                                    </div>
                                  )}
                                </PopoverPopup>
                              </Popover>

                              <Button
                                type="button"
                                size="xs"
                                variant="outline"
                                data-testid={`triage-btn-priority-${item.work_item_id}`}
                                onClick={() =>
                                  void stageItem(item, {
                                    staged_priority: nextPriority(item.staged_priority),
                                    decision_origin: "user_edited",
                                  })
                                }
                              >
                                {priorityLabel(item.staged_priority)} <ActionKey filled={false}>p</ActionKey>
                              </Button>
                              {/* Inline Note / Reason */}
                              <div className="min-w-56 flex-1">
                                <Input
                                  size="sm"
                                  aria-label={`Note or reason for ${item.issue?.title ?? item.work_item_id}`}
                                  data-testid={`triage-note-${item.work_item_id}`}
                                  placeholder="Add transition reason or backlog note…"
                                  value={noteValue}
                                  onChange={(e) => {
                                    const val = e.target.value;
                                    setNoteDrafts((prev) => ({ ...prev, [item.work_item_id]: val }));
                                  }}
                                  onBlur={() => {
                                    if (noteValue !== (item.staged_note ?? "")) {
                                      void stageItem(item, { staged_note: noteValue, decision_origin: "user_edited" });
                                    } else {
                                      setNoteDrafts((prev) => withoutKeys(prev, [item.work_item_id]));
                                    }
                                  }}
                                  onKeyDown={(e) => {
                                    if (e.key === "Enter") {
                                      e.currentTarget.blur();
                                    }
                                  }}
                                />
                              </div>
                            </div>
                          </div>
                        </li>
                      );
                    })}
                  </ul>
                )}
              </WorkspacePageContainer>
            </TabsPanel>
          </Tabs>

          {/* Keyboard hint bar */}
          <footer className="hidden shrink-0 items-center gap-3 border-t border-border bg-muted/20 px-4 py-1.5 text-muted-foreground text-xs sm:flex">
            <span><Kbd>j</Kbd>/<Kbd>k</Kbd> Navigate</span>
            <span><Kbd>[</Kbd>/<Kbd>]</Kbd> Bucket</span>
            <span><Kbd>t</Kbd> Todo</span>
            <span><Kbd>b</Kbd> Backlog</span>
            <span><Kbd>x</Kbd> Cancel</span>
            <span><Kbd>m</Kbd> Transfer</span>
            <span><Kbd>p</Kbd> Priority</span>
            <span><Kbd>u</Kbd> Clear</span>
            <span><Kbd>Enter</Kbd> Details</span>
          </footer>
        </>
      )}

      {/* Right-hand slide-over issue detail drawer */}
      <Sheet open={drawerItem !== null} onOpenChange={(open) => { if (!open) setDrawerItemId(null); }}>
        <SheetPopup side="right" className="w-full max-w-lg" data-testid="triage-detail-drawer">
          {drawerItem ? (
            <>
              <SheetHeader>
                <SheetTitle>
                  #{drawerItem.issue?.number ?? drawerItem.work_item_id} {drawerItem.issue?.title ?? drawerItem.work_item_id}
                </SheetTitle>
                <SheetDescription>
                  State: {drawerItem.issue?.state ?? "Backlog"} · Priority: {priorityLabel(drawerItem.issue?.priority)}
                </SheetDescription>
              </SheetHeader>
              <SheetPanel className="space-y-4">
                {drawerItem.ai_summary || drawerItem.ai_rationale ? (
                  <div className="space-y-1 rounded-lg border border-border bg-muted/30 p-3">
                    <div className="flex items-center gap-1.5 font-medium text-foreground text-xs">
                      <SparklesIcon className="size-3.5" aria-hidden="true" />
                      AI Triage Notes
                    </div>
                    {drawerItem.ai_summary ? <p className="text-foreground text-xs">{drawerItem.ai_summary}</p> : null}
                    {drawerItem.ai_rationale ? <p className="text-muted-foreground text-xs">{drawerItem.ai_rationale}</p> : null}
                  </div>
                ) : null}

                {drawerItem.issue?.labels && drawerItem.issue.labels.length > 0 ? (
                  <div className="flex flex-wrap gap-1">
                    {drawerItem.issue.labels.map((label) => (
                      <Badge key={label} size="sm" variant="secondary">{label}</Badge>
                    ))}
                  </div>
                ) : null}

                <div className="space-y-1">
                  <h3 className="font-medium text-foreground text-xs">Description</h3>
                  <div className="whitespace-pre-wrap break-words rounded-md border border-border bg-background p-3 text-foreground text-xs">
                    {drawerItem.issue?.body?.trim() || "No description provided."}
                  </div>
                </div>
              </SheetPanel>
            </>
          ) : null}
        </SheetPopup>
      </Sheet>
    </div>
  );
}
