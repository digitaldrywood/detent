import React from "react";
import { RotateCwIcon } from "lucide-react";
import { Badge } from "../../components/ui/badge.tsx";
import { Tooltip, TooltipPopup, TooltipTrigger } from "../../components/ui/tooltip.tsx";
import { usageMeterState } from "../../components/ui/usage-meter.tsx";
import type { ProviderCapacity } from "../../contracts/account.ts";
import { cn } from "../../lib/utils.ts";
import { useNowMinute } from "../../hooks/useNowMinute.ts";
import { formatLocalTime, formatRelativeTime } from "./format.ts";

const usageMaxAge = 2 * 60 * 1000;

type UsageWindow = NonNullable<ProviderCapacity["usage_windows"]>[number];

function windowStatus(capacity: ProviderCapacity, window: UsageWindow, current: number): { stale: boolean; unknown: boolean; atRisk: boolean } {
  const observed = window.observed_at ? Date.parse(window.observed_at) : Number.NaN;
  const age = current - observed;
  const stale = Number.isFinite(observed) && (age < 0 || age >= usageMaxAge || (window.reset_at !== undefined && current >= Date.parse(window.reset_at)));
  const unknown = !Number.isFinite(observed) || window.percent_used === undefined;
  const atRisk = capacity.billing === "subscription" && !stale && !unknown && window.percent_used !== undefined && window.percent_used >= 80;
  return { stale, unknown, atRisk };
}

function countdown(iso: string, current: number): string {
  const remaining = Date.parse(iso) - current;
  if (!Number.isFinite(remaining) || remaining <= 0) return "now";
  const minutes = Math.ceil(remaining / 60_000);
  if (minutes < 60) return `${minutes}m`;
  const hours = Math.round(minutes / 60);
  return hours < 48 ? `${hours}h` : `${Math.round(hours / 24)}d`;
}

const WINDOW_ORDER = ["five_hour", "weekly"];
const WINDOW_LABELS: Record<string, string> = { five_hour: "5-hour", weekly: "Weekly" };
const WINDOW_SHORT_LABELS: Record<string, string> = { five_hour: "5h", weekly: "Wk", seven_day: "7d" };
const CANONICAL_BACKENDS = new Set(["claude", "claude_code", "codex", "antigravity", "opencode", "pi_agent", "gemini"]);

export interface DeduplicatedProviderCapacity {
  readonly capacity: ProviderCapacity;
  readonly aliases: readonly string[];
}

function windowRank(kind: string): number {
  const index = WINDOW_ORDER.indexOf(kind);
  return index === -1 ? WINDOW_ORDER.length : index;
}

function compareWindowKinds(left: string, right: string): number {
  return windowRank(left) - windowRank(right) || left.localeCompare(right);
}

function compareCanonicalBackend(left: ProviderCapacity, right: ProviderCapacity): number {
  const leftNorm = left.backend.trim().toLowerCase();
  const rightNorm = right.backend.trim().toLowerCase();
  const leftCanonical = CANONICAL_BACKENDS.has(leftNorm) ? 0 : 1;
  const rightCanonical = CANONICAL_BACKENDS.has(rightNorm) ? 0 : 1;
  if (leftCanonical !== rightCanonical) return leftCanonical - rightCanonical;
  const provider = left.provider.trim().toLowerCase();
  const leftMatchesProvider = leftNorm === provider ? 0 : 1;
  const rightMatchesProvider = rightNorm === provider ? 0 : 1;
  if (leftMatchesProvider !== rightMatchesProvider) return leftMatchesProvider - rightMatchesProvider;
  if (leftNorm.length !== rightNorm.length) return leftNorm.length - rightNorm.length;
  return leftNorm.localeCompare(rightNorm);
}

function fractionalNanos(iso?: string): number {
  if (!iso) return 0;
  const match = /\.(\d+)/.exec(iso);
  if (!match) return 0;
  return Number(match[1]!.slice(0, 9).padEnd(9, "0"));
}

