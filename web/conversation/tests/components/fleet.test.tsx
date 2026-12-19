// @vitest-environment jsdom
import { createMemoryHistory, createRootRoute, createRouter, RouterProvider } from "@tanstack/react-router";
import { act, cleanup, fireEvent, render, renderHook, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";

import { RunnerProblems } from "../../src/app/fleet/RunnerProblems.tsx";
import React from "react";
import { RunnerDetailPage } from "../../src/app/fleet/RunnerDetailPage.tsx";
import { CapacityPanel } from "../../src/app/fleet/CapacityPanel.tsx";
import { ProviderSummary } from "../../src/app/usage/ProviderSummary.tsx";
import { RunnersSectionView as RunnersList } from "../../src/app/fleet/RunnersSection.tsx";
import { antigravitySwitchAccountCommand, type SpritePoolMember } from "../../src/app/fleet/runnerPresentation.ts";
import { RunnerSetupSteps, spriteBootstrapPin } from "../../src/app/fleet/EnrollRunner.tsx";
import type { FleetResponse, RunnerRouting } from "../../src/contracts/account.ts";
import { decodeFleet, type SuggestedLimit } from "../../src/contracts/account.ts";
import { useRunnerSuggestions } from "../../src/app/fleet/runnerSuggestions.ts";
import { AccountError, makeAccountApi } from "../../src/app/account/api.ts";
import { ClientContext } from "../../src/app/client.ts";
import { refreshRunnerNames, resetRunnerNamesForTests, runnerDisplay, useRunnerNames } from "../../src/app/work/lib/runnerNames.ts";
import { parseRunnerWindow, serializeRunnerWindow } from "../../src/app/fleet/runnerSchedule.ts";
import { ToastProvider } from "../../src/components/ui/toast";
import emptyFixture from "../../src/contracts/fixtures/account-fleet-empty.json";
import fleetFixture from "../../src/contracts/fixtures/account-fleet.json";
import capacityFixture from "../../src/contracts/fixtures/account-runner-capacity.json";
import bootstrapFixture from "../../src/contracts/fixtures/account-bootstrap.json";

afterEach(() => { cleanup(); vi.useRealTimers(); vi.restoreAllMocks(); vi.unstubAllGlobals(); resetRunnerNamesForTests(); window.history.replaceState(null, "", "/"); });

const FLEET = fleetFixture as unknown as FleetResponse;
const EMPTY = emptyFixture as unknown as FleetResponse;
const NOW = Date.parse("2026-09-10T12:09:31Z");
const ROUTING: RunnerRouting = {
  display_name: FLEET.runners[0]!.display_name, state: "active", capacity_limit: 6,
  project_ids: ["prj_known", "prj_unknown"], tags: ["linux"],
  isolation_tier: "sandbox", host_services: ["tcp:127.0.0.1:8080"],
  availability: { timezone: "America/Chicago", windows: ["Mon-Fri 09:00-17:00", "Sat-Sun 00:00-24:00"], hard_deadline: "30m" },
};
const RUNNER = { can_edit_projects: true, ...FLEET.runners[0]!, editable: true, claim_refusal_reason: "", routing: ROUTING, revision: 7 };
const PROJECTS = [{ id: "prj_known", name: "Known project" }, { id: "prj_second", name: "Second project" }];

it.each([false, true])("shows remote browser approval instructions (project-only: %s)", (projectOnly) => {
  render(<RunnerSetupSteps projectOnly={projectOnly} hubUrl="https://hub.example.test" projectName="example-project" />);
  const connect = screen.getByText("Connect the machine").closest("li");
  expect(connect?.textContent).toContain('--name "<name>"');
  expect(connect?.textContent).toContain("host name");
  const approval = screen.getByText("Approve in the browser").closest("li");
  expect(approval?.textContent).toContain("runner’s page");
  expect(approval?.textContent).toContain("--remote");
  expect(approval?.textContent).toContain("detent connect --help");
  expect(approval?.textContent).toContain("sign in, enter the code and confirm the computer");
  expect(approval?.textContent).toContain("Approve within 10 minutes");
  expect(approval?.textContent).toContain("Leave the command running until it reports connected");
  expect(approval?.textContent).not.toContain("127.0.0.1");
});

function RunnersSectionView(props: React.ComponentProps<typeof RunnersList> & {
  onSaveRouting?: React.ComponentProps<typeof RunnerDetailPage>["onSave"];
  onReloadRunner?: () => Promise<void>;
  suggestions?: Record<string, SuggestedLimit>;
  loadHostHistory?: React.ComponentProps<typeof RunnerDetailPage>["loadHostHistory"];
}) {
  const [id, setId] = React.useState<string | null>(null);
  const runner = props.fleet.runners.find((entry) => entry.id === id);
  return runner ? <RunnerDetailPage runner={runner} projects={props.projects ?? []} editable={(runner.editable ?? props.fleet.editable) !== false} onSave={props.onSaveRouting} onReload={props.onReloadRunner} suggestion={props.suggestions?.[runner.id]} loadHostHistory={props.loadHostHistory} now={props.now} onClose={() => setId(null)} /> : <RunnersList {...props} onOpenRunner={(entry) => setId(entry.id)} />;
}

function renderSection(fleet: FleetResponse = FLEET) {
  render(<RunnersSectionView fleet={fleet} now={NOW} />);
}

describe("Sprite bootstrap pin", () => {
  it.each([
    ["v1.2.3", { ref: "v1.2.3", release: "v1.2.3" }],
    ["1.2.3", { ref: "v1.2.3", release: "v1.2.3" }],
    ["operator-landed-3c51987c563b", { ref: "3c51987c563b", release: null }],
    ["3c51987c563b", { ref: "3c51987c563b", release: null }],
    ["", { ref: "latest", release: null }],
    ["dev", { ref: "latest", release: null }],
  ])("resolves %s", (version, expected) => {
    expect(spriteBootstrapPin(version)).toEqual(expected);
  });
});

describe("runner rows", () => {
  it.each([
    ["subscription", "Subscription"], ["api_key", "API key"], ["unknown", "Billing unknown"], [undefined, "Billing unknown"],
  ] as const)("shows backend billing in details: %s", (billing, label) => {
    const capacity = { ...RUNNER.provider_capacity[0]!, billing, usage_windows: [{ kind: "weekly", percent_used: 95, observed_at: new Date(NOW - 30_000).toISOString() }] };
    renderSection({ ...FLEET, runners: [{ ...RUNNER, provider_capacity: [capacity] }] });
    expect(within(screen.getByTestId("host-card")).queryByText(new RegExp(`${capacity.backend}.*${label}`))).toBeNull();
    if (billing === "api_key") expect(screen.queryByText(/95% used|At risk/)).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: `Manage ${RUNNER.display_name}` }));
    expect(within(screen.getByRole("article")).getByText(new RegExp(`${capacity.backend}.*${label}`))).toBeTruthy();
  });

  it.each([
    ["at risk", 85, 30_000, "At risk"],
    ["threshold", 80, 30_000, "At risk"],
    ["below threshold", 79.9, 30_000, null],
    ["weekly", 40, 30_000, null],
    ["zero", 0, 30_000, null],
    ["between hourly polls", 85, 55 * 60 * 1000, "At risk"],
    ["stale", 85, 2 * 60 * 60 * 1000, "Stale"],
    ["future", 85, -1_000, "Stale"],
    ["unknown", undefined, undefined, "Unknown"],
  ])("shows subscription usage only in details: %s", (_name, percent, age, status) => {
    const window = { kind: "weekly", percent_used: percent, reset_at: new Date(NOW + 3_600_000).toISOString(), observed_at: age === undefined ? undefined : new Date(NOW - age).toISOString() };
    const capacity = { ...RUNNER.provider_capacity[0]!, billing: "subscription" as const, usage_windows: [window] };
    renderSection({ ...FLEET, runners: [{ ...RUNNER, provider_capacity: [capacity] }] });
    expect(screen.queryByRole("list", { name: `${capacity.backend} subscription usage` })).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: `Manage ${RUNNER.display_name}` }));
    const row = within(screen.getByRole("list", { name: `${capacity.backend} subscription usage` }));
    expect(row.getByText(percent === undefined ? /Usage unknown/ : new RegExp(`${Math.round(percent)}% used`))).toBeTruthy();
    expect(row.getByText(/Resets/)).toBeTruthy();
    expect(row.getByText(age === undefined ? "Observation unknown" : /Observed/)).toBeTruthy();
    if (status) expect(row.getByText(status)).toBeTruthy();
    else expect(row.queryByText("At risk")).toBeNull();
    expect(row.queryByText("Healthy")).toBeNull();
    const detail = within(screen.getByRole("article"));
    expect(detail.getByRole("list", { name: `${capacity.backend} subscription usage` })).toBeTruthy();
    if (status) expect(detail.getByText(status)).toBeTruthy();
  });

  it("preserves decoded unknown usage and old-runner presentation", () => {
    const capacity = { ...RUNNER.provider_capacity[0]!, usage_windows: [{ kind: "five_hour" }] };
    const decoded = decodeFleet({ ...FLEET, runners: [{ ...RUNNER, provider_capacity: [capacity] }] });
    expect(decoded.runners[0]!.provider_capacity[0]!.usage_windows).toEqual([{ kind: "five_hour" }]);
    const { rerender } = render(<RunnersSectionView fleet={decoded} now={NOW} />);
    fireEvent.click(screen.getByRole("button", { name: `Manage ${RUNNER.display_name}` }));
    expect(screen.getByText("Reset unknown")).toBeTruthy();
    expect(screen.getByText("Observation unknown")).toBeTruthy();
    rerender(<RunnersSectionView fleet={{ ...FLEET, runners: [RUNNER] }} now={NOW} />);
    expect(screen.queryByText(/Usage unknown|Reset unknown|Observation unknown|At risk|Stale/)).toBeNull();
  });

  it.each([
    ["healthy", "healthy", "active", undefined, "Healthy", null],
    ["attention", "needs_attention", "active", undefined, "Needs attention", "Needs attention"],
    ["draining", "healthy", "draining", undefined, "Draining", "Finishing running work"],
    ["offline", "offline", "active", undefined, "Offline", "Offline"],
    ["failed update", "healthy", "active", "refused", "Needs attention", "Update failed · reinstall needed"],
  ])("renders a compact %s row without diagnostics", (_name, health, state, update, label, reason) => {
    const onOpenRunner = vi.fn();
    const runner = { ...RUNNER, health: health!, state: state!, version: "1.2.3", ...(update ? { update: { status: update, desired: { version: "1.2.4" } } } : {}) };
    render(<RunnersList fleet={{ ...FLEET, runners: [runner] }} projects={PROJECTS} onOpenRunner={onOpenRunner} />);
    const row = within(screen.getByTestId("host-card"));
    expect(row.getByRole("img", { name: label! })).toBeTruthy();
    if (reason) expect(row.getByText(reason)).toBeTruthy();
    else expect(row.queryByText("Healthy")).toBeNull();
    expect(row.getByText("1.2.3")).toBeTruthy();
    expect(row.getByText(`Requested total: ${runner.capacity_limit} slots`)).toBeTruthy();
    expect(row.getByText(`Shared machine: ${runner.host_used} of ${runner.host_capacity} slots in use`)).toBeTruthy();
    expect(row.queryByRole("alert")).toBeNull();
    expect(row.queryByRole("list", { name: /subscription usage/ })).toBeNull();
    fireEvent.click(row.getByRole("button", { name: `Manage ${runner.display_name}` }));
    expect(onOpenRunner).toHaveBeenCalledWith(runner);
    expect(screen.queryByRole("dialog")).toBeNull();
  });

  it("keeps raw problem and update output out of the list", () => {
    renderSection({ ...FLEET, runners: [{ ...RUNNER, health: "needs_attention", problems: [{ code: "backend_probe_failed", message: "raw probe failure", error_output: "raw stack trace", check: "raw probe command", fix_hint: "Check provider setup", fix_command: "provider login", first_seen: "2026-09-10T12:00:00Z" }] }] });
    const row = within(screen.getByTestId("host-card"));
    expect(row.getByText("Backend probe failed")).toBeTruthy();
    expect(row.queryByText(/raw|provider login/)).toBeNull();
    expect(screen.queryByRole("heading", { name: "Capacity right now" })).toBeNull();
    expect(screen.queryByRole("region", { name: "Provider accounts" })).toBeNull();
  });

  it.each([undefined, "", "1.2.3"])("shows only a reported version badge (%s)", (version) => {
    renderSection({ ...FLEET, runners: [{ ...RUNNER, version, has_heartbeat: false }] });
    expect(within(screen.getByTestId("host-card")).getByText("Version unknown")).toBeTruthy();
    expect(within(screen.getByTestId("host-card")).queryByText("1.2.3")).toBeNull();
  });

  it("refreshes active and historical names through the scoped names projection", async () => {
    vi.useFakeTimers();
    const id = FLEET.runners[0]!.id;
    const active = FLEET.runners[1]!;
    const names = { [id]: { display_name: "Retired Mac", hostname: "retired.local" }, [active.id]: { display_name: active.display_name, hostname: active.hostname } };
    const fetch = vi.fn(async () => new Response(JSON.stringify({ runner_names: names })));
    vi.stubGlobal("fetch", fetch);
    const client = { bootstrap: bootstrapFixture, http: { origin: "https://hub.test", apiBase: "/api/v2/organizations/org_test", csrfToken: "test" } } as unknown as React.ContextType<typeof ClientContext>;
    const { result } = renderHook(() => useRunnerNames(), { wrapper: ({ children }) => <ClientContext.Provider value={client}>{children}</ClientContext.Provider> });
    await act(async () => {});
    expect(runnerDisplay(result.current, id)).toBe("Retired Mac");
    expect(result.current.get(active.id)).toEqual({ display: active.display_name, host: active.hostname });
    expect(result.current.get(id)?.host).toBe("retired.local");
    expect(runnerDisplay(result.current, "runner_0000000000000000000000000000dead")).toBe("runner_00000000");
    expect(fetch).toHaveBeenCalledWith("https://hub.test/api/v2/organizations/org_test/fleet?include=names", expect.objectContaining({ method: "GET", credentials: "same-origin" }));
    const shared = renderHook(() => useRunnerNames(), { wrapper: ({ children }) => <ClientContext.Provider value={client}>{children}</ClientContext.Provider> });
    expect(fetch).toHaveBeenCalledTimes(1);
    names[active.id]!.display_name = "Build host";
    await act(async () => { refreshRunnerNames(client!); });
    expect(fetch).toHaveBeenCalledTimes(2);
    expect(runnerDisplay(result.current, active.id)).toBe("Build host");
    expect(runnerDisplay(shared.result.current, active.id)).toBe("Build host");
    names[active.id]!.display_name = "Test host";
    await act(async () => { await vi.advanceTimersByTimeAsync(60_000); });
    expect(fetch).toHaveBeenCalledTimes(3);
    expect(runnerDisplay(result.current, active.id)).toBe("Test host");
    expect(runnerDisplay(shared.result.current, active.id)).toBe("Test host");
    fetch.mockImplementation(async () => new Response("", { status: 403 }));
    await act(async () => { await vi.advanceTimersByTimeAsync(60_000); });
    expect(runnerDisplay(result.current, active.id)).toBe("Test host");
    shared.unmount();
    cleanup();
    const otherClient = { ...client!, bootstrap: { ...bootstrapFixture, actor: { ...bootstrapFixture.actor, principal_id: "other-account" } } };
    const other = renderHook(() => useRunnerNames(), { wrapper: ({ children }) => <ClientContext.Provider value={otherClient}>{children}</ClientContext.Provider> });
    await act(async () => {});
    expect(other.result.current.size).toBe(0);
    expect(runnerDisplay(other.result.current, id)).toBe(id);
  });

  it("reads the suggestion and host history through the existing runner and fleet routes", async () => {
    const fetch = vi.fn(async (_input: string, _init?: RequestInit) => new Response(JSON.stringify([]), { status: 200, headers: { "content-type": "application/json" } }));
    const api = makeAccountApi({ origin: "https://hub.test", apiBase: "/api/v2/organizations/org_test", csrfToken: "test", fetch });
    await api.runnerHostHistory("runner/a", "2026-09-03T13:00:00Z", "2026-09-10T13:00:00Z");
    expect(fetch.mock.calls[0]![0]).toBe("https://hub.test/api/v2/organizations/org_test/fleet?include=host_metrics&runner_id=runner%2Fa&from=2026-09-03T13%3A00%3A00Z&to=2026-09-10T13%3A00%3A00Z");
    fetch.mockResolvedValueOnce(new Response(JSON.stringify({ recommendation: { suggested_limit: { limit: 4, current: 6, direction: "lower", hours_covered: 30, saturated_hours: 5, reasons: [] } } }), { status: 200, headers: { "content-type": "application/json" } }));
    expect((await api.runnerCapacity("runner/a")).recommendation?.suggested_limit?.limit).toBe(4);
    expect(fetch.mock.calls[1]![0]).toBe("https://hub.test/api/v2/organizations/org_test/runners/runner%2Fa/capacity");
    fetch.mockResolvedValueOnce(new Response(JSON.stringify({ recommendation: { suggested_limit: { limit: 4, current: 6, direction: "shrink", hours_covered: 30, saturated_hours: 5, reasons: [] } } }), { status: 200, headers: { "content-type": "application/json" } }));
    await expect(api.runnerCapacity("runner/a")).rejects.toThrow();
  });

  it("reads capacity only for runner managers and again only for a runner whose revision changed", async () => {
    const read = vi.fn(async (id: string) => ({ recommendation: { suggested_limit: { limit: 1, current: 2, direction: "lower" as const, hours_covered: 30, saturated_hours: 5, reasons: [id] } } }));
    const first = [{ id: "a", revision: 1 }, { id: "b", revision: 1 }];
    const viewer = renderHook(() => useRunnerSuggestions(read, first, false));
    await act(async () => undefined);
    expect(read).not.toHaveBeenCalled();
    expect(viewer.result.current).toEqual({});
    viewer.unmount();
    let release!: () => void;
    const { result, rerender } = renderHook(({ runners }) => useRunnerSuggestions(read, runners, true), { initialProps: { runners: first } });
    await waitFor(() => expect(Object.keys(result.current).toSorted()).toEqual(["a", "b"]));
    expect(read.mock.calls.map(([id]) => id)).toEqual(["a", "b"]);
    read.mockImplementationOnce((id: string) => new Promise((resolve) => { release = () => resolve({ recommendation: { suggested_limit: { limit: 1, current: 2, direction: "lower", hours_covered: 31, saturated_hours: 5, reasons: [id] } } }); }));
    rerender({ runners: [{ id: "a", revision: 1 }, { id: "b", revision: 2 }] });
    await waitFor(() => expect(result.current.b).toBeUndefined());
    expect(result.current.a?.hours_covered).toBe(30);
    expect(read.mock.calls.map(([id]) => id)).toEqual(["a", "b", "b"]);
    await act(async () => release());
    await waitFor(() => expect(result.current.b?.hours_covered).toBe(31));
  });

  it("removes through the existing DELETE API and accepts its empty response", async () => {
    const fetch = vi.fn(async () => new Response(null, { status: 204 }));
    const api = makeAccountApi({ origin: "https://hub.test", apiBase: "/api/v2/organizations/org_test", csrfToken: "test", fetch });
    await api.removeRunner("runner/a");
    expect(fetch.mock.calls[0]).toEqual([
      "https://hub.test/api/v2/organizations/org_test/runners/runner%2Fa",
      expect.objectContaining({ method: "DELETE" }),
    ]);
  });
  it.each([false, true])("confirms removal and keeps refusal visible (refused=%s)", async (refused) => {
    const remove = vi.fn(async () => {
      if (refused) throw new Error("This runner has active work. Drain it first.");
    });
    render(<RunnersSectionView fleet={{ ...FLEET, editable: true }} onRemoveRunner={remove} />);
    fireEvent.click(screen.getByRole("button", { name: `More actions for ${FLEET.runners[0]!.display_name}` }));
    fireEvent.click(await screen.findByRole("menuitem", { name: "Remove runner" }));
    expect(remove).not.toHaveBeenCalled();
    fireEvent.click(within(screen.getByRole("dialog")).getByRole("button", { name: "Cancel" }));
    expect(remove).not.toHaveBeenCalled();
    fireEvent.click(screen.getByRole("button", { name: `More actions for ${FLEET.runners[0]!.display_name}` }));
    fireEvent.click(await screen.findByRole("menuitem", { name: "Remove runner" }));
    fireEvent.click(within(screen.getByRole("dialog")).getByRole("button", { name: "Remove runner" }));
    await waitFor(() => expect(remove).toHaveBeenCalledWith(FLEET.runners[0]));
    if (refused) {
      await waitFor(() => expect(screen.getByRole("alert").textContent).toContain("active work"));
      expect(screen.getAllByTestId("host-card")).toHaveLength(FLEET.runners.length);
    } else {
      await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    }
  });

  it("hides removal from a read-only fleet", () => {
    render(<RunnersSectionView fleet={{ ...FLEET, editable: false }} onRemoveRunner={vi.fn()} />);
    expect(screen.queryByRole("button", { name: /Remove runner/ })).toBeNull();
  });
  it("shows sleeping Sprites without capacity or attention warnings", () => {
    renderSection({ ...FLEET, runners: [{ ...FLEET.runners[1]!, state: "active", reported_capacity: 2, health: "asleep", claim_refusal_reason: "", problems: [], sprite: { name: "build-host", status: "warm", can_wake: true, wake_failed: false } }] });
    expect(screen.getByText("Asleep, wakes on new work")).toBeTruthy();
    expect(screen.queryByRole("alert")).toBeNull();
    expect(screen.queryByText(/slots can't take work/)).toBeNull();
    expect(screen.getByRole("link", { name: "Needs attention 0" })).toBeTruthy();
    expect(document.querySelectorAll('[data-slot-state="unavailable"]')).toHaveLength(0);
  });
  it.each([
    ["v1.2.3", "Too old to take work, needs v1.2.4"],
    ["v1.2.4", ""],
    ["v1.3.0", ""],
    ["dev", ""],
  ])("renders the Hub admission refusal for %s", (version, reason) => {
    renderSection({ ...FLEET, current: "v1.2.4", minimum_runner_version: "v1.2.4", runners: [{ ...FLEET.runners[0]!, version, claim_refusal_reason: reason }] });
    fireEvent.click(screen.getByRole("button", { name: `Manage ${FLEET.runners[0]!.display_name}` }));
    const warning = screen.queryByTestId("host-update");
    if (reason !== "") {
      expect(warning?.textContent).toContain("Runner update needed");
      expect(screen.queryByText(reason)).toBeNull();
    } else {
      expect(warning).toBeNull();
    }
  });

  it.each([
    { tier: "sandbox", probe: ["native-trusted"], allowed: false },
    { tier: "native-trusted", probe: ["native-trusted"], allowed: false },
    { tier: "native-trusted", probe: ["sandbox", "native-trusted"], allowed: true },
  ])("gates Sandbox for a Sprite with saved tier $tier on its isolation probe $probe", ({ tier, probe, allowed }) => {
    const runner = { ...RUNNER, isolation_tier: tier, routing: { ...ROUTING, isolation_tier: tier }, backend_isolation: { codex: probe }, problems: [{ code: "tier_unavailable", message: "Access unavailable", fix_hint: "Choose supported access", first_seen: "2026-09-10T12:00:00Z" }], sprite: { name: "build-host", status: "warm", can_wake: true, wake_failed: false } };
    render(<RunnersSectionView fleet={{ ...FLEET, editable: true, runners: [runner] }} projects={PROJECTS} onSaveRouting={vi.fn()} />);
    fireEvent.click(screen.getByRole("button", { name: "Manage Example laptop" }));
    const sheet = within(screen.getByRole("article"));
    expect(sheet.getByRole("radio", { name: "Sandbox" }).getAttribute("aria-disabled") === "true").toBe(!allowed);
    expect(sheet.getByRole("radio", { name: tier === "sandbox" ? "Sandbox" : "Full access" }).getAttribute("aria-checked")).toBe("true");
    expect(sheet.queryByText("Sandbox on a Fly Sprite needs a passing isolation probe on that runner: update the runner, then switch it to Sandbox once it reports sandbox support.") !== null).toBe(!allowed);
    expect(sheet.queryByRole("button", { name: "Switch to Sandbox" }) !== null).toBe(allowed);
    expect(sheet.getByRole("radio", { name: "Full access" }).getAttribute("aria-disabled")).not.toBe("true");
  });

  it("shows contextual problems and filters through the segmented control", () => {
    const problem = { code: "tier_unavailable", message: "Sandbox tooling is unavailable", fix_hint: "Repair the sandbox tooling", first_seen: "2026-09-10T12:00:00Z" };
    renderSection({ ...FLEET, runners: FLEET.runners.map((runner, index) => index === 0 ? { ...runner, health: "needs_attention", problems: [problem] } : runner) });
    expect(screen.getByRole("link", { name: "Needs attention 1" })).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: `Manage ${FLEET.runners[0]!.display_name}` }));
    const sheet = within(screen.getByRole("article"));
    expect(sheet.getByText("Agent access unavailable")).toBeTruthy();
    expect(sheet.getByText(problem.fix_hint)).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Back to Runners" }));
    fireEvent.click(screen.getByRole("link", { name: "Needs attention 1" }));
    expect(window.location.search).toBe("?health=needs_attention");
    expect(screen.getAllByTestId("host-card")).toHaveLength(1);
    fireEvent.click(screen.getByRole("link", { name: "All 2" }));
    expect(window.location.search).toBe("");
    expect(screen.getAllByTestId("host-card")).toHaveLength(FLEET.runners.length);
  });

  it("draws one row per runner with leases and host capacity", () => {
    renderSection();
    const rows = screen.getAllByTestId("host-card");
    expect(rows).toHaveLength(FLEET.runners.length);
    expect(within(rows[0]!).getByRole("heading", { name: "Example laptop" })).toBeTruthy();
    expect(rows[0]!.textContent).toContain(`Shared machine: ${FLEET.runners[0]!.host_used} of ${FLEET.runners[0]!.host_capacity} slots in use`);
    expect(rows[1]!.textContent).toContain(`Shared machine: ${FLEET.runners[1]!.host_used} of ${FLEET.runners[1]!.host_capacity} slots in use`);
    expect(rows[1]!.textContent).toContain("Runner update needed");
    expect(screen.queryByTestId("runner-capacity")).toBeNull();
    expect(screen.queryAllByRole("heading", { level: 1 })).toHaveLength(0);
  });

  it("groups local runners and Fly Sprites with counts, status badges, project allocation, and Sprites token link", () => {
    const localRunner = { ...RUNNER, id: "rnr_local", display_name: "Studio Mac", sprite: undefined };
    const onlineSprite = {
      ...RUNNER,
      id: "rnr_sprite_online",
      display_name: "sprite-online",
      state: "enrolled",
      health: "online",
      connection_health: "online",
      routing: { ...ROUTING, scope: "organization" as const, project_ids: ["prj_known", "prj_second"] },
      sprite: { name: "sprite-online", status: "running", can_wake: true, wake_failed: false },
    };
    const matchedOnlineMember = {
      name: "sprite-online",
      allocation_project_id: "prj_known",
      state: "active",
      status: "ready",
      bootstrap_log: "",
      runner_id: "rnr_sprite_online",
      idle_since: "",
    };
    const sleepingSprite = {
      ...RUNNER,
      id: "rnr_sprite_sleep",
      display_name: "sprite-sleep",
      health: "asleep",
      connection_health: "offline",
      routing: undefined,
      sprite: { name: "sprite-sleep", status: "warm", can_wake: true, wake_failed: false },
    };
    const awaitingLoginMember = {
      name: "sprite-login",
      allocation_project_id: "prj_second",
      state: "enrolled",
      status: "awaiting_login",
      bootstrap_log: "",
      runner_id: "",
      idle_since: "",
    };
    const matchedSleepMember = {
      name: "sprite-sleep",
      allocation_project_id: "prj_known",
      state: "enrolled",
      status: "sleeping",
      bootstrap_log: "",
      runner_id: "rnr_sprite_sleep",
      idle_since: "",
    };
    const onOpenSpritesToken = vi.fn();
    render(
      <RunnersList
        fleet={{ ...FLEET, runners: [localRunner, onlineSprite, sleepingSprite] }}
        projects={PROJECTS}
        spritePoolMembers={[matchedOnlineMember, matchedSleepMember, awaitingLoginMember]}
        spritesTokenHref="/example-org/settings/integrations#sprites"
        onOpenSpritesToken={onOpenSpritesToken}
      />,
    );

    expect(screen.getByRole("link", { name: "All 4" })).toBeTruthy();
    expect(screen.getByRole("link", { name: "Needs attention 1" })).toBeTruthy();

    const localSection = within(screen.getByTestId("local-runners-section"));
    expect(localSection.getByRole("heading", { name: /Local runners\s*1/ })).toBeTruthy();
    expect(localSection.getAllByTestId("host-card")).toHaveLength(1);
    expect(localSection.getByRole("heading", { name: "Studio Mac" })).toBeTruthy();

    const spritesSection = within(screen.getByTestId("fly-sprites-section"));
    expect(spritesSection.getByRole("heading", { name: /Fly Sprites\s*3/ })).toBeTruthy();
    const spriteCards = spritesSection.getAllByTestId("host-card");
    expect(spriteCards).toHaveLength(2);
    const onlineCard = within(spriteCards[0]!);
    const onlineDot = onlineCard.getByRole("img", { name: "Online" });
    expect(onlineDot.querySelector("span")?.className).toContain("bg-success");
    expect(onlineCard.queryByRole("img", { name: "Offline" })).toBeNull();
    expect(onlineCard.getByText("Allocated to Known project")).toBeTruthy();
    expect(onlineCard.getByText(/Known project:.*in use/)).toBeTruthy();
    expect(onlineCard.getByText(/Second project:.*in use/)).toBeTruthy();
    expect(onlineCard.queryByText("Allocated to Second project")).toBeNull();
    const sleepingCard = within(spriteCards[1]!);
    expect(sleepingCard.getByRole("img", { name: "Sleeping" }).querySelector("span")?.className).toContain("bg-muted-foreground");
    expect(spritesSection.getAllByTestId("sprite-member-row")).toHaveLength(1);
    expect(spritesSection.getByText("Online")).toBeTruthy();
    expect(spritesSection.getByText("Sleeping")).toBeTruthy();
    expect(spritesSection.getByText("Awaiting login")).toBeTruthy();
    expect(spritesSection.getByText("Second project")).toBeTruthy();
    expect(spritesSection.getAllByText(/Known project/).length).toBeGreaterThanOrEqual(2);

    const tokenLink = spritesSection.getByRole("link", { name: "Sprites token" });
    expect(tokenLink.getAttribute("href")).toBe("/example-org/settings/integrations#sprites");
    fireEvent.click(tokenLink);
    expect(onOpenSpritesToken).toHaveBeenCalledTimes(1);

    fireEvent.click(screen.getByRole("link", { name: "Needs attention 1" }));
    expect(localSection.getByText("No local runners need attention.")).toBeTruthy();
    expect(spritesSection.queryAllByTestId("host-card")).toHaveLength(0);
    expect(spritesSection.getAllByTestId("sprite-member-row")).toHaveLength(1);
    expect(spritesSection.getByText("Awaiting login")).toBeTruthy();
  });

  it("renders clear empty states for local-only, sprites-only, and empty fleets", () => {
    const localOnly = { ...FLEET, runners: [{ ...RUNNER, sprite: undefined }] };
    const spriteOnly = {
      ...FLEET,
      runners: [{ ...RUNNER, id: "rnr_sprite", display_name: "sprite-1", sprite: { name: "sprite-1", status: "running", can_wake: true, wake_failed: false } }],
    };

    const { rerender } = render(<RunnersList fleet={localOnly} projects={PROJECTS} />);
    expect(within(screen.getByTestId("local-runners-section")).getAllByTestId("host-card")).toHaveLength(1);
    expect(within(screen.getByTestId("fly-sprites-section")).getByText("No Fly Sprites running yet.")).toBeTruthy();

    rerender(<RunnersList fleet={spriteOnly} projects={PROJECTS} />);
    expect(within(screen.getByTestId("local-runners-section")).getByText(/No local runners enrolled/)).toBeTruthy();
    expect(within(screen.getByTestId("fly-sprites-section")).getAllByTestId("host-card")).toHaveLength(1);

    rerender(<RunnersList fleet={EMPTY} projects={PROJECTS} />);
    expect(screen.getByText("No runners yet. Add a runner manually or get help setting one up in chat.")).toBeTruthy();
    expect(within(screen.getByTestId("fly-sprites-section")).getByText("No Fly Sprites running yet.")).toBeTruthy();
  });

  it("shows Awaiting login on matched Sprite HostCards and Offline for enrolled pool members absent from fleet", () => {
    const matchedRunner = {
      ...RUNNER,
      id: "rnr_sprite_auth",
      display_name: "sprite-auth",
      health: "healthy",
      connection_health: "online",
      sprite: { name: "sprite-auth", status: "running", can_wake: true, wake_failed: false },
    };
    const matchedAwaitingLogin = {
      name: "sprite-auth",
      allocation_project_id: "prj_known",
      state: "enrolled",
      status: "awaiting_login",
      bootstrap_log: "",
      runner_id: "rnr_sprite_auth",
      idle_since: "",
    };
    const absentEnrolledMember = {
      name: "sprite-absent",
      allocation_project_id: "",
      state: "enrolled",
      status: "enrolled",
      bootstrap_log: "",
      runner_id: "rnr_absent",
      idle_since: "",
    };

    const matchedWarningRunner = {
      ...RUNNER,
      id: "rnr_sprite_warn",
      display_name: "sprite-warn",
      state: "active",
      health: "needs_attention",
      connection_health: "online",
      problems: [{ code: "backend_probe_failed", message: "Backend probe failed", fix_hint: "Check backend", first_seen: "2026-09-10T12:00:00Z" }],
      sprite: { name: "sprite-warn", status: "running", can_wake: true, wake_failed: false },
    };
    const matchedReadyWarningMember = {
      name: "sprite-warn",
      allocation_project_id: "prj_known",
      state: "active",
      status: "ready",
      bootstrap_log: "",
      runner_id: "rnr_sprite_warn",
      idle_since: "",
    };

    render(
      <RunnersList
        fleet={{ ...FLEET, runners: [matchedRunner, matchedWarningRunner] }}
        projects={PROJECTS}
        spritePoolMembers={[matchedAwaitingLogin, matchedReadyWarningMember, absentEnrolledMember]}
      />,
    );

    const spritesSection = within(screen.getByTestId("fly-sprites-section"));
    const spriteCards = spritesSection.getAllByTestId("host-card");
    const matchedCard = within(spriteCards[0]!);
    expect(matchedCard.getByText("Awaiting login")).toBeTruthy();
    expect(matchedCard.getByRole("img", { name: "Awaiting login" })).toBeTruthy();
    expect(matchedCard.queryByRole("img", { name: "Healthy" })).toBeNull();
    const warningCard = within(spriteCards[1]!);
    expect(warningCard.getByRole("img", { name: "Needs attention" }).querySelector("span")?.className).toContain("bg-warning");
    expect(warningCard.queryByRole("img", { name: "Online" })).toBeNull();
    const absentRow = within(spritesSection.getByTestId("sprite-member-row"));
    expect(absentRow.getByText("Offline")).toBeTruthy();
    expect(absentRow.queryByText("Online")).toBeNull();

    fireEvent.click(screen.getByRole("link", { name: "Needs attention 2" }));
    expect(spritesSection.getAllByTestId("host-card")).toHaveLength(2);
    expect(spritesSection.queryAllByTestId("sprite-member-row")).toHaveLength(0);
  });

  it("matches a Sprite pool member by runner ID before partitioning when runner.sprite is omitted", () => {
    const onOpenRunner = vi.fn();
    const runnerWithoutSpriteField = {
      ...RUNNER,
      id: "rnr_pool_only_id",
      display_name: "sprite-no-metadata",
      health: "healthy",
      connection_health: "online",
      routing: undefined,
      sprite: undefined,
    };
    const activeMember = {
      name: "sprite-no-metadata",
      allocation_project_id: "prj_known",
      state: "active",
      status: "ready",
      bootstrap_log: "",
      runner_id: "rnr_pool_only_id",
      idle_since: "",
    };

    render(
      <RunnersList
        fleet={{ ...FLEET, runners: [runnerWithoutSpriteField] }}
        projects={PROJECTS}
        spritePoolMembers={[activeMember]}
        onOpenRunner={onOpenRunner}
      />,
    );

    expect(screen.getByRole("link", { name: "All 1" })).toBeTruthy();

    const localSection = within(screen.getByTestId("local-runners-section"));
    expect(localSection.getByRole("heading", { name: /Local runners\s*0/ })).toBeTruthy();
    expect(localSection.queryAllByTestId("host-card")).toHaveLength(0);

    const spritesSection = within(screen.getByTestId("fly-sprites-section"));
    expect(spritesSection.getByRole("heading", { name: /Fly Sprites\s*1/ })).toBeTruthy();
    expect(spritesSection.queryAllByTestId("sprite-member-row")).toHaveLength(0);
    const spriteCards = spritesSection.getAllByTestId("host-card");
    expect(spriteCards).toHaveLength(1);
    const card = within(spriteCards[0]!);
    expect(card.getByText("Online")).toBeTruthy();
    expect(card.getByText("Allocated to Known project")).toBeTruthy();
    fireEvent.click(card.getByRole("button", { name: "Manage sprite-no-metadata" }));
    expect(onOpenRunner).toHaveBeenCalledWith(runnerWithoutSpriteField);
  });

  it("gives explicit offline connection health precedence over running Fly machine status", () => {
    const disconnectedSprite = {
      ...RUNNER,
      id: "rnr_sprite_disconnected",
      display_name: "sprite-disconnected",
      health: "healthy",
      connection_health: "offline",
      sprite: { name: "sprite-disconnected", status: "running", can_wake: true, wake_failed: false },
    };

    render(<RunnersList fleet={{ ...FLEET, runners: [disconnectedSprite] }} projects={PROJECTS} />);

    const spritesSection = within(screen.getByTestId("fly-sprites-section"));
    const card = within(spritesSection.getByTestId("host-card"));
    expect(card.getByRole("img", { name: "Offline" })).toBeTruthy();
    expect(card.getAllByText("Offline").length).toBeGreaterThanOrEqual(1);
    expect(card.queryByText("Online")).toBeNull();
  });

  it.each<{ readonly name: string; readonly spritePoolMembers: readonly SpritePoolMember[] }>([
    {
      name: "without a pool member",
      spritePoolMembers: [],
    },
    {
      name: "with a matching sleeping pool member",
      spritePoolMembers: [
        {
          name: "sprite-leased-warm",
          allocation_project_id: "prj_known",
          state: "active",
          status: "sleeping",
          bootstrap_log: "",
          runner_id: "rnr_sprite_leased_warm",
          idle_since: "2026-09-10T11:50:00Z",
        },
      ],
    },
  ])("shows Needs attention instead of Sleeping for an offline warm Sprite with an outstanding lease ($name)", ({ spritePoolMembers }) => {
    const leasedWarmSprite = {
      ...RUNNER,
      id: "rnr_sprite_leased_warm",
      display_name: "sprite-leased-warm",
      state: "active",
      health: "needs_attention",
      connection_health: "offline",
      leases: [
        {
          lease_id: "lease_sprite_active",
          work_item_id: "wi_sprite_active",
          title: "Active Sprite lease",
          project_id: "prj_known",
          expires_at: "2026-09-10T12:10:00Z",
        },
      ],
      sprite: { name: "sprite-leased-warm", status: "warm", can_wake: true, wake_failed: false },
    };

    render(<RunnersList fleet={{ ...FLEET, runners: [leasedWarmSprite] }} projects={PROJECTS} spritePoolMembers={spritePoolMembers} />);

    fireEvent.click(screen.getByRole("link", { name: "Needs attention 1" }));
    const spritesSection = within(screen.getByTestId("fly-sprites-section"));
    const card = within(spritesSection.getByTestId("host-card"));
    const badge = card.getByText("Needs attention");
    expect(badge.getAttribute("data-slot")).toBe("badge");
    expect(badge.className).toContain("text-warning-foreground");
    expect(card.getByRole("img", { name: "Needs attention" }).querySelector("span")?.className).toContain("bg-warning");
    expect(card.queryByText("Sleeping")).toBeNull();
  });

  it.each([
    {
      name: "signed-out provider check",
      problem: { code: "backend_missing", check: "provider sign-in", message: "not signed in", fix_hint: "Sign in on this runner.", fix_command: "codex login --device-auth", first_seen: "2026-09-10T12:00:00Z" },
      wantBadge: "Awaiting login",
      forbidAwaitingLogin: false,
    },
    {
      name: "signed-out readiness probe",
      problem: { code: "backend_missing", check: "codex login status", message: "not signed in", fix_hint: "Sign in on this runner.", fix_command: "codex login --device-auth", first_seen: "2026-09-10T12:00:00Z" },
      wantBadge: "Awaiting login",
      forbidAwaitingLogin: false,
    },
    {
      name: "missing executable on PATH",
      problem: { code: "backend_missing", check: "codex --version", message: "The backend prerequisite bubblewrap (bwrap) is missing from PATH.", fix_hint: "Install bubblewrap.", fix_command: "sudo apt-get install bubblewrap socat", first_seen: "2026-09-10T12:00:00Z" },
      wantBadge: "Needs attention",
      forbidAwaitingLogin: true,
    },
  ])("badges fleet Sprites without pool status accurately for $name", ({ problem, wantBadge, forbidAwaitingLogin }) => {
    const spriteRunner = {
      ...RUNNER,
      id: "rnr_sprite_problem",
      display_name: "sprite-problem",
      health: "needs_attention",
      connection_health: "online",
      problems: [problem],
      sprite: { name: "sprite-problem", status: "running", can_wake: true, wake_failed: false },
    };

    render(<RunnersList fleet={{ ...FLEET, runners: [spriteRunner] }} projects={PROJECTS} />);

    const spritesSection = within(screen.getByTestId("fly-sprites-section"));
    const card = within(spritesSection.getByTestId("host-card"));
    expect(card.getByText(wantBadge)).toBeTruthy();
    if (forbidAwaitingLogin) {
      expect(card.queryByText("Awaiting login")).toBeNull();
    }
  });
});

