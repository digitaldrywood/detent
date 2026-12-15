import React from "react";
import { CheckIcon, ChevronDownIcon } from "lucide-react";

import { Badge } from "../../../components/ui/badge.tsx";
import { Button } from "../../../components/ui/button.tsx";
import { TabsList, TabsTab } from "../../../components/ui/tabs.tsx";
import { cn } from "../../../lib/utils.ts";
import type { TriageSessionItemView } from "../lib/triageHttp.ts";

export interface BucketGroup {
  readonly key: string;
  readonly label: string;
  readonly order: number;
  readonly allItems: readonly TriageSessionItemView[];
  readonly pendingItems: readonly TriageSessionItemView[];
}

function BucketSummary({ bucket }: { readonly bucket: BucketGroup }): React.ReactElement {
  const total = bucket.allItems.length;
  const decided = bucket.allItems.filter((item) => Boolean(item.applied_at) || item.staged_action !== "none").length;
  const pending = bucket.pendingItems.length;
  return (
    <>
      <span className="flex items-start justify-between gap-2">
        <span className="min-w-0 break-words">{bucket.label}</span>{" "}
        <Badge size="sm" variant={pending === 0 ? "success" : "secondary"} className="mt-0.5 tabular-nums">
          {pending === 0 ? <CheckIcon aria-hidden="true" /> : null}
          {pending}
          <span className="sr-only"> pending</span>
        </Badge>
      </span>{" "}
      <span className="flex items-center gap-2 font-normal text-muted-foreground text-xs tabular-nums">
        <span aria-hidden="true" className="h-1 min-w-0 flex-1 overflow-hidden rounded-full bg-muted-foreground/20">
          <span
            className={cn("block h-full rounded-full", pending === 0 ? "bg-success" : "bg-foreground/60")}
            style={{ width: `${(decided / total) * 100}%` }}
          />
        </span>
        <span className="shrink-0">{decided} of {total} decided</span>
      </span>
    </>
  );
}

export function TriageBucketRail({
  buckets,
  current,
}: {
  readonly buckets: readonly BucketGroup[];
  readonly current: BucketGroup;
}): React.ReactElement {
  const [open, setOpen] = React.useState(false);
  const listId = React.useId();
  return (
    <aside className="shrink-0 border-b border-border @4xl/triage:flex @4xl/triage:w-64 @4xl/triage:flex-col @4xl/triage:overflow-y-auto @4xl/triage:border-r @4xl/triage:border-b-0">
      <div className="p-2 @4xl/triage:hidden">
        <Button
          variant="ghost"
          className="w-full justify-between"
          aria-expanded={open}
          aria-controls={listId}
          data-testid="triage-bucket-toggle"
          onClick={() => setOpen((value) => !value)}
        >
          <span className="min-w-0 truncate">{current.label}</span>
          <span className="flex shrink-0 items-center gap-2 font-normal text-muted-foreground text-xs tabular-nums">
            {current.pendingItems.length} pending · {buckets.length} {buckets.length === 1 ? "bucket" : "buckets"}
            <ChevronDownIcon className={cn("transition-transform motion-reduce:transition-none", open && "rotate-180")} />
          </span>
        </Button>
      </div>
      <div id={listId} className={cn("max-h-72 overflow-y-auto @4xl/triage:block @4xl/triage:max-h-none", !open && "hidden")}>
        <TabsList activateOnFocus aria-label="Triage buckets" className="p-2">
          {buckets.map((bucket) => (
            <TabsTab
              key={bucket.key}
              value={bucket.key}
              data-testid={`triage-bucket-${bucket.key}`}
              onClick={() => setOpen(false)}
            >
              <BucketSummary bucket={bucket} />
            </TabsTab>
          ))}
        </TabsList>
      </div>
    </aside>
  );
}
