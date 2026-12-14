import React from "react";

import { Button } from "../../components/ui/button.tsx";
import { ChartPanel } from "../../components/ui/chart.tsx";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "../../components/ui/table.tsx";
import type { BootstrapProject } from "../../contracts/index.ts";
import type { ReportShippedSummary } from "../../contracts/reports.ts";
import { formatCount } from "../usage/usageFormat.ts";
import { ReportFilterChip } from "./filters.tsx";
import { Muted } from "./parts.tsx";

const STORAGE_PREFIX = "detent.reports.shipped.projects.";

function storageKey(organizationId: string): string {
  return `${STORAGE_PREFIX}${organizationId}`;
}

function readStoredSelection(organizationId: string): readonly string[] | null {
  try {
    const raw = globalThis.localStorage?.getItem(storageKey(organizationId));
    if (raw === null || raw === undefined) return null;
    const parsed: unknown = JSON.parse(raw);
    if (!Array.isArray(parsed)) return null;
    return parsed.filter((value): value is string => typeof value === "string" && value.length > 0);
  } catch {
    return null;
  }
}

function writeStoredSelection(organizationId: string, selected: readonly string[] | null): void {
  try {
    if (selected === null) {
      globalThis.localStorage?.removeItem(storageKey(organizationId));
      return;
    }
    globalThis.localStorage?.setItem(storageKey(organizationId), JSON.stringify(selected));
  } catch {
  }
}

export function formatUpdatedAgo(refreshedAt: string | null, nowMs: number = Date.now()): string {
  if (refreshedAt === null || refreshedAt === "") return "Not updated yet";
  const parsed = Date.parse(refreshedAt);
  if (Number.isNaN(parsed)) return "Not updated yet";
  const seconds = Math.max(0, Math.floor((nowMs - parsed) / 1000));
  if (seconds < 60) return `Updated ${seconds}s ago`;
  const minutes = Math.floor(seconds / 60);
  if (minutes < 60) return `Updated ${minutes}m ago`;
  const hours = Math.floor(minutes / 60);
  if (hours < 24) return `Updated ${hours}h ago`;
  const days = Math.floor(hours / 24);
  return `Updated ${days}d ago`;
}

function defaultProjectIds(summary: ReportShippedSummary): readonly string[] {
  return summary.projects.filter((row) => row.paused !== true).map((row) => row.project_id);
}

function sameSelection(a: readonly string[], b: readonly string[]): boolean {
  if (a.length !== b.length) return false;
  const set = new Set(a);
  return b.every((id) => set.has(id));
}

export function ShippedSummary({
  summary,
  projects,
  nowMs,
}: {
  readonly summary: ReportShippedSummary;
  readonly projects: readonly BootstrapProject[];
  readonly nowMs?: number | undefined;
}): React.ReactElement {
  const validIds = React.useMemo(() => new Set(summary.projects.map((row) => row.project_id)), [summary.projects]);
  const defaults = React.useMemo(() => defaultProjectIds(summary), [summary]);
  const [selected, setSelected] = React.useState<readonly string[]>(() => {
    const stored = readStoredSelection(summary.organization_id);
    if (stored === null) return defaults;
    return stored.filter((id) => validIds.has(id));
  });

  React.useEffect(() => {
    const stored = readStoredSelection(summary.organization_id);
    if (stored === null) {
      setSelected(defaults);
      return;
    }
    setSelected(stored.filter((id) => validIds.has(id)));
  }, [defaults, summary.organization_id, validIds]);

  const handleSelect = (next: readonly string[]) => {
    setSelected(next);
    writeStoredSelection(summary.organization_id, next);
  };

  const handleReset = () => {
    setSelected(defaults);
    writeStoredSelection(summary.organization_id, null);
  };

  const projectName = (id: string) => projects.find((project) => project.id === id)?.name ?? id;
  const selectedSet = new Set(selected);
  const rows = summary.projects.filter((row) => selectedSet.has(row.project_id));
  const totals = rows.reduce(
    (acc, row) => ({
      shipped_1h: acc.shipped_1h + row.shipped_1h,
      shipped_4h: acc.shipped_4h + row.shipped_4h,
      shipped_24h: acc.shipped_24h + row.shipped_24h,
    }),
    { shipped_1h: 0, shipped_4h: 0, shipped_24h: 0 },
  );
  const options = summary.projects.map((row) => ({ value: row.project_id, label: projectName(row.project_id) }));
  const isCustom = !sameSelection(selected, defaults);

  return (
    <ChartPanel
      title="Shipped (1h / 4h / 24h)"
      actions={
        <div className="flex flex-wrap items-center gap-2">
          <span className="text-muted-foreground text-xs">{formatUpdatedAgo(summary.refreshed_at, nowMs)}</span>
          <ReportFilterChip
            label="Projects"
            options={options}
            selected={selected}
            onChange={handleSelect}
          />
          <Button size="compact" variant="ghost" disabled={!isCustom} onClick={handleReset}>
            Reset view
          </Button>
        </div>
      }
      footnote="Merged and landed code Changes only."
    >
      {rows.length === 0 ? (
        <Muted>No projects selected.</Muted>
      ) : (
        <Table aria-label="Shipped Changes by project">
          <TableHeader>
            <TableRow>
              <TableHead>Project</TableHead>
              <TableHead className="text-right">Last 1h</TableHead>
              <TableHead className="text-right">Last 4h</TableHead>
              <TableHead className="text-right">Last 24h</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {rows.map((row) => (
              <TableRow key={row.project_id}>
                <TableCell className="font-medium">{projectName(row.project_id)}</TableCell>
                <TableCell className="text-right tabular-nums">{formatCount(row.shipped_1h)}</TableCell>
                <TableCell className="text-right tabular-nums">{formatCount(row.shipped_4h)}</TableCell>
                <TableCell className="text-right tabular-nums">{formatCount(row.shipped_24h)}</TableCell>
              </TableRow>
            ))}
            <TableRow>
              <TableCell className="font-semibold">Total</TableCell>
              <TableCell className="text-right font-semibold tabular-nums">{formatCount(totals.shipped_1h)}</TableCell>
              <TableCell className="text-right font-semibold tabular-nums">{formatCount(totals.shipped_4h)}</TableCell>
              <TableCell className="text-right font-semibold tabular-nums">{formatCount(totals.shipped_24h)}</TableCell>
            </TableRow>
          </TableBody>
        </Table>
      )}
    </ChartPanel>
  );
}
