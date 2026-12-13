import React from "react";
import { Link } from "@tanstack/react-router";
import type { FleetRunner, UpdatesReport } from "../../contracts/account.ts";
import { Badge } from "../../components/ui/badge.tsx";
import { Button } from "../../components/ui/button.tsx";
import { RunnerStatusDot } from "../../components/RunnerStatusDot.tsx";
import { cn } from "../../lib/utils.ts";
import { runnerUpdateStatusLabel } from "./format.ts";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "../../components/ui/table.tsx";
import { Tooltip, TooltipPopup, TooltipTrigger } from "../../components/ui/tooltip.tsx";
import { deduplicateProviderCapacities, ProviderCapacityCell } from "./ProviderUsage.tsx";
import { fleetHosts } from "./capacity.ts";

const CHECK_ONLY_TAGS = new Set(["remote_check", "remote-check", "check_worker", "check-worker"]);

function isCheckOnlyRunner(runner: FleetRunner): boolean {
  if (runner.check_only === true) return true;
  const tags = [...(runner.tags ?? []), ...(runner.routing?.tags ?? [])];
  return tags.some((tag) => CHECK_ONLY_TAGS.has(tag.trim().toLowerCase()));
}

const MAX_PROVIDER_COLUMNS = 3;

const SLOT_TONES = {
  running: "border-primary bg-primary",
  free: "border-muted-foreground bg-muted-foreground/20",
  unavailable: "border-dashed border-warning bg-warning/10",
};

const VERSION_TONES = {
  current: "text-success-foreground",
  patch: "text-warning-foreground",
  minor: "text-error-foreground",
};

function minorLine(version: string): string | null {
  return /^v?(\d+)\.(\d+)\./.exec(version)?.slice(1, 3).join(".") ?? null;
}

function versionLag(version: string, hub: string, behind: boolean): keyof typeof VERSION_TONES {
  if (!behind) return "current";
  const runner = minorLine(version);
  return runner !== null && runner === minorLine(hub) ? "patch" : "minor";
}

function runnerState(runner: FleetRunner): string {
  if (runner.health === "asleep") return "Asleep";
  if (runner.connection_health === "offline" || runner.health === "offline") return "Offline";
  if (runner.update?.status === "draining") return "Finishing work before updating";
  if (runner.state === "draining") return "Finishing current work";
  if (runner.state === "disabled") return "Paused";
  if (runner.claim_refusal_reason) return "Cannot take new work";
  if (runner.update?.status === "applying") return "Updating";
  if (runner.update?.status === "uncertain" || runner.update?.status === "refused") return "Update needs attention";
  return ({ online: "Online", asleep: "Asleep", outside_hours: "Outside working hours", needs_attention: "Needs attention" } as Record<string, string>)[runner.health] ?? "Status unavailable";
}

