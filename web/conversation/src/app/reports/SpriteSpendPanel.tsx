import React from "react";

import { Badge } from "../../components/ui/badge.tsx";
import { Chart, ChartPanel } from "../../components/ui/chart.tsx";
import { MetricTile, MetricTileGroup } from "../../components/ui/metric-tile.tsx";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "../../components/ui/table.tsx";
import { Toggle, ToggleGroup } from "../../components/ui/toggle-group.tsx";
import type { SpriteSpendReport, SpriteSpendWindow } from "../../contracts/usage.ts";
import { formatDayShort, formatHourShort, formatUsd } from "../usage/usageFormat.ts";
import { Dash, Muted } from "./parts.tsx";

export interface SpriteSpendProjectOption {
  readonly id: string;
  readonly name: string;
}

export type SpriteSpendWindowKey = "24h" | "7d" | "30d" | "12w";

const WINDOW_TABS: readonly { readonly value: SpriteSpendWindowKey; readonly label: string; readonly shortLabel: string; readonly tileLabel: string }[] = [
  { value: "24h", label: "Hourly (24h)", shortLabel: "24h", tileLabel: "Hourly (24h)" },
  { value: "7d", label: "Daily (7d)", shortLabel: "7d", tileLabel: "Daily (7d)" },
  { value: "30d", label: "Daily (30d)", shortLabel: "30d", tileLabel: "Daily (30d)" },
  { value: "12w", label: "Weekly (12w)", shortLabel: "12w", tileLabel: "Weekly (12w)" },
];

function isSpriteSpendWindowKey(value: unknown): value is SpriteSpendWindowKey {
  return value === "24h" || value === "7d" || value === "30d" || value === "12w";
}

function microsToUsd(micros: number | null): number | null {
  return micros === null ? null : micros / 1_000_000;
}

function isUnavailableReason(window: SpriteSpendWindow): boolean {
  return (
    window.unavailable.includes("sprite_spend_unavailable") ||
    window.unavailable.includes("sprite_population_exceeded")
  );
}

function coverageBadge(window: SpriteSpendWindow): { label: string; variant: "secondary" | "warning" | "outline" } {
  if (window.coverage === "complete") return { label: "Complete coverage", variant: "secondary" };
  if (window.coverage === "partial") return { label: "Partial coverage", variant: "warning" };
  if (isUnavailableReason(window)) return { label: "Unavailable", variant: "outline" };
  return { label: "No data", variant: "outline" };
}

function windowDetail(window: SpriteSpendWindow): string {
  if (!window.has_data) {
    if (window.unavailable.includes("sprite_population_exceeded")) return "exceeds read limit";
    if (isUnavailableReason(window)) return "temporarily unavailable";
    if (window.unavailable.includes("sprite_usage_missing")) return "awaiting usage import";
    return "no Sprite usage recorded";
  }
  if (window.known_micros === null) {
    if (window.unavailable.includes("sprite_population_exceeded")) return "exceeds read limit";
    if (isUnavailableReason(window)) return "temporarily unavailable";
    return "cost unknown";
  }
  const parts: string[] = [];
  if (window.billed_micros !== null && window.estimated_micros !== null) {
    parts.push("billed + estimated");
  } else if (window.billed_micros !== null) {
    parts.push("provider billed");
  } else if (window.estimated_micros !== null) {
    parts.push("estimated");
  }
  if (window.coverage === "partial") {
    parts.push("partial coverage");
  }
  return parts.join(" · ");
}

function bucketLabel(granularity: string, from: string): string {
  if (granularity === "hour") return formatHourShort(from, "UTC");
  return formatDayShort(from.slice(0, 10));
}

function emptyStateCopy(report: SpriteSpendReport, window: SpriteSpendWindow): string {
  if (window.unavailable.includes("sprite_population_exceeded")) {
    return "Sprite spend is unavailable for this window because the observation volume exceeds the read limit.";
  }
  if (window.unavailable.includes("sprite_spend_unavailable")) {
    return "Sprite spend is temporarily unavailable.";
  }
  if (window.unavailable.includes("sprite_usage_missing") || report.configured_sprites > 0) {
    return "Sprites are configured, but no Sprite usage records have been imported for this window yet.";
  }
  return "No Sprite usage recorded yet.";
}

function unavailableSummary(window: SpriteSpendWindow): string | null {
  if (window.coverage !== "partial") return null;
  const reasons: string[] = [];
  if (window.gap_count > 0) reasons.push(`${window.gap_count} coverage ${window.gap_count === 1 ? "gap" : "gaps"}`);
  if (window.unknown_observations > 0) reasons.push(`${window.unknown_observations} unknown`);
  if (window.stale_observations > 0) reasons.push(`${window.stale_observations} stale`);
  if (reasons.length === 0) return "Partial coverage — some Sprite usage intervals are incomplete.";
  return `Partial coverage (${reasons.join(", ")}).`;
}

