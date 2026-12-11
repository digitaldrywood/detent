import React from "react";

import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "../../../components/ui/table.tsx";
import { Button } from "../../../components/ui/button.tsx";
import type { WorkTab } from "../lib/viewState.ts";
import { cn } from "../../../lib/utils.ts";
import { issueNumber, projectHue } from "../lib/format.ts";
import { isLive, type WorkItemView } from "../lib/model.ts";
import { resolveAssignee, type MemberOption } from "../lib/issuePickers.ts";
import { AssigneeAvatar } from "./issueGlyphs.tsx";
import { LaneMenu } from "./LaneMenu.tsx";
import { AgeText, ElapsedText, Pill, PullRequestBadge, priorityTone, statusPill } from "./IssueCard.tsx";

export function WorkList({
  items,
  tab = "active",
  hasMore = false,
  loading = false,
  onLoadMore,
  showProject,
  members = [],
  now,
  onOpen,
  onIntent,
  onIntentEnd,
  movesFor,
  onMove,
}: {
  items: readonly WorkItemView[];
  tab?: WorkTab;
  hasMore?: boolean;
  loading?: boolean;
  onLoadMore?: () => void;
  showProject: boolean;
  members?: readonly MemberOption[];
  now?: number;
  onOpen: (item: WorkItemView) => void;
  onIntent?: (item: WorkItemView) => void;
  onIntentEnd?: () => void;
  movesFor: (item: WorkItemView) => readonly string[];
  onMove: (item: WorkItemView, toState: string) => void;
}): React.ReactElement {
  const closedColumns = tab === "closed" || tab === "all";
  const closedOnly = tab === "closed";
  const issueButtons = React.useRef<(HTMLButtonElement | null)[]>([]);

  const navigateRows = (event: React.KeyboardEvent<HTMLButtonElement>, index: number) => {
    if (event.altKey || event.ctrlKey || event.metaKey || event.shiftKey) return;
    const target = event.key === "ArrowDown" ? Math.min(index + 1, items.length - 1)
      : event.key === "ArrowUp" ? Math.max(index - 1, 0)
      : event.key === "Home" ? 0
      : event.key === "End" ? items.length - 1
      : null;
    if (target === null) return;
    event.preventDefault();
    issueButtons.current[target]?.focus();
  };

  if (items.length === 0) {
    return (
      <p className="px-5 py-12 text-center text-muted-foreground text-sm" data-testid="work-list-empty">
        No issues match this view.
      </p>
    );
  }
  return (
    <div className="px-5 pb-6" data-testid="work-list">
      <Table className={cn("min-w-[1040px] table-fixed", showProject && "min-w-[1200px]")}>
        <TableHeader>
          <TableRow>
            {showProject ? <TableHead className="w-40">Project</TableHead> : null}
            <TableHead className="w-20">Issue</TableHead>
            <TableHead>Title</TableHead>
            <TableHead className="w-32">Lane</TableHead>
            {closedColumns ? <TableHead className="w-24">Closed</TableHead> : null}
            {closedOnly ? null : <>
              <TableHead className="w-36">Status</TableHead>
              <TableHead className="w-40">Worker</TableHead>
            </>}
            <TableHead className="w-24">Priority</TableHead>
            {closedColumns ? <TableHead className="w-48">Change</TableHead> : <TableHead className="w-16 text-right">Age</TableHead>}
            <TableHead className="w-8" />
          </TableRow>
        </TableHeader>
        <TableBody>
          {items.map((item, index) => {
            const status = statusPill(item);
            return (
              <TableRow key={item.id} data-testid="work-list-row" data-work-item={item.id}>
                {showProject ? (
                  <TableCell className="text-muted-foreground">
                    <span className="inline-flex min-w-0 items-center gap-1.5">
                      <span
                        aria-hidden
                        className={cn("size-2 shrink-0 rounded-full", item.terminal && "bg-muted-foreground")}
                        style={item.terminal ? undefined : {
                          backgroundColor: `oklch(0.72 0.15 ${projectHue(item.projectId)})`,
                        }}
                      />
                      <span className="truncate">{item.projectName}</span>
                    </span>
                  </TableCell>
                ) : null}
                <TableCell className="font-mono text-muted-foreground tabular-nums">
                  {issueNumber(item.identifier, item.number)}
                </TableCell>
                <TableCell className="max-w-0 whitespace-normal">
                  <button
                    type="button"
                    data-testid="work-list-open"
                    ref={(button) => { issueButtons.current[index] = button; }}
                    onKeyDown={(event) => navigateRows(event, index)}
                    onClick={() => onOpen(item)}
                    onPointerEnter={onIntent === undefined ? undefined : () => onIntent(item)}
                    onFocus={onIntent === undefined ? undefined : () => onIntent(item)}
                    onPointerLeave={onIntentEnd}
                    onBlur={onIntentEnd}
                    title={item.title}
                    className="max-w-full cursor-pointer truncate rounded-sm text-left align-middle outline-none ring-ring focus-visible:ring-2 hover:underline"
                  >
                    {item.title}
                  </button>
                  <PullRequestBadge item={item} className="ml-2" />
                </TableCell>
                <TableCell className="text-muted-foreground">
                  <span className="inline-flex items-center gap-1.5">
                    {item.terminal ? <span aria-hidden className={cn("size-2 shrink-0 rounded-full",
                      item.state.toLowerCase() === "cancelled" ? "border border-dashed border-muted-foreground" : "bg-muted-foreground")} /> : null}
                    {item.state}
                  </span>
                </TableCell>
                {closedColumns ? <TableCell className="text-muted-foreground tabular-nums" title={item.closedAt ?? undefined}>
                  {item.terminal && item.closedAt ? <><AgeText at={item.closedAt} now={now} /> ago</> : "—"}
                </TableCell> : null}
                {closedOnly ? null : <>
                <TableCell>
                  {status === null ? (
                    <span className="text-muted-foreground">—</span>
                  ) : (
                    <Pill
                      tone={status.tone}
                      title={item.terminal && item.attempt !== null ? `Last attempt: ${item.attempt.status}` : undefined}
                      aria-label={item.terminal && item.attempt !== null ? `${status.label}. Last attempt: ${item.attempt.status}` : undefined}
                    >
                      {status.label}
                    </Pill>
                  )}
                </TableCell>
                <TableCell className="text-muted-foreground">
                  {isLive(item) && item.attempt !== null ? (
                    <span className="inline-flex max-w-40 items-center gap-1.5" title={item.attempt.runner ?? undefined}>
                      <span
                        aria-hidden
                        className="size-1.5 shrink-0 rounded-full bg-success motion-safe:animate-status-pulse"
                      />
                      <span className="truncate">{item.attempt.runner ?? "Runner"}</span>
                      <span className="shrink-0 tabular-nums">
                        <ElapsedText at={item.attempt.startedAt} now={now} />
                      </span>
                    </span>
                  ) : item.assignees.length > 0 ? (() => {
                    const resolved = item.assignees.map((assignee) => resolveAssignee(assignee, members));
                    const primary = resolved[0]!;
                    const extra = resolved.length > 1 ? ` +${resolved.length - 1}` : "";
                    const label = resolved.map((entry) => entry.label).join(", ");
                    return (
                      <span
                        className="inline-flex max-w-40 items-center gap-1.5"
                        data-testid="work-list-assignee"
                        title={`Assigned to ${label} · held from automated dispatch`}
                      >
                        <AssigneeAvatar name={primary.label} src={primary.avatarUrl} className="size-4 text-[8px]" />
                        <span className="truncate text-foreground/80">{primary.label}{extra}</span>
                      </span>
                    );
                  })() : (
                    "—"
                  )}
                </TableCell>
                </>}
                <TableCell>
                  {item.priority === null ? (
                    <span className="text-muted-foreground">—</span>
                  ) : (
                    <Pill tone={priorityTone(item.priority, item.terminal)} aria-label={`Priority: ${item.priority}`}>
                      {item.priority}
                    </Pill>
                  )}
                </TableCell>
                {closedColumns ? <TableCell className="text-muted-foreground" title={item.listChange?.headSha}>
                  <span className="block truncate">{item.listChange === null || item.listChange === undefined ? "—"
                    : `${item.listChange.branch ? `${item.listChange.branch} · ` : ""}${item.listChange.headSha.slice(0, 7) || "—"}`}</span>
                </TableCell> : <TableCell className="text-right text-muted-foreground tabular-nums">
                  <AgeText at={item.updatedAt} now={now} />
                </TableCell>}
                <TableCell>
                  <LaneMenu item={item} lanes={movesFor(item)} onMove={onMove} />
                </TableCell>
              </TableRow>
            );
          })}
          {hasMore ? <TableRow>
            <TableCell colSpan={(showProject ? 1 : 0) + (closedOnly ? 7 : closedColumns ? 9 : 8)} className="text-center">
              <Button size="xs" variant="ghost" disabled={loading} onClick={onLoadMore} data-testid="work-list-more">
                {loading ? "Loading…" : "Show more"}
              </Button>
            </TableCell>
          </TableRow> : null}
        </TableBody>
      </Table>
    </div>
  );
}
