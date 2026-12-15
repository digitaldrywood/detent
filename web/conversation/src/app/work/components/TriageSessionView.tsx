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
  RefreshCwIcon,
  RotateCcwIcon,
  SparklesIcon,
  XCircleIcon,
} from "lucide-react";

import { Badge } from "../../../components/ui/badge.tsx";
import { Button } from "../../../components/ui/button.tsx";
import { Input } from "../../../components/ui/input.tsx";
import { Kbd } from "../../../components/ui/kbd.tsx";
import { Menu, MenuItem, MenuPopup, MenuSeparator, MenuTrigger } from "../../../components/ui/menu.tsx";
import { Popover, PopoverPopup, PopoverTrigger } from "../../../components/ui/popover.tsx";
import {
  Sheet,
  SheetDescription,
  SheetHeader,
  SheetPanel,
  SheetPopup,
  SheetTitle,
} from "../../../components/ui/sheet.tsx";
import {
  buildLocalAITriagePrompt,
  type StageEditInput,
  type TriageAction,
  type TriageHttpClient,
  type TriageSession,
  type TriageSessionItemView,
  type TriageSessionResponse,
} from "../lib/triageHttp.ts";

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
  readonly onBack: () => void;
  readonly onSwitchSession: (sessionId: string) => void;
  readonly onNewSession: () => void;
  readonly onApplied?: () => void;
}

interface BucketGroup {
  readonly key: string;
  readonly label: string;
  readonly order: number;
  readonly allItems: readonly TriageSessionItemView[];
  readonly pendingItems: readonly TriageSessionItemView[];
}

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

