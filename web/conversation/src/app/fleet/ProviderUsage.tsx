import React from "react";
import { Link } from "@tanstack/react-router";
import { RotateCwIcon } from "lucide-react";
import { Badge } from "../../components/ui/badge.tsx";
import { Popover, PopoverPopup, PopoverTrigger } from "../../components/ui/popover.tsx";
import { Tooltip, TooltipPopup, TooltipTrigger } from "../../components/ui/tooltip.tsx";
import type { ProviderCapacity } from "../../contracts/account.ts";
import { cn } from "../../lib/utils.ts";
import { useNowMinute } from "../../hooks/useNowMinute.ts";
import { formatLocalTime, formatRelativeTime } from "./format.ts";

const usageMaxAge = 2 * 60 * 60 * 1000;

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

const WINDOW_ORDER = ["five_hour", "weekly", "seven_day"];
const WINDOW_LABELS: Record<string, string> = { five_hour: "5-hour", weekly: "Weekly", seven_day: "Weekly" };
const WINDOW_SHORT_LABELS: Record<string, string> = { five_hour: "5h", weekly: "Wk", seven_day: "Wk" };
const WINDOW_DURATION_MS: Record<string, number> = {
  five_hour: 5 * 60 * 60 * 1000,
  weekly: 7 * 24 * 60 * 60 * 1000,
  weekly_opus: 7 * 24 * 60 * 60 * 1000,
  weekly_sonnet: 7 * 24 * 60 * 60 * 1000,
  seven_day: 7 * 24 * 60 * 60 * 1000,
  seven_day_opus: 7 * 24 * 60 * 60 * 1000,
  seven_day_sonnet: 7 * 24 * 60 * 60 * 1000,
};
const CANONICAL_BACKENDS = new Set(["claude", "claude_code", "codex", "antigravity", "opencode", "pi_agent", "gemini"]);

