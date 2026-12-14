import { UnlockIcon } from "lucide-react";
import React from "react";

import type { NativeDependency } from "../../../contracts/work.ts";
import { Badge } from "../../../components/ui/badge.tsx";
import { Popover, PopoverPopup, PopoverTrigger } from "../../../components/ui/popover.tsx";
import { PreviewCard, PreviewCardPopup, PreviewCardTrigger } from "../../../components/ui/preview-card.tsx";
import type { WorkItemView } from "../lib/model.ts";
import { dependencyLabel, unblocksLabel } from "../lib/dependencies.ts";
import { useNow } from "../lib/useWork.ts";
import { Pill } from "./Pill.tsx";
import { StateGlyph } from "./issueGlyphs.tsx";

export function DependencyChips({ links, showRunning = true, interactive = true }: { links: readonly NativeDependency[]; showRunning?: boolean; interactive?: boolean }): React.ReactElement {
  const now = useNow();
  return <div className="flex flex-wrap gap-1.5">
    {links.map((link) => <Badge key={link.work_item_id} variant="outline" size="sm" className="max-w-full gap-1.5"
      title={`${dependencyLabel(link)} · ${link.state}`}
      render={interactive ? <a href={link.web_url ?? undefined} onClick={(event) => event.stopPropagation()} /> : undefined}>
      <StateGlyph category={link.terminal ? "completed" : link.started_at || link.dispatchable === false ? "started" : "unstarted"} />
      <span className="max-w-52 truncate">{dependencyLabel(link)}</span>
      {showRunning && link.started_at ? <span className="text-muted-foreground">running {Math.max(0, Math.floor((now - Date.parse(link.started_at)) / 60_000))}m</span> : null}
    </Badge>)}
  </div>;
}

export function DependencyPopover({ item, kind, children, enabled = true }: {
  item: WorkItemView; kind: "blocked" | "unblocks"; children: React.ReactElement; enabled?: boolean;
}): React.ReactElement {
  const links = kind === "blocked" ? (item.blockers ?? []).filter((link) => !link.terminal) : item.dependents ?? [];
  const reason = kind === "blocked" ? item.blockedReason : item.unblocksReason;
  const only = links.length === 1 && (kind === "unblocks" || item.blockedBy.length === 1) ? links[0] : undefined;
  const href = enabled && only?.number ? only.web_url : undefined;
  const linked = href !== undefined;
  const trigger = React.useRef<HTMLElement | null>(null);
  const focused = React.useRef(false);
  const restoring = React.useRef(false);
  const wasLinked = React.useRef(linked);
  React.useLayoutEffect(() => {
    if (wasLinked.current === linked) return;
    wasLinked.current = linked;
    if (!focused.current) return;
    focused.current = false;
    if (document.activeElement !== null && document.activeElement !== document.body) return;
    restoring.current = true;
    trigger.current?.focus();
    restoring.current = false;
  }, [linked]);
  if (!enabled) return children;
  return <span className="contents" onFocus={() => { focused.current = true; }} onBlur={() => { focused.current = false; }}>
    {href !== undefined ? <PreviewCard>
      <PreviewCardTrigger ref={trigger as React.Ref<HTMLAnchorElement>} href={href} delay={300} onClick={(event) => event.stopPropagation()}
        className="rounded-md outline-none focus-visible:ring-2 focus-visible:ring-ring hover:[&>span]:underline [&>span]:underline-offset-2">
        {children}
      </PreviewCardTrigger>
      <PreviewCardPopup className="w-80 space-y-2 p-4">
        {reason ? <p className="text-sm">{reason}</p> : null}
        <DependencyChips links={links} interactive={false} />
      </PreviewCardPopup>
    </PreviewCard> : <DependencyLinksPopover label={kind === "blocked" ? "Waiting on" : "Unblocks"} links={links} reason={reason} trigger={trigger} restoring={restoring}>{children}</DependencyLinksPopover>}
  </span>;
}

function DependencyLinksPopover({ label, links, reason, trigger, restoring, children }: {
  label: string; links: readonly NativeDependency[]; reason: string | undefined;
  trigger: React.RefObject<HTMLElement | null>; restoring: React.RefObject<boolean>; children: React.ReactElement;
}): React.ReactElement {
  const [open, setOpen] = React.useState(false);
  const returning = React.useRef(false);
  return <Popover open={open} onOpenChange={(next) => {
    if (!next) returning.current = document.activeElement?.closest("[data-slot=popover-popup]") != null;
    setOpen(next);
  }}>
    <PopoverTrigger ref={trigger as React.Ref<HTMLButtonElement>} openOnHover className="rounded-md outline-none focus-visible:ring-2 focus-visible:ring-ring" render={<button type="button" />}
      onBlur={() => { returning.current = false; }}
      onFocus={() => {
        if (!restoring.current && !returning.current) setOpen(true);
        returning.current = false;
      }}>
      {children}
    </PopoverTrigger>
    <PopoverPopup aria-label={label} side="top" align="start" width="md" className="space-y-2">
      {reason ? <p className="text-sm">{reason}</p> : null}
      <DependencyChips links={links} />
    </PopoverPopup>
  </Popover>;
}

export function DependencyPanels({ item, queued }: { item: WorkItemView; queued: boolean }): React.ReactElement | null {
  const blockers = item.blockers ?? [];
  const open = blockers.filter((link) => !link.terminal);
  const landed = blockers.filter((link) => link.terminal);
  const dependents = item.dependents ?? [];
  const latest = landed.toSorted((a, b) => (a.closed_at ?? "").localeCompare(b.closed_at ?? "")).at(-1);
  if (open.length === 0 && dependents.length === 0 && (!queued || item.dependencyReady === false || latest === undefined)) return null;
  return <div className="space-y-3">
    {open.length > 0 ? <section aria-label="Blocked" className="space-y-2 rounded-lg border border-border bg-card p-3">
      <div className="flex flex-wrap items-center gap-2"><Pill tone="err">Blocked</Pill>{item.blockedReason ? <p className="text-sm">{item.blockedReason}</p> : null}</div>
      <DependencyChips links={open} />
    </section> : queued && item.dependencyReady !== false && landed.length > 0 ? <section aria-label="Queued" className="flex flex-wrap items-center gap-2 rounded-lg border border-border bg-card p-3 text-sm">
      <Pill tone="warn">Queued</Pill><p>Unblocked when <a className="text-primary hover:underline" href={latest!.web_url}>{dependencyLabel(latest!)}</a> landed; waiting to start.</p>
    </section> : null}
    {dependents.length > 0 ? <section aria-label="Unblocks" className="space-y-2 rounded-lg border border-border bg-card p-3">
      <div className="flex flex-wrap items-center gap-2"><Pill tone="info"><UnlockIcon aria-hidden />{unblocksLabel(dependents)}</Pill>{item.unblocksReason ? <p className="text-sm">{item.unblocksReason}</p> : null}</div>
      <DependencyChips links={dependents} />
    </section> : null}
  </div>;
}
