import type { FleetRunner } from "../../contracts/account.ts";

const CHECK_WORKER_TAGS = new Set(["remote_check", "remote-check", "check_worker", "check-worker"]);

export function isCheckOnlyRunner(runner: FleetRunner): boolean {
  if (runner.check_only) return true;
  return runner.routing?.tags.some((tag) => CHECK_WORKER_TAGS.has(tag.trim().toLowerCase())) ?? false;
}

function canTakeWork(entry: FleetRunner): boolean {
  const health = entry.capacity_health ?? entry.health;
  if (entry.state !== "active" || (health !== "online" && health !== "asleep") || entry.claim_refusal_reason) return false;
  return entry.provider_capacity.length === 0 || entry.provider_capacity.some((provider) => provider.state !== "exhausted" && (provider.max_concurrent === undefined || provider.max_concurrent === 0 || provider.used < provider.max_concurrent));
}

export function fleetHosts(runners: readonly FleetRunner[]) {
  const machines = new Map<string, FleetRunner[]>();
  for (const runner of runners) {
    const group = machines.get(runner.machine_id) ?? [];
    group.push(runner);
    machines.set(runner.machine_id, group);
  }
  return [...machines.values()].map((group) => {
    const runner = group[0]!;
    const agentRunners = group.filter((entry) => !isCheckOnlyRunner(entry));
    const checkOnlyRunners = group.filter(isCheckOnlyRunner);
    const checkOnly = agentRunners.length === 0;
    const leases = [...new Map(agentRunners.flatMap((entry) => entry.leases.map((lease) => [lease.lease_id, lease] as const))).values()];
    const agentLeaseIds = new Set(leases.map((lease) => lease.lease_id));
    const ciLeases = [...new Map(checkOnlyRunners.flatMap((entry) => entry.leases.filter((lease) => !agentLeaseIds.has(lease.lease_id)).map((lease) => [lease.lease_id, lease] as const))).values()];
    const ciSlots = Math.min(runner.host_capacity, checkOnlyRunners.reduce((count, entry) => count + Math.max(0, entry.capacity_limit), 0));
    const totalHostUsed = Math.max(leases.length + ciLeases.length, ...group.map((entry) => entry.host_used));
    const hostHeadroom = Math.max(0, runner.host_capacity - totalHostUsed);
    const used = agentRunners.length === 0 ? 0 : Math.max(leases.length, ...agentRunners.map((entry) => Math.max(0, entry.host_used - ciLeases.length)));
    const assigned = Math.min(Math.max(0, runner.host_capacity - ciLeases.length), agentRunners.reduce((count, entry) => count + Math.max(0, entry.capacity_limit), 0));
    const capacity = Math.max(used, assigned);
    const available = agentRunners.reduce((count, entry) => canTakeWork(entry) ? count + Math.max(0, Math.min(entry.capacity_limit, entry.reported_capacity) - entry.leases.length) : count, 0);
    const free = Math.min(Math.max(0, capacity - used), available, hostHeadroom);
    return { runner, runners: group, leases, used, capacity, free, checkOnly, ciSlots };
  });
}