function compareObservedAt(left?: string, right?: string): number {
  const leftMs = left ? Date.parse(left) : Number.NaN;
  const rightMs = right ? Date.parse(right) : Number.NaN;
  const leftValid = Number.isFinite(leftMs);
  const rightValid = Number.isFinite(rightMs);
  if (leftValid !== rightValid) return leftValid ? 1 : -1;
  if (!leftValid) return 0;
  if (leftMs !== rightMs) return leftMs - rightMs;
  return fractionalNanos(left) - fractionalNanos(right);
}

function preferWindow(current: UsageWindow, candidate: UsageWindow): UsageWindow {
  const order = compareObservedAt(candidate.observed_at, current.observed_at);
  if (order !== 0) return order > 0 ? candidate : current;
  const currentHasPercent = current.percent_used !== undefined;
  const candidateHasPercent = candidate.percent_used !== undefined;
  if (currentHasPercent !== candidateHasPercent) {
    return candidateHasPercent ? candidate : current;
  }
  return current;
}

export function deduplicateProviderCapacities(capacities: readonly ProviderCapacity[]): readonly DeduplicatedProviderCapacity[] {
  const labelsByProviderAlias = new Map<string, Set<string>>();
  for (const entry of capacities) {
    const providerKey = (entry.provider || entry.backend).trim().toLowerCase();
    const aliasKey = (entry.shared_account_alias || entry.account_alias).trim().toLowerCase();
    const labelKey = entry.account_label?.trim().toLowerCase() ?? "";
    if (!labelKey) continue;
    const key = `${providerKey}::${aliasKey}`;
    const labels = labelsByProviderAlias.get(key) ?? new Set<string>();
    labels.add(labelKey);
    labelsByProviderAlias.set(key, labels);
  }

  const identityGroups = new Map<string, ProviderCapacity[]>();
  for (const entry of capacities) {
    const providerKey = (entry.provider || entry.backend).trim().toLowerCase();
    const aliasKey = (entry.shared_account_alias || entry.account_alias).trim().toLowerCase();
    const labelKey = entry.account_label?.trim().toLowerCase() ?? "";
    let identityKey: string;
    if (labelKey) {
      identityKey = `${providerKey}::label:${labelKey}`;
    } else {
      const labels = labelsByProviderAlias.get(`${providerKey}::${aliasKey}`);
      if (labels?.size === 1) {
        const [onlyLabel] = labels;
        identityKey = `${providerKey}::label:${onlyLabel}`;
      } else if (labels && labels.size > 1) {
        identityKey = `${providerKey}::ambiguous:${aliasKey}:${entry.backend.trim().toLowerCase()}`;
      } else {
        identityKey = `${providerKey}::unlabeled:${aliasKey}`;
      }
    }
    const group = identityGroups.get(identityKey) ?? [];
    group.push(entry);
    identityGroups.set(identityKey, group);
  }

  const groups: ProviderCapacity[][] = [];
  for (const group of identityGroups.values()) {
    const hasApiKey = group.some((item) => item.billing === "api_key");
    const hasSubscription = group.some((item) => item.billing === "subscription");
    if (hasApiKey && hasSubscription) {
      const byBilling = new Map<string, ProviderCapacity[]>();
      for (const item of group) {
        const bucket = item.billing === "api_key" ? "api_key" : item.billing === "subscription" ? "subscription" : "unknown";
        const list = byBilling.get(bucket) ?? [];
        list.push(item);
        byBilling.set(bucket, list);
      }
      groups.push(...byBilling.values());
    } else {
      groups.push(group);
    }
  }

  return groups.map((group) => {
    const sorted = [...group].sort(compareCanonicalBackend);
    const primary = sorted[0]!;
    const aliases = [...new Set(sorted.map((item) => item.backend).filter((backend) => backend !== primary.backend))];
    const accountLabel = sorted.map((item) => item.account_label?.trim()).find((label): label is string => Boolean(label));
    const mergedWindows = new Map<string, UsageWindow>();
    for (const item of sorted) {
      for (const window of item.usage_windows ?? []) {
        const existing = mergedWindows.get(window.kind);
        mergedWindows.set(window.kind, existing ? preferWindow(existing, window) : window);
      }
    }
    const usageWindows = [...mergedWindows.values()].sort((left, right) => compareWindowKinds(left.kind, right.kind));
    const concreteBilling = sorted.map((item) => item.billing).find((billing) => billing === "subscription" || billing === "api_key");
    const billing = primary.billing === "subscription" || primary.billing === "api_key"
      ? primary.billing
      : concreteBilling ?? primary.billing;
    const latestObserved = sorted
      .map((item) => item.observed_at)
      .filter((value) => Number.isFinite(Date.parse(value)))
      .sort((left, right) => compareObservedAt(right, left))[0] ?? primary.observed_at;
    return {
      capacity: {
        ...primary,
        billing,
        observed_at: latestObserved,
        ...(accountLabel ? { account_label: accountLabel } : {}),
        ...(usageWindows.length > 0 ? { usage_windows: usageWindows } : {}),
      },
      aliases,
    };
  });
}