describe("shared host capacity", () => {
  function renderCapacity(fleet: FleetResponse) { render(<CapacityPanel runners={fleet.runners} onOpen={vi.fn()} />); }
  const active = { ...FLEET.runners[0]!, machine_id: "machine_shared", state: "active", health: "online", claim_refusal_reason: "", provider_capacity: [], host_capacity: 8, host_used: 1, capacity_limit: 8, reported_capacity: 8 };
  const lease = active.leases[0]!;

  it("counts a shared eight-slot host once and retains each identity's work", () => {
    renderCapacity({ ...FLEET, runners: [
      { ...active, capacity_limit: 4, reported_capacity: 4, host_used: 3 },
      { ...active, id: "runner_sibling", display_name: "Sibling", capacity_limit: 4, reported_capacity: 4, host_used: 3, leases: [
        { ...lease, lease_id: "lease_second", work_item_id: "wi_second" },
        { ...lease, lease_id: "lease_third", work_item_id: "wi_third" },
      ] },
    ] });
    expect(screen.getByText("3 of 8 slots occupied")).toBeTruthy();
    const host = screen.getByTestId("runner-capacity");
    expect(host.querySelectorAll("[data-slot-state]")).toHaveLength(8);
    expect(host.querySelectorAll('[data-slot-state="running"]')).toHaveLength(3);
    expect(host.querySelectorAll('[data-slot-state="free"]')).toHaveLength(5);
    expect(host.querySelector('[title="#wi_second connections: custom alerts from segment membership"]')).toBeTruthy();

  });

  it.each([
    ["draining", { state: "draining" }, 0],
    ["disabled", { state: "disabled" }, 0],
    ["offline", { health: "offline" }, 0],
    ["outside hours", { health: "outside_hours" }, 0],
    ["needs attention", { health: "needs_attention" }, 0],
    ["uncertain update on an online runner", { health: "needs_attention", capacity_health: "online", update: { status: "uncertain", desired: { version: "1.2.4" } } }, 7],
    ["refused update on an online runner", { health: "needs_attention", capacity_health: "online", update: { status: "refused", desired: { version: "1.2.4" } } }, 7],
    ["uncertain update with claim refused", { health: "needs_attention", capacity_health: "online", claim_refusal_reason: "Too old to take work", update: { status: "uncertain", desired: { version: "1.2.4" } } }, 0],
    ["uncertain update on an offline runner", { health: "needs_attention", capacity_health: "offline", update: { status: "uncertain", desired: { version: "1.2.4" } } }, 0],
    ["uncertain update outside hours", { health: "needs_attention", capacity_health: "outside_hours", update: { status: "uncertain", desired: { version: "1.2.4" } } }, 0],
    ["uncertain update with other problems", { health: "needs_attention", capacity_health: "needs_attention", update: { status: "uncertain", desired: { version: "1.2.4" } } }, 0],
    ["uncertain update with provider exhausted", { health: "needs_attention", capacity_health: "online", update: { status: "uncertain", desired: { version: "1.2.4" } }, provider_capacity: [{ ...FLEET.runners[0]!.provider_capacity[0]!, state: "exhausted" }] }, 0],
    ["uncertain update with default provider report", { health: "needs_attention", capacity_health: "online", update: { status: "uncertain", desired: { version: "1.2.4" } }, provider_capacity: [{ ...FLEET.runners[0]!.provider_capacity[0]!, max_concurrent: undefined, state: "unknown", used: 12 }] }, 7],
    ["uncertain update with zero account limit", { health: "needs_attention", capacity_health: "online", update: { status: "uncertain", desired: { version: "1.2.4" } }, provider_capacity: [{ ...FLEET.runners[0]!.provider_capacity[0]!, max_concurrent: 0, state: "unknown" }] }, 7],
    ["claim refused", { claim_refusal_reason: "Too old to take work" }, 0],
    ["reported limit", { reported_capacity: 3 }, 2],
    ["default provider report", { provider_capacity: [{ ...FLEET.runners[0]!.provider_capacity[0]!, max_concurrent: undefined, state: "unknown", used: 12 }] }, 7],
    ["zero account limit", { provider_capacity: [{ ...FLEET.runners[0]!.provider_capacity[0]!, max_concurrent: 0, state: "unknown" }] }, 7],
    ["bounded provider full", { provider_capacity: [{ ...FLEET.runners[0]!.provider_capacity[0]!, max_concurrent: 2, used: 2 }] }, 0],
  ])("preserves running work and limits free slots for %s", (_name, values, free) => {
    renderCapacity(decodeFleet({ ...FLEET, runners: [{ ...active, ...values }] }));
    const host = screen.getByTestId("runner-capacity");
    expect(screen.getByText("1 of 8 slots occupied")).toBeTruthy();
    expect(host.querySelectorAll('[data-slot-state="running"]')).toHaveLength(1);
    expect(host.querySelectorAll('[data-slot-state="free"]')).toHaveLength(free);
    expect(host.querySelectorAll('[data-slot-state="unavailable"]')).toHaveLength(7 - free);
    if (free < 7) {
      expect(screen.getByText(`${7 - free} slots can't take work`)).toBeTruthy();
    } else {
      expect(screen.queryByText(/slots can't take work/)).toBeNull();
    }
  });

  it("counts a runner limit below the host ceiling as its slots, not as slots that can't take work", () => {
    renderCapacity({ ...FLEET, runners: [{ ...active, capacity_limit: 2 }] });
    const host = screen.getByTestId("runner-capacity");
    expect(screen.getByText("1 of 2 slots occupied")).toBeTruthy();
    expect(screen.queryByText(/slots can't take work/)).toBeNull();
    expect(host.querySelectorAll('[data-slot-state="free"]')).toHaveLength(1);
    expect(host.querySelectorAll('[data-slot-state="unavailable"]')).toHaveLength(0);
  });

  it("counts only offline runner slots as unable to take work across a mixed fleet", () => {
    renderCapacity({ ...FLEET, runners: [
      { ...active, capacity_limit: 1, reported_capacity: 1 },
      { ...active, id: "runner_mini", machine_id: "machine_mini", host_capacity: 4, host_used: 0, capacity_limit: 2, reported_capacity: 2, leases: [] },
      { ...active, id: "runner_hosted", machine_id: "machine_hosted", state: "draining", health: "offline", connection_health: "offline", host_capacity: 1, host_used: 0, capacity_limit: 1, reported_capacity: 1, leases: [] },
    ] });
    expect(screen.getByText("1 of 4 slots occupied")).toBeTruthy();
    expect(screen.getByText("2 free")).toBeTruthy();
    expect(screen.getByText("1 slots can't take work")).toBeTruthy();
  });

  it("uses only an active sibling's remaining allowance while another drains", () => {
    renderCapacity({ ...FLEET, runners: [
      { ...active, state: "draining", host_used: 2 },
      { ...active, id: "runner_sibling", host_used: 2, capacity_limit: 2, reported_capacity: 4, leases: [{ ...lease, lease_id: "lease_second" }] },
    ] });
    const host = screen.getByTestId("runner-capacity");
    expect(host.querySelectorAll('[data-slot-state="running"]')).toHaveLength(2);
    expect(host.querySelectorAll('[data-slot-state="free"]')).toHaveLength(1);
    expect(host.querySelectorAll('[data-slot-state="unavailable"]')).toHaveLength(5);
  });

  it("keeps distinct machine identities separate despite identical names", () => {
    renderCapacity({ ...FLEET, runners: [active, { ...active, id: "runner_other", machine_id: "machine_other" }] });
    expect(screen.getAllByTestId("runner-capacity")).toHaveLength(2);
    expect(screen.getByText("2 of 16 slots occupied")).toBeTruthy();
  });

  it.each([
    ["check_only flag while asleep", { check_only: true, health: "asleep", connection_health: "offline", reported_capacity: 0, routing: { ...ROUTING, tags: [] } }],
    ["remote_check tag while online", { check_only: undefined, health: "online", connection_health: "online", reported_capacity: 0, routing: { ...ROUTING, tags: ["remote_check"] } }],
    ["check-worker tag while asleep", { check_only: undefined, health: "asleep", connection_health: "offline", reported_capacity: 2, routing: { ...ROUTING, tags: ["check-worker"] } }],
  ])("excludes CI-only runner slots from unavailable agent slot warnings (%s)", (_label, ciOverrides) => {
    const ciRunner = {
      ...active,
      id: "runner_ci",
      machine_id: "machine_ci",
      display_name: "ci-sprite",
      host_capacity: 2,
      host_used: 0,
      capacity_limit: 2,
      leases: [],
      provider_capacity: [],
      problems: [],
      ...ciOverrides,
    };
    const agentRunner = {
      ...active,
      capacity_limit: 4,
      reported_capacity: 4,
    };
    const decoded = decodeFleet({ ...FLEET, runners: [agentRunner, ciRunner] });
    renderCapacity(decoded);
    expect(screen.getByText("1 of 4 slots occupied")).toBeTruthy();
    expect(screen.getByText("3 free")).toBeTruthy();
    expect(screen.queryByText(/slots can't take work/)).toBeNull();
    expect(document.querySelectorAll('[data-slot-state="unavailable"]')).toHaveLength(0);
  });

  it("excludes CI-only runner leases from agent used and free slots on a mixed host", () => {
    const idleAgent = {
      ...active,
      id: "runner_mixed_agent",
      machine_id: "machine_mixed",
      host_capacity: 4,
      host_used: 1,
      capacity_limit: 2,
      reported_capacity: 2,
      leases: [],
    };
    const busyCI = {
      ...active,
      id: "runner_mixed_ci",
      machine_id: "machine_mixed",
      check_only: true,
      host_capacity: 4,
      host_used: 1,
      capacity_limit: 2,
      reported_capacity: 2,
      provider_capacity: [],
      leases: [{ ...lease, lease_id: "lease_ci_only" }],
    };
    renderCapacity(decodeFleet({ ...FLEET, runners: [idleAgent, busyCI] }));
    const host = screen.getByTestId("runner-capacity");
    expect(screen.getByText("0 of 2 slots occupied")).toBeTruthy();
    expect(screen.getByText("2 free")).toBeTruthy();
    expect(screen.queryByText(/slots can't take work/)).toBeNull();
    expect(host.querySelectorAll('[data-slot-state="running"]')).toHaveLength(0);
    expect(host.querySelectorAll('[data-slot-state="free"]')).toHaveLength(2);
    expect(host.querySelectorAll('[data-slot-state="unavailable"]')).toHaveLength(0);
  });

  it("caps free agent slots by physical host headroom when a CI lease occupies a slot on a 2-slot host", () => {
    const idleAgent = {
      ...active,
      id: "runner_tight_agent",
      machine_id: "machine_tight",
      host_capacity: 2,
      host_used: 1,
      capacity_limit: 2,
      reported_capacity: 2,
      leases: [],
    };
    const busyCI = {
      ...active,
      id: "runner_tight_ci",
      machine_id: "machine_tight",
      check_only: true,
      host_capacity: 2,
      host_used: 1,
      capacity_limit: 2,
      reported_capacity: 2,
      provider_capacity: [],
      leases: [{ ...lease, lease_id: "lease_tight_ci" }],
    };
    renderCapacity(decodeFleet({ ...FLEET, runners: [idleAgent, busyCI] }));
    const host = screen.getByTestId("runner-capacity");
    expect(screen.getByText("0 of 1 slots occupied")).toBeTruthy();
    expect(screen.getByText("1 free")).toBeTruthy();
    expect(screen.queryByText(/slots can't take work/)).toBeNull();
    expect(host.querySelectorAll('[data-slot-state="running"]')).toHaveLength(0);
    expect(host.querySelectorAll('[data-slot-state="free"]')).toHaveLength(1);
    expect(host.querySelectorAll('[data-slot-state="unavailable"]')).toHaveLength(0);
  });

  it("renders dynamic provider columns per host, deduplicates backend aliases, and shows stacked bars with hover details", async () => {
    const now = Date.parse("2026-10-15T12:00:00Z");
    const observed = new Date(now - 30_000).toISOString();
    const reset = new Date(now + 3_600_000).toISOString();
    const reset5hMid = new Date(now + 2.5 * 3_600_000).toISOString();
    const resetWeeklyEarly = new Date(now + 5 * 24 * 3_600_000).toISOString();
    const runner = {
      ...active,
      provider_capacity: [
        {
          ...FLEET.runners[0]!.provider_capacity[0]!,
          provider: "anthropic",
          backend: "claude-alt",
          account_alias: "default",
          account_label: "owner@example.com",
          billing: "subscription" as const,
          usage_windows: [{ kind: "weekly", percent_used: 35, observed_at: observed, reset_at: reset }],
        },
        {
          ...FLEET.runners[0]!.provider_capacity[0]!,
          provider: "anthropic",
          backend: "claude",
          account_alias: "default",
          account_label: "owner@example.com",
          billing: "unknown" as const,
          usage_windows: [{ kind: "five_hour", percent_used: 20, observed_at: observed, reset_at: reset }],
        },
        {
          ...FLEET.runners[0]!.provider_capacity[0]!,
          provider: "openai",
          backend: "codex",
          account_alias: "default",
          account_label: "builder@example.com",
          billing: "subscription" as const,
          usage_windows: [{ kind: "five_hour", percent_used: 60, observed_at: observed, reset_at: reset5hMid }],
        },
      ],
    };
    const siblingHost = {
      ...active,
      id: "runner_other_host",
      machine_id: "machine_other_host",
      display_name: "Other host",
      provider_capacity: [
        {
          ...FLEET.runners[0]!.provider_capacity[0]!,
          provider: "openai",
          backend: "codex",
          account_alias: "default",
          account_label: "second@example.com",
          billing: "subscription" as const,
          usage_windows: [{ kind: "weekly", percent_used: 90, observed_at: observed, reset_at: resetWeeklyEarly }],
        },
      ],
    };
    render(<CapacityPanel runners={[runner, siblingHost]} onOpen={vi.fn()} now={now} />);
    const table = screen.getByRole("table");
    expect(table.className).toContain("w-full");
    expect(screen.getByRole("columnheader", { name: "claude" })).toBeTruthy();
    expect(screen.getByRole("columnheader", { name: "codex" })).toBeTruthy();
    expect(screen.queryByRole("columnheader", { name: "claude-alt" })).toBeNull();
    const rows = screen.getAllByTestId("runner-capacity");
    expect(rows).toHaveLength(2);

    const firstRowItems = within(rows[0]!).getAllByTestId("provider-capacity-item");
    expect(firstRowItems).toHaveLength(2);
    expect(firstRowItems[0]!.getAttribute("aria-label")).toBe("claude · Subscription · owner@example.com · Alias: claude-alt");
    expect(within(firstRowItems[0]!).getByText("owner@example.com")).toBeTruthy();
    expect(within(firstRowItems[0]!).getByText("5h")).toBeTruthy();
    expect(within(firstRowItems[0]!).getByText("20%")).toBeTruthy();
    expect(within(firstRowItems[0]!).getByText("Wk")).toBeTruthy();
    expect(within(firstRowItems[0]!).getByText("35%")).toBeTruthy();
    expect(within(firstRowItems[0]!).getAllByRole("meter").map((m) => m.getAttribute("data-usage-tone"))).toEqual(["green", "green"]);

    expect(firstRowItems[1]!.getAttribute("aria-label")).toBe("codex · Subscription · builder@example.com");
    expect(within(firstRowItems[1]!).getByText("builder@example.com")).toBeTruthy();
    expect(within(firstRowItems[1]!).getByRole("meter").getAttribute("data-usage-tone")).toBe("yellow");

    const secondRowCells = within(rows[1]!).getAllByRole("cell");
    expect(within(secondRowCells[2]!).getByLabelText("Not configured")).toBeTruthy();
    const secondRowItems = within(rows[1]!).getAllByTestId("provider-capacity-item");
    expect(secondRowItems).toHaveLength(1);
    expect(within(secondRowItems[0]!).getByRole("meter").getAttribute("data-usage-tone")).toBe("red");

    fireEvent.focus(firstRowItems[0]!);
    expect(await screen.findByText("Alias: claude-alt")).toBeTruthy();
    expect(document.querySelector('[data-slot="tooltip-popup"]')?.textContent).toContain("Account: owner@example.com");
    expect(screen.getByText(/20% used/)).toBeTruthy();
    expect(screen.getByText(/35% used/)).toBeTruthy();
  });

  it("stacks providers in one column once a fourth provider would not fit", () => {
    const now = Date.parse("2026-10-15T12:00:00Z");
    const observed = new Date(now - 30_000).toISOString();
    const reset = new Date(now + 3_600_000).toISOString();
    const capacityFor = (backend: string) => ({
      ...FLEET.runners[0]!.provider_capacity[0]!,
      provider: backend,
      backend,
      account_alias: "default",
      billing: "subscription" as const,
      usage_windows: [{ kind: "weekly", percent_used: 35, observed_at: observed, reset_at: reset }],
    });
    const backends = ["antigravity", "claude", "codex", "opencode"];
    const full = { ...active, provider_capacity: backends.map(capacityFor) };
    const partial = { ...active, id: "runner_other_host", machine_id: "machine_other_host", display_name: "Other host", provider_capacity: backends.slice(0, 2).map(capacityFor) };
    const bare = { ...active, id: "runner_bare_host", machine_id: "machine_bare_host", display_name: "Bare host", provider_capacity: [] };
    const columns = render(<CapacityPanel runners={[{ ...active, provider_capacity: backends.slice(0, 3).map(capacityFor) }]} onOpen={vi.fn()} now={now} />);
    expect(screen.getAllByRole("columnheader").map((header) => header.textContent)).toEqual(["Runner", "Slots", ...backends.slice(0, 3)]);
    columns.unmount();
    render(<CapacityPanel runners={[full, partial, bare]} onOpen={vi.fn()} now={now} />);
    expect(screen.getAllByRole("columnheader").map((header) => header.textContent)).toEqual(["Runner", "Slots", "Providers"]);
    const rows = screen.getAllByTestId("runner-capacity");
    expect(within(rows[0]!).getAllByRole("group").map((group) => group.getAttribute("aria-label"))).toEqual(backends);
    expect(within(within(rows[0]!).getByRole("group", { name: "opencode" })).getAllByTestId("provider-capacity-item")).toHaveLength(1);
    expect(within(rows[1]!).getAllByRole("group").map((group) => group.getAttribute("aria-label"))).toEqual(["antigravity", "claude"]);
    expect(within(rows[2]!).queryByRole("group")).toBeNull();
    expect(within(rows[2]!).getByLabelText("Not configured")).toBeTruthy();
  });

  it.each([
    ["check_only flag", { check_only: true }],
    ["remote_check tag", { tags: ["remote_check"] }],
    ["remote-check routing tag", { routing: { ...ROUTING, tags: ["remote-check"] } }],
    ["check_worker tag", { tags: ["check_worker"] }],
    ["check-worker routing tag", { routing: { ...ROUTING, tags: ["check-worker"] } }],
  ])("shows a quiet CI checks only indicator without LLM providers for %s", (_name, overrides) => {
    const runner = {
      ...active,
      ...overrides,
      provider_capacity: [FLEET.runners[0]!.provider_capacity[0]!],
    };
    render(<CapacityPanel runners={[runner]} onOpen={vi.fn()} />);
    const row = screen.getByTestId("runner-capacity");
    expect(within(row).getByText("CI checks only")).toBeTruthy();
    expect(within(row).queryByTestId("provider-capacity-item")).toBeNull();
    expect(within(row).queryByText("codex")).toBeNull();
  });

  it("scopes the CI checks only badge to the CI runner on a mixed host and keeps agent providers", () => {
    const agentRunner = {
      ...active,
      id: "runner_agent",
      display_name: "Agent runner",
      provider_capacity: [FLEET.runners[0]!.provider_capacity[0]!],
    };
    const ciRunner = {
      ...active,
      id: "runner_ci",
      display_name: "CI runner",
      check_only: true,
      provider_capacity: [FLEET.runners[0]!.provider_capacity[1]!],
    };
    render(<CapacityPanel runners={[agentRunner, ciRunner]} onOpen={vi.fn()} />);
    const row = screen.getByTestId("runner-capacity");
    const cells = within(row).getAllByRole("cell");
    const runnerCell = cells[0]!;
    const providersCell = cells[2]!;
    expect(screen.getByRole("columnheader", { name: "codex" })).toBeTruthy();
    expect(screen.queryByRole("columnheader", { name: "claude_code" })).toBeNull();
    expect(within(runnerCell).getAllByText("CI checks only")).toHaveLength(1);
    expect(within(providersCell).queryByText("CI checks only")).toBeNull();
    expect(within(providersCell).getAllByTestId("provider-capacity-item")).toHaveLength(1);
    expect(within(providersCell).getByLabelText("codex · Billing unknown")).toBeTruthy();
    expect(within(providersCell).queryByText("claude_code")).toBeNull();
  });
});

describe("providers", () => {
  it("folds every runner's capacity onto one table row per provider", () => {
    render(<ProviderSummary runners={FLEET.runners} />);
    const providers = screen.getByRole("region", { name: "Provider accounts" });
    expect(providers.querySelectorAll("tbody tr")).toHaveLength(2);
    expect(within(providers).getByText("codex")).toBeTruthy();
    expect(within(providers).getByText("claude")).toBeTruthy();
    expect(within(providers).getAllByText(/models/).length).toBeGreaterThan(0);
    expect(within(providers).queryByText(/gpt-6-astra/)).toBeNull();
  });

  it("invites enrollment and omits capacity when the fleet is empty", () => {
    renderSection(EMPTY);

    expect(screen.getByText("No runners yet. Add a runner manually or get help setting one up in chat.")).toBeTruthy();
    expect(screen.queryAllByTestId("host-card")).toHaveLength(0);
    expect(screen.queryByRole("heading", { name: "Capacity right now" })).toBeNull();
  });
});

describe("runner details", () => {
  const LOWER = { limit: 4, current: 6, direction: "lower" as const, hours_covered: 91, saturated_hours: 19, reasons: ["CPU stayed at 90% or more for 2+ hours running in 11 of 91 busy hours."] };
  const HOUR = {
    hour: "2026-09-10T10:00:00Z", logical_cores: 16, memory_total_bytes: 128 * 2 ** 30, memory_available_min_bytes: 24 * 2 ** 30, memory_sample_count: 120,
    swap_used_max_bytes: 0, pressure_warn_count: 3, pressure_critical_count: 0, cpu_sample_count: 120, cpu_busy_average_percent: 95, load1_max: 32, load_sample_count: 120,
    disk_free_min_bytes: 50e9, disk_total_min_bytes: 2000 * 2 ** 30, disk_sample_count: 120,
  };

  it.each([["v1.2.3", "1.2.3", "same as the Hub"], ["1.2.2", "1.2.3", "Hub is 1.2.3"]])("compares the reported version %s with Hub %s", (version, currentVersion, label) => {
    render(<RunnerDetailPage runner={{ ...RUNNER, version }} currentVersion={currentVersion} projects={PROJECTS} editable onSave={vi.fn()} onClose={vi.fn()} />);
    expect(screen.getByText(label!)).toBeTruthy();
    expect(screen.getByText(`Shared machine: ${RUNNER.host_used} of ${RUNNER.host_capacity} slots in use across runner identities`)).toBeTruthy();
  });

  it.each(["menu", "detail", "detail with a capacity edit"])("checks the name and saves from the %s", async (surface) => {
    const user = userEvent.setup();
    let runner = { ...RUNNER, display_name: "Build host", routing: { ...ROUTING, display_name: "Build host" } };
    const save = vi.fn(async (_runner, routing: Partial<RunnerRouting>) => {
      if (routing.display_name === undefined) return;
      runner = { ...runner, display_name: routing.display_name, revision: 8, routing: { ...runner.routing, ...routing } };
      rerender(view());
    });
    const view = () => <RunnersSectionView fleet={{ ...FLEET, runners: [runner] }} projects={PROJECTS} onSaveRouting={save} />;
    const { rerender } = render(view());
    if (surface === "menu") {
      await user.click(screen.getByRole("button", { name: "More actions for Build host" }));
      await user.click(await screen.findByRole("menuitem", { name: "Rename" }));
    } else {
      await user.click(screen.getByRole("button", { name: "Manage Build host" }));
    }
    const form = within(screen.getByRole(surface === "menu" ? "dialog" : "article"));
    const name = form.getByRole("textbox", { name: "Name" }) as HTMLInputElement;
    const submit = form.getByRole("button", { name: surface === "menu" ? "Save name" : "Save runner" });
    expect(name.value).toBe("Build host");
    for (const invalid of [" ", "é".repeat(101), "Build\thost", "Build host\t"]) {
      fireEvent.change(name, { target: { value: invalid } });
      await user.click(submit);
      expect(form.getByRole("alert").textContent).toContain("Enter a name");
      expect(save).not.toHaveBeenCalled();
    }
    fireEvent.change(name, { target: { value: " Test host " } });
    if (surface === "detail with a capacity edit") {
      fireEvent.change(form.getByRole("spinbutton", { name: "Total runner slots" }), { target: { value: "3" } });
    }
    await user.click(submit);
    const expected = surface === "detail with a capacity edit" ? { ...ROUTING, display_name: "Test host", capacity_limit: 3 } : { display_name: "Test host" };
    expect(save).toHaveBeenCalledWith(expect.objectContaining({ revision: 7 }), expected);
    expect(await screen.findByRole("heading", { name: /Test host$/ })).toBeTruthy();
  });

  it.each(["Build\thost", ""])("saves unrelated routing with the legacy name %j", async (displayName) => {
    const routing = { ...ROUTING, display_name: displayName };
    const runner = { ...RUNNER, display_name: displayName, routing };
    const save = vi.fn(async () => {});
    render(<RunnerDetailPage runner={runner} projects={PROJECTS} editable onSave={save} onClose={vi.fn()} />);

    fireEvent.change(screen.getByRole("spinbutton", { name: "Total runner slots" }), { target: { value: "3" } });
    await userEvent.click(screen.getByRole("button", { name: "Save runner" }));
    expect(save).toHaveBeenCalledWith(runner, { ...routing, capacity_limit: 3 });
  });

  it("reloads a conflicting rename and requires the manager to review the saved name", async () => {
    const user = userEvent.setup();
    let runner = { ...RUNNER, display_name: "Build host", routing: { ...ROUTING, display_name: "Build host" } };
    const save = vi.fn().mockRejectedValue(new AccountError({ status: 409, code: "conflict", message: "Runner changed" }));
    const reload = vi.fn(async () => {
      runner = { ...runner, display_name: "Test host", revision: 8, routing: { ...runner.routing, display_name: "Test host" } };
      rerender(view());
    });
    const view = () => <RunnersSectionView fleet={{ ...FLEET, runners: [runner] }} projects={PROJECTS} onSaveRouting={save} onReloadRunner={reload} />;
    const { rerender } = render(view());
    await user.click(screen.getByRole("button", { name: "More actions for Build host" }));
    await user.click(await screen.findByRole("menuitem", { name: "Rename" }));
    const dialog = within(await screen.findByRole("dialog", { name: "Rename runner" }));
    fireEvent.change(dialog.getByRole("textbox", { name: "Name" }), { target: { value: "Release host" } });
    await user.click(dialog.getByRole("button", { name: "Save name" }));
    expect((await dialog.findByRole("alert")).textContent).toContain("Review");
    expect((dialog.getByRole("textbox", { name: "Name" }) as HTMLInputElement).value).toBe("Test host");
    expect(reload).toHaveBeenCalledOnce();
    expect(save).toHaveBeenCalledOnce();
  });

  it("fills only the draft from the suggestion until Save runner", async () => {
    const save = vi.fn().mockResolvedValue(undefined);
    render(<RunnersSectionView fleet={{ ...FLEET, editable: true, runners: [RUNNER] }} projects={PROJECTS} onSaveRouting={save} suggestions={{ [RUNNER.id]: LOWER }} />);
    fireEvent.click(screen.getByRole("button", { name: "Manage Example laptop" }));
    const box = within(screen.getByTestId("suggested-limit-box"));
    expect(box.getByText("Suggested: 4 jobs at once")).toBeTruthy();
    expect(box.getByText(LOWER.reasons[0]!)).toBeTruthy();
    fireEvent.click(box.getByRole("button", { name: "Use 4" }));
    expect((screen.getByRole("spinbutton", { name: "Total runner slots" }) as HTMLInputElement).value).toBe("4");
    expect(box.queryByRole("button")).toBeNull();
    expect(box.queryByText(/fills Total runner slots/)).toBeNull();
    expect(save).not.toHaveBeenCalled();
    fireEvent.click(screen.getByRole("button", { name: "Save runner" }));
    await waitFor(() => expect(save).toHaveBeenCalledWith(RUNNER, { ...ROUTING, capacity_limit: 4 }));
  });

  it.each([["already applied", { ...LOWER, limit: 6 }, "Suggested: 6 jobs at once"], ["unknown direction", { ...LOWER, direction: "shrink" as SuggestedLimit["direction"] }, null]] as const)("offers no apply when the suggestion is %s", (_case, suggestion, heading) => {
    render(<RunnersSectionView fleet={{ ...FLEET, editable: true, runners: [RUNNER] }} projects={PROJECTS} onSaveRouting={vi.fn()} suggestions={{ [RUNNER.id]: suggestion }} />);
    fireEvent.click(screen.getByRole("button", { name: "Manage Example laptop" }));
    expect(screen.queryByTestId("suggested-limit-box")?.querySelector("p")?.textContent ?? null).toBe(heading);
    expect(screen.queryByRole("button", { name: /^Use / })).toBeNull();
  });

  it("shows thin evidence without a number or an apply button", () => {
    render(<RunnersSectionView fleet={{ ...FLEET, editable: true, runners: [RUNNER] }} projects={PROJECTS} onSaveRouting={vi.fn()} suggestions={{ [RUNNER.id]: { current: 6, direction: "insufficient_evidence", hours_covered: 9, saturated_hours: 0, reasons: [] } }} />);
    fireEvent.click(screen.getByRole("button", { name: "Manage Example laptop" }));
    const box = within(screen.getByTestId("suggested-limit-box"));
    expect(box.getByText("Not enough data yet")).toBeTruthy();
    expect(box.queryByRole("button")).toBeNull();
  });

  it("charts host load for the selected range and notes low disk", async () => {
    vi.useFakeTimers({ toFake: ["Date"] });
    vi.setSystemTime(NOW);
    const load = vi.fn().mockResolvedValue([HOUR, { ...HOUR, hour: "2026-09-10T11:00:00Z", cpu_busy_average_percent: 40, load1_max: 8, pressure_warn_count: 0, disk_free_min_bytes: 120e9 }]);
    render(<RunnersSectionView fleet={{ ...FLEET, runners: [RUNNER] }} now={NOW} loadHostHistory={load} />);
    fireEvent.click(screen.getByRole("button", { name: "Manage Example laptop" }));
    const section = within(await screen.findByTestId("host-load"));
    await waitFor(() => expect(section.getByText("Hours ≥ 90% CPU")).toBeTruthy());
    expect(section.getByText("95%")).toBeTruthy();
    expect(section.getByText("2")).toBeTruthy();
    expect(section.getByText("24 GB")).toBeTruthy();
    expect(section.getByText(/Free disk fell to 50\.0 GB on Sep 10\./)).toBeTruthy();
    const memory = within(section.getByRole("region", { name: "Memory" }));
    const ticks = [...memory.getByRole("img", { name: "Free memory and swap by hour" }).querySelectorAll("text")].map((text) => text.textContent);
    expect(ticks).not.toContain("128 GB");
    expect(Math.max(...ticks.filter((text) => text?.endsWith(" GB")).map((text) => Number.parseInt(text!, 10)))).toBeLessThan(64);
    fireEvent.keyDown(memory.getByRole("img", { name: "Free memory and swap by hour" }), { key: "ArrowRight" });
    const readout = memory.getByRole("status");
    expect(readout.textContent).toContain("Pressure warning");
    expect(readout.textContent).not.toContain("128 GB");
    expect(load).toHaveBeenCalledWith(RUNNER.id, "2026-09-03T13:00:00.000Z", "2026-09-10T13:00:00.000Z");
    fireEvent.click(section.getByRole("button", { name: "24h" }));
    await waitFor(() => expect(load).toHaveBeenLastCalledWith(RUNNER.id, "2026-09-09T13:00:00.000Z", "2026-09-10T13:00:00.000Z"));
  });

  it.each([403, 404])("hides host load without an error when the read returns %s", async (status) => {
    const load = vi.fn().mockRejectedValue(new AccountError({ status, code: "not_found", message: "Not found" }));
    render(<RunnersSectionView fleet={{ ...FLEET, runners: [RUNNER] }} now={NOW} loadHostHistory={load} />);
    fireEvent.click(screen.getByRole("button", { name: "Manage Example laptop" }));
    await waitFor(() => expect(load).toHaveBeenCalled());
    await waitFor(() => expect(screen.queryByTestId("host-load")).toBeNull());
    expect(screen.queryByRole("alert")).toBeNull();
  });

  it.each([["prj_known", "prj_unknown"], ["prj_unknown"]])("preserves unreadable project grants without displaying raw IDs: %s", async (...projectIds) => {
    const save = vi.fn().mockResolvedValue(undefined);
    const runner = { ...RUNNER, routing: { ...ROUTING, project_ids: projectIds } };
    render(<RunnersSectionView fleet={{ ...FLEET, editable: true, runners: [runner] }} projects={PROJECTS} onSaveRouting={save} />);
    const row = within(screen.getByTestId("host-card"));
    expect(row.getByText(/Unavailable project/)).toBeTruthy();
    expect(row.queryByText("No projects reported")).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "Manage Example laptop" }));
    const sheet = screen.getByRole("article");
    expect((within(sheet).getByRole("checkbox", { name: "Known project" }) as HTMLInputElement).checked).toBe(projectIds.includes("prj_known"));
    expect((within(sheet).getByRole("checkbox", { name: "Unavailable project" }) as HTMLInputElement).checked).toBe(true);
    expect(sheet.textContent).not.toContain("prj_unknown");
    fireEvent.click(within(sheet).getByRole("button", { name: "Save runner" }));
    await waitFor(() => expect(save).toHaveBeenCalledWith(runner, runner.routing));
  });

  it("saves a permitted runner when unrelated projects prevent org-wide editing", async () => {
    const save = vi.fn().mockResolvedValue(undefined);
    const runner = { ...RUNNER, editable: true, can_edit_projects: false, routing: { ...ROUTING, state: "draining" } };
    render(<RunnersSectionView fleet={{ ...FLEET, editable: false, runners: [runner] }} projects={PROJECTS} onSaveRouting={save} />);
    fireEvent.click(screen.getByRole("button", { name: "Manage Example laptop" }));
    expect((screen.getByRole("checkbox", { name: "Known project" }) as HTMLInputElement).disabled).toBe(true);
    fireEvent.click(screen.getByRole("radio", { name: "Active Takes new work" }));
    fireEvent.click(screen.getByRole("button", { name: "Decrease total runner slots" }));
    fireEvent.click(screen.getByRole("button", { name: "Save runner" }));
    await waitFor(() => expect(save).toHaveBeenCalledWith(runner, expect.objectContaining({ state: "active", capacity_limit: 5, project_ids: ROUTING.project_ids })));
  });

  it("edits allowed projects and lets unknown projects be reselected", async () => {
    const save = vi.fn().mockResolvedValue(undefined);
    render(<RunnersSectionView fleet={{ ...FLEET, editable: true, runners: [RUNNER] }} projects={PROJECTS} onSaveRouting={save} />);
    fireEvent.click(screen.getByRole("button", { name: "Manage Example laptop" }));
    const sheet = screen.getByRole("article");
    expect((within(sheet).getByRole("checkbox", { name: "Second project" }) as HTMLInputElement).checked).toBe(false);
    fireEvent.click(within(sheet).getByRole("checkbox", { name: "Second project" }));
    fireEvent.click(within(sheet).getByRole("checkbox", { name: "Unavailable project" }));
    fireEvent.click(within(sheet).getByRole("checkbox", { name: "Unavailable project" }));
    fireEvent.click(within(sheet).getByRole("button", { name: "Save runner" }));
    await waitFor(() => expect(save).toHaveBeenCalledWith(RUNNER, expect.objectContaining({
      project_ids: ["prj_known", "prj_second", "prj_unknown"],
    })));
  });

  it.each(["Mon-Fri 09:00-17:00", "Sat-Sun 00:00-24:00", "Fri-Mon 22:00-06:00", "Tue-Tue 08:15-12:45", " Mon-Fri  09:00-17:00 "])("preserves the existing hours string %s", (window) => {
    expect(serializeRunnerWindow(parseRunnerWindow(window))).toBe(window);
    expect(serializeRunnerWindow({ ...parseRunnerWindow(window), until: "13:00" })).toBe(`${parseRunnerWindow(window).days} ${parseRunnerWindow(window).from}-13:00`);
  });

  it("serializes edited hours and chips and clears deadlines for always available", async () => {
    const save = vi.fn().mockResolvedValue(undefined);
    const { rerender } = render(<RunnersSectionView fleet={{ ...FLEET, editable: true, runners: [RUNNER] }} projects={PROJECTS} onSaveRouting={save} />);
    fireEvent.click(screen.getByRole("button", { name: "Manage Example laptop" }));
    fireEvent.change(screen.getByLabelText("Until 1"), { target: { value: "18:00" } });
    fireEvent.change(screen.getByLabelText("Add tag"), { target: { value: "gpu,linux" } });
    fireEvent.click(screen.getByRole("button", { name: "Save runner" }));
    await waitFor(() => expect(save).toHaveBeenCalledWith(RUNNER, expect.objectContaining({
      tags: ["linux", "gpu"], availability: { ...ROUTING.availability, windows: ["Mon-Fri 09:00-18:00", "Sat-Sun 00:00-24:00"] },
    })));
    await screen.findByText("Runner saved");
    fireEvent.click(screen.getByRole("button", { name: "Back to Runners" }));
    rerender(<RunnersSectionView fleet={{ ...FLEET, editable: true, runners: [RUNNER] }} projects={PROJECTS} onSaveRouting={save} />);
    fireEvent.click(screen.getByRole("button", { name: "Manage Example laptop" }));
    fireEvent.change(screen.getByLabelText("Availability"), { target: { value: "always" } });
    fireEvent.click(screen.getByRole("button", { name: "Save runner" }));
    await waitFor(() => expect(save).toHaveBeenLastCalledWith(RUNNER, expect.objectContaining({
      availability: { ...ROUTING.availability, windows: [], hard_deadline: "" }
    })));
  });

  it.each([false, true])("shows routing and missing grants when this runner is read-only (fleet editable: %s)", (editable) => {
    const reason = 'Project "Second project" lacks a manage_runner grant; ask an owner or admin.';
    render(<RunnersSectionView fleet={{ ...FLEET, editable, runners: [{ ...RUNNER, editable: false, edit_refusal_reason: reason }] }} projects={PROJECTS} onSaveRouting={vi.fn()} />);
    fireEvent.click(screen.getByRole("button", { name: "Manage Example laptop" }));
    const sheet = screen.getByRole("article");
    expect(sheet.querySelectorAll("input, select, textarea")).toHaveLength(0);
    expect(sheet.querySelector('[data-slot="sheet-footer"]')).toBeNull();
    for (const name of ["Taking work", "Capacity", "Allowed projects", "Tags", "Schedule", "Agent access", "Running work", "Provider accounts"]) {
      expect(within(sheet).getByRole("heading", { name })).toBeTruthy();
    }
    expect(within(sheet).getByRole("status").textContent).toContain(reason);
    expect(sheet.textContent).toContain("Known project");
    expect(sheet.textContent).toContain("Unavailable project");
    expect(sheet.textContent).not.toContain("prj_unknown");
    expect(sheet.textContent).toContain("linux");
    expect(sheet.textContent).toContain("tcp:127.0.0.1:8080");
    expect(sheet.textContent).toContain("Sat-Sun 00:00-24:00");
    expect(sheet.textContent).not.toContain("Tags are not reported");
  });

  it("shows project checkout failures and the authentication command on the runner page", () => {
    const runner = { ...RUNNER, project_checkouts: {
      prj_known: { status: "missing", message: "Cannot clone https://github.com/example-org/example-project.git", fix_command: "gh auth login --hostname github.com --git-protocol https" },
      prj_unknown: { status: "ready" },
    } };
    render(<RunnersSectionView fleet={{ ...FLEET, runners: [runner] }} projects={PROJECTS} />);
    fireEvent.click(screen.getByRole("button", { name: "Manage Example laptop" }));
    const sheet = screen.getByRole("article");
    expect(within(sheet).getByText("Checkout unavailable")).toBeTruthy();
    expect(within(sheet).queryByText("Cannot clone https://github.com/example-org/example-project.git")).toBeNull();
    expect(within(sheet).getByText("gh auth login --hostname github.com --git-protocol https")).toBeTruthy();
    expect(within(sheet).getByText("Checkout ready")).toBeTruthy();
    expect(within(sheet).getByText("The runner retries automatically after repository access is fixed.")).toBeTruthy();
  });

  it("does not invent settings when the fleet omits routing for a viewer", () => {
    render(<RunnersSectionView fleet={{ ...FLEET, editable: false, runners: [{ ...FLEET.runners[0]!, availability: ROUTING.availability }] }} projects={PROJECTS} />);
    fireEvent.click(screen.getByRole("button", { name: "Manage Example laptop" }));
    const sheet = screen.getByRole("article");
    expect(sheet.querySelectorAll("input, select, textarea")).toHaveLength(0);
    expect(sheet.textContent).toContain("Project access is not reported.");
    expect(sheet.textContent).toContain("Tags are not reported.");
    expect(sheet.textContent).toContain("Host services are not reported.");
    expect(sheet.textContent).toContain("Mon-Fri 09:00-17:00");
  });

  it.each([false, true])("shows save errors and reviews the routing revision after a conflict with reload failure %s", async (reloadFails) => {
    const save = vi.fn()
      .mockRejectedValueOnce(new AccountError({ status: 400, code: "invalid", message: "Invalid runner hours" }))
      .mockRejectedValueOnce(new AccountError({ status: 409, code: "conflict", message: "revision conflict" }))
      .mockResolvedValue(undefined);
    const fresh = { ...RUNNER, revision: 8, routing: { ...ROUTING, state: "draining", capacity_limit: 3, project_capacity_limits: { prj_known: 0 } } };
    const reload = vi.fn(async () => {
      if (reloadFails) throw new Error("Fleet unavailable");
      rerender(<RunnersSectionView fleet={{ ...FLEET, editable: true, runners: [fresh] }} projects={PROJECTS} onSaveRouting={save} onReloadRunner={reload} />);
    });
    const { rerender } = render(<RunnersSectionView fleet={{ ...FLEET, editable: true, runners: [RUNNER] }} projects={PROJECTS} onSaveRouting={save} onReloadRunner={reload} />);
    fireEvent.click(screen.getByRole("button", { name: "Manage Example laptop" }));
    fireEvent.change(screen.getByLabelText("Total runner slots"), { target: { value: "10" } });
    fireEvent.change(screen.getByLabelText("Known project maximum slots"), { target: { value: "4" } });
    fireEvent.change(screen.getByLabelText("Add tag"), { target: { value: "gpu" } });
    fireEvent.click(screen.getByRole("button", { name: "Save runner" }));
    const saveError = await screen.findByRole("alert");
    expect(saveError.textContent).toContain("Invalid runner hours");
    expect(saveError.closest("form")).not.toBeNull();
    expect((screen.getByLabelText("Total runner slots") as HTMLInputElement).value).toBe("10");
    expect((screen.getByLabelText("Known project maximum slots") as HTMLInputElement).value).toBe("4");
    expect(screen.getByRole("button", { name: "Remove tag gpu" })).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Save runner" }));
    await waitFor(() => expect(screen.getByRole("alert").textContent).toContain(reloadFails ? "Could not reload it: Fleet unavailable" : "settings have been reloaded"));
    expect(reload).toHaveBeenCalledOnce();
    if (reloadFails) {
      expect((screen.getByLabelText("Total runner slots") as HTMLInputElement).value).toBe("10");
      expect((screen.getByLabelText("Known project maximum slots") as HTMLInputElement).value).toBe("4");
      expect(screen.getByRole("button", { name: "Remove tag gpu" })).toBeTruthy();
      rerender(<RunnersSectionView fleet={{ ...FLEET, editable: true, runners: [fresh] }} projects={PROJECTS} onSaveRouting={save} onReloadRunner={reload} />);
      expect((screen.getByLabelText("Total runner slots") as HTMLInputElement).value).toBe("10");
      expect((screen.getByLabelText("Known project maximum slots") as HTMLInputElement).value).toBe("4");
      expect(screen.getByRole("button", { name: "Remove tag gpu" })).toBeTruthy();
      fireEvent.click(screen.getByRole("button", { name: "Save runner" }));
      expect(save).toHaveBeenCalledTimes(2);
      fireEvent.click(screen.getByRole("button", { name: "Review latest settings" }));
    }
    expect((screen.getByLabelText("Total runner slots") as HTMLInputElement).value).toBe("3");
    expect((screen.getByLabelText("Known project maximum slots") as HTMLInputElement).value).toBe("0");
    expect(screen.queryByRole("button", { name: "Remove tag gpu" })).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "Save runner" }));
    await waitFor(() => expect(save).toHaveBeenLastCalledWith(fresh, fresh.routing));
  });

  it("copies a fix command from Needs attention and cancels without saving", async () => {
    const save = vi.fn();
    const writeText = vi.fn().mockResolvedValueOnce(undefined).mockRejectedValueOnce(new Error("Clipboard denied"));
    vi.stubGlobal("navigator", { ...navigator, clipboard: { writeText } });
    const command = "example-agent auth login";
    const problems = [
      { code: "sandbox", message: "Sandbox unavailable", fix_hint: "Repair sandbox", first_seen: "2026-09-10T12:00:00Z" },
      { code: "provider", message: "Provider unavailable", fix_command: command, fix_hint: "Sign in", first_seen: "2026-09-10T12:01:00Z" },
    ];
    const routeTree = createRootRoute({
      component: () => (
        <ToastProvider>
          <RunnersSectionView fleet={{ ...FLEET, editable: true, runners: [{ ...RUNNER, health: "needs_attention", problems }] }} projects={PROJECTS} onSaveRouting={save} />
        </ToastProvider>
      ),
    });
    const router = createRouter({ routeTree, history: createMemoryHistory() });
    await router.load();
    render(<RouterProvider router={router} />);
    fireEvent.click(screen.getByRole("button", { name: "Manage Example laptop" }));
    const sheet = screen.getByRole("article");
    expect(within(sheet).getAllByRole("alert")).toHaveLength(2);
    expect(sheet.textContent).not.toContain("raw stack trace");
    const row = within(within(sheet).getAllByRole("alert")[1]!);
    const copy = row.getByRole("button", { name: "Copy fix command" });
    await act(async () => { fireEvent.click(copy); });
    expect(writeText).toHaveBeenCalledExactlyOnceWith(command);
    expect(screen.getByText("Copied", { selector: "[data-slot=toast-title]" }).closest("[data-slot=toast-viewport-anchored]")).toBeTruthy();
    await act(async () => { fireEvent.click(copy); });
    expect(writeText.mock.calls).toEqual([[command], [command]]);
    expect(screen.getByText("Copy failed", { selector: "[data-slot=toast-title]" }).closest("[data-slot=toast-viewport-anchored]")).toBeTruthy();
    fireEvent.click(within(sheet).getByRole("button", { name: "Back to Runners" }));
    expect(save).not.toHaveBeenCalled();
    expect(screen.getByRole("button", { name: "Manage Example laptop" })).toBeTruthy();
  });


  it("shows outside hours as a plain runner status", () => {
    renderSection({ ...FLEET, runners: [{ ...FLEET.runners[0]!, health: "outside_hours", claim_refusal_reason: "" }] });
    const row = screen.getByTestId("host-card");
    expect(within(row).getByText("Outside hours")).toBeTruthy();
    expect(screen.queryByRole("alert")).toBeNull();
  });
});

describe("runner problem reports", () => {
  it("shows each problem with its fix action and excludes raw diagnostics", () => {
    render(<RunnerProblems runner={{ ...RUNNER, problems: [
      { code: "backend_missing", message: "raw error message", check: "raw probe", error_output: "raw stack trace", fix_command: "example-agent auth login", fix_hint: "Sign in", first_seen: "2026-09-10T12:00:00Z", subject: "example-agent" },
      { code: "policy_mismatch", project_id: "prj_second", message: "raw policy digest", fix_hint: "Approve the project policy", first_seen: "2026-09-10T12:00:00Z" },
    ] }} />);
    expect(screen.getByText("Provider sign-in or setup needed")).toBeTruthy();
    expect(screen.getByText("Project policy needs approval")).toBeTruthy();
    expect(screen.getByRole("button", { name: "Copy fix command" })).toBeTruthy();
    expect(screen.getByText("Approve the project policy")).toBeTruthy();
    expect(screen.queryByText(/raw/)).toBeNull();
  });
});


describe("runner slot settings", () => {
  const routing: RunnerRouting = { ...ROUTING, project_ids: PROJECTS.map((project) => project.id), project_capacity_limits: { prj_second: 0 }, project_ranks: { prj_known: 10 }, availability: { ...ROUTING.availability, window_slots: { "Mon-Fri 09:00-17:00": 3 } } };
  const runner = decodeFleet({ ...FLEET, runners: [{ ...RUNNER, state: "draining", host_capacity: 8, host_used: 3, routing: { ...routing, state: "draining" }, capacity_configuration: capacityFixture }] }).runners[0]!;

  it.each(["prj_known", "prj_second", null])("prunes unselected maxima when converting organization scope to projects: %s", async (selected) => {
    const save = vi.fn().mockResolvedValue(undefined);
    const organizationRunner = { ...runner, routing: { ...runner.routing!, scope: "organization" as const, project_ids: [], project_capacity_limits: { prj_known: 4, prj_second: 0 } } };
    render(<RunnersSectionView fleet={{ ...FLEET, runners: [organizationRunner] }} projects={PROJECTS} onSaveRouting={save} />);
    fireEvent.click(screen.getByRole("button", { name: "Manage Example laptop" }));
    fireEvent.change(screen.getByLabelText("Runner scope"), { target: { value: "projects" } });
    if (selected) fireEvent.click(screen.getByRole("checkbox", { name: selected === "prj_known" ? "Known project" : "Second project" }));
    fireEvent.click(screen.getByRole("button", { name: "Save runner" }));
    await waitFor(() => expect(save).toHaveBeenCalledWith(organizationRunner, {
      ...organizationRunner.routing, scope: "projects", project_ids: selected ? [selected] : [],
      project_capacity_limits: selected === "prj_known" ? { prj_known: 4 } : selected === "prj_second" ? { prj_second: 0 } : {},
    }));
  });

  it.each(["draining", "disabled"].flatMap((state) => ["total", "projects", "both"].map((setting) => ({ state, setting }))))("saves $setting capacity settings for a $state runner, reloads them, and leaves sibling settings and grants intact", async ({ state, setting }) => {
    const edited = { ...runner, state, routing: { ...runner.routing!, state } };
    let fleet: FleetResponse = { ...FLEET, runners: [edited, { ...RUNNER, id: "runner_second", display_name: "Second runner", state: "disabled" }] };
    const sibling = fleet.runners[1];
    const save = vi.fn(async (saved, next) => {
      fleet = { ...fleet, runners: fleet.runners.map((entry) => entry.id === saved.id ? { ...entry, revision: 8, routing: next, capacity_limit: next.capacity_limit } : entry) };
      rerender(view());
    });
    const view = () => <RunnersSectionView fleet={fleet} projects={PROJECTS} onSaveRouting={save} />;
    const { rerender, unmount } = render(view());
    fireEvent.click(screen.getByRole("button", { name: "Manage Example laptop" }));
    expect(screen.getByText("2 slots in use · effective maximum 6")).toBeTruthy();
    expect(screen.getByText("1 slots in use · effective maximum 0")).toBeTruthy();
    if (setting !== "projects") fireEvent.change(screen.getByLabelText("Total runner slots"), { target: { value: "8" } });
    if (setting !== "total") {
      fireEvent.change(screen.getByLabelText("Known project maximum slots"), { target: { value: "4" } });
      fireEvent.change(screen.getByLabelText("Second project maximum slots"), { target: { value: "" } });
    }
    fireEvent.change(screen.getByLabelText("Add tag"), { target: { value: "gpu" } });
    fireEvent.click(screen.getByRole("button", { name: "Save runner" }));
    await screen.findByText("Runner saved", { exact: true });
    expect(save).toHaveBeenCalledWith(edited, { ...edited.routing, capacity_limit: setting === "projects" ? 6 : 8, project_capacity_limits: setting === "total" ? { prj_second: 0 } : { prj_known: 4 }, tags: ["linux", "gpu"] });
    expect(fleet.runners[1]).toBe(sibling);
    fireEvent.click(screen.getByRole("button", { name: "Save runner" }));
    await waitFor(() => expect(save).toHaveBeenLastCalledWith(expect.objectContaining({ revision: 8 }), expect.objectContaining({ capacity_limit: setting === "projects" ? 6 : 8, project_capacity_limits: setting === "total" ? { prj_second: 0 } : { prj_known: 4 } })));
    unmount();
    render(view());
    fireEvent.click(screen.getByRole("button", { name: "Manage Example laptop" }));
    expect((screen.getByLabelText("Total runner slots") as HTMLInputElement).value).toBe(setting === "projects" ? "6" : "8");
    expect((screen.getByLabelText("Known project maximum slots") as HTMLInputElement).value).toBe(setting === "total" ? "" : "4");
    expect((screen.getByLabelText("Second project maximum slots") as HTMLInputElement).value).toBe(setting === "total" ? "0" : "");
  });

  it.each([
    ...["", "-1", "1.5", "10001", "1e2"].map((value) => ({ field: "Total runner slots", value })),
    ...["-1", "1.5", "1e2"].map((value) => ({ field: "Known project maximum slots", value })),
  ])("refuses invalid $field value '$value' without saving", async ({ field, value }) => {
    const save = vi.fn();
    render(<RunnersSectionView fleet={{ ...FLEET, runners: [runner] }} projects={PROJECTS} onSaveRouting={save} />);
    fireEvent.click(screen.getByRole("button", { name: "Manage Example laptop" }));
    fireEvent.change(screen.getByLabelText(field), { target: { value } });
    fireEvent.submit(screen.getByRole("button", { name: "Save runner" }).closest("form")!);
    expect(screen.getByRole("alert").textContent).toContain("whole numbers from 0 to 10000");
    expect(save).not.toHaveBeenCalled();
  });

  it.each(["draining", "disabled"])("accepts explicit zero without reactivating a %s runner and validates project maxima independently", async (state) => {
    const edited = { ...runner, state, routing: { ...runner.routing!, state } };
    const save = vi.fn().mockResolvedValue(undefined);
    render(<RunnersSectionView fleet={{ ...FLEET, runners: [edited] }} projects={PROJECTS} onSaveRouting={save} />);
    fireEvent.click(screen.getByRole("button", { name: "Manage Example laptop" }));
    fireEvent.change(screen.getByLabelText("Total runner slots"), { target: { value: "0" } });
    fireEvent.change(screen.getByLabelText("Known project maximum slots"), { target: { value: "10001" } });
    fireEvent.submit(screen.getByRole("button", { name: "Save runner" }).closest("form")!);
    expect(save).not.toHaveBeenCalled();
    fireEvent.change(screen.getByLabelText("Known project maximum slots"), { target: { value: "0" } });
    fireEvent.click(screen.getByRole("button", { name: "Save runner" }));
    await waitFor(() => expect(save).toHaveBeenCalledWith(edited, expect.objectContaining({ capacity_limit: 0, project_capacity_limits: { prj_known: 0, prj_second: 0 }, state })));
  });

  it("retains drafts when a background refresh changes the revision and requires review", async () => {
    const save = vi.fn();
    const view = (revision: number) => <RunnersSectionView fleet={{ ...FLEET, runners: [{ ...runner, revision }] }} projects={PROJECTS} onSaveRouting={save} />;
    const { rerender } = render(view(7));
    fireEvent.click(screen.getByRole("button", { name: "Manage Example laptop" }));
    fireEvent.change(screen.getByLabelText("Known project maximum slots"), { target: { value: "4" } });
    rerender(view(8));
    expect((screen.getByLabelText("Known project maximum slots") as HTMLInputElement).value).toBe("4");
    fireEvent.click(screen.getByRole("button", { name: "Save runner" }));
    expect(save).not.toHaveBeenCalled();
    fireEvent.click(screen.getByRole("button", { name: "Review latest settings" }));
    expect((screen.getByLabelText("Known project maximum slots") as HTMLInputElement).value).toBe("");
  });

  it.each([false, true])("shows named scoped read-only maxima for organization scope %s", async (organization) => {
    const scoped = { ...runner, editable: false, routing: { ...routing, scope: organization ? "organization" as const : "projects" as const }, capacity_configuration: { ...runner.capacity_configuration!, projects: { ...runner.capacity_configuration!.projects, hidden: { desired: 9, applied: 9, effective: 6, used: 1 } } } };
    const { rerender } = render(<RunnersSectionView fleet={{ ...FLEET, runners: [scoped] }} projects={PROJECTS} onSaveRouting={vi.fn()} />);
    fireEvent.click(screen.getByRole("button", { name: "Manage Example laptop" }));
    const sheet = screen.getByRole("article");
    expect(within(sheet).getByText("Known project maximum slots: Inherited total")).toBeTruthy();
    expect(within(sheet).getByText("Second project maximum slots: 0")).toBeTruthy();
    expect(sheet.querySelectorAll("input,select,textarea")).toHaveLength(0);
    expect(sheet.textContent).not.toContain("hidden");
    rerender(<RunnersSectionView fleet={{ ...FLEET, runners: [{ ...scoped, routing: undefined }] }} projects={PROJECTS} onSaveRouting={vi.fn()} />);
    expect(within(sheet).getByText("Project access is not reported.")).toBeTruthy();
    expect(sheet.textContent).not.toContain("Known project maximum slots:");
    expect(sheet.textContent).not.toContain("Second project maximum slots:");
    rerender(<RunnersSectionView fleet={{ ...FLEET, runners: [scoped] }} projects={PROJECTS} onSaveRouting={vi.fn()} />);
    expect(within(sheet).getByText("Known project maximum slots: Inherited total")).toBeTruthy();
    expect(within(sheet).getByText("Second project maximum slots: 0")).toBeTruthy();
    rerender(<RunnersSectionView fleet={{ ...FLEET, runners: [{ ...scoped, revision: 8, routing: { ...scoped.routing, capacity_limit: 8, project_capacity_limits: { prj_known: 4 } } }] }} projects={PROJECTS} onSaveRouting={vi.fn()} />);
    expect(within(sheet).getByText("Total runner slots: 8")).toBeTruthy();
    expect(within(sheet).getByText("Known project maximum slots: 4")).toBeTruthy();
    expect(within(sheet).getByText("Second project maximum slots: Inherited total")).toBeTruthy();
    const save = vi.fn().mockResolvedValue(undefined);
    const writable = { ...scoped, editable: true, revision: 9, routing: { ...scoped.routing, capacity_limit: 8, project_capacity_limits: { prj_known: 4 } } };
    rerender(<RunnersSectionView fleet={{ ...FLEET, runners: [{ ...writable, routing: undefined }] }} projects={PROJECTS} onSaveRouting={save} />);
    expect(within(sheet).getByText("Project access is not reported.")).toBeTruthy();
    rerender(<RunnersSectionView fleet={{ ...FLEET, runners: [writable] }} projects={PROJECTS} onSaveRouting={save} />);
    expect((screen.getByLabelText("Total runner slots") as HTMLInputElement).value).toBe("8");
    expect((screen.getByLabelText("Known project maximum slots") as HTMLInputElement).value).toBe("4");
    fireEvent.click(screen.getByRole("button", { name: "Save runner" }));
    await waitFor(() => expect(save).toHaveBeenCalledWith(writable, writable.routing));
  });

  it.each([null, 3])("never treats a requested increase as effective with evidence %s", (effective) => {
    const capacity = { ...capacityFixture, desired: 8, effective, status: "partially_applied", limits: [...capacityFixture.limits, { owner: "provider:codex", limit: 3, constraint: "Unmanaged provider ceiling" }] };
    render(<RunnersSectionView fleet={decodeFleet({ ...FLEET, runners: [{ ...runner, capacity_configuration: capacity }] })} projects={PROJECTS} />);
    const row = within(screen.getByTestId("host-card"));
    expect(row.getByText("Requested total: 8 slots")).toBeTruthy();
    expect(row.getByText(new RegExp(`Effective total: ${effective ?? "unknown"}.*Pending or constrained`))).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Manage Example laptop" }));
    expect(within(screen.getByRole("article")).getByText(/Unmanaged provider ceiling/)).toBeTruthy();
    expect(row.queryByText("Effective total: 8 slots")).toBeNull();
  });

  it("sends only the name and revision for a name-only routing update", async () => {
    const fetch = vi.fn(async () => new Response("{}", { status: 200 }));
    const api = makeAccountApi({ origin: "https://hub.test", apiBase: "/api/v2/organizations/org_test", csrfToken: "test", fetch });
    await api.setRunnerRouting({ runner: runner.id, revision: 7, displayName: "Build host" });
    expect(fetch).toHaveBeenCalledOnce();
    const [url, request] = fetch.mock.calls[0]! as unknown as [string, RequestInit];
    expect(url).toBe(`https://hub.test/api/v2/organizations/org_test/runners/${runner.id}/routing`);
    expect(request.method).toBe("PUT");
    expect(JSON.parse(request.body as string)).toEqual({ expected_revision: 7, display_name: "Build host" });
  });

  it("sends maxima and total to routing with revision and idempotency, preserving unrelated settings", async () => {
    const fetch = vi.fn(async () => new Response("{}", { status: 200 }));
    const api = makeAccountApi({ origin: "https://hub.test", apiBase: "/api/v2/organizations/org_test", csrfToken: "test", fetch });
    await api.setRunnerRouting({ runner: runner.id, revision: 7, displayName: runner.display_name, tags: routing.tags, state: "draining", capacityLimit: 8, projectIds: routing.project_ids, projectCapacityLimits: { prj_known: 4, prj_second: 0 }, projectRanks: routing.project_ranks, availability: routing.availability, isolationTier: routing.isolation_tier, hostServices: routing.host_services });
    expect(fetch).toHaveBeenCalledOnce();
    const [url, request] = fetch.mock.calls[0]! as unknown as [string, RequestInit];
    expect(url).toBe(`https://hub.test/api/v2/organizations/org_test/runners/${runner.id}/routing`);
    expect(request.method).toBe("PUT");
    expect(JSON.parse(request.body as string)).toEqual({ expected_revision: 7, display_name: runner.display_name, tags: routing.tags, state: "draining", capacity_limit: 8, project_ids: routing.project_ids, project_capacity_limits: { prj_known: 4, prj_second: 0 }, project_ranks: routing.project_ranks, availability: routing.availability, isolation_tier: routing.isolation_tier, host_services: routing.host_services, idempotency_key: expect.any(String) });
  });
});

describe("Antigravity isolated home configuration", () => {
  it.each([
    ["/srv/example-agy-home", { version: "v0.225.0" }, "detent hub runner login antigravity --switch"],
    ["/srv/example-agy-home", { backendId: "agy-work", version: "0.225.0" }, "detent hub runner login agy-work --switch"],
    ["/srv/example-agy-home", { backendId: "my 'agy' backend", version: "dev" }, "detent hub runner login 'my '\\''agy'\\'' backend' --switch"],
    ["/srv/example-agy-home", { version: "v0.224.5" }, "AGY_CLI_FORCE_FILE_TOKEN_STORAGE=1 HOME=/srv/example-agy-home agy"],
    ["/Users/example user/agy home", { version: "0.224.0" }, "AGY_CLI_FORCE_FILE_TOKEN_STORAGE=1 HOME='/Users/example user/agy home' agy"],
    ["/srv/it's-agy", { version: "v0.9.0" }, "AGY_CLI_FORCE_FILE_TOKEN_STORAGE=1 HOME='/srv/it'\\''s-agy' agy"],
    ["", { version: "v0.225.0" }, ""],
    ["   ", { version: "v0.225.0" }, ""],
  ])("formats switch-account command for %j (%j)", (home, options, expected) => {
    expect(antigravitySwitchAccountCommand(home, options)).toBe(expected);
  });

  it("shows Antigravity isolated home path and copies detent hub runner login switch command for current runners", async () => {
    const writeText = vi.fn().mockResolvedValue(undefined);
    vi.stubGlobal("navigator", { clipboard: { writeText } });
    const home = "/srv/example-agy-home";
    const decoded = decodeFleet({
      ...FLEET,
      runners: [{
        ...RUNNER,
        version: "v0.225.0",
        antigravity_home: home,
        provider_capacity: [
          ...RUNNER.provider_capacity,
          {
            provider: "antigravity",
            backend: "agy-work",
            account_alias: "work@example.com",
            models: ["gemini-4-neon-medium"],
            max_concurrent: 2,
            availability: "available",
            observed_at: "2026-09-10T12:04:31Z",
            used: 0,
            state: "ready",
            reason: "",
          },
        ],
      }],
    });
    render(<RunnersSectionView fleet={decoded} projects={PROJECTS} now={NOW} />);
    fireEvent.click(screen.getByRole("button", { name: `Manage ${RUNNER.display_name}` }));

    const detail = within(screen.getByRole("article"));
    expect(detail.getByText("Antigravity isolated home")).toBeTruthy();
    expect(detail.getByText(home)).toBeTruthy();
    const expectedCommand = "detent hub runner login agy-work --switch";
    expect(detail.getByText(expectedCommand)).toBeTruthy();

    fireEvent.click(detail.getByRole("button", { name: "Copy switch-account command" }));
    await waitFor(() => expect(writeText).toHaveBeenCalledWith(expectedCommand));
    expect(detail.getByRole("button", { name: "Copy switch-account command" }).textContent).toBe("Copied");
  });

  it("keeps legacy Antigravity switch-account command for runners older than 0.225.0", async () => {
    const writeText = vi.fn().mockResolvedValue(undefined);
    vi.stubGlobal("navigator", { clipboard: { writeText } });
    const home = "/srv/example-agy-home";
    const decoded = decodeFleet({ ...FLEET, runners: [{ ...RUNNER, version: "v0.224.0", antigravity_home: home }] });
    render(<RunnersSectionView fleet={decoded} projects={PROJECTS} now={NOW} />);
    fireEvent.click(screen.getByRole("button", { name: `Manage ${RUNNER.display_name}` }));

    const detail = within(screen.getByRole("article"));
    const expectedCommand = `AGY_CLI_FORCE_FILE_TOKEN_STORAGE=1 HOME=${home} agy`;
    expect(detail.getByText(expectedCommand)).toBeTruthy();

    fireEvent.click(detail.getByRole("button", { name: "Copy switch-account command" }));
    await waitFor(() => expect(writeText).toHaveBeenCalledWith(expectedCommand));
    expect(detail.getByRole("button", { name: "Copy switch-account command" }).textContent).toBe("Copied");
  });

  it("omits Antigravity isolated home section when unset", () => {
    const decoded = decodeFleet({ ...FLEET, runners: [RUNNER] });
    render(<RunnersSectionView fleet={decoded} projects={PROJECTS} now={NOW} />);
    fireEvent.click(screen.getByRole("button", { name: `Manage ${RUNNER.display_name}` }));
    const detail = within(screen.getByRole("article"));
    expect(detail.queryByText("Antigravity isolated home")).toBeNull();
    expect(detail.queryByRole("button", { name: /Antigravity switch-account command/ })).toBeNull();
  });

  it("renders missing tools and incompatible OS details with copyable OS-matched install commands in Fleet Manage", async () => {
    const writeText = vi.fn().mockResolvedValue(undefined);
    vi.stubGlobal("navigator", { clipboard: { writeText } });
    const runnerWithRequirements = {
      ...RUNNER,
      health: "needs_attention",
      os: "darwin",
      architecture: "arm64",
      problems: [
        {
          code: "tool_missing",
          project_id: "prj_known",
          subject: "initdb",
          check: "requirements",
          message: "missing required tool initdb",
          fix_hint: "Install initdb on this darwin runner.",
          fix_command: "brew install postgresql@18",
          first_seen: "2026-09-10T12:00:00Z",
        },
        {
          code: "platform_incompatible",
          project_id: "prj_second",
          subject: "platform",
          check: "os/arch",
          message: "unsupported platform darwin/arm64: requires linux/amd64",
          fix_hint: "Remove this project from this darwin/arm64 runner.",
          first_seen: "2026-09-10T12:00:00Z",
        },
      ],
    };
    const decoded = decodeFleet({ ...FLEET, runners: [runnerWithRequirements] });
    render(<RunnersSectionView fleet={decoded} projects={PROJECTS} now={NOW} />);
    fireEvent.click(screen.getByRole("button", { name: `Manage ${RUNNER.display_name}` }));

    const detail = within(screen.getByRole("article"));
    expect(detail.getByText("Missing required tool")).toBeTruthy();
    expect(detail.getByText("initdb · Known project")).toBeTruthy();
    expect(detail.getByText("missing required tool initdb")).toBeTruthy();
    expect(detail.getByText("brew install postgresql@18")).toBeTruthy();

    fireEvent.click(detail.getByRole("button", { name: "Copy install command for initdb" }));
    await waitFor(() => expect(writeText).toHaveBeenCalledWith("brew install postgresql@18"));

    expect(detail.getByText("Incompatible OS or architecture")).toBeTruthy();
    expect(detail.getByText("unsupported platform darwin/arm64: requires linux/amd64")).toBeTruthy();
  });
});

describe("Sprite setup and attention commands", () => {
  const spriteAlpha = {
    ...RUNNER,
    id: "runner_sprite_alpha",
    display_name: "sprite-alpha",
    hostname: "sprite-alpha",
    health: "needs_attention",
    sprite: { name: "sprite-alpha", organization: "example-org-one", status: "running", can_wake: true, wake_failed: false },
    project_checkouts: {
      prj_known: { status: "missing", message: "Cannot clone https://github.com/example-org/example-project.git", fix_command: "gh auth login" },
    },
    problems: [
      { code: "backend_missing", subject: "codex", check: "provider sign-in", message: "not signed in", fix_command: "codex login --device-auth", fix_hint: "Sign in on this runner.", first_seen: "2026-10-31T20:00:00Z" },
      { code: "settings_invalid", check: "commit_signing", message: "Commit signing unavailable; runner commits are unsigned.", fix_hint: "Restore a signing key usable without pinentry; startup-unavailable signing requires a runner restart.", first_seen: "2026-10-31T20:00:00Z" },
    ],
  };

  const spriteBeta = {
    ...RUNNER,
    id: "runner_sprite_beta",
    display_name: "sprite-beta",
    hostname: "sprite-beta",
    health: "needs_attention",
    sprite: { name: "sprite-beta", organization: "example-org-two", status: "running", can_wake: true, wake_failed: false },
    problems: [
      { code: "backend_missing", subject: "claude", check: "provider sign-in", message: "not signed in", fix_command: "claude auth login", fix_hint: "Sign in on this runner.", first_seen: "2026-10-31T20:00:00Z" },
      { code: "backend_missing", subject: "antigravity", check: "provider sign-in", message: "not signed in", fix_command: "HOME=/var/tmp/detent-agy-home agy", fix_hint: "Run this command to sign in.", first_seen: "2026-10-31T20:00:00Z" },
    ],
  };

  const spriteGamma = {
    ...RUNNER,
    id: "runner_sprite_gamma",
    display_name: "sprite-gamma",
    hostname: "sprite-gamma",
    health: "needs_attention",
    sprite: { name: "sprite-gamma", status: "running", can_wake: true, wake_failed: false },
    problems: [
      { code: "backend_missing", subject: "claude", check: "provider sign-in", message: "not signed in", fix_command: "claude auth login", fix_hint: "Sign in on this runner.", first_seen: "2026-10-31T20:00:00Z" },
    ],
  };

  it("opens the Needs attention badge disclosure on HostCard with scoped Mac and Sprite commands for two organizations and withholds console copy when organization is unresolved", async () => {
    render(<RunnersList fleet={{ ...FLEET, runners: [spriteAlpha, spriteBeta, spriteGamma] }} projects={PROJECTS} onOpenRunner={vi.fn()} />);
    const cards = screen.getAllByTestId("host-card");
    expect(cards).toHaveLength(3);
    expect(screen.queryByText("sprite console -o example-org-one -s sprite-alpha")).toBeNull();

    fireEvent.click(within(cards[0]!).getByRole("button", { name: "Needs attention commands for sprite-alpha" }));
    const alphaActions = await screen.findByTestId("sprite-setup-actions");
    expect(within(alphaActions).getByText("Run on your Mac")).toBeTruthy();
    expect(within(alphaActions).getByText("Run inside the Sprite")).toBeTruthy();
    expect(within(alphaActions).getByText("sprite console -o example-org-one -s sprite-alpha")).toBeTruthy();
    expect(within(alphaActions).getByText("codex login --device-auth")).toBeTruthy();
    expect(within(alphaActions).getByText("gh auth login --hostname github.com --git-protocol https")).toBeTruthy();
    expect(within(alphaActions).getByText("gh auth setup-git")).toBeTruthy();
    const alphaSigning = within(alphaActions).getByTestId("sprite-commit-signing-guidance");
    expect(alphaSigning).toBeTruthy();
    expect(within(alphaSigning).getByText("detent hub runner setup-signing")).toBeTruthy();
    expect(alphaActions.textContent).not.toContain("SPRITE_ORG");

    fireEvent.click(within(cards[1]!).getByRole("button", { name: "Needs attention commands for sprite-beta" }));
    const betaActions = await screen.findByTestId("sprite-setup-actions");
    expect(within(betaActions).getByText("sprite console -o example-org-two -s sprite-beta")).toBeTruthy();
    expect(within(betaActions).getByText("claude auth login")).toBeTruthy();
    expect(within(betaActions).getByText("HOME=/var/tmp/detent-agy-home agy")).toBeTruthy();
    expect(within(betaActions).queryByText("codex login --device-auth")).toBeNull();
    expect(within(betaActions).queryByText("gh auth setup-git")).toBeNull();
    expect(within(betaActions).queryByTestId("sprite-commit-signing-guidance")).toBeNull();

    fireEvent.click(within(cards[2]!).getByRole("button", { name: "Needs attention commands for sprite-gamma" }));
    const gammaActions = await screen.findByTestId("sprite-setup-actions");
    expect(within(gammaActions).getByTestId("sprite-console-org-unresolved")).toBeTruthy();
    expect(within(gammaActions).queryByRole("button", { name: /console command for sprite-gamma/ })).toBeNull();
    expect(gammaActions.textContent).not.toContain("SPRITE_ORG");
    expect(gammaActions.textContent).not.toContain("sprite console");
    expect(within(gammaActions).getByText("claude auth login")).toBeTruthy();
  });

  it("removes obsolete actions across readiness transitions and distinguishes missing credentials from missing executables", () => {
    const { rerender } = render(<RunnerDetailPage runner={spriteAlpha} projects={PROJECTS} editable={false} onClose={vi.fn()} />);
    const freshActions = within(screen.getByTestId("sprite-setup-actions"));
    expect(freshActions.getByText("sprite console -o example-org-one -s sprite-alpha")).toBeTruthy();
    expect(freshActions.getByText("codex login --device-auth")).toBeTruthy();
    expect(freshActions.getByText("gh auth login --hostname github.com --git-protocol https")).toBeTruthy();
    expect(freshActions.getByText("gh auth setup-git")).toBeTruthy();
    expect(freshActions.getByTestId("sprite-commit-signing-guidance")).toBeTruthy();

    const readyCheckouts = { prj_known: { status: "ready" as const } };

    // Partial sign-in: GitHub checkout ready, Codex still pending.
    const partial = { ...spriteAlpha, project_checkouts: readyCheckouts, problems: [spriteAlpha.problems[0]!] };
    rerender(<RunnerDetailPage runner={partial} projects={PROJECTS} editable={false} onClose={vi.fn()} />);
    const partialActions = within(screen.getByTestId("sprite-setup-actions"));
    expect(partialActions.getByText("codex login --device-auth")).toBeTruthy();
    expect(partialActions.queryByText("gh auth login --hostname github.com --git-protocol https")).toBeNull();
    expect(partialActions.queryByText("gh auth setup-git")).toBeNull();
    expect(partialActions.queryByTestId("sprite-commit-signing-guidance")).toBeNull();

    // Signing-only failure: Codex & GitHub cleared, only commit_signing remains.
    const signingOnly = { ...spriteAlpha, project_checkouts: readyCheckouts, problems: [spriteAlpha.problems[1]!] };
    rerender(<RunnerDetailPage runner={signingOnly} projects={PROJECTS} editable={false} onClose={vi.fn()} />);
    const signingActions = within(screen.getByTestId("sprite-setup-actions"));
    expect(signingActions.getByText("sprite console -o example-org-one -s sprite-alpha")).toBeTruthy();
    expect(signingActions.queryByText("codex login --device-auth")).toBeNull();
    expect(signingActions.queryByText("gh auth login --hostname github.com --git-protocol https")).toBeNull();
    expect(signingActions.queryByText("gh auth setup-git")).toBeNull();
    const signingGuidance = signingActions.getByTestId("sprite-commit-signing-guidance");
    expect(within(signingGuidance).getByText("detent hub runner setup-signing")).toBeTruthy();
    expect(signingGuidance.textContent).not.toContain("ssh-keygen");
    expect(signingGuidance.textContent).not.toContain("gh ssh-key add");
    expect(signingGuidance.textContent).not.toContain("PRIVATE KEY");

    // Missing executable vs missing credentials distinction.
    const missingCli = {
      ...spriteAlpha,
      project_checkouts: readyCheckouts,
      problems: [{ code: "backend_missing", subject: "codex", check: "codex --version", message: "A configured agent backend is unavailable.", fix_command: "npm install -g @openai/codex", fix_hint: "Install Codex CLI.", first_seen: "2026-10-31T20:00:00Z" }],
    };
    rerender(<RunnerDetailPage runner={missingCli} projects={PROJECTS} editable={false} onClose={vi.fn()} />);
    expect(screen.getByText("Provider CLI missing")).toBeTruthy();
    const missingCliActions = within(screen.getByTestId("sprite-setup-actions"));
    expect(missingCliActions.getByText(/Executable missing on this Sprite/)).toBeTruthy();
    expect(missingCliActions.getByText("npm install -g @openai/codex")).toBeTruthy();

    // Missing sandbox/host prerequisite preserves the prerequisite diagnosis instead of claiming the provider CLI is missing.
    const missingPrerequisite = {
      ...spriteAlpha,
      project_checkouts: readyCheckouts,
      problems: [{ code: "backend_missing", subject: "native/codex/sandbox", check: "isolation sandbox", message: "The backend prerequisite bubblewrap (bwrap) is missing from PATH.", fix_command: "sudo apt-get install bubblewrap socat", fix_hint: "Install bubblewrap and ensure bwrap is on the runner's PATH.", first_seen: "2026-10-31T20:00:00Z" }],
    };
    rerender(<RunnerDetailPage runner={missingPrerequisite} projects={PROJECTS} editable={false} onClose={vi.fn()} />);
    expect(screen.getByText("Backend prerequisite missing")).toBeTruthy();
    expect(screen.queryByText("Provider CLI missing")).toBeNull();
    const missingPrereqActions = within(screen.getByTestId("sprite-setup-actions"));
    expect(missingPrereqActions.getByText("Backend prerequisite missing (native/codex/sandbox)")).toBeTruthy();
    expect(missingPrereqActions.getByText("The backend prerequisite bubblewrap (bwrap) is missing from PATH.")).toBeTruthy();
    expect(missingPrereqActions.getByText("sudo apt-get install bubblewrap socat")).toBeTruthy();
    expect(missingPrereqActions.queryByText(/Provider CLI missing/)).toBeNull();
    expect(missingPrereqActions.queryByText(/Executable missing on this Sprite/)).toBeNull();

    // All readiness checks cleared: setup commands disappear.
    const ready = { ...spriteAlpha, health: "healthy", project_checkouts: readyCheckouts, problems: [] };
    rerender(<RunnerDetailPage runner={ready} projects={PROJECTS} editable={false} onClose={vi.fn()} />);
    expect(screen.queryByTestId("sprite-setup-actions")).toBeNull();
    expect(screen.queryByText(/sprite console/)).toBeNull();
  });

  it("reuses authorized pool member waiting_for steps on HostCard and RunnerDetailPage when aggregate provider readiness fails without individual backend problems, then clears them when ready", async () => {
    const aggregateClaudeRunner = {
      ...RUNNER,
      id: "runner_sprite_claude_aggregate",
      display_name: "sprite-claude",
      hostname: "sprite-claude",
      health: "healthy",
      connection_health: "online",
      sprite: { name: "sprite-claude", organization: "example-org-two", status: "running", can_wake: true, wake_failed: false },
      project_checkouts: { prj_known: { status: "ready" as const } },
      problems: [],
    };
    const pendingMember: SpritePoolMember = {
      name: "sprite-claude",
      organization: "example-org-two",
      allocation_project_id: "prj_known",
      state: "enrolled",
      bootstrap_log: "",
      runner_id: aggregateClaudeRunner.id,
      idle_since: "2026-10-31T20:00:00Z",
      status: "awaiting_login",
      waiting_for: [{ check: "provider", command: "claude auth login" }],
    };
    const readyMember: SpritePoolMember = {
      ...pendingMember,
      status: "ready",
      waiting_for: [],
    };

    const listView = render(
      <RunnersList
        fleet={{ ...FLEET, runners: [aggregateClaudeRunner] }}
        projects={PROJECTS}
        spritePoolMembers={[pendingMember]}
        onOpenRunner={vi.fn()}
      />,
    );
    const card = screen.getByTestId("host-card");
    const trigger = within(card).getByRole("button", { name: "Needs attention commands for sprite-claude" });
    expect(trigger.textContent).toContain("Awaiting login");
    fireEvent.click(trigger);
    const listActions = await screen.findByTestId("sprite-setup-actions");
    expect(within(listActions).getByText("Run on your Mac")).toBeTruthy();
    expect(within(listActions).getByText("Run inside the Sprite")).toBeTruthy();
    expect(within(listActions).getByText("sprite console -o example-org-two -s sprite-claude")).toBeTruthy();
    expect(within(listActions).getByText("claude auth login")).toBeTruthy();
    expect(within(listActions).queryByText("gh auth setup-git")).toBeNull();
    expect(within(listActions).queryByTestId("sprite-commit-signing-guidance")).toBeNull();

    listView.rerender(
      <RunnersList
        fleet={{ ...FLEET, runners: [aggregateClaudeRunner] }}
        projects={PROJECTS}
        spritePoolMembers={[readyMember]}
        onOpenRunner={vi.fn()}
      />,
    );
    expect(within(screen.getByTestId("host-card")).queryByRole("button", { name: "Needs attention commands for sprite-claude" })).toBeNull();
    expect(screen.queryByTestId("sprite-setup-actions")).toBeNull();
    listView.unmount();

    const detailView = render(
      <RunnerDetailPage
        runner={aggregateClaudeRunner}
        spriteMember={pendingMember}
        projects={PROJECTS}
        editable={false}
        onClose={vi.fn()}
      />,
    );
    const detailActions = within(screen.getByTestId("sprite-setup-actions"));
    expect(detailActions.getByText("Run on your Mac")).toBeTruthy();
    expect(detailActions.getByText("Run inside the Sprite")).toBeTruthy();
    expect(detailActions.getByText("sprite console -o example-org-two -s sprite-claude")).toBeTruthy();
    expect(detailActions.getByText("claude auth login")).toBeTruthy();
    expect(detailActions.queryByText("gh auth setup-git")).toBeNull();
    expect(detailActions.queryByTestId("sprite-commit-signing-guidance")).toBeNull();

    detailView.rerender(
      <RunnerDetailPage
        runner={aggregateClaudeRunner}
        spriteMember={readyMember}
        projects={PROJECTS}
        editable={false}
        onClose={vi.fn()}
      />,
    );
    expect(screen.queryByTestId("sprite-setup-actions")).toBeNull();
    expect(screen.queryByText(/sprite console/)).toBeNull();
  });

  it("reconciles stale runner provider, checkout and signing state against refreshed member readiness on both HostCard and RunnerDetailPage", async () => {
    const mixedReadinessRunner = {
      ...RUNNER,
      id: "runner_sprite_mixed_readiness",
      display_name: "sprite-mixed",
      hostname: "sprite-mixed",
      health: "needs_attention",
      connection_health: "online",
      sprite: { name: "sprite-mixed", organization: "example-org-one", status: "running", can_wake: true, wake_failed: false },
      project_checkouts: {
        prj_known: { status: "missing" as const, message: "Cannot clone https://github.com/example-org/example-project.git", fix_command: "gh auth login" },
      },
      problems: [
        { code: "backend_missing", project_id: "prj_known", subject: "codex", check: "provider sign-in", message: "not signed in", fix_command: "codex login --device-auth", fix_hint: "Sign in on this runner.", first_seen: "2026-10-31T20:00:00Z" },
        { code: "settings_invalid", project_id: "prj_known", check: "commit_signing", message: "Commit signing unavailable; runner commits are unsigned.", fix_hint: "Restore a signing key usable without pinentry; startup-unavailable signing requires a runner restart.", first_seen: "2026-10-31T20:00:00Z" },
      ],
    };
    const claudeOnlyPendingMember: SpritePoolMember = {
      name: "sprite-mixed",
      organization: "example-org-one",
      allocation_project_id: "prj_known",
      state: "enrolled",
      bootstrap_log: "",
      runner_id: mixedReadinessRunner.id,
      idle_since: "2026-10-31T20:00:00Z",
      status: "awaiting_login",
      waiting_for: [{ check: "provider", command: "claude auth login" }],
    };
    const signingOnlyMember: SpritePoolMember = {
      ...claudeOnlyPendingMember,
      status: "awaiting_setup",
      waiting_for: [{ check: "commit_signing", command: "" }],
    };
    const readyMember: SpritePoolMember = {
      ...claudeOnlyPendingMember,
      status: "ready",
      waiting_for: [],
    };

    const listView = render(
      <RunnersList
        fleet={{ ...FLEET, runners: [mixedReadinessRunner] }}
        projects={PROJECTS}
        spritePoolMembers={[claudeOnlyPendingMember]}
        onOpenRunner={vi.fn()}
      />,
    );
    const card = screen.getByTestId("host-card");
    fireEvent.click(within(card).getByRole("button", { name: "Needs attention commands for sprite-mixed" }));
    const listActions = await screen.findByTestId("sprite-setup-actions");
    expect(within(listActions).getByText("sprite console -o example-org-one -s sprite-mixed")).toBeTruthy();
    expect(within(listActions).getByText("claude auth login")).toBeTruthy();
    expect(screen.queryByText("codex login --device-auth")).toBeNull();
    expect(screen.queryByText("gh auth login --hostname github.com --git-protocol https")).toBeNull();
    expect(screen.queryByText("gh auth setup-git")).toBeNull();
    expect(screen.queryByTestId("sprite-commit-signing-guidance")).toBeNull();

    // Signing-only member clears earlier failed checkout and Codex login on HostCard.
    listView.rerender(
      <RunnersList
        fleet={{ ...FLEET, runners: [mixedReadinessRunner] }}
        projects={PROJECTS}
        spritePoolMembers={[signingOnlyMember]}
        onOpenRunner={vi.fn()}
      />,
    );
    const signingCard = screen.getByTestId("host-card");
    expect(within(signingCard).getByText("Awaiting setup")).toBeTruthy();
    expect(within(signingCard).getByText("Commit signing unavailable")).toBeTruthy();
    expect(within(signingCard).queryByText("Awaiting login")).toBeNull();
    expect(within(signingCard).queryByText("Provider sign-in needed")).toBeNull();
    const signingListActions = screen.getByTestId("sprite-setup-actions");
    expect(within(signingListActions).getByText("sprite console -o example-org-one -s sprite-mixed")).toBeTruthy();
    expect(within(signingListActions).getByTestId("sprite-commit-signing-guidance")).toBeTruthy();
    expect(within(signingListActions).queryByText("codex login --device-auth")).toBeNull();
    expect(within(signingListActions).queryByText("claude auth login")).toBeNull();
    expect(within(signingListActions).queryByText("gh auth login --hostname github.com --git-protocol https")).toBeNull();
    expect(within(signingListActions).queryByText("gh auth setup-git")).toBeNull();

    // Ready member clears all setup actions, signing problem, and stale warning badge/reason on HostCard.
    listView.rerender(
      <RunnersList
        fleet={{ ...FLEET, runners: [mixedReadinessRunner] }}
        projects={PROJECTS}
        spritePoolMembers={[readyMember]}
        onOpenRunner={vi.fn()}
      />,
    );
    const readyCard = screen.getByTestId("host-card");
    expect(within(readyCard).queryByRole("button", { name: "Needs attention commands for sprite-mixed" })).toBeNull();
    expect(within(readyCard).getByText("Online")).toBeTruthy();
    expect(within(readyCard).queryByText("Awaiting login")).toBeNull();
    expect(within(readyCard).queryByText("Awaiting setup")).toBeNull();
    expect(within(readyCard).queryByText("Needs attention")).toBeNull();
    expect(within(readyCard).queryByText("Provider sign-in needed")).toBeNull();
    expect(within(readyCard).queryByText("Commit signing unavailable")).toBeNull();
    expect(screen.queryByTestId("sprite-setup-actions")).toBeNull();
    expect(screen.queryByText("codex login --device-auth")).toBeNull();
    listView.unmount();

    const detailView = render(
      <RunnerDetailPage
        runner={mixedReadinessRunner}
        spriteMember={claudeOnlyPendingMember}
        projects={PROJECTS}
        editable={false}
        onClose={vi.fn()}
      />,
    );
    const detailActions = within(screen.getByTestId("sprite-setup-actions"));
    expect(detailActions.getByText("sprite console -o example-org-one -s sprite-mixed")).toBeTruthy();
    expect(detailActions.getByText("claude auth login")).toBeTruthy();
    expect(screen.queryByText("codex login --device-auth")).toBeNull();
    expect(screen.queryByText("gh auth login --hostname github.com --git-protocol https")).toBeNull();
    expect(screen.queryByText("gh auth setup-git")).toBeNull();
    expect(screen.queryByText("gh auth login")).toBeNull();
    const claudePendingProjects = within(screen.getByRole("region", { name: "Allowed projects" }));
    expect(claudePendingProjects.getByText("Checkout unavailable")).toBeTruthy();
    expect(claudePendingProjects.queryByText("Checkout ready")).toBeNull();
    expect(screen.queryByTestId("sprite-commit-signing-guidance")).toBeNull();

    // Signing-only member removes obsolete login commands while preserving current project checkout status.
    detailView.rerender(
      <RunnerDetailPage
        runner={mixedReadinessRunner}
        spriteMember={signingOnlyMember}
        projects={PROJECTS}
        editable={false}
        onClose={vi.fn()}
      />,
    );
    const signingDetailActions = within(screen.getByTestId("sprite-setup-actions"));
    expect(signingDetailActions.getByText("sprite console -o example-org-one -s sprite-mixed")).toBeTruthy();
    expect(signingDetailActions.getByTestId("sprite-commit-signing-guidance")).toBeTruthy();
    expect(signingDetailActions.queryByText("codex login --device-auth")).toBeNull();
    expect(signingDetailActions.queryByText("claude auth login")).toBeNull();
    expect(signingDetailActions.queryByText("gh auth login --hostname github.com --git-protocol https")).toBeNull();
    expect(signingDetailActions.queryByText("gh auth setup-git")).toBeNull();
    expect(screen.queryByText("gh auth login")).toBeNull();
    const signingPendingProjects = within(screen.getByRole("region", { name: "Allowed projects" }));
    expect(signingPendingProjects.getByText("Checkout unavailable")).toBeTruthy();
    expect(signingPendingProjects.queryByText("Checkout ready")).toBeNull();

    // Once the fleet reports a ready project checkout alongside signing-only setup, Allowed projects shows Checkout ready.
    detailView.rerender(
      <RunnerDetailPage
        runner={{
          ...mixedReadinessRunner,
          project_checkouts: { prj_known: { status: "ready" } },
        }}
        spriteMember={signingOnlyMember}
        projects={PROJECTS}
        editable={false}
        onClose={vi.fn()}
      />,
    );
    expect(within(screen.getByRole("region", { name: "Allowed projects" })).getByText("Checkout ready")).toBeTruthy();
    expect(screen.queryByText("gh auth login")).toBeNull();

    // Ready member clears all setup actions and retained signing/provider problems on RunnerDetailPage.
    detailView.rerender(
      <RunnerDetailPage
        runner={mixedReadinessRunner}
        spriteMember={readyMember}
        projects={PROJECTS}
        editable={false}
        onClose={vi.fn()}
      />,
    );
    expect(screen.queryByTestId("sprite-setup-actions")).toBeNull();
    expect(screen.queryByTestId("sprite-commit-signing-guidance")).toBeNull();
    expect(screen.queryByText("claude auth login")).toBeNull();
    expect(screen.queryByText("codex login --device-auth")).toBeNull();
    expect(screen.queryByText("gh auth login --hostname github.com --git-protocol https")).toBeNull();
    expect(screen.queryByText("gh auth setup-git")).toBeNull();
    expect(screen.queryByText("gh auth login")).toBeNull();
    expect(screen.queryByText("Checkout unavailable")).toBeNull();
    expect(within(screen.getByRole("region", { name: "Allowed projects" })).getByText("Checkout ready")).toBeTruthy();
    expect(screen.queryByText("Commit signing unavailable")).toBeNull();
    expect(screen.queryByText("Provider sign-in needed")).toBeNull();

    // Authentication failure followed by a checkout timeout: GitHub login disappears while the project stays unavailable.
    const githubPendingMember: SpritePoolMember = {
      ...claudeOnlyPendingMember,
      status: "awaiting_login",
      waiting_for: [{ check: "github", command: "gh auth login --hostname github.com --git-protocol https" }],
    };
    detailView.rerender(
      <RunnerDetailPage
        runner={mixedReadinessRunner}
        spriteMember={githubPendingMember}
        projects={PROJECTS}
        editable={false}
        onClose={vi.fn()}
      />,
    );
    const githubPendingProjects = within(screen.getByRole("region", { name: "Allowed projects" }));
    expect(githubPendingProjects.getByText("Checkout unavailable")).toBeTruthy();
    expect(githubPendingProjects.getByText("gh auth login")).toBeTruthy();

    const checkoutTimeoutMember: SpritePoolMember = {
      ...claudeOnlyPendingMember,
      status: "awaiting_setup",
      waiting_for: [],
    };
    detailView.rerender(
      <RunnerDetailPage
        runner={mixedReadinessRunner}
        spriteMember={checkoutTimeoutMember}
        projects={PROJECTS}
        editable={false}
        onClose={vi.fn()}
      />,
    );
    const timeoutProjects = within(screen.getByRole("region", { name: "Allowed projects" }));
    expect(timeoutProjects.getByText("Checkout unavailable")).toBeTruthy();
    expect(timeoutProjects.queryByText("Checkout ready")).toBeNull();
    expect(timeoutProjects.queryByText("gh auth login")).toBeNull();
    expect(screen.queryByText("gh auth login --hostname github.com --git-protocol https")).toBeNull();
    expect(screen.queryByText("gh auth setup-git")).toBeNull();

    // Multi-project runner: scoped member readiness clears only its own project row while another project's checkout failure stays visible.
    const multiProjectRunner = {
      ...mixedReadinessRunner,
      routing: { ...ROUTING, project_ids: ["prj_known", "prj_second"] },
      project_checkouts: {
        prj_known: { status: "missing" as const, message: "Cannot clone https://github.com/example-org/example-project.git", fix_command: "gh auth login" },
        prj_second: { status: "missing" as const, message: "Cannot clone https://github.com/example-org/second-project.git", fix_command: "gh auth login" },
      },
    };
    detailView.rerender(
      <RunnerDetailPage
        runner={multiProjectRunner}
        spriteMember={readyMember}
        projects={PROJECTS}
        editable={false}
        onClose={vi.fn()}
      />,
    );
    const allowedProjects = screen.getByRole("region", { name: "Allowed projects" });
    const knownRow = within(allowedProjects).getByText("Known project").closest("div");
    const secondRow = within(allowedProjects).getByText("Second project").closest("div");
    expect(knownRow).not.toBeNull();
    expect(secondRow).not.toBeNull();
    expect(within(knownRow!).getByText("Checkout ready")).toBeTruthy();
    expect(within(knownRow!).queryByText("Checkout unavailable")).toBeNull();
    expect(within(knownRow!).queryByText("gh auth login")).toBeNull();
    expect(within(secondRow!).getByText("Checkout unavailable")).toBeTruthy();
    expect(within(secondRow!).getByText("gh auth login")).toBeTruthy();

    // Missing CLI installed -> login pending: stale codex --version install problem clears while unrelated backend install stays visible.
    const installedCodexRunner = {
      ...mixedReadinessRunner,
      project_checkouts: { prj_known: { status: "ready" as const } },
      problems: [
        { code: "backend_missing", project_id: "prj_known", subject: "codex", check: "codex --version", message: "A configured agent backend is unavailable.", fix_command: "npm install -g @openai/codex", fix_hint: "Install Codex CLI.", first_seen: "2026-10-31T20:00:00Z" },
        { code: "backend_missing", project_id: "prj_known", subject: "claude", check: "claude --version", message: "A configured agent backend is unavailable.", fix_command: "npm install -g @anthropic-ai/claude-code", fix_hint: "Install Claude Code CLI.", first_seen: "2026-10-31T20:00:00Z" },
      ],
    };
    const codexLoginPendingMember: SpritePoolMember = {
      ...claudeOnlyPendingMember,
      status: "awaiting_login",
      waiting_for: [
        { check: "provider", command: "codex login --device-auth" },
        { check: "provider_cli", command: "npm install -g @anthropic-ai/claude-code" },
      ],
    };
    detailView.rerender(
      <RunnerDetailPage
        runner={installedCodexRunner}
        spriteMember={codexLoginPendingMember}
        projects={PROJECTS}
        editable={false}
        onClose={vi.fn()}
      />,
    );
    const codexLoginActions = within(screen.getByTestId("sprite-setup-actions"));
    expect(codexLoginActions.getByText("codex login --device-auth")).toBeTruthy();
    expect(codexLoginActions.queryByText("npm install -g @openai/codex")).toBeNull();
    expect(screen.queryByText("npm install -g @openai/codex")).toBeNull();
    expect(codexLoginActions.getByText("npm install -g @anthropic-ai/claude-code")).toBeTruthy();

    // Provider check passes while GitHub checkout still needs login: Hub omits provider_cli and returns
    // awaiting_login with GitHub steps. Both GitHub commands stay visible and stale Claude install disappears on both surfaces.
    const staleClaudeInstallGitHubPendingRunner = {
      ...mixedReadinessRunner,
      problems: [
        { code: "backend_missing", project_id: "prj_known", subject: "claude", check: "claude --version", message: "A configured agent backend is unavailable.", fix_command: "npm install -g @anthropic-ai/claude-code", fix_hint: "Install Claude Code CLI.", first_seen: "2026-10-31T20:00:00Z" },
      ],
    };
    const githubOnlyPendingMember: SpritePoolMember = {
      ...claudeOnlyPendingMember,
      status: "awaiting_login",
      waiting_for: [
        { check: "github", command: "gh auth login --hostname github.com --git-protocol https" },
        { check: "github", command: "gh auth setup-git" },
      ],
    };
    detailView.rerender(
      <RunnerDetailPage
        runner={staleClaudeInstallGitHubPendingRunner}
        spriteMember={githubOnlyPendingMember}
        projects={PROJECTS}
        editable={false}
        onClose={vi.fn()}
      />,
    );
    const githubOnlyDetailActions = within(screen.getByTestId("sprite-setup-actions"));
    expect(githubOnlyDetailActions.getByText("sprite console -o example-org-one -s sprite-mixed")).toBeTruthy();
    expect(githubOnlyDetailActions.getByText("gh auth login --hostname github.com --git-protocol https")).toBeTruthy();
    expect(githubOnlyDetailActions.getByText("gh auth setup-git")).toBeTruthy();
    expect(githubOnlyDetailActions.queryByText("npm install -g @anthropic-ai/claude-code")).toBeNull();
    expect(screen.queryByText("npm install -g @anthropic-ai/claude-code")).toBeNull();
    expect(screen.queryByText("Provider CLI missing")).toBeNull();

    // Unallocated organization pool member with passing checkout and missing Claude CLI: Hub reports status "awaiting_setup"
    // with provider_cli waiting_for, so runner detail preserves Claude installation without offering Claude login,
    // and clears it once the Hub reports status "ready" with empty waiting_for.
    const unallocatedMissingClaudeRunner = {
      ...mixedReadinessRunner,
      project_checkouts: { prj_known: { status: "ready" as const } },
      problems: [
        { code: "backend_missing", project_id: "prj_known", subject: "claude", check: "claude --version", message: "A configured agent backend is unavailable.", fix_command: "npm install -g @anthropic-ai/claude-code", fix_hint: "Install Claude Code CLI.", first_seen: "2026-10-31T20:00:00Z" },
      ],
    };
    const unallocatedMissingClaudeMember: SpritePoolMember = {
      name: "sprite-mixed",
      organization: "example-org-one",
      state: "enrolled",
      bootstrap_log: "",
      runner_id: unallocatedMissingClaudeRunner.id,
      idle_since: "2026-10-31T20:00:00Z",
      status: "awaiting_setup",
      waiting_for: [{ check: "provider_cli", command: "npm install -g @anthropic-ai/claude-code" }],
    };
    const unallocatedReadyMember: SpritePoolMember = {
      ...unallocatedMissingClaudeMember,
      status: "ready",
      waiting_for: [],
    };
    detailView.rerender(
      <RunnerDetailPage
        runner={unallocatedMissingClaudeRunner}
        spriteMember={unallocatedMissingClaudeMember}
        projects={PROJECTS}
        editable={false}
        onClose={vi.fn()}
      />,
    );
    const unallocatedClaudeActions = within(screen.getByTestId("sprite-setup-actions"));
    expect(unallocatedClaudeActions.getByText("sprite console -o example-org-one -s sprite-mixed")).toBeTruthy();
    expect(unallocatedClaudeActions.getByText("npm install -g @anthropic-ai/claude-code")).toBeTruthy();
    expect(screen.queryByText("claude auth login")).toBeNull();

    detailView.rerender(
      <RunnerDetailPage
        runner={unallocatedMissingClaudeRunner}
        spriteMember={unallocatedReadyMember}
        projects={PROJECTS}
        editable={false}
        onClose={vi.fn()}
      />,
    );
    expect(screen.queryByTestId("sprite-setup-actions")).toBeNull();
    expect(screen.queryByText("npm install -g @anthropic-ai/claude-code")).toBeNull();

    // Allocated ready member proves scoped project WorkReady() passed, so stale scoped backend_missing clears.
    detailView.rerender(
      <RunnerDetailPage
        runner={unallocatedMissingClaudeRunner}
        spriteMember={readyMember}
        projects={PROJECTS}
        editable={false}
        onClose={vi.fn()}
      />,
    );
    expect(screen.queryByTestId("sprite-setup-actions")).toBeNull();
    expect(screen.queryByText("npm install -g @anthropic-ai/claude-code")).toBeNull();
    detailView.unmount();

    // Verify HostCard attention disclosure also shows both GitHub commands and drops stale Claude install when provider passes.
    const githubOnlyListView = render(
      <RunnersList
        fleet={{ ...FLEET, runners: [staleClaudeInstallGitHubPendingRunner] }}
        projects={PROJECTS}
        spritePoolMembers={[githubOnlyPendingMember]}
        onOpenRunner={vi.fn()}
      />,
    );
    const githubOnlyCard = screen.getByTestId("host-card");
    expect(within(githubOnlyCard).queryByText("Provider CLI missing")).toBeNull();
    fireEvent.click(within(githubOnlyCard).getByRole("button", { name: "Needs attention commands for sprite-mixed" }));
    const githubOnlyListActions = await screen.findByTestId("sprite-setup-actions");
    expect(within(githubOnlyListActions).getByText("sprite console -o example-org-one -s sprite-mixed")).toBeTruthy();
    expect(within(githubOnlyListActions).getByText("gh auth login --hostname github.com --git-protocol https")).toBeTruthy();
    expect(within(githubOnlyListActions).getByText("gh auth setup-git")).toBeTruthy();
    expect(within(githubOnlyListActions).queryByText("npm install -g @anthropic-ai/claude-code")).toBeNull();
    expect(screen.queryByText("npm install -g @anthropic-ai/claude-code")).toBeNull();
    githubOnlyListView.unmount();
  });

  it("shows the Mac console command without speculative inside-Sprite actions when awaiting setup before the first readiness report", async () => {
    const freshRunner = {
      ...RUNNER,
      id: "runner_sprite_fresh",
      display_name: "sprite-fresh",
      hostname: "sprite-fresh",
      health: "online",
      sprite: { name: "sprite-fresh", organization: "example-org-one", status: "running", can_wake: true, wake_failed: false },
      problems: [],
    };
    const freshMember = {
      name: "sprite-fresh",
      organization: "example-org-one",
      allocation_project_id: "prj_known",
      state: "enrolled",
      status: "awaiting_setup",
      waiting_for: [],
      bootstrap_log: "Enrolled",
      runner_id: "runner_sprite_fresh",
      idle_since: "2026-10-31T20:00:00Z",
    };

    const listView = render(
      <RunnersList
        fleet={{ ...FLEET, runners: [freshRunner] }}
        projects={PROJECTS}
        spritePoolMembers={[freshMember]}
        onOpenRunner={vi.fn()}
      />,
    );
    const card = screen.getByTestId("host-card");
    fireEvent.click(within(card).getByRole("button", { name: "Needs attention commands for sprite-fresh" }));
    const listActions = await screen.findByTestId("sprite-setup-actions");
    expect(within(listActions).getByText("Run on your Mac")).toBeTruthy();
    expect(within(listActions).getByText("sprite console -o example-org-one -s sprite-fresh")).toBeTruthy();
    expect(within(listActions).queryByText("Run inside the Sprite")).toBeNull();
    expect(within(listActions).queryByText("codex login --device-auth")).toBeNull();
    expect(within(listActions).queryByText("claude auth login")).toBeNull();
    expect(within(listActions).queryByText("gh auth login --hostname github.com --git-protocol https")).toBeNull();
    expect(within(listActions).queryByText("gh auth setup-git")).toBeNull();
    expect(within(listActions).queryByText("detent hub runner setup-signing")).toBeNull();
    expect(within(listActions).queryByTestId("sprite-commit-signing-guidance")).toBeNull();
    listView.unmount();

    const detailView = render(
      <RunnerDetailPage
        runner={freshRunner}
        spriteMember={freshMember}
        projects={PROJECTS}
        editable={false}
        onClose={vi.fn()}
      />,
    );
    const detailActions = within(screen.getByTestId("sprite-setup-actions"));
    expect(detailActions.getByText("Run on your Mac")).toBeTruthy();
    expect(detailActions.getByText("sprite console -o example-org-one -s sprite-fresh")).toBeTruthy();
    expect(detailActions.queryByText("Run inside the Sprite")).toBeNull();
    expect(detailActions.queryByText("codex login --device-auth")).toBeNull();
    expect(detailActions.queryByText("claude auth login")).toBeNull();
    expect(detailActions.queryByText("gh auth login --hostname github.com --git-protocol https")).toBeNull();
    expect(detailActions.queryByText("gh auth setup-git")).toBeNull();
    expect(detailActions.queryByText("detent hub runner setup-signing")).toBeNull();
    expect(detailActions.queryByTestId("sprite-commit-signing-guidance")).toBeNull();
    detailView.unmount();
  });
});