export function TriageSessionView({
  organizationId,
  projectId,
  projectName,
  projects,
  sessions,
  initialData,
  api,
  onBack,
  onSwitchSession,
  onNewSession,
  onApplied,
}: TriageSessionViewProps): React.ReactElement {
  const [data, setData] = React.useState<TriageSessionResponse>(initialData);
  const [activeBucketKey, setActiveBucketKey] = React.useState<string>("");
  const [focusedIndex, setFocusedIndex] = React.useState<number>(0);
  const [drawerItemId, setDrawerItemId] = React.useState<string | null>(null);
  const [transferPopoverItemId, setTransferPopoverItemId] = React.useState<string | null>(null);
  const [noteDrafts, setNoteDrafts] = React.useState<Readonly<Record<string, string>>>({});
  const [applying, setApplying] = React.useState(false);
  const [clearing, setClearing] = React.useState(false);
  const [bannerError, setBannerError] = React.useState<string | null>(null);
  const [copiedPrompt, setCopiedPrompt] = React.useState(false);
  const pendingStagesRef = React.useRef<Set<Promise<boolean>>>(new Set());
  const failedStageIdsRef = React.useRef<Set<string>>(new Set());

  React.useEffect(() => {
    setData(initialData);
    setFocusedIndex(0);
    setDrawerItemId(null);
    setTransferPopoverItemId(null);
    setBannerError(null);
  }, [initialData]);

  // Poll while session is waiting for Local AI (MCP) items.
  React.useEffect(() => {
    if (data.session.status !== "waiting") return;
    let cancelled = false;
    const timer = globalThis.setInterval(() => {
      void api.getSession(projectId, data.session.id).then((fresh) => {
        if (cancelled) return;
        setData(fresh);
      }).catch(() => {});
    }, 3000);
    return () => {
      cancelled = true;
      globalThis.clearInterval(timer);
    };
  }, [api, projectId, data.session.id, data.session.status]);

  const buckets = React.useMemo<readonly BucketGroup[]>(() => {
    const byKey = new Map<string, { label: string; order: number; all: TriageSessionItemView[]; pending: TriageSessionItemView[] }>();
    for (const item of data.items) {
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
  }, [data.items]);

  const currentBucket = React.useMemo(() => {
    if (buckets.length === 0) return null;
    return buckets.find((b) => b.key === activeBucketKey) ?? buckets[0]!;
  }, [buckets, activeBucketKey]);

  React.useEffect(() => {
    if (currentBucket && currentBucket.key !== activeBucketKey) {
      setActiveBucketKey(currentBucket.key);
    }
  }, [currentBucket, activeBucketKey]);

  const visibleItems = currentBucket?.pendingItems ?? [];

  React.useEffect(() => {
    if (visibleItems.length === 0) {
      setFocusedIndex(0);
    } else if (focusedIndex >= visibleItems.length) {
      setFocusedIndex(visibleItems.length - 1);
    }
  }, [visibleItems.length, focusedIndex]);

  const otherProjects = React.useMemo(
    () => projects.filter((p) => p.id !== projectId),
    [projects, projectId],
  );

  const tabDecidedCount = React.useMemo(
    () => visibleItems.filter((item) => item.staged_action !== "none").length,
    [visibleItems],
  );
  const allDecidedCount = React.useMemo(
    () => data.items.filter((item) => !item.applied_at && item.staged_action !== "none").length,
    [data.items],
  );
  const failedItems = React.useMemo(
    () => data.items.filter((item) => !item.applied_at && Boolean(item.last_error_code)),
    [data.items],
  );
  const editedCount = React.useMemo(
    () => data.items.filter((item) => !item.applied_at && item.decision_origin === "user_edited").length,
    [data.items],
  );
  const pendingCount = React.useMemo(
    () => data.items.filter((item) => !item.applied_at).length,
    [data.items],
  );

  const drawerItem = React.useMemo(
    () => (drawerItemId ? data.items.find((i) => i.work_item_id === drawerItemId) ?? null : null),
    [data.items, drawerItemId],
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

      const previousItem = item;
      const task = (async (): Promise<boolean> => {
        try {
          const res = await api.updateItemStage(projectId, data.session.id, item.work_item_id, {
            staged_action: nextAction,
            staged_target_project_id: nextTarget,
            staged_priority: nextPrio,
            staged_note: nextNote,
            decision_origin: nextOrigin,
          });
          failedStageIdsRef.current.delete(item.work_item_id);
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
          failedStageIdsRef.current.add(item.work_item_id);
          setData((prev) => ({
            ...prev,
            items: prev.items.map((candidate) =>
              candidate.work_item_id === previousItem.work_item_id ? previousItem : candidate,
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

  const handleClearTabMarks = async () => {
    if (!currentBucket) return;
    setClearing(true);
    setBannerError(null);
    try {
      const fresh = await api.clearBucket(projectId, data.session.id, currentBucket.key);
      setData(fresh);
    } catch (err) {
      setBannerError(err instanceof Error ? err.message : "Could not clear tab marks");
    } finally {
      setClearing(false);
    }
  };

  const runApply = async (opts: { bucketKey?: string; retryFailedOnly?: boolean }) => {
    setApplying(true);
    setBannerError(null);
    try {
      // Wait for any in-flight stage edits before committing, and abort if any save failed.
      if (pendingStagesRef.current.size > 0) {
        const outcomes = await Promise.all([...pendingStagesRef.current]);
        if (outcomes.some((ok) => !ok)) {
          setApplying(false);
          return;
        }
      }
      const reviewedItems = data.items.filter((item) => {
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
      const expectedActions: Record<string, TriageAction> = {};
      for (const item of reviewedItems) {
        expectedActions[item.work_item_id] = item.staged_action;
      }
      let currentData = data;
      if (opts.retryFailedOnly) {
        // Refresh from Hub first so retries pick up latest issue revisions.
        currentData = await api.getSession(projectId, data.session.id);
        setData(currentData);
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
      await api.applySession(projectId, data.session.id, {
        request_id: `apply_${Date.now()}`,
        bucket_key: opts.bucketKey,
        work_item_ids: reviewedIds,
        retry_failed_only: opts.retryFailedOnly,
        revisions,
        expected_actions: expectedActions,
      });
      const fresh = await api.getSession(projectId, data.session.id);
      setData(fresh);
      onApplied?.();
    } catch (err) {
      setBannerError(err instanceof Error ? err.message : "Batch apply failed");
    } finally {
      setApplying(false);
    }
  };

  // Keyboard shortcuts for active triage list.
  React.useEffect(() => {
    if (data.session.status === "waiting" || visibleItems.length === 0) return;
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.metaKey || event.ctrlKey || event.altKey) return;
      if (isTypingTarget(event.target)) {
        if (event.key === "Escape" && event.target instanceof HTMLElement) {
          event.target.blur();
        }
        return;
      }
      const focused = visibleItems[focusedIndex];
      if (!focused) return;

      switch (event.key) {
        case "j":
        case "ArrowDown":
          event.preventDefault();
          setFocusedIndex((idx) => Math.min(visibleItems.length - 1, idx + 1));
          break;
        case "k":
        case "ArrowUp":
          event.preventDefault();
          setFocusedIndex((idx) => Math.max(0, idx - 1));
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
  }, [data.session.status, visibleItems, focusedIndex, stageItem, drawerItemId]);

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
    <div className="flex h-full min-h-0 flex-col bg-background" data-testid="triage-session-view">
      {/* Header */}
      <header className="flex shrink-0 flex-wrap items-center justify-between gap-2 border-b border-border px-3 py-2.5 sm:px-5">
        <div className="flex min-w-0 items-center gap-2">
          <Button type="button" size="xs" variant="ghost" onClick={onBack} data-testid="triage-back-to-board">
            <ArrowLeftIcon className="size-3.5" />
            <span className="hidden sm:inline">Back to Board</span>
          </Button>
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
              <span>·</span>
              <span data-testid="triage-edited-count">{editedCount} edited by you</span>
              {failedItems.length > 0 ? (
                <>
                  <span>·</span>
                  <span className="font-medium text-destructive-foreground">{failedItems.length} failed</span>
                </>
              ) : null}
            </div>
          </div>
        </div>

        <div className="flex flex-wrap items-center gap-2">
          {currentBucket && visibleItems.length > 0 ? (
            <Button
              type="button"
              size="xs"
              variant="outline"
              data-testid="triage-clear-tab-marks"
              disabled={clearing || applying || tabDecidedCount === 0}
              onClick={() => void handleClearTabMarks()}
            >
              <RotateCcwIcon className="size-3.5" />
              Clear Tab Marks
            </Button>
          ) : null}
          {currentBucket ? (
            <Button
              type="button"
              size="xs"
              variant="outline"
              data-testid="triage-apply-tab"
              disabled={applying || tabDecidedCount === 0}
              onClick={() => void runApply({ bucketKey: currentBucket.key })}
            >
              {applying ? <LoaderCircleIcon className="size-3.5 animate-spin" /> : null}
              Apply Tab ({tabDecidedCount})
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
            <RefreshCwIcon className="size-3.5" />
            Refresh &amp; Retry Failed
          </Button>
        </div>
      ) : null}

      {bannerError ? (
        <div role="alert" className="shrink-0 border-b border-destructive/30 bg-destructive/8 px-3 py-2 text-destructive-foreground text-xs sm:px-5">
          {bannerError}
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
          <span>Applying staged decisions item by item…</span>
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
                onClick={() => void api.getSession(projectId, data.session.id).then(setData)}
              >
                <RefreshCwIcon className="size-3.5" />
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
            All {data.items.length} triaged {data.items.length === 1 ? "issue has" : "issues have"} been applied to {projectName}.
          </p>
          <Button type="button" size="sm" onClick={onBack}>
            Back to Work Board
          </Button>
        </div>
      ) : (
        <>
          {/* Bucket Tabs */}
          <div className="flex shrink-0 items-center gap-1 overflow-x-auto border-b border-border px-3 py-1.5 sm:px-5" role="tablist" aria-label="Triage buckets">
            {buckets.map((bucket) => {
              const active = currentBucket?.key === bucket.key;
              return (
                <button
                  key={bucket.key}
                  type="button"
                  role="tab"
                  aria-selected={active}
                  data-testid={`triage-tab-${bucket.key}`}
                  onClick={() => {
                    setActiveBucketKey(bucket.key);
                    setFocusedIndex(0);
                  }}
                  className={`inline-flex shrink-0 items-center gap-1.5 rounded-md px-2.5 py-1 font-medium text-xs transition-colors ${
                    active
                      ? "bg-accent text-foreground"
                      : "text-muted-foreground hover:bg-accent/50 hover:text-foreground"
                  }`}
                >
                  <span>{bucket.label}</span>
                  <Badge size="sm" variant={bucket.pendingItems.length === 0 ? "success" : "secondary"}>
                    {bucket.pendingItems.length}
                  </Badge>
                </button>
              );
            })}
          </div>

          {/* Bucket Item List */}
          <div className="min-h-0 flex-1 overflow-auto p-3 sm:p-5">
            {visibleItems.length === 0 ? (
              <div className="flex flex-col items-center justify-center gap-2 rounded-xl border border-border bg-card p-8 text-center" data-testid="triage-tab-complete">
                <CheckCircle2Icon className="size-8 text-success-foreground" aria-hidden="true" />
                <h3 className="font-semibold text-foreground text-sm">Tab Complete</h3>
                <p className="text-muted-foreground text-xs">
                  Every item in {currentBucket?.label} has been applied.
                </p>
                {buckets.some((b) => b.pendingItems.length > 0) ? (
                  <Button
                    type="button"
                    size="xs"
                    variant="outline"
                    onClick={() => {
                      const next = buckets.find((b) => b.pendingItems.length > 0);
                      if (next) setActiveBucketKey(next.key);
                    }}
                  >
                    Next pending tab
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
                      role="option"
                      aria-selected={focused}
                      data-testid={`triage-row-${item.work_item_id}`}
                      data-focused={focused ? "true" : "false"}
                      onClick={() => setFocusedIndex(idx)}
                      className={`rounded-lg border p-3 transition-colors ${
                        focused
                          ? "border-primary bg-accent/35 ring-1 ring-primary/30"
                          : "border-border bg-card hover:bg-accent/20"
                      }`}
                    >
                      <div className="flex flex-col gap-2 lg:flex-row lg:items-start lg:justify-between">
                        <div className="min-w-0 flex-1 space-y-1">
                          <div className="flex flex-wrap items-center gap-1.5">
                            <span className="font-mono text-muted-foreground text-xs">
                              #{item.issue?.number ?? item.work_item_id}
                            </span>
                            <button
                              type="button"
                              className="truncate text-left font-medium text-foreground text-sm hover:underline"
                              data-testid={`triage-open-drawer-${item.work_item_id}`}
                              onClick={(e) => {
                                e.stopPropagation();
                                setFocusedIndex(idx);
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
                            <p className="text-muted-foreground text-xs">{item.ai_summary}</p>
                          ) : null}
                          {item.ai_rationale ? (
                            <p className="text-muted-foreground/80 text-xs italic">{item.ai_rationale}</p>
                          ) : null}
                        </div>

                        {/* Action Controls */}
                        <div className="flex flex-wrap items-center gap-1.5" onClick={(e) => e.stopPropagation()}>
                          <Button
                            type="button"
                            size="xs"
                            variant={item.staged_action === "todo" ? "default" : "outline"}
                            data-testid={`triage-btn-todo-${item.work_item_id}`}
                            onClick={() => void stageItem(item, { staged_action: "todo", decision_origin: "user_edited" })}
                          >
                            Todo <Kbd className="hidden sm:inline-flex">t</Kbd>
                          </Button>
                          <Button
                            type="button"
                            size="xs"
                            variant={item.staged_action === "backlog" ? "default" : "outline"}
                            data-testid={`triage-btn-backlog-${item.work_item_id}`}
                            onClick={() => void stageItem(item, { staged_action: "backlog", decision_origin: "user_edited" })}
                          >
                            Backlog <Kbd className="hidden sm:inline-flex">b</Kbd>
                          </Button>
                          <Button
                            type="button"
                            size="xs"
                            variant={item.staged_action === "cancel" ? "destructive" : "outline"}
                            data-testid={`triage-btn-cancel-${item.work_item_id}`}
                            onClick={() => void stageItem(item, { staged_action: "cancel", decision_origin: "user_edited" })}
                          >
                            <XCircleIcon className="size-3.5" />
                            Cancel <Kbd className="hidden sm:inline-flex">x</Kbd>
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
                                  data-testid={`triage-btn-transfer-${item.work_item_id}`}
                                />
                              }
                            >
                              <ArrowRightLeftIcon className="size-3.5" />
                              Transfer <Kbd className="hidden sm:inline-flex">m</Kbd>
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
                            {priorityLabel(item.staged_priority)} <Kbd className="hidden sm:inline-flex">p</Kbd>
                          </Button>
                        </div>
                      </div>

                      {/* Inline Note / Reason */}
                      <div className="mt-2" onClick={(e) => e.stopPropagation()}>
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
                            }
                          }}
                          onKeyDown={(e) => {
                            if (e.key === "Enter") {
                              e.currentTarget.blur();
                            }
                          }}
                        />
                      </div>
                    </li>
                  );
                })}
              </ul>
            )}
          </div>

          {/* Keyboard hint bar */}
          <footer className="hidden shrink-0 items-center gap-3 border-t border-border bg-muted/20 px-5 py-1.5 text-muted-foreground text-xs sm:flex">
            <span><Kbd>j</Kbd>/<Kbd>k</Kbd> Navigate</span>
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