export function usageWindowKinds(capacities: readonly ProviderCapacity[]): string[] {
  const kinds = new Set(capacities.filter((capacity) => capacity.billing !== "api_key").flatMap((capacity) => capacity.usage_windows?.map((window) => window.kind) ?? []));
  return [...kinds].sort(compareWindowKinds);
}

export function usageWindowLabel(kind: string): string {
  const label = kind.replaceAll("_", " ");
  return WINDOW_LABELS[kind] ?? label.charAt(0).toUpperCase() + label.slice(1);
}

export function usageWindowShortLabel(kind: string): string {
  return WINDOW_SHORT_LABELS[kind] ?? usageWindowLabel(kind);
}

function Hint({ label, children, className }: { readonly label: string; readonly children: React.ReactNode; readonly className?: string }): React.ReactElement {
  return <Tooltip>
    <TooltipTrigger render={<span className={cn("inline-flex items-center gap-1", className)} tabIndex={0} aria-label={label} />}>{children}</TooltipTrigger>
    <TooltipPopup side="top">{label}</TooltipPopup>
  </Tooltip>;
}

export function UsageWindowCell({ capacity, kind, now, showLabel = false, compact = false }: {
  readonly capacity: ProviderCapacity;
  readonly kind: string;
  readonly now?: number;
  readonly showLabel?: boolean;
  readonly compact?: boolean;
}): React.ReactElement {
  useNowMinute();
  const current = now ?? Date.now();
  const window = capacity.usage_windows?.find((candidate) => candidate.kind === kind);
  if (!window) return <span className="text-muted-foreground/60">–</span>;
  const { stale, unknown, atRisk } = windowStatus(capacity, window, current);
  const percent = window.percent_used;
  const displayPercent = percent === undefined ? undefined : Math.round(percent);
  const state = percent === undefined ? "normal" : usageMeterState(percent, 100);
  const dimmed = stale || unknown;
  const usage = `${kind.replaceAll("_", " ")} · ${displayPercent === undefined ? "Usage unknown" : `${displayPercent}% used`}${atRisk ? " · At risk" : stale ? " · Stale" : unknown ? " · Unknown" : ""}`;
  return <span className={cn(compact ? "inline-flex items-center gap-1.5" : "inline-grid grid-cols-[4rem_2.75rem_2.75rem] items-center gap-x-2", "text-muted-foreground")} data-usage-window={window.kind}>
    {showLabel ? <span className="text-muted-foreground/80">{usageWindowShortLabel(kind)}</span> : null}
    <Hint label={usage} className={compact ? "inline-flex items-center gap-1.5" : "col-span-2 grid grid-cols-subgrid"}>
      {displayPercent === undefined ? (
        <span aria-hidden="true" className={cn("h-1.5 overflow-hidden rounded-full bg-muted outline-1 outline-dashed outline-border", compact ? "w-12" : "w-16")} />
      ) : (
        <span role="meter" aria-valuemin={0} aria-valuemax={100} aria-valuenow={displayPercent} aria-label={usage} className={cn("h-1.5 overflow-hidden rounded-full bg-muted", compact ? "w-12" : "w-16", dimmed && "outline-1 outline-dashed outline-border")}>
          <span className={cn("block h-full rounded-full", dimmed ? "bg-muted-foreground/40" : state === "reached" ? "bg-error" : state === "warning" ? "bg-warning" : "bg-primary")} style={{ width: `${Math.min(100, Math.max(0, percent ?? 0))}%` }} />
        </span>
      )}
      <span className={cn("text-right tabular-nums", !dimmed && (state === "reached" ? "text-error-foreground" : state === "warning" ? "text-warning-foreground" : "text-foreground"))}>{displayPercent === undefined ? "?" : `${displayPercent}%`}</span>
    </Hint>
    <Hint label={window.reset_at ? `Resets ${formatLocalTime(window.reset_at)}` : "Reset unknown"} className="justify-end tabular-nums">
      <RotateCwIcon aria-hidden="true" className="size-3" />
      {window.reset_at ? countdown(window.reset_at, current) : "?"}
    </Hint>
  </span>;
}