export function CapacityPanel({ runners, appUpdates, onOpen, showProviders = true, now }: {
  readonly runners: readonly FleetRunner[];
  readonly appUpdates?: UpdatesReport | null;
  readonly now?: number;
  readonly showProviders?: boolean;
  readonly onOpen?: (runner: FleetRunner) => void;
}): React.ReactElement {
  const hosts = fleetHosts(runners);
  const updates = new Map(appUpdates?.runners.map((runner) => [runner.runner_id, runner]));
  const used = hosts.reduce((count, host) => count + host.used, 0);
  const total = hosts.reduce((count, host) => count + host.capacity, 0);
  const free = hosts.reduce((count, host) => count + host.free, 0);
  const unavailable = hosts.reduce((count, host) => count + Math.max(0, host.capacity - host.used - host.free), 0);
  const hostRows = hosts.map((host) => {
    const agentRunners = host.runners.filter((runner) => !isCheckOnlyRunner(runner));
    const providers = showProviders
      ? agentRunners.flatMap((runner) => deduplicateProviderCapacities(runner.provider_capacity).map((entry) => ({ runner, ...entry })))
      : [];
    return { host, agentRunners, providers };
  });
  const providerColumnMap = new Map<string, string>();
  if (showProviders) {
    for (const { providers } of hostRows) {
      for (const { capacity } of providers) {
        const label = capacity.backend.trim();
        const key = label.toLowerCase();
        if (key && !providerColumnMap.has(key)) providerColumnMap.set(key, label);
      }
    }
  }
  const providerColumns = [...providerColumnMap.entries()]
    .map(([key, label]) => ({ key, label }))
    .sort((left, right) => left.key.localeCompare(right.key));
  const stackProviders = providerColumns.length > MAX_PROVIDER_COLUMNS;
  const providerCells = (matching: (typeof hostRows)[number]["providers"], showRunnerName: boolean) => matching.map(({ runner, capacity, aliases }) => (
    <ProviderCapacityCell
      key={`${runner.id}-${capacity.provider}-${capacity.backend}-${capacity.billing ?? "unknown"}-${capacity.account_label ?? capacity.account_alias}`}
      runnerName={runner.display_name || runner.hostname}
      showRunnerName={showRunnerName}
      capacity={capacity}
      aliases={aliases}
      now={now}
    />
  ));
  return (
    <section aria-label="Capacity right now" className="min-w-0 space-y-3">
      <h2 className="text-sm font-medium">Capacity right now</h2>
      {hosts.length === 0 ? <p className="text-sm text-muted-foreground">No runners enrolled.</p> : <>
        <div className="flex flex-wrap items-baseline gap-x-4 gap-y-1">
          <p className="text-base font-medium tabular-nums">{used} of {total} slots occupied</p>
          <p className="text-xs text-muted-foreground">{free} free</p>
          {unavailable > 0 ? <p className="text-xs text-warning-foreground">{unavailable} slots can't take work</p> : null}
          {appUpdates && appUpdates.behind_count > 0 ? <p className="text-xs text-warning-foreground">{appUpdates.behind_count} {appUpdates.behind_count === 1 ? "runner" : "runners"} behind the Hub</p> : null}
        </div>
        <p className="text-xs text-muted-foreground">Occupied slots include execution, finalization and merging across projects. Work board live counts follow its filters. New work also depends on project access and provider availability.{appUpdates ? " Versions are what each runner’s last heartbeat reported." : ""}</p>
        <Table className="w-full text-xs">
          <TableHeader>
            <TableRow className="hover:bg-transparent">
              <TableHead className="w-[1%]">Runner</TableHead>
              {appUpdates ? <TableHead className="w-[1%]">Version</TableHead> : null}
              <TableHead className="w-[1%]">Slots</TableHead>
              {stackProviders ? <TableHead>Providers</TableHead> : providerColumns.map((column) => (
                <TableHead key={column.key} className="whitespace-nowrap">
                  {column.label}
                </TableHead>
              ))}
            </TableRow>
          </TableHeader>
          <TableBody>
            {hostRows.map(({ host, agentRunners, providers }) => {
              return <TableRow key={host.runner.machine_id} data-testid="runner-capacity" className="hover:bg-transparent">
                <TableCell className="w-[1%] align-top">
                  <div className="space-y-1">
                    {host.runners.map((runner) => {
                      const state = runnerState(runner);
                      const checkOnly = isCheckOnlyRunner(runner);
                      return <div key={runner.id} className="flex min-w-0 items-center gap-2">
                        <RunnerStatusDot runner={runner} label={state} />
                        {onOpen ? <Button variant="link" size="compact" onClick={() => onOpen(runner)} aria-label={"Open " + (runner.display_name || runner.hostname)}>{runner.display_name || runner.hostname}</Button> : <Link to="/settings/runners" className="min-w-0 text-sm font-medium hover:underline">{runner.display_name || runner.hostname}</Link>}
                        {checkOnly ? <Badge variant="secondary" size="sm">CI checks only</Badge> : null}
                      </div>;
                    })}
                  </div>
                </TableCell>
                {appUpdates ? <TableCell className="w-[1%] align-top">
                  <div className="space-y-1 leading-5">
                    {host.runners.map((runner) => {
                      const update = updates.get(runner.id);
                      if (!update?.version) return <div key={runner.id} className="text-muted-foreground">Not reported</div>;
                      const lag = versionLag(update.version, appUpdates.current, update.behind);
                      const label = update.behind ? `Behind the Hub ${appUpdates.current}${runner.update ? ` · ${runnerUpdateStatusLabel(runner.update.status)}` : ""}` : "Same as the Hub";
                      return <div key={runner.id}><Tooltip>
                        <TooltipTrigger render={<span tabIndex={0} aria-label={`${update.version} · ${label}`} data-version-lag={lag} className={cn("font-mono", VERSION_TONES[lag])} />}>{update.version}</TooltipTrigger>
                        <TooltipPopup side="top">{label}</TooltipPopup>
                      </Tooltip></div>;
                    })}
                  </div>
                </TableCell> : null}
                <TableCell className="w-[1%] align-top">
                  <div className="flex w-39 flex-wrap gap-1" aria-label={`${host.used} of ${host.capacity} slots occupied on ${host.runner.display_name || host.runner.hostname} · ${host.free} free · ${Math.max(0, host.capacity - host.used - host.free)} can't take work`}>
                    {Array.from({ length: Math.min(64, host.capacity) }, (_, index) => {
                      const lease = host.leases[index];
                      const state = index < host.used ? "running" : index < host.used + host.free ? "free" : "unavailable";
                      return <span key={index} data-slot-state={state} title={lease ? "#" + lease.work_item_id + " " + lease.title : state === "running" ? "Occupied slot" : state === "free" ? "Free slot" : "Can't take work"} className={cn("size-4 shrink-0 rounded-sm border", SLOT_TONES[state])} />;
                    })}
                    {host.capacity > 64 ? <span className="text-muted-foreground">+{host.capacity - 64}</span> : null}
                  </div>
                </TableCell>
                {stackProviders ? (
                  <TableCell className="align-top whitespace-normal">
                    {providers.length > 0 ? (
                      <div className="flex flex-wrap gap-x-4 gap-y-2">
                        {providerColumns.map((column) => {
                          const matching = providers.filter(({ capacity }) => capacity.backend.trim().toLowerCase() === column.key);
                          return matching.length > 0 ? (
                            <div key={column.key} role="group" aria-label={column.label} className="flex min-w-48 flex-col items-start gap-1 whitespace-nowrap">
                              <span className="px-1.5 font-medium">{column.label}</span>
                              {providerCells(matching, agentRunners.length > 1)}
                            </div>
                          ) : null;
                        })}
                      </div>
                    ) : (
                      <span className="text-muted-foreground/40" aria-label="Not configured">–</span>
                    )}
                  </TableCell>
                ) : providerColumns.map((column) => {
                  const matching = providers.filter(({ capacity }) => capacity.backend.trim().toLowerCase() === column.key);
                  return (
                    <TableCell key={column.key} className="align-top">
                      {matching.length > 0 ? (
                        <div className="flex flex-col items-start gap-1.5">
                          {providerCells(matching, agentRunners.length > 1)}
                        </div>
                      ) : (
                        <span className="text-muted-foreground/40" aria-label="Not configured">–</span>
                      )}
                    </TableCell>
                  );
                })}
              </TableRow>;
            })}
          </TableBody>
        </Table>
        <div className="flex flex-wrap gap-x-5 gap-y-2 text-xs text-muted-foreground" aria-label="Slot legend">
          {([["running", "Occupied"], ["free", "Free"], ["unavailable", "Can't take work"]] as const).map(([state, label]) => <span key={state} className="flex items-center gap-2"><span aria-hidden="true" className={cn("size-3 rounded-sm border", SLOT_TONES[state])} />{label}</span>)}
        </div>
      </>}
    </section>
  );
}