export function SpriteSpendPanel({
  report,
  unavailableMessage,
  scopeNote,
  projects = [],
  defaultWindow = "24h",
}: {
  readonly report: SpriteSpendReport | null;
  readonly unavailableMessage?: string | undefined;
  readonly scopeNote?: string | undefined;
  readonly projects?: readonly SpriteSpendProjectOption[];
  readonly defaultWindow?: SpriteSpendWindowKey;
}): React.ReactElement {
  const windows = report?.windows ?? [];
  const initialWindow = React.useMemo<SpriteSpendWindowKey>(() => {
    if (windows.some((w) => w.window === defaultWindow)) return defaultWindow;
    const first = windows[0]?.window;
    return isSpriteSpendWindowKey(first) ? first : "24h";
  }, [defaultWindow, windows]);

  const [selectedWindow, setSelectedWindow] = React.useState<SpriteSpendWindowKey>(initialWindow);

  React.useEffect(() => {
    if (windows.length > 0 && !windows.some((w) => w.window === selectedWindow)) {
      setSelectedWindow(initialWindow);
    }
  }, [initialWindow, windows, selectedWindow]);

  const byKey = React.useMemo(() => {
    const map = new Map<string, SpriteSpendWindow>();
    for (const win of windows) map.set(win.window, win);
    return map;
  }, [windows]);

  const active = byKey.get(selectedWindow) ?? windows[0] ?? null;
  const availableTabs = WINDOW_TABS.filter((tab) => byKey.has(tab.value));
  const projectName = (id: string) => {
    if (id === "") return "Organization pool";
    return projects.find((project) => project.id === id)?.name ?? id;
  };

  const badge = active ? coverageBadge(active) : unavailableMessage ? { label: "Unavailable", variant: "outline" as const } : null;
  const partialNote = active ? unavailableSummary(active) : null;
  const showProjectBreakdown = report !== null && report.scope !== "project" && active !== null && active.by_project.length > 0;
  const categories = active
    ? active.buckets.map((bucket) => ({
        key: bucket.from,
        label: bucketLabel(active.granularity, bucket.from),
      }))
    : [];
  const unknownMarker =
    active && active.buckets.some((bucket) => bucket.unknown_observations > 0)
      ? {
          label: "Unknown cost",
          color: "var(--warning)",
          at: active.buckets.map((bucket) => bucket.unknown_observations > 0),
        }
      : undefined;

  const footnoteParts: string[] = [];
  if (scopeNote) {
    footnoteParts.push(scopeNote);
  }
  footnoteParts.push("All buckets are in UTC.");
  if (showProjectBreakdown) {
    footnoteParts.push("Project totals are a breakdown of organization totals.");
  }
  if (partialNote !== null) {
    footnoteParts.push(partialNote);
  }

  return (
    <ChartPanel
      title="Sprite spend"
      actions={
        <div className="flex flex-wrap items-center gap-2">
          {badge ? <Badge variant={badge.variant}>{badge.label}</Badge> : null}
          {availableTabs.length > 1 ? (
            <ToggleGroup
              aria-label="Sprite spend window"
              value={[selectedWindow]}
              onValueChange={(values) => {
                const next = values[0];
                if (isSpriteSpendWindowKey(next)) setSelectedWindow(next);
              }}
            >
              {availableTabs.map((tab) => (
                <Toggle key={tab.value} value={tab.value} aria-label={tab.label}>
                  <span className="sm:hidden">{tab.shortLabel}</span>
                  <span className="hidden sm:inline">{tab.label}</span>
                </Toggle>
              ))}
            </ToggleGroup>
          ) : null}
        </div>
      }
      footnote={footnoteParts.join(" ")}
    >
      <div className="flex min-w-0 flex-col gap-5" data-testid="sprite-spend-panel">
        <MetricTileGroup aria-label="Sprite spend summary" className="lg:grid-cols-4">
          {WINDOW_TABS.map((tab) => {
            const win = byKey.get(tab.value);
            const usd = win ? microsToUsd(win.known_micros) : null;
            return (
              <MetricTile
                key={tab.value}
                label={tab.tileLabel}
                value={usd === null ? null : formatUsd(usd)}
                detail={win ? windowDetail(win) : "unavailable"}
              />
            );
          })}
        </MetricTileGroup>

        {active === null || !active.has_data ? (
          <Muted>
            <Dash /> {report !== null && active ? emptyStateCopy(report, active) : (unavailableMessage ?? "No Sprite usage recorded yet.")}
          </Muted>
        ) : (
          <Chart
            ariaLabel={`Sprite spend per ${active.granularity} (${active.window})`}
            categories={categories}
            height={200}
            formatValue={(value) => formatUsd(value)}
            marker={unknownMarker}
            series={[
              {
                id: "sprite-spend",
                label: "Sprite spend",
                color: "var(--info)",
                kind: "bar",
                values: active.buckets.map((bucket) => microsToUsd(bucket.known_micros)),
              },
            ]}
          />
        )}

        {showProjectBreakdown && active ? (
          <Table aria-label="Sprite spend by project">
            <TableHeader>
              <TableRow>
                <TableHead>Project</TableHead>
                <TableHead className="text-right">Estimated</TableHead>
                <TableHead className="text-right">Billed</TableHead>
                <TableHead className="text-right">Total</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {active.by_project.map((row) => {
                const est = microsToUsd(row.estimated_micros);
                const billed = microsToUsd(row.billed_micros);
                const total = microsToUsd(row.known_micros);
                return (
                  <TableRow key={row.project_id || "__org__"}>
                    <TableCell className="font-medium">{projectName(row.project_id)}</TableCell>
                    <TableCell className="text-right tabular-nums">{est === null ? <Dash /> : formatUsd(est)}</TableCell>
                    <TableCell className="text-right tabular-nums">{billed === null ? <Dash /> : formatUsd(billed)}</TableCell>
                    <TableCell className="text-right font-medium tabular-nums">{total === null ? <Dash /> : formatUsd(total)}</TableCell>
                  </TableRow>
                );
              })}
            </TableBody>
          </Table>
        ) : null}
      </div>
    </ChartPanel>
  );
}