export function windowElapsedPercent(window: Pick<UsageWindow, "kind" | "reset_at">, current: number): number | null {
  const duration = WINDOW_DURATION_MS[window.kind];
  if (!duration || !window.reset_at) return null;
  const resetMs = Date.parse(window.reset_at);
  if (!Number.isFinite(resetMs)) return null;
  const remaining = resetMs - current;
  if (remaining <= 0 || remaining > duration) return null;
  const elapsed = (1 - remaining / duration) * 100;
  return Math.round(Math.min(100, Math.max(0, elapsed)));
}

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
    if (entry.account_state === "signed_out") {
      identityKey = `${providerKey}::signed_out:${aliasKey}:${entry.backend.trim()}`;
    } else if (labelKey) {
      identityKey = `${providerKey}::label:${labelKey}`;
    } else if (entry.account_state === "unknown" || entry.account_state === "signed_in") {
      identityKey = `${providerKey}::${entry.account_state}:${aliasKey}:${entry.backend.trim()}`;
    } else {
      const labels = labelsByProviderAlias.get(`${providerKey}::${aliasKey}`);
      if (labels && labels.size > 0) {
        identityKey = `${providerKey}::unlabeled:${aliasKey}:${entry.backend.trim()}`;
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
    const accountState = accountLabel
      ? "signed_in"
      : sorted.map((item) => item.account_state).find((state) => state === "signed_out" || state === "signed_in")
        ?? sorted.map((item) => item.account_state).find((state) => state !== undefined);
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
        ...(accountState ? { account_state: accountState } : {}),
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

export type UsageBarTone = "green" | "yellow" | "red" | "muted";

const BAR_TONE_CLASSES: Record<UsageBarTone, string> = {
  green: "bg-success",
  yellow: "bg-warning",
  red: "bg-error",
  muted: "bg-muted-foreground/40",
};

const TEXT_TONE_CLASSES: Record<UsageBarTone, string> = {
  green: "text-foreground",
  yellow: "text-warning-foreground",
  red: "text-error-foreground",
  muted: "text-muted-foreground",
};

export function usageBarTone(
  percent: number | undefined,
  dimmed: boolean,
  elapsed?: number | null,
): UsageBarTone {
  if (dimmed || percent === undefined) return "muted";
  if (percent >= 100) return "red";
  if (elapsed !== undefined && elapsed !== null) {
    const overPace = percent - elapsed;
    if (overPace >= 20) return "red";
    if (overPace > 5) return "yellow";
    return "green";
  }
  if (percent >= 85) return "red";
  if (percent >= 60) return "yellow";
  return "green";
}

function providerFreshnessInfo(capacity: ProviderCapacity, current: number): { state: "unknown" | "stale" | "fresh"; label: string } | null {
  const windows = capacity.billing === "api_key" ? [] : capacity.usage_windows ?? [];
  if (windows.length === 0) return null;
  const observed = windows.map((window) => window.observed_at).filter((at): at is string => at !== undefined).sort()[0];
  const missing = windows.some((window) => !window.observed_at);
  const stale = windows.some((window) => windowStatus(capacity, window, current).stale);
  const state = missing ? "unknown" : stale ? "stale" : "fresh";
  const label = missing ? "Observation unknown" : `${stale ? "Stale · observed" : "Observed"} ${formatRelativeTime(observed!, current)}`;
  return { state, label };
}

function Hint({ label, children, className }: { readonly label: string; readonly children: React.ReactNode; readonly className?: string }): React.ReactElement {
  const [pinned, setPinned] = React.useState(false);
  const [preview, setPreview] = React.useState(false);
  return (
    <Tooltip disabled={pinned} open={preview && !pinned} onOpenChange={setPreview}>
      <Popover open={pinned} onOpenChange={setPinned}>
        <TooltipTrigger
          render={
            <PopoverTrigger
              nativeButton={false}
              render={<span className={cn("inline-flex cursor-pointer touch-manipulation items-center gap-1", className)} tabIndex={0} aria-label={label} />}
            />
          }
        >
          {children}
        </TooltipTrigger>
        <TooltipPopup side="top" className="max-w-[calc(100vw-2rem)]">{label}</TooltipPopup>
        <PopoverPopup side="top" initialFocus={false} finalFocus={false} tooltipStyle className="max-w-[calc(100vw-2rem)]">{label}</PopoverPopup>
      </Popover>
    </Tooltip>
  );
}

function UsageMeterBar({
  percent,
  displayPercent,
  elapsed,
  tone,
  dimmed,
  usage,
  widthClass,
}: {
  readonly percent: number | undefined;
  readonly displayPercent: number | undefined;
  readonly elapsed: number | null;
  readonly tone: UsageBarTone;
  readonly dimmed: boolean;
  readonly usage: string;
  readonly widthClass: string;
}): React.ReactElement {
  return (
    <span className={cn("relative inline-flex items-center", widthClass)}>
      {displayPercent === undefined ? (
        <span
          aria-label={usage}
          className="h-1.5 w-full overflow-hidden rounded-full bg-muted outline-1 outline-dashed outline-border"
        />
      ) : (
        <span
          role="meter"
          aria-valuemin={0}
          aria-valuemax={100}
          aria-valuenow={displayPercent}
          aria-label={usage}
          data-usage-tone={tone}
          className={cn(
            "h-1.5 w-full overflow-hidden rounded-full bg-muted",
            dimmed && "outline-1 outline-dashed outline-border",
          )}
        >
          <span
            className={cn("block h-full rounded-full", BAR_TONE_CLASSES[tone])}
            style={{ width: `${Math.min(100, Math.max(0, percent ?? 0))}%` }}
          />
        </span>
      )}
      {elapsed !== null ? (
        <span
          aria-hidden="true"
          data-pace-marker={elapsed}
          className="pointer-events-none absolute -top-0.5 -bottom-0.5 w-px -translate-x-1/2 bg-foreground/80"
          style={{ left: `${elapsed}%` }}
        />
      ) : null}
    </span>
  );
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
  const elapsed = windowElapsedPercent(window, current);
  const dimmed = stale || unknown;
  const tone = usageBarTone(percent, dimmed, elapsed);
  const usage = `${kind.replaceAll("_", " ")} · ${displayPercent === undefined ? "Usage unknown" : `${displayPercent}% used`}${atRisk ? " · At risk" : stale ? " · Stale" : unknown ? " · Unknown" : ""}`;
  return <span className={cn(compact ? "inline-flex items-center gap-1.5" : "inline-grid grid-cols-[4rem_2.75rem_2.75rem] items-center gap-x-2", "text-muted-foreground")} data-usage-window={window.kind}>
    {showLabel ? <span className="text-muted-foreground/80">{usageWindowShortLabel(kind)}</span> : null}
    <Hint label={usage} className={compact ? "inline-flex items-center gap-1.5" : "col-span-2 grid grid-cols-subgrid"}>
      <UsageMeterBar
        percent={percent}
        displayPercent={displayPercent}
        elapsed={elapsed}
        tone={tone}
        dimmed={dimmed}
        usage={usage}
        widthClass={compact ? "w-12" : "w-16"}
      />
      <span className={cn("text-right tabular-nums", TEXT_TONE_CLASSES[tone])}>{displayPercent === undefined ? "?" : `${displayPercent}%`}</span>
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
  const info = providerFreshnessInfo(capacity, current);
  if (!info) return null;
  return <Hint label={info.label}>
    <span data-freshness={info.state} className={cn("size-2 rounded-full", info.state === "unknown" ? "bg-muted-foreground/50" : info.state === "stale" ? "bg-warning" : "bg-success")} />
  </Hint>;
}

export function ProviderCapacityCell({
  runnerName,
  showRunnerName = false,
  capacity,
  aliases,
  now,
}: {
  readonly runnerName: string;
  readonly showRunnerName?: boolean;
  readonly capacity: ProviderCapacity;
  readonly aliases: readonly string[];
  readonly now?: number;
}): React.ReactElement {
  useNowMinute();
  const [pinned, setPinned] = React.useState(false);
  const [preview, setPreview] = React.useState(false);
  const current = now ?? Date.now();
  const windows = capacity.billing === "api_key" ? [] : capacity.usage_windows ?? [];
  const freshness = providerFreshnessInfo(capacity, current);

  const accountText = accountDisplayText(capacity);
  const summaryParts = [billingLabel(capacity)];
  if (accountText) summaryParts.push(accountText);
  if (aliases.length > 0) summaryParts.push(`${aliases.length === 1 ? "Alias" : "Aliases"}: ${aliases.join(", ")}`);
  const cellAriaLabel = `${capacity.backend} · ${summaryParts.join(" · ")}`;
  const triggerClass = cn(
    "inline-flex min-w-0 cursor-pointer touch-manipulation flex-col gap-1 rounded-md px-1.5 py-1 text-left transition-colors hover:bg-muted/50 focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-ring",
    pinned && "bg-muted/50",
  );
  const popupClass = "max-w-[calc(100vw-2rem)] text-left";
  const details = (
    <div className="space-y-1.5 py-0.5 text-left">
      <div className="flex items-center justify-between gap-3">
        <span className="font-medium text-popover-foreground">
          {showRunnerName ? `${runnerName} · ` : ""}{capacity.backend}
        </span>
        <span className="text-muted-foreground">{billingLabel(capacity)}</span>
      </div>
      {accountText ? (
        <div className="text-muted-foreground">
          Account: <span className="text-popover-foreground">{accountText}</span>
        </div>
      ) : null}
      {aliases.length > 0 ? (
        <div className="text-muted-foreground">
          {aliases.length === 1 ? "Alias" : "Aliases"}: {aliases.join(", ")}
        </div>
      ) : null}
      {capacity.billing === "api_key" ? (
        <div className="text-muted-foreground">View runner-reported API spend in Usage</div>
      ) : windows.length > 0 ? (
        <div className="space-y-1 border-t border-border/60 pt-1">
          {windows.map((window) => {
            const { stale, unknown, atRisk } = windowStatus(capacity, window, current);
            const displayPercent = window.percent_used === undefined ? undefined : Math.round(window.percent_used);
            const elapsed = windowElapsedPercent(window, current);
            const statusText = atRisk ? "At risk" : stale ? "Stale" : unknown ? "Unknown" : null;
            return (
              <div key={window.kind} className="space-y-0.5">
                <div className="flex items-center justify-between gap-3 tabular-nums">
                  <span className="font-medium text-popover-foreground">{usageWindowLabel(window.kind)}</span>
                  <span>
                    {displayPercent === undefined ? "Usage unknown" : `${displayPercent}% used`}
                    {statusText ? ` · ${statusText}` : ""}
                  </span>
                </div>
                <div className="text-[11px] text-muted-foreground">
                  {window.reset_at
                    ? `Resets in ${countdown(window.reset_at, current)} (${formatLocalTime(window.reset_at)})`
                    : "Reset unknown"}
                  {elapsed !== null ? ` · Pace ${elapsed}%` : ""}
                </div>
              </div>
            );
          })}
          {freshness ? (
            <div data-freshness={freshness.state} className="border-t border-border/60 pt-1 text-[11px] text-muted-foreground">
              {freshness.label}
            </div>
          ) : null}
        </div>
      ) : (
        <div className="text-muted-foreground">No usage windows reported</div>
      )}
    </div>
  );

  return (
    <Tooltip disabled={pinned} open={preview && !pinned} onOpenChange={setPreview}>
      <Popover open={pinned} onOpenChange={setPinned}>
        <TooltipTrigger
          render={
            <PopoverTrigger
              nativeButton={capacity.billing !== "api_key"}
              render={
                capacity.billing === "api_key" ? (
                  <div
                    tabIndex={0}
                    data-testid="provider-capacity-item"
                    aria-label={cellAriaLabel}
                    className={triggerClass}
                  />
                ) : (
                  <button
                    type="button"
                    data-testid="provider-capacity-item"
                    aria-label={cellAriaLabel}
                    className={triggerClass}
                  />
                )
              }
            />
          }
        >
          {showRunnerName ? (
            <span className="max-w-32 truncate text-[11px] text-muted-foreground">{runnerName}</span>
          ) : null}
          {capacity.billing === "api_key" ? (
            <div className="flex flex-col gap-0.5">
              {accountText ? (
                <span
                  data-provider-account=""
                  className="max-w-44 truncate text-[11px] leading-tight text-muted-foreground"
                >
                  {accountText}
                </span>
              ) : null}
              <Link
                to="/usage"
                onClick={(event) => event.stopPropagation()}
                aria-label="View runner-reported API spend in Usage"
                className="text-muted-foreground hover:underline"
              >
                API key
              </Link>
            </div>
          ) : windows.length > 0 ? (
            <div className="flex flex-col gap-1">
              {accountText ? (
                <span
                  data-provider-account=""
                  className="max-w-44 truncate text-[11px] leading-tight text-muted-foreground"
                >
                  {accountText}
                </span>
              ) : null}
              <div className="grid grid-cols-[max-content_minmax(1.5rem,4.5rem)_2.25rem_2rem] gap-x-1.5 gap-y-1">
                {windows.map((window) => {
                  const { stale, unknown, atRisk } = windowStatus(capacity, window, current);
                  const percent = window.percent_used;
                  const displayPercent = percent === undefined ? undefined : Math.round(percent);
                  const elapsed = windowElapsedPercent(window, current);
                  const dimmed = stale || unknown;
                  const tone = usageBarTone(percent, dimmed, elapsed);
                  const usage = `${window.kind.replaceAll("_", " ")} · ${displayPercent === undefined ? "Usage unknown" : `${displayPercent}% used`}${atRisk ? " · At risk" : stale ? " · Stale" : unknown ? " · Unknown" : ""}`;
                  return (
                    <div
                      key={window.kind}
                      data-usage-window={window.kind}
                      className="col-span-4 grid grid-cols-subgrid items-center text-[11px] leading-tight"
                    >
                      <span className="min-w-6 text-muted-foreground/80">{usageWindowShortLabel(window.kind)}</span>
                      <UsageMeterBar
                        percent={percent}
                        displayPercent={displayPercent}
                        elapsed={elapsed}
                        tone={tone}
                        dimmed={dimmed}
                        usage={usage}
                        widthClass="w-full"
                      />
                      <span className={cn("text-right tabular-nums", TEXT_TONE_CLASSES[tone])}>
                        {displayPercent === undefined ? "?" : `${displayPercent}%`}
                      </span>
                      <span data-reset-countdown="" className="text-right text-muted-foreground/80 tabular-nums">
                        {window.reset_at ? countdown(window.reset_at, current) : "–"}
                      </span>
                    </div>
                  );
                })}
              </div>
            </div>
          ) : capacity.account_label ? (
            <span
              data-provider-account=""
              className="max-w-44 truncate text-[11px] leading-tight text-muted-foreground"
            >
              {capacity.account_label}
            </span>
          ) : capacity.account_state === "signed_out" ? (
            <span data-provider-account="" className="inline-flex items-center gap-1.5 text-muted-foreground">
              <span aria-hidden="true" className="size-1.5 shrink-0 rounded-full bg-warning" />
              <span>Not signed in</span>
            </span>
          ) : (
            <div className="flex flex-col gap-0.5">
              {accountText ? (
                <span
                  data-provider-account=""
                  className="max-w-44 truncate text-[11px] leading-tight text-muted-foreground"
                >
                  {accountText}
                </span>
              ) : null}
              <span className="inline-flex items-center gap-1.5 text-muted-foreground">
                <span
                  aria-hidden="true"
                  className={cn(
                    "size-1.5 shrink-0 rounded-full",
                    capacity.state === "exhausted" || capacity.state === "cooldown" ? "bg-warning" : "bg-success",
                  )}
                />
                <span>{capacity.state === "exhausted" ? "Exhausted" : capacity.state === "cooldown" ? "Cooling down" : "Ready"}</span>
              </span>
            </div>
          )}
        </TooltipTrigger>
        <TooltipPopup side="top" className={popupClass}>
          {details}
        </TooltipPopup>
        <PopoverPopup
          side="top"
          initialFocus={false}
          finalFocus={false}
          tooltipStyle
          className={popupClass}
        >
          {details}
        </PopoverPopup>
      </Popover>
    </Tooltip>
  );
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

export function accountDisplayText(capacity: ProviderCapacity): string | null {
  const label = capacity.account_label?.trim();
  if (label) return label;
  if (capacity.account_state === "signed_out") return "Not signed in";
  if (capacity.account_state === "unknown") return "Account unknown";
  if (capacity.account_state === "signed_in") return "Signed in";
  return null;
}

export function billingLabel(capacity: ProviderCapacity): string {
  return capacity.billing === "subscription" ? "Subscription" : capacity.billing === "api_key" ? "API key" : "Billing unknown";
}