export function ProviderFreshness({ capacity, now }: { readonly capacity: ProviderCapacity; readonly now?: number }): React.ReactElement | null {
  useNowMinute();
  const current = now ?? Date.now();
  const windows = capacity.billing === "api_key" ? [] : capacity.usage_windows ?? [];
  if (windows.length === 0) return null;
  const observed = windows.map((window) => window.observed_at).filter((at): at is string => at !== undefined).sort()[0];
  const missing = windows.some((window) => !window.observed_at);
  const stale = windows.some((window) => windowStatus(capacity, window, current).stale);
  const label = missing ? "Observation unknown" : `${stale ? "Stale · observed" : "Observed"} ${formatRelativeTime(observed!, current)}`;
  return <Hint label={label}>
    <span data-freshness={missing ? "unknown" : stale ? "stale" : "fresh"} className={cn("size-2 rounded-full", missing ? "bg-muted-foreground/50" : stale ? "bg-warning" : "bg-success")} />
  </Hint>;
}

export function ProviderUsage({ capacity, now }: { readonly capacity: ProviderCapacity; readonly now?: number }): React.ReactElement | null {
  useNowMinute();
  const current = now ?? Date.now();
  if (capacity.billing === "api_key" || !capacity.usage_windows?.length) return null;
  return <ul className="space-y-1 text-xs text-muted-foreground" aria-label={`${capacity.backend} subscription usage`}>
    {capacity.usage_windows.map((window) => {
      const { stale, unknown, atRisk } = windowStatus(capacity, window, current);
      return <li key={window.kind} className="flex flex-wrap items-center gap-x-2 gap-y-1">
        <span>{window.kind.replaceAll("_", " ")} · {window.percent_used === undefined ? "Usage unknown" : `${Math.round(window.percent_used)}% used`}</span>
        {atRisk ? <Badge variant="warning" size="sm">At risk</Badge> : stale ? <Badge variant="secondary" size="sm">Stale</Badge> : unknown ? <Badge variant="secondary" size="sm">Unknown</Badge> : null}
        <span>{window.reset_at ? <>Resets <time dateTime={window.reset_at}>{formatLocalTime(window.reset_at)}</time></> : "Reset unknown"}</span>
        <span>{window.observed_at ? <>Observed <time dateTime={window.observed_at}>{formatRelativeTime(window.observed_at, current)}</time></> : "Observation unknown"}</span>
      </li>;
    })}
  </ul>;
}

export function billingLabel(capacity: ProviderCapacity): string {
  return capacity.billing === "subscription" ? "Subscription" : capacity.billing === "api_key" ? "API key" : "Billing unknown";
}
