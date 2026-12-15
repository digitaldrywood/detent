import React from "react";
import { CheckIcon, CopyIcon, KeyboardIcon, LoaderCircleIcon, SparklesIcon, TerminalIcon } from "lucide-react";

import { Badge } from "../../../components/ui/badge.tsx";
import { Button } from "../../../components/ui/button.tsx";
import {
  Dialog,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogPanel,
  DialogPopup,
  DialogTitle,
} from "../../../components/ui/dialog.tsx";
import { Input } from "../../../components/ui/input.tsx";
import { Label } from "../../../components/ui/label.tsx";
import { Textarea } from "../../../components/ui/textarea.tsx";
import { ToggleGroup, ToggleGroupItem } from "../../../components/ui/toggle-group.tsx";
import {
  buildLocalAITriagePrompt,
  type TriageHttpClient,
  type TriageSessionResponse,
  type TriageSourceKind,
} from "../lib/triageHttp.ts";

export interface TriageLauncherDialogProps {
  readonly open: boolean;
  readonly organizationId: string;
  readonly projectId: string;
  readonly projectName: string;
  readonly backlogCount?: number;
  readonly api: TriageHttpClient;
  readonly onClose: () => void;
  readonly onSessionReady: (session: TriageSessionResponse) => void;
}

export function TriageLauncherDialog({
  open,
  organizationId,
  projectId,
  projectName,
  backlogCount,
  api,
  onClose,
  onSessionReady,
}: TriageLauncherDialogProps): React.ReactElement {
  const [mode, setMode] = React.useState<TriageSourceKind>("local_ai");
  const [title, setTitle] = React.useState("Backlog Triage");
  const [lunaScope, setLunaScope] = React.useState<"all" | "p0_p1" | "oldest" | "newest">("all");
  const [lunaLimit, setLunaLimit] = React.useState<number>(25);
  const [lunaFocus, setLunaFocus] = React.useState("");
  const [manualGroupBy, setManualGroupBy] = React.useState<"priority" | "label" | "age">("priority");
  const [busy, setBusy] = React.useState(false);
  const [error, setError] = React.useState<string | null>(null);
  const [waitingSession, setWaitingSession] = React.useState<TriageSessionResponse | null>(null);
  const [copied, setCopied] = React.useState(false);

  const promptText = React.useMemo(() => {
    const sid = waitingSession?.session.id ?? "<session_id>";
    return buildLocalAITriagePrompt({
      organizationId,
      projectId,
      sessionId: sid,
      projectName,
    });
  }, [organizationId, projectId, projectName, waitingSession?.session.id]);

  // Poll while a waiting local_ai session is open in the launcher so it auto-transitions when items arrive.
  React.useEffect(() => {
    if (!open || !waitingSession || waitingSession.session.status !== "waiting") return;
    let cancelled = false;
    const interval = globalThis.setInterval(() => {
      void api.getSession(projectId, waitingSession.session.id).then((fresh) => {
        if (cancelled) return;
        if (fresh.items.length > 0 || fresh.session.status !== "waiting") {
          onSessionReady(fresh);
        }
      }).catch(() => {});
    }, 3000);
    return () => {
      cancelled = true;
      globalThis.clearInterval(interval);
    };
  }, [open, waitingSession, api, projectId, onSessionReady]);

  const handleCreateLocalAI = async () => {
    setBusy(true);
    setError(null);
    try {
      const created = await api.createSession(projectId, {
        request_id: `triage_local_${Date.now()}`,
        title: title.trim() || "Backlog Triage",
        source_kind: "local_ai",
      });
      setWaitingSession(created);
    } catch (err) {
      setError(err instanceof Error ? err.message : "Could not create triage session");
    } finally {
      setBusy(false);
    }
  };

  const handleCopyPrompt = async () => {
    let target = waitingSession;
    if (!target) {
      setBusy(true);
      setError(null);
      try {
        target = await api.createSession(projectId, {
          request_id: `triage_local_${Date.now()}`,
          title: title.trim() || "Backlog Triage",
          source_kind: "local_ai",
        });
        setWaitingSession(target);
      } catch (err) {
        setError(err instanceof Error ? err.message : "Could not create triage session");
        setBusy(false);
        return;
      } finally {
        setBusy(false);
      }
    }
    const text = buildLocalAITriagePrompt({
      organizationId,
      projectId,
      sessionId: target.session.id,
      projectName,
    });
    try {
      await navigator.clipboard.writeText(text);
      setCopied(true);
      globalThis.setTimeout(() => setCopied(false), 2000);
    } catch {
      setError("Could not copy to clipboard");
    }
  };

  const handleStartLuna = async () => {
    setBusy(true);
    setError(null);
    try {
      const created = await api.createSession(projectId, {
        request_id: `triage_luna_${Date.now()}`,
        title: title.trim() || "Luna Backlog Triage",
        source_kind: "luna",
        luna_scope: lunaScope,
        luna_limit: lunaLimit,
        luna_focus: lunaFocus.trim() || undefined,
      });
      onSessionReady(created);
    } catch (err) {
      setError(err instanceof Error ? err.message : "Luna analysis failed");
    } finally {
      setBusy(false);
    }
  };

  const handleStartManual = async () => {
    setBusy(true);
    setError(null);
    try {
      const created = await api.createSession(projectId, {
        request_id: `triage_manual_${Date.now()}`,
        title: title.trim() || "Manual Backlog Triage",
        source_kind: "manual",
        manual_group_by: manualGroupBy,
      });
      onSessionReady(created);
    } catch (err) {
      setError(err instanceof Error ? err.message : "Could not start manual triage");
    } finally {
      setBusy(false);
    }
  };

  return (
    <Dialog open={open} onOpenChange={(next) => { if (!next) onClose(); }}>
      <DialogPopup className="max-w-xl" data-testid="triage-launcher-dialog">
        <DialogHeader>
          <DialogTitle>Triage Backlog</DialogTitle>
          <DialogDescription>
            Review and batch-apply decisions for {projectName}
            {backlogCount === undefined ? "" : ` (${backlogCount} Backlog ${backlogCount === 1 ? "issue" : "issues"})`}.
          </DialogDescription>
        </DialogHeader>

        <DialogPanel className="space-y-4">
          <div className="space-y-1.5">
            <Label htmlFor="triage-session-title">Session title</Label>
            <Input
              id="triage-session-title"
              value={title}
              onChange={(e) => setTitle(e.target.value)}
              placeholder="Backlog Triage"
              maxLength={256}
            />
          </div>

          <div className="grid grid-cols-1 gap-2 sm:grid-cols-3" role="radiogroup" aria-label="Triage setup mode">
            <button
              type="button"
              role="radio"
              aria-checked={mode === "local_ai"}
              data-testid="triage-mode-local-ai"
              onClick={() => { setMode("local_ai"); setError(null); }}
              className={`flex flex-col items-start gap-1.5 rounded-lg border p-3 text-left transition-colors ${
                mode === "local_ai"
                  ? "border-primary bg-accent/50 text-foreground"
                  : "border-border bg-background text-muted-foreground hover:bg-accent/30"
              }`}
            >
              <div className="flex w-full items-center justify-between gap-1">
                <TerminalIcon className="size-4 text-foreground" aria-hidden="true" />
                <Badge size="sm" variant="info">Recommended</Badge>
              </div>
              <span className="font-medium text-foreground text-sm">Local AI (MCP)</span>
              <span className="text-muted-foreground text-xs">
                Audit code locally and populate buckets via MCP.
              </span>
            </button>

            <button
              type="button"
              role="radio"
              aria-checked={mode === "luna"}
              data-testid="triage-mode-luna"
              onClick={() => { setMode("luna"); setError(null); }}
              className={`flex flex-col items-start gap-1.5 rounded-lg border p-3 text-left transition-colors ${
                mode === "luna"
                  ? "border-primary bg-accent/50 text-foreground"
                  : "border-border bg-background text-muted-foreground hover:bg-accent/30"
              }`}
            >
              <SparklesIcon className="size-4 text-foreground" aria-hidden="true" />
              <span className="font-medium text-foreground text-sm">Analyze with Luna</span>
              <span className="text-muted-foreground text-xs">
                Built-in AI groups a bounded slice of Backlog.
              </span>
            </button>

            <button
              type="button"
              role="radio"
              aria-checked={mode === "manual"}
              data-testid="triage-mode-manual"
              onClick={() => { setMode("manual"); setError(null); }}
              className={`flex flex-col items-start gap-1.5 rounded-lg border p-3 text-left transition-colors ${
                mode === "manual"
                  ? "border-primary bg-accent/50 text-foreground"
                  : "border-border bg-background text-muted-foreground hover:bg-accent/30"
              }`}
            >
              <KeyboardIcon className="size-4 text-foreground" aria-hidden="true" />
              <span className="font-medium text-foreground text-sm">Quick Manual</span>
              <span className="text-muted-foreground text-xs">
                Open immediately with keyboard shortcuts.
              </span>
            </button>
          </div>

          {mode === "local_ai" ? (
            <div className="space-y-3 rounded-lg border border-border bg-muted/30 p-3" data-testid="triage-panel-local-ai">
              <div className="flex items-center justify-between gap-2">
                <span className="whitespace-nowrap font-medium text-foreground text-xs">AI prompt</span>
                <Button
                  type="button"
                  size="xs"
                  variant="outline"
                  data-testid="triage-copy-prompt"
                  disabled={busy}
                  onClick={() => void handleCopyPrompt()}
                >
                  {copied ? <CheckIcon className="size-3.5" /> : <CopyIcon className="size-3.5" />}
                  {copied ? "Copied" : "Copy AI Prompt"}
                </Button>
              </div>
              {waitingSession ? (
                <div className="flex flex-wrap items-center gap-2 text-xs">
                  <Badge variant="warning">Waiting for items</Badge>
                  <span className="font-mono text-muted-foreground" data-testid="triage-waiting-session-id">
                    {waitingSession.session.id}
                  </span>
                </div>
              ) : null}
              <pre
                data-testid="triage-prompt-preview"
                className="max-h-40 overflow-auto whitespace-pre-wrap break-words rounded-md border border-border bg-background p-2.5 font-mono text-muted-foreground text-xs"
              >
                {promptText}
              </pre>
            </div>
          ) : null}

          {mode === "luna" ? (
            <div className="space-y-3 rounded-lg border border-border bg-muted/30 p-3" data-testid="triage-panel-luna">
              <div className="space-y-1.5">
                <Label>Backlog slice</Label>
                <ToggleGroup
                  size="segmented"
                  value={[lunaScope]}
                  onValueChange={(values) => {
                    if (values[0]) setLunaScope(values[0] as "all" | "p0_p1" | "oldest" | "newest");
                  }}
                >
                  <ToggleGroupItem value="all">Current Backlog</ToggleGroupItem>
                  <ToggleGroupItem value="p0_p1">P0 / P1 only</ToggleGroupItem>
                  <ToggleGroupItem value="oldest">Oldest</ToggleGroupItem>
                  <ToggleGroupItem value="newest">Newest</ToggleGroupItem>
                </ToggleGroup>
              </div>
              <div className="space-y-1.5">
                <Label>Max issues to analyze</Label>
                <ToggleGroup
                  size="segmented"
                  value={[String(lunaLimit)]}
                  onValueChange={(values) => {
                    if (values[0]) setLunaLimit(Number(values[0]));
                  }}
                >
                  <ToggleGroupItem value="15">15</ToggleGroupItem>
                  <ToggleGroupItem value="25">25</ToggleGroupItem>
                  <ToggleGroupItem value="50">50</ToggleGroupItem>
                </ToggleGroup>
              </div>
              <div className="space-y-1.5">
                <Label htmlFor="triage-luna-focus">Focus instruction (optional)</Label>
                <Textarea
                  id="triage-luna-focus"
                  rows={2}
                  value={lunaFocus}
                  onChange={(e) => setLunaFocus(e.target.value)}
                  placeholder="e.g. Prioritize P0 reliability fixes and flag obsolete UI requests"
                  maxLength={1024}
                />
              </div>
            </div>
          ) : null}

          {mode === "manual" ? (
            <div className="space-y-2 rounded-lg border border-border bg-muted/30 p-3" data-testid="triage-panel-manual">
              <Label>Group Backlog by</Label>
              <ToggleGroup
                size="segmented"
                value={[manualGroupBy]}
                onValueChange={(values) => {
                  if (values[0]) setManualGroupBy(values[0] as "priority" | "label" | "age");
                }}
              >
                <ToggleGroupItem value="priority" data-testid="triage-group-priority">Priority</ToggleGroupItem>
                <ToggleGroupItem value="label" data-testid="triage-group-label">Label</ToggleGroupItem>
                <ToggleGroupItem value="age" data-testid="triage-group-age">Age</ToggleGroupItem>
              </ToggleGroup>
            </div>
          ) : null}

          {error ? (
            <p role="alert" className="rounded-md border border-destructive/30 bg-destructive/8 px-3 py-2 text-destructive-foreground text-xs">
              {error}
            </p>
          ) : null}
        </DialogPanel>

        <DialogFooter>
          <Button type="button" variant="outline" onClick={onClose} disabled={busy}>
            Cancel
          </Button>
          {mode === "local_ai" ? (
            waitingSession ? (
              <Button
                type="button"
                data-testid="triage-open-waiting"
                onClick={() => onSessionReady(waitingSession)}
              >
                Open Waiting Session
              </Button>
            ) : (
              <Button
                type="button"
                data-testid="triage-create-local-ai"
                disabled={busy}
                onClick={() => void handleCreateLocalAI()}
              >
                {busy ? <LoaderCircleIcon className="size-4 animate-spin" /> : null}
                Create Waiting Session
              </Button>
            )
          ) : null}
          {mode === "luna" ? (
            <Button
              type="button"
              data-testid="triage-start-luna"
              disabled={busy}
              onClick={() => void handleStartLuna()}
            >
              {busy ? <LoaderCircleIcon className="size-4 animate-spin" /> : <SparklesIcon className="size-4" />}
              {busy ? "Analyzing…" : "Analyze with Luna"}
            </Button>
          ) : null}
          {mode === "manual" ? (
            <Button
              type="button"
              data-testid="triage-start-manual"
              disabled={busy}
              onClick={() => void handleStartManual()}
            >
              {busy ? <LoaderCircleIcon className="size-4 animate-spin" /> : null}
              Start Manual Triage
            </Button>
          ) : null}
        </DialogFooter>
      </DialogPopup>
    </Dialog>
  );
}
