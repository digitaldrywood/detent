// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { createMemoryHistory, createRootRoute, createRoute, createRouter, Outlet, RouterProvider } from "@tanstack/react-router";
import { afterEach, describe, expect, it, vi } from "vitest";

import { ClientContext } from "../../src/app/client.ts";
import { RunnersSettings } from "../../src/app/fleet/RunnersSection.tsx";
import { searchSettings, settingsSearchItems } from "../../src/components/settings/settingsSearch.ts";
import type { ConversationClient } from "../../src/runtime/bootstrap.ts";
import type { SpritePool, ProjectSpriteAllocation, ProjectSpriteMetrics } from "../../src/contracts/account.ts";
import { ProjectSpriteControls } from "../../src/app/account/ProjectSpriteControls.tsx";
import fleet from "../../src/contracts/fixtures/account-fleet.json";

if (typeof globalThis.PointerEvent === "undefined") {
  globalThis.PointerEvent = globalThis.MouseEvent as unknown as typeof PointerEvent;
}

afterEach(() => {
  cleanup();
  window.history.replaceState(null, "", "/");
  window.sessionStorage.clear();
  vi.unstubAllGlobals();
});

const initialAllocation = { project_id: "project_example", managed: true, desired_count: 2, allocated_count: 2, shortfall: 0, provision_failures: 0, revision: "7" };
const emptyMetrics: ProjectSpriteMetrics = {
  project_id: "project_example",
  window: "24h",
  window_start: "2026-12-05T15:00:00Z",
  window_end: "2026-12-06T15:00:00Z",
  total_jobs: 0,
  queued_jobs: 0,
  running_jobs: 0,
  succeeded_jobs: 0,
  failed_jobs: 0,
  cancelled_jobs: 0,
  failure_attribution: { source: 0, instance: 0, unattributed: 0 },
  claimed_jobs: 0,
  finished_jobs: 0,
  queue_wait_p50_seconds: 0,
  queue_wait_p90_seconds: 0,
  run_duration_p50_seconds: 0,
  run_duration_p90_seconds: 0,
  sprite_active_minutes: 0,
  offload: { remote_jobs_total: 0, remote_jobs_succeeded: 0, remote_jobs_failed: 0, remote_jobs_in_flight: 0 },
};

function mountProjectControls(options: {
  canManage?: boolean;
  allocation?: typeof ProjectSpriteAllocation.Type;
  pool?: typeof SpritePool.Type;
  metrics?: ProjectSpriteMetrics | ((window: string) => Promise<Response>);
  token?: boolean;
  tokenRead?: () => Promise<Response>;
  mutate?: (input: Record<string, unknown>) => Promise<Response>;
} = {}) {
  let allocation = options.allocation ?? initialAllocation;
  let pool = options.pool ?? { ...emptyPool, max_runners: 4 };
  const writes: Record<string, unknown>[] = [];
  const paths: string[] = [];
  const fetcher = vi.fn(async (input: string, init?: RequestInit) => {
    paths.push(String(input));
    if (String(input).includes("/sprite-pool/metrics")) {
      const url = new URL(String(input), "https://example.test");
      const window = url.searchParams.get("window") ?? "24h";
      if (typeof options.metrics === "function") return options.metrics(window);
      const payload = options.metrics ? { ...options.metrics, window } : { ...emptyMetrics, window };
      return new Response(JSON.stringify(payload));
    }
    if (String(input).endsWith("/sprite-pool/allocation")) {
      if (init?.method === "PUT") {
        const body = JSON.parse(String(init.body));
        writes.push(body);
        if (options.mutate) return options.mutate(body);
        expect(body.expected_revision).toBe(allocation.revision);
        expect(init.headers).toMatchObject({ "X-CSRF-Token": "csrf" });
        allocation = { ...allocation, managed: true, desired_count: body.desired_count, revision: String(Number(allocation.revision) + 1), provision_failures: 0 };
      }
      return new Response(JSON.stringify(allocation));
    }
    if (String(input).endsWith("/sprite-pool")) return new Response(JSON.stringify(pool));
    if (String(input).endsWith("/secrets/fly_sprites_token")) return options.tokenRead ? options.tokenRead() : new Response(JSON.stringify({ kind: "fly_sprites_token", present: options.token ?? true }));
    throw new Error(`Unexpected request ${input}`);
  });
  vi.stubGlobal("fetch", fetcher);
  const client = {
    account: {
      organization: { id: "org_example", name: "Example organization" },
      projects: [{ id: "project_example", name: "Example project", can_write: options.canManage ?? true }],
      base_path: "/example-org",
    },
    http: { origin: "", apiBase: "/api/v2/organizations/org_example", csrfToken: "csrf" },
  } as unknown as ConversationClient;
  const router = createRouter({
    routeTree: createRootRoute({ component: () => <ProjectSpriteControls projectId="project_example" canManage={options.canManage ?? true} /> }),
    history: createMemoryHistory({ initialEntries: ["/"] }),
  });
  render(<ClientContext.Provider value={client}><RouterProvider router={router as never} /></ClientContext.Provider>);
  return { writes, paths, setAllocation: (value: typeof allocation) => { allocation = value; }, setPool: (value: typeof pool) => { pool = value; } };
}

describe("Project Sprite count controls", () => {
  it.each(["endpoint", "network"])("keeps decrement and Off available after a token metadata %s failure", async (failure) => {
    let tokenAvailable = false;
    const f = mountProjectControls({ tokenRead: async () => {
      if (tokenAvailable) return new Response(JSON.stringify({ kind: "fly_sprites_token", present: true }));
      if (failure === "network") throw new TypeError("Connection lost");
      return new Response("{}", { status: 503 });
    } });
    await screen.findByText("Desired 2 · Actual 2 · Ready 0");
    await screen.findByText(/Decrease or turn Off project Sprites/);
    expect((screen.getByRole("button", { name: "Increase project Sprites" }) as HTMLButtonElement).disabled).toBe(true);
    fireEvent.click(screen.getByRole("button", { name: "Decrease project Sprites" }));
    await screen.findByText("Desired 1 · Actual 2 · Ready 0");
    fireEvent.click(screen.getByRole("button", { name: "Off" }));
    await screen.findByText("Desired 0 · Actual 2 · Ready 0");
    expect(f.writes.map((body) => body.desired_count)).toEqual([1, 0]);
    expect(f.writes.map((body) => body.expected_revision)).toEqual(["7", "8"]);
    tokenAvailable = true;
    fireEvent.click(screen.getByRole("button", { name: "Reload Sprites" }));
    await waitFor(() => expect((screen.getByRole("button", { name: "Increase project Sprites" }) as HTMLButtonElement).disabled).toBe(false));
    expect(screen.queryByText(/Decrease or turn Off project Sprites/)).toBeNull();
  });

  it("uses the project command for increment, decrement, Off and reload", async () => {
    const f = mountProjectControls();
    await screen.findByText("Desired 2 · Actual 2 · Ready 0");
    fireEvent.click(screen.getByRole("button", { name: "Increase project Sprites" }));
    await screen.findByText("Desired 3 · Actual 2 · Ready 0");
    fireEvent.click(screen.getByRole("button", { name: "Decrease project Sprites" }));
    await screen.findByText("Desired 2 · Actual 2 · Ready 0");
    fireEvent.click(screen.getByRole("button", { name: "Off" }));
    await screen.findByText("Desired 0 · Actual 2 · Ready 0");
    expect(screen.getByText(/Retained checkpoints or other provider storage/)).toBeDefined();
    expect((screen.getByRole("button", { name: "Decrease project Sprites" }) as HTMLButtonElement).disabled).toBe(true);
    expect(f.writes.map((body) => body.desired_count)).toEqual([3, 2, 0]);
    expect(f.writes.map((body) => body.expected_revision)).toEqual(["7", "8", "9"]);
    expect(new Set(f.writes.map((body) => body.idempotency_key)).size).toBe(3);
    expect(f.paths.every((path) => path.includes("/projects/project_example/") || path.endsWith("/secrets/fly_sprites_token"))).toBe(true);
    f.setAllocation({ ...initialAllocation, revision: "11", desired_count: 1 });
    fireEvent.click(screen.getByRole("button", { name: "Reload Sprites" }));
    await screen.findByText("Desired 1 · Actual 2 · Ready 0");
  });

  it.each([false, true])("preserves read-only and unprepared states (canManage=%s)", async (canManage) => {
    const f = mountProjectControls({ canManage, token: false, pool: emptyPool, allocation: { ...initialAllocation, managed: false, desired_count: 0, revision: "0" } });
    await screen.findByText("Desired 0 · Actual 2 · Ready 0");
    expect((screen.getByRole("button", { name: "Increase project Sprites" }) as HTMLButtonElement).disabled).toBe(true);
    expect(screen.getByRole("link", { name: "Set the organization Sprites token" }).getAttribute("href")).toBe("/example-org/settings/integrations#sprites");
    expect(screen.getByText(/Subscription logins cannot be copied/)).toBeDefined();
    expect(screen.getByText(/Provider billing stays as configured/)).toBeDefined();
    expect(f.writes).toEqual([]);
  });

  it("does not offer writes to a non-manager on a prepared project", async () => {
    const f = mountProjectControls({ canManage: false });
    await screen.findByText("Desired 2 · Actual 2 · Ready 0");
    for (const name of ["Increase project Sprites", "Decrease project Sprites", "Off"]) {
      expect((screen.getByRole("button", { name }) as HTMLButtonElement).disabled).toBe(true);
    }
    expect(f.writes).toEqual([]);
  });

  it("coalesces repeated clicks and retries an uncertain result with the original key", async () => {
    let rejectRequest!: (reason: Error) => void;
    const pending = new Promise<Response>((_resolve, reject) => { rejectRequest = reject; });
    const mutate = vi.fn().mockImplementationOnce(() => pending).mockResolvedValueOnce(new Response(JSON.stringify({ ...initialAllocation, desired_count: 3, revision: "8" })));
    const f = mountProjectControls({ mutate });
    const increase = await screen.findByRole("button", { name: "Increase project Sprites" });
    await waitFor(() => expect((increase as HTMLButtonElement).disabled).toBe(false));
    fireEvent.click(increase);
    fireEvent.click(increase);
    expect(f.writes).toHaveLength(1);
    rejectRequest(new TypeError("Connection lost"));
    fireEvent.click(await screen.findByRole("button", { name: "Retry request" }));
    await waitFor(() => expect(f.writes).toHaveLength(2));
    expect(f.writes[1]).toEqual(f.writes[0]);
    await waitFor(() => expect(screen.queryByRole("alert")).toBeNull());
  });

  it.each([403, 409])("requires reload after a refused write (%s)", async (status) => {
    const f = mountProjectControls({ mutate: async () => new Response(JSON.stringify({ code: "refused", message: "Access or revision changed" }), { status }) });
    await screen.findByText("Desired 2 · Actual 2 · Ready 0");
    fireEvent.click(screen.getByRole("button", { name: "Increase project Sprites" }));
    await screen.findByRole("alert");
    expect((screen.getByRole("button", { name: "Increase project Sprites" }) as HTMLButtonElement).disabled).toBe(true);
    expect(screen.queryByRole("button", { name: "Retry request" })).toBeNull();
    if (status === 409) expect(screen.getByText(/Reload before choosing a new total/)).toBeDefined();
    f.setAllocation({ ...initialAllocation, desired_count: 4, revision: "9" });
    fireEvent.click(screen.getByRole("button", { name: "Reload Sprites" }));
    await screen.findByText("Desired 4 · Actual 2 · Ready 0");
  });

  it("shows only this project's readiness, exact login commands and draining progress", async () => {
    const login = { ...member, name: "example-login", allocation_project_id: "project_example", status: "awaiting_login", waiting_for: [{ check: "provider", command: "claude auth login" }, { check: "github", command: "gh auth login" }, { check: "github", command: "gh auth setup-git" }, { check: "signing", command: "detent hub runner setup-signing" }] };
    const f = mountProjectControls({ pool: { ...emptyPool, max_runners: 5, members: [login, { ...member, name: "example-ready", allocation_project_id: "project_example", status: "ready" }, { ...member, name: "other-project", allocation_project_id: "project_other", status: "ready" }] } });
    await screen.findByText("Desired 2 · Actual 2 · Ready 1");
    expect(screen.getByText("claude auth login")).toBeDefined();
    expect(screen.getByText("gh auth login")).toBeDefined();
    expect(screen.getByText("gh auth setup-git")).toBeDefined();
    expect(screen.getByText("Commit signing")).toBeDefined();
    expect(screen.getByText("detent hub runner setup-signing")).toBeDefined();
    expect(screen.getByText(/stays not ready until both/)).toBeDefined();
    expect(screen.queryByText(/other-project/)).toBeNull();
    f.setPool({ ...emptyPool, max_runners: 5, members: [{ ...login, state: "deleting", status: "draining", waiting_for: [] }] });
    fireEvent.click(screen.getByRole("button", { name: "Off" }));
    await screen.findByText("Desired 0 · Actual 2 · Ready 0 · Draining 1");
    expect(screen.getByText(/finish active work and publish durable recovery/)).toBeDefined();
  });

  it("recovers partial provisioning failures using the same desired count", async () => {
    const f = mountProjectControls({ allocation: { ...initialAllocation, allocated_count: 1, shortfall: 1, provision_failures: 3 }, pool: { ...emptyPool, max_runners: 4, members: [{ ...member, allocation_project_id: "project_example", status: "unreachable" }] } });
    await screen.findByText(/Shortfall 1:/);
    expect(screen.getByText(/Unreachable · recovery needed/)).toBeDefined();
    fireEvent.click(screen.getByRole("button", { name: "Retry provisioning" }));
    await waitFor(() => expect(screen.queryByRole("button", { name: "Retry provisioning" })).toBeNull());
    expect(f.writes[0]).toMatchObject({ desired_count: 2, expected_revision: "7" });
  });

  it("renders empty offload metrics cleanly and switches trailing windows", async () => {
    const f = mountProjectControls();
    const panel = await screen.findByTestId("sprite-offload-metrics");
    await within(panel).findByText("No remote check jobs recorded in the last 24h.");
    fireEvent.click(within(panel).getByRole("button", { name: "7d" }));
    await within(panel).findByText("No remote check jobs recorded in the last 7d.");
    expect(f.paths.some((p) => p.endsWith("/sprite-pool/metrics?window=7d"))).toBe(true);
  });

  it("renders populated offload metrics with percentiles, active minutes and failure attribution", async () => {
    mountProjectControls({
      metrics: {
        ...emptyMetrics,
        total_jobs: 12,
        queued_jobs: 1,
        running_jobs: 2,
        succeeded_jobs: 6,
        failed_jobs: 3,
        failure_attribution: { source: 2, instance: 1, unattributed: 0 },
        claimed_jobs: 11,
        finished_jobs: 9,
        queue_wait_p50_seconds: 12.5,
        queue_wait_p90_seconds: 75,
        run_duration_p50_seconds: 90,
        run_duration_p90_seconds: 185,
        sprite_active_minutes: 14.5,
        offload: { remote_jobs_total: 12, remote_jobs_succeeded: 6, remote_jobs_failed: 3, remote_jobs_in_flight: 3 },
      },
    });
    const panel = await screen.findByTestId("sprite-offload-metrics");
    await within(panel).findByText("12");
    expect(within(panel).getByText("6 passed · 3 failed · 3 active")).toBeDefined();
    expect(within(panel).getByText("p50 12.5s")).toBeDefined();
    expect(within(panel).getByText("p90 1m 15s")).toBeDefined();
    expect(within(panel).getByText("p50 1m 30s")).toBeDefined();
    expect(within(panel).getByText("p90 3m 5s")).toBeDefined();
    expect(within(panel).getByText("14.5 min")).toBeDefined();
    expect(within(panel).getByText("Failure attribution: 2 check/test · 1 runner/infra")).toBeDefined();
  });

  it("keeps Sprite allocation controls usable when metrics endpoint fails", async () => {
    mountProjectControls({
      metrics: async () => new Response("{}", { status: 503 }),
    });
    await screen.findByText("Desired 2 · Actual 2 · Ready 0");
    const panel = await screen.findByTestId("sprite-offload-metrics");
    await within(panel).findByText("Offload metrics are unavailable.");
    expect((screen.getByRole("button", { name: "Increase project Sprites" }) as HTMLButtonElement).disabled).toBe(false);
  });
});

const member = { name: "build-sprite", state: "enrolled", runner_id: "runner_build", bootstrap_log: "", idle_since: "" };
const emptyPool = { min_runners: 0, max_runners: 0, idle_seconds: 300, bootstrap: "", revision: 1, members: [] as typeof member[] };

function mountPool(
  pool: typeof SpritePool.Type = emptyPool,
  token: boolean | "failed" = false,
  saveError?: string,
  fleetRunners: typeof fleet.runners = [{ ...fleet.runners[0]!, health: "online" }],
) {
  let poolRequests = 0;
  vi.stubGlobal("fetch", vi.fn(async (input: string, init?: RequestInit) => {
    if (String(input).endsWith("/sprite-pool")) {
      poolRequests += 1;
      if (init?.method === "PUT" && saveError) return new Response(JSON.stringify({ code: "invalid_request", message: saveError }), { status: 422 });
      if (init?.method === "PUT") pool = { ...pool, ...JSON.parse(String(init.body)), revision: pool.revision + 1 };
      return new Response(JSON.stringify(pool));
    }
    if (String(input).endsWith("/secrets/fly_sprites_token")) {
      if (token === "failed") return new Response("{}", { status: 503 });
      return new Response(JSON.stringify({ kind: "fly_sprites_token", present: token }));
    }
    return new Response(JSON.stringify({ ...fleet, runners: fleetRunners }));
  }));
  const client = {
    account: {
      organization: { id: "org_build", name: "Build" },
      actor: { can_manage: true, can_manage_runners: false },
      projects: [{ id: "project_build", name: "detent.build", can_write: true }, { id: "project_detent", name: "detent", can_write: true }],
      base_path: "/organizations/org_build",
    },
    http: { origin: "", apiBase: "/api/v2/organizations/org_build", csrfToken: "csrf" },
  } as unknown as ConversationClient;
  const router = createRouter({
    routeTree: createRootRoute({ component: RunnersSettings }),
    history: createMemoryHistory({ initialEntries: ["/"] }),
  });
  render(<ClientContext.Provider value={client}><RouterProvider router={router as never} /></ClientContext.Provider>);
  return { getPoolRequests: () => poolRequests };
}

describe("Sprite pool setup and attention", () => {
  it.each([
    { name: "mixed members", max: 6, states: ["active", "provisioning", "enrolled", "draining", "deleting"] },
    { name: "only deleted members in an enabled pool", max: 6, states: [] },
    { name: "only deleted members in a disabled pool", max: 0, states: [] },
  ])("hides deleted history with $name", async ({ max, states }) => {
    const current = states.map((state) => ({ ...member, name: `example-${state}`, state, bootstrap_log: `Current ${state} log` }));
    const deleted = ["first", "second"].map((name) => ({ ...member, name: `deleted-${name}`, state: "deleted", runner_id: "", bootstrap_log: `Historical ${name} log` }));
    mountPool({ ...emptyPool, max_runners: max, members: [...deleted, ...current] }, true);
    const row = await screen.findByTestId("sprite-pool-row");
    await waitFor(() => expect(row.textContent).toContain(max === 0 ? "Not set up." : `${states.length} members`));
    fireEvent.click(within(row).getByRole("button", { name: max === 0 ? "Set up Sprites" : "Configure pool" }));
    const dialog = within(await screen.findByRole("dialog", { name: "Organization Sprite pool" }));
    for (const item of current) {
      expect(await dialog.findByText(`${item.name} · ${item.state}`)).toBeDefined();
      expect(dialog.getByText(item.bootstrap_log)).toBeDefined();
    }
    for (const item of deleted) {
      expect(dialog.queryByText(`${item.name} · deleted`)).toBeNull();
      expect(dialog.queryByText(item.bootstrap_log)).toBeNull();
    }
    expect(dialog.queryByText("Runner has not enrolled.")).toBeNull();
    expect(dialog.queryAllByText("Last bootstrap log")).toHaveLength(states.length);
    expect((dialog.getByLabelText("Maximum runners") as HTMLInputElement).value).toBe(String(max));
    expect(dialog.getByRole("button", { name: "Save pool" })).toBeDefined();
  });

  it("explains an unsupported setup instead of hiding the preparation requirement", async () => {
    const message = "Sprite pools require hosted configuration and the project secret store";
    mountPool(emptyPool, true, message);
    fireEvent.click(await screen.findByRole("button", { name: "Set up Sprites" }));
    fireEvent.change(await screen.findByLabelText("Maximum runners"), { target: { value: "4" } });
    fireEvent.click(screen.getByRole("button", { name: "Save pool" }));
    expect(await screen.findByText(message)).toBeDefined();
  });

  it.each([
    { name: "unused without a token", pool: emptyPool, token: false, state: "not_set_up" },
    { name: "unused with a token", pool: emptyPool, token: true, state: "not_set_up" },
    { name: "unused with a failed check", pool: emptyPool, token: "failed", state: "not_set_up" },
    { name: "only deleted members", pool: { ...emptyPool, members: [{ ...member, state: "deleted" }] }, token: false, state: "not_set_up" },
    { name: "enabled without a token", pool: { ...emptyPool, max_runners: 4 }, token: false, state: "missing" },
    { name: "enabled with a failed check", pool: { ...emptyPool, max_runners: 4 }, token: "failed", state: "failed" },
    { name: "zero ceiling with an enrolled member", pool: { ...emptyPool, members: [member] }, token: false, state: "missing" },
    { name: "enabled and healthy", pool: { ...emptyPool, max_runners: 4 }, token: true, state: "healthy" },
  ] as const)("$name", async ({ pool, token, state }) => {
    mountPool(pool, token);
    const row = await screen.findByTestId("sprite-pool-row");
    const warning = state === "missing" || state === "failed";
    await waitFor(() => expect(row.textContent).not.toContain("Checking Sprites token"));
    await waitFor(() => expect(screen.getByRole("link", { name: `Needs attention ${warning ? 1 : 0}` })).toBeDefined());
    const controls = within(row);
    if (state === "not_set_up") {
      expect(row.textContent).toContain("Not set up. Sprites start runners for every project when work is queued.");
      expect(row.textContent).not.toContain("Floor");
      expect(row.querySelector(".text-warning-foreground, .text-destructive, [role=alert]")).toBeNull();
      fireEvent.click(controls.getByRole("button", { name: "Set up Sprites" }));
      const dialog = await screen.findByRole("dialog", { name: "Organization Sprite pool" });
      expect((within(dialog).getByLabelText("Maximum runners") as HTMLInputElement).value).toBe("0");
      expect(within(dialog).queryByRole("alert")).toBeNull();
      await userEvent.keyboard("{Escape}");
      await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    } else {
      expect(controls.getByRole("button", { name: "Configure pool" })).toBeDefined();
      expect(row.textContent).toContain(`Floor 0 · Ceiling ${pool.max_runners} · Idle 300s · ${pool.members.length} members`);
      if (warning) {
        expect(row.textContent).toContain(state === "missing"
          ? "No organization Sprites token is set, so the Hub cannot start Sprites."
          : "Could not check the organization’s Sprites token.");
        expect(controls.getByRole("link", { name: state === "missing" ? "Set a Sprites token" : "Review the token" }).getAttribute("href"))
          .toBe("/organizations/org_build/settings/integrations#sprites");
        fireEvent.click(controls.getByRole("button", { name: "Configure pool" }));
        const dialog = await screen.findByRole("dialog");
        expect(within(dialog).getByRole("status").textContent).toContain(state === "missing" ? "No organization Sprites token is set" : "Could not check the organization’s Sprites token");
        expect(within(dialog).getByRole("link", { name: state === "missing" ? "Set a Sprites token" : "Review the token" }).getAttribute("href")).toBe("/organizations/org_build/settings/integrations#sprites");
        expect((within(dialog).getByLabelText("Maximum runners") as HTMLInputElement).value).toBe(String(pool.max_runners));
        await userEvent.keyboard("{Escape}");
        await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
      } else {
        expect(row.querySelector(".text-warning-foreground")).toBeNull();
      }
    }
    fireEvent.click(screen.getByRole("link", { name: `Needs attention ${warning ? 1 : 0}` }));
    await waitFor(() => expect(screen.queryByTestId("sprite-pool-row") !== null).toBe(warning));
  });

  it.each([false, true])("saves explicit idle sharing from %s", async (initial) => {
    mountPool({ ...emptyPool, share_idle_capacity: initial }, true);
    fireEvent.click(await screen.findByRole("button", { name: "Set up Sprites" }));
    const checkbox = await screen.findByRole("checkbox", { name: "Share idle Sprites with other projects" });
    expect(checkbox.getAttribute("aria-checked")).toBe(String(initial));
    expect(screen.queryByText(/Off by default. When on, a project Sprite/)).toBeNull();
    await userEvent.click(screen.getByRole("button", { name: "Help for Share idle Sprites with other projects" }));
    expect(await screen.findByText(/Off by default. When on, a project Sprite/)).toBeDefined();
    expect(checkbox.getAttribute("aria-checked")).toBe(String(initial));
    await userEvent.keyboard("{Escape}");
    await userEvent.click(checkbox);
    fireEvent.click(screen.getByRole("button", { name: "Save pool" }));
    await waitFor(() => {
      const calls = vi.mocked(fetch).mock.calls.filter(([, init]) => init?.method === "PUT");
      expect(calls).toHaveLength(1);
      expect(JSON.parse(String(calls[0]?.[1]?.body))).toMatchObject({ share_idle_capacity: !initial, revision: 1, idempotency_key: expect.any(String) });
    });
    await waitFor(() => expect(screen.getByRole("button", { name: "Save pool" }).hasAttribute("disabled")).toBe(false));
    fireEvent.click(screen.getByRole("button", { name: "Reload pool" }));
    await waitFor(() => expect(checkbox.getAttribute("aria-checked")).toBe(String(!initial)));
  });

  it("updates attention after disabling an enabled pool", async () => {
    mountPool({ ...emptyPool, max_runners: 4 });
    await screen.findByRole("link", { name: "Needs attention 1" });
    fireEvent.click(screen.getByRole("button", { name: "Configure pool" }));
    fireEvent.change(await screen.findByLabelText("Maximum runners"), { target: { value: "0" } });
    fireEvent.click(screen.getByRole("button", { name: "Save pool" }));
    await waitFor(() => expect(screen.getByTestId("sprite-pool-row").textContent).toContain("Not set up."));
    await userEvent.keyboard("{Escape}");
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    await screen.findByRole("link", { name: "Needs attention 0" });
    expect(screen.getByTestId("sprite-pool-row").textContent).toContain("Not set up.");
  });

  it("keeps Fly Sprites stable without refetch looping when the fleet is empty and a pool member is unenrolled", async () => {
    const unenrolled = { ...member, name: "sprite-provisioning", state: "provisioning", status: "provisioning", runner_id: "", allocation_project_id: "project_build" };
    const { getPoolRequests } = mountPool({ ...emptyPool, max_runners: 4, members: [unenrolled] }, true, undefined, []);
    const row = await screen.findByTestId("sprite-member-row");
    expect(within(row).getByText("sprite-provisioning")).toBeDefined();
    expect(within(row).getByText("Provisioning")).toBeDefined();
    expect(within(row).getByText("detent.build")).toBeDefined();
    await waitFor(() => expect(screen.getByTestId("sprite-pool-row").textContent).toContain("1 members"));
    fireEvent.click(screen.getByRole("button", { name: "Configure pool" }));
    const dialog = await screen.findByRole("dialog", { name: "Organization Sprite pool" });
    expect(await within(dialog).findByText("sprite-provisioning · provisioning")).toBeDefined();
    expect(getPoolRequests()).toBe(1);
    expect(screen.getByTestId("sprite-member-row")).toBeDefined();
  });

  it.each([
    { query: "Runners", targetId: "settings-runners" },
    { query: "Fly Sprites", targetId: "settings-sprites" },
  ])("navigates from Sprites token to /settings/integrations#sprites and handles #$targetId search target", async ({ query, targetId }) => {
    const originalScrollIntoView = Object.getOwnPropertyDescriptor(HTMLElement.prototype, "scrollIntoView");
    try {
      const scrolled: Element[] = [];
      const scrollIntoView = vi.fn(function (this: Element) { scrolled.push(this); });
      Object.defineProperty(HTMLElement.prototype, "scrollIntoView", { configurable: true, value: scrollIntoView });
      vi.stubGlobal("matchMedia", vi.fn(() => ({ matches: true })));
      vi.stubGlobal("fetch", vi.fn(async (input: string) => {
        if (String(input).endsWith("/sprite-pool")) return new Response(JSON.stringify(emptyPool));
        if (String(input).endsWith("/secrets/fly_sprites_token")) return new Response(JSON.stringify({ kind: "fly_sprites_token", present: true }));
        return new Response(JSON.stringify({ ...fleet, runners: [{ ...fleet.runners[0]!, health: "online" }] }));
      }));
      const client = {
        account: {
          organization: { id: "org_build", name: "Build" },
          actor: { can_manage: true, can_manage_runners: false },
          projects: [{ id: "project_build", name: "detent.build", can_write: true }],
          base_path: "/organizations/org_build",
        },
        http: { origin: "", apiBase: "/api/v2/organizations/org_build", csrfToken: "csrf" },
      } as unknown as ConversationClient;
      const onNavigate = vi.fn();
      const rootRoute = createRootRoute({ component: Outlet });
      const runnersRoute = createRoute({
        getParentRoute: () => rootRoute,
        path: "/settings/runners",
        component: () => <RunnersSettings onNavigate={onNavigate} />,
      });
      const integrationsRoute = createRoute({
        getParentRoute: () => rootRoute,
        path: "/settings/integrations",
        component: () => <div id="sprites">Sprites integration target</div>,
      });
      const router = createRouter({
        routeTree: rootRoute.addChildren([runnersRoute, integrationsRoute]),
        history: createMemoryHistory({ initialEntries: [`/settings/runners#${targetId}`] }),
      });
      render(<ClientContext.Provider value={client}><RouterProvider router={router as never} /></ClientContext.Provider>);
      await waitFor(() => expect(scrollIntoView).toHaveBeenCalled());
      const hit = searchSettings(query, settingsSearchItems(["runners"]))[0];
      expect(hit?.to).toBe("/settings/runners");
      expect(hit?.targetId).toBe(targetId);
      const targetElement = document.getElementById(targetId);
      expect(targetElement).toBeTruthy();
      expect(scrolled.some((element) => targetElement!.contains(element))).toBe(true);
      await waitFor(() => expect(router.state.location.hash).toBe(""));
      const tokenLink = await screen.findByRole("link", { name: "Sprites token" });
      fireEvent.click(tokenLink);
      await screen.findByText("Sprites integration target");
      expect(router.state.location.pathname).toBe("/settings/integrations");
      expect(router.state.location.hash).toBe("sprites");
      expect(onNavigate).not.toHaveBeenCalled();
    } finally {
      if (originalScrollIntoView) {
        Object.defineProperty(HTMLElement.prototype, "scrollIntoView", originalScrollIntoView);
      } else {
        delete (HTMLElement.prototype as { scrollIntoView?: unknown }).scrollIntoView;
      }
    }
  });

  it("shows scoped console, provider, GitHub and signing commands in the organization pool dialog and clears them when ready", async () => {
    const members = [
      {
        ...member,
        name: "sprite-alpha",
        organization: "example-org-one",
        status: "awaiting_login",
        waiting_for: [
          { check: "provider", command: "codex login --device-auth" },
          { check: "github", command: "gh auth login --hostname github.com --git-protocol https" },
          { check: "github", command: "gh auth setup-git" },
        ],
      },
      {
        ...member,
        name: "sprite-beta",
        organization: "example-org-two",
        status: "ready",
        waiting_for: [{ check: "commit_signing", command: "" }],
      },
      {
        ...member,
        name: "sprite-unresolved",
        organization: "",
        status: "awaiting_login",
        waiting_for: [{ check: "provider", command: "claude auth login" }],
      },
      {
        ...member,
        name: "sprite-ready",
        organization: "example-org-one",
        status: "ready",
        waiting_for: [],
      },
    ];
    mountPool({ ...emptyPool, max_runners: 4, members }, true);
    fireEvent.click(await screen.findByRole("button", { name: "Configure pool" }));
    const dialog = within(await screen.findByRole("dialog", { name: "Organization Sprite pool" }));
    expect(await dialog.findByText("sprite console -o example-org-one -s sprite-alpha")).toBeDefined();
    expect(dialog.getByText("codex login --device-auth")).toBeDefined();
    expect(dialog.getByText("gh auth login --hostname github.com --git-protocol https")).toBeDefined();
    expect(dialog.getByText("gh auth setup-git")).toBeDefined();
    expect(dialog.getByText("sprite console -o example-org-two -s sprite-beta")).toBeDefined();
    const signingGuidance = dialog.getByTestId("sprite-commit-signing-guidance");
    expect(within(signingGuidance).getByText("detent hub runner setup-signing")).toBeDefined();
    expect(signingGuidance.textContent).not.toContain("PRIVATE KEY");
    expect(dialog.getByTestId("sprite-console-org-unresolved")).toBeDefined();
    expect(dialog.queryByRole("button", { name: /console command for sprite-unresolved/ })).toBeNull();
    expect(dialog.getByText("claude auth login")).toBeDefined();
    expect(dialog.queryByText(/SPRITE_ORG/)).toBeNull();
    expect(dialog.queryByText(/sprite-ready.*sprite console/)).toBeNull();
    expect(dialog.queryByText("sprite console -o example-org-one -s sprite-ready")).toBeNull();
  });

  it("shows console and Claude CLI installation in the pool dialog, withholds Claude login, and clears installation once the executable is present", async () => {
    let phase: "missing_cli" | "needs_login" | "ready" = "missing_cli";
    const makePoolResponse = () => ({
      ...emptyPool,
      max_runners: 1,
      members: [
        {
          ...member,
          name: "sprite-claude-cli",
          organization: "example-org-one",
          runner_id: "rnr_sprite_claude_cli",
          status: phase === "missing_cli" ? "awaiting_setup" : phase === "needs_login" ? "awaiting_login" : "ready",
          waiting_for:
            phase === "missing_cli"
              ? [{ check: "provider_cli", command: "npm install -g @anthropic-ai/claude-code" }]
              : phase === "needs_login"
                ? [{ check: "provider", command: "claude auth login" }]
                : [],
        },
      ],
    });

    vi.stubGlobal("fetch", vi.fn(async (input: string) => {
      if (String(input).endsWith("/sprite-pool")) return new Response(JSON.stringify(makePoolResponse()));
      if (String(input).endsWith("/secrets/fly_sprites_token")) {
        return new Response(JSON.stringify({ kind: "fly_sprites_token", present: true, organization_slug: "example-org-one" }));
      }
      if (String(input).endsWith("/fleet")) {
        return new Response(JSON.stringify({ ...fleet, runners: [] }));
      }
      throw new Error(`Unexpected request ${input}`);
    }));

    const client = {
      account: {
        organization: { id: "org_example", name: "Example organization" },
        actor: { can_manage: true, can_manage_runners: false },
        projects: [{ id: "project_example", name: "Example project", can_write: true }],
        base_path: "/organizations/org_example",
      },
      http: { origin: "", apiBase: "/api/v2/organizations/org_example", csrfToken: "csrf" },
    } as unknown as ConversationClient;

    const router = createRouter({
      routeTree: createRootRoute({ component: RunnersSettings }),
      history: createMemoryHistory({ initialEntries: ["/"] }),
    });
    render(<ClientContext.Provider value={client}><RouterProvider router={router as never} /></ClientContext.Provider>);

    fireEvent.click(await screen.findByRole("button", { name: "Configure pool" }));
    const dialog = within(await screen.findByRole("dialog", { name: "Organization Sprite pool" }));

    expect(await dialog.findByText("sprite console -o example-org-one -s sprite-claude-cli")).toBeDefined();
    expect(dialog.getByText("Provider CLI missing")).toBeDefined();
    expect(dialog.getByText("npm install -g @anthropic-ai/claude-code")).toBeDefined();
    expect(dialog.queryByText("claude auth login")).toBeNull();

    phase = "needs_login";
    fireEvent.click(dialog.getByRole("button", { name: "Reload pool" }));

    await waitFor(() => {
      expect(dialog.queryByText("npm install -g @anthropic-ai/claude-code")).toBeNull();
    });
    expect(dialog.queryByText("Provider CLI missing")).toBeNull();
    expect(dialog.getByText("sprite console -o example-org-one -s sprite-claude-cli")).toBeDefined();
    expect(dialog.getByText("claude auth login")).toBeDefined();

    phase = "ready";
    fireEvent.click(dialog.getByRole("button", { name: "Reload pool" }));

    await waitFor(() => {
      expect(dialog.queryByText("claude auth login")).toBeNull();
    });
    expect(dialog.queryByText("sprite console -o example-org-one -s sprite-claude-cli")).toBeNull();
  });

  it("refreshes fleet readiness on Reload pool so a cleared Codex login disappears from both the dialog and the runner card", async () => {
    let codexReady = false;
    const baseRunner = fleet.runners[0]!;
    const makeFleetResponse = () => ({
      ...fleet,
      runners: [
        {
          ...baseRunner,
          id: "rnr_sprite_alpha",
          machine_id: "machine_sprite_alpha",
          display_name: "sprite-alpha",
          hostname: "sprite-alpha.example.internal",
          health: codexReady ? "healthy" : "needs_attention",
          connection_health: "online",
          sprite: {
            name: "sprite-alpha",
            organization: "example-org-one",
            status: codexReady ? "ready" : "awaiting_login",
            can_wake: false,
            wake_failed: false,
          },
          problems: codexReady
            ? []
            : [
                {
                  code: "backend_missing",
                  subject: "codex",
                  check: "provider sign-in",
                  message: "not signed in",
                  fix_hint: "Sign in on this runner, then wait for its next heartbeat.",
                  fix_command: "codex login --device-auth",
                  first_seen: "2026-12-08T00:00:00Z",
                },
              ],
        },
      ],
    });
    const makePoolResponse = () => ({
      ...emptyPool,
      max_runners: 1,
      members: [
        {
          ...member,
          name: "sprite-alpha",
          organization: "example-org-one",
          runner_id: "rnr_sprite_alpha",
          status: codexReady ? "ready" : "awaiting_login",
          waiting_for: codexReady ? [] : [{ check: "provider", command: "codex login --device-auth" }],
        },
      ],
    });

    vi.stubGlobal("fetch", vi.fn(async (input: string) => {
      if (String(input).endsWith("/sprite-pool")) return new Response(JSON.stringify(makePoolResponse()));
      if (String(input).endsWith("/secrets/fly_sprites_token")) {
        return new Response(JSON.stringify({ kind: "fly_sprites_token", present: true, organization_slug: "example-org-one" }));
      }
      if (String(input).endsWith("/fleet")) return new Response(JSON.stringify(makeFleetResponse()));
      throw new Error(`Unexpected request ${input}`);
    }));

    const client = {
      account: {
        organization: { id: "org_example", name: "Example organization" },
        actor: { can_manage: true, can_manage_runners: false },
        projects: [{ id: "project_example", name: "Example project", can_write: true }],
        base_path: "/organizations/org_example",
      },
      http: { origin: "", apiBase: "/api/v2/organizations/org_example", csrfToken: "csrf" },
    } as unknown as ConversationClient;

    const rootRoute = createRootRoute({ component: Outlet });
    const runnersRoute = createRoute({
      getParentRoute: () => rootRoute,
      path: "/settings/runners",
      component: () => <RunnersSettings />,
    });
    const router = createRouter({
      routeTree: rootRoute.addChildren([runnersRoute]),
      history: createMemoryHistory({ initialEntries: ["/settings/runners"] }),
    });

    render(<ClientContext.Provider value={client}><RouterProvider router={router as never} /></ClientContext.Provider>);

    const spritesSection = within(await screen.findByTestId("fly-sprites-section"));
    const attentionButton = await spritesSection.findByRole("button", { name: /Needs attention/ });
    fireEvent.click(attentionButton);
    expect(await screen.findByText("codex login --device-auth")).toBeDefined();
    fireEvent.click(attentionButton);

    fireEvent.click(await screen.findByRole("button", { name: "Configure pool" }));
    const dialog = within(await screen.findByRole("dialog", { name: "Organization Sprite pool" }));
    expect(await dialog.findByText("codex login --device-auth")).toBeDefined();

    codexReady = true;
    fireEvent.click(dialog.getByRole("button", { name: "Reload pool" }));

    await waitFor(() => {
      expect(dialog.queryByText("codex login --device-auth")).toBeNull();
    });
    await waitFor(() => {
      expect(spritesSection.queryByRole("button", { name: /Needs attention/ })).toBeNull();
    });
    expect(screen.queryByText("codex login --device-auth")).toBeNull();
  });

  it("matches enrolled Sprite pool members strictly by runner_id across list and detail views", async () => {
    const baseRunner = fleet.runners[0]!;
    const readyRunner = {
      ...baseRunner,
      id: "rnr_shared_ready",
      machine_id: "machine_shared_ready",
      display_name: "sprite-shared-ready",
      hostname: "sprite-shared-ready.example.internal",
      health: "healthy",
      connection_health: "online",
      sprite: { name: "sprite-shared", organization: "example-org-one", status: "ready", can_wake: false, wake_failed: false },
      problems: [],
    };
    const waitingRunner = {
      ...baseRunner,
      id: "rnr_shared_waiting",
      machine_id: "machine_shared_waiting",
      display_name: "sprite-shared-waiting",
      hostname: "sprite-shared-waiting.example.internal",
      health: "needs_attention",
      connection_health: "online",
      sprite: { name: "sprite-shared", organization: "example-org-two", status: "awaiting_login", can_wake: false, wake_failed: false },
      problems: [
        {
          code: "backend_missing",
          subject: "claude_code",
          check: "provider sign-in",
          message: "not signed in",
          fix_hint: "Sign in on this runner, then wait for its next heartbeat.",
          fix_command: "claude auth login",
          first_seen: "2026-12-08T00:00:00Z",
        },
      ],
    };
    const poolWithOneRunnerId = {
      ...emptyPool,
      max_runners: 2,
      members: [
        {
          ...member,
          name: "sprite-shared",
          organization: "example-org-two",
          runner_id: "rnr_shared_waiting",
          status: "awaiting_login",
          waiting_for: [
            { check: "provider", command: "claude auth login" },
            { check: "commit_signing", command: "" },
          ],
        },
      ],
    };

    let poolReads = 0;
    vi.stubGlobal("fetch", vi.fn(async (input: string) => {
      if (String(input).endsWith("/sprite-pool")) {
        poolReads += 1;
        return new Response(JSON.stringify(poolWithOneRunnerId));
      }
      if (String(input).endsWith("/secrets/fly_sprites_token")) {
        return new Response(JSON.stringify({ kind: "fly_sprites_token", present: true, organization_slug: "example-org-one" }));
      }
      if (String(input).endsWith("/fleet")) {
        return new Response(JSON.stringify({ ...fleet, runners: [readyRunner, waitingRunner] }));
      }
      if (String(input).includes("/capacity") || String(input).includes("/host-history")) {
        return new Response(JSON.stringify({ suggestions: [], samples: [] }));
      }
      throw new Error(`Unexpected request ${input}`);
    }));

    const client = {
      account: {
        organization: { id: "org_example", name: "Example organization" },
        actor: { can_manage: true, can_manage_runners: false },
        projects: [{ id: "project_example", name: "Example project", can_write: true }],
        base_path: "/organizations/org_example",
      },
      http: { origin: "", apiBase: "/api/v2/organizations/org_example", csrfToken: "csrf" },
    } as unknown as ConversationClient;

    const mountRunners = (runnerId?: string) => {
      const rootRoute = createRootRoute({ component: Outlet });
      const runnersRoute = createRoute({
        getParentRoute: () => rootRoute,
        path: "/settings/runners",
        component: () => <RunnersSettings {...(runnerId ? { runnerId } : {})} />,
      });
      const router = createRouter({
        routeTree: rootRoute.addChildren([runnersRoute]),
        history: createMemoryHistory({ initialEntries: ["/settings/runners"] }),
      });
      return render(<ClientContext.Provider value={client}><RouterProvider router={router as never} /></ClientContext.Provider>);
    };

    const listRender = mountRunners();
    const spritesSection = within(await screen.findByTestId("fly-sprites-section"));
    const readyCard = (await spritesSection.findByText("sprite-shared-ready")).closest("article")!;
    const waitingCard = (await spritesSection.findByText("sprite-shared-waiting")).closest("article")!;
    expect(within(readyCard).queryByRole("button", { name: /Needs attention/ })).toBeNull();
    const waitingAttention = within(waitingCard).getByRole("button", { name: /Needs attention/ });
    fireEvent.click(waitingAttention);
    expect(await screen.findByText("sprite console -o example-org-two -s sprite-shared")).toBeDefined();
    expect(screen.getByText("claude auth login")).toBeDefined();
    expect(screen.getByTestId("sprite-commit-signing-guidance")).toBeDefined();
    expect(screen.queryByText("sprite console -o example-org-one -s sprite-shared")).toBeNull();
    listRender.unmount();

    const readsBeforeReadyDetail = poolReads;
    const readyDetailRender = mountRunners("rnr_shared_ready");
    await screen.findByRole("heading", { name: /sprite-shared-ready/ });
    await waitFor(() => {
      expect(poolReads).toBeGreaterThan(readsBeforeReadyDetail);
    });
    expect(screen.queryByText("claude auth login")).toBeNull();
    expect(screen.queryByTestId("sprite-commit-signing-guidance")).toBeNull();
    expect(screen.queryByText("sprite console -o example-org-one -s sprite-shared")).toBeNull();
    readyDetailRender.unmount();

    mountRunners("rnr_shared_waiting");
    await screen.findByRole("heading", { name: /sprite-shared-waiting/ });
    expect(await screen.findByText("sprite console -o example-org-two -s sprite-shared")).toBeDefined();
    expect(screen.getAllByText("claude auth login").length).toBeGreaterThan(0);
    expect(screen.getByTestId("sprite-commit-signing-guidance")).toBeDefined();
  });

  it("shows the Mac console command without speculative actions when a pool member is awaiting setup before its first readiness report", async () => {
    const freshMember = {
      ...member,
      name: "sprite-fresh-pool",
      organization: "example-org-two",
      allocation_project_id: "project_example",
      status: "awaiting_setup",
      waiting_for: [],
    };
    mountProjectControls({
      pool: { ...emptyPool, max_runners: 2, members: [freshMember] },
    });
    const controlsActions = within(await screen.findByTestId("sprite-setup-actions"));
    expect(controlsActions.getByText("Run on your Mac")).toBeDefined();
    expect(controlsActions.getByText("sprite console -o example-org-two -s sprite-fresh-pool")).toBeDefined();
    expect(controlsActions.queryByText("Run inside the Sprite")).toBeNull();
    expect(controlsActions.queryByText("codex login --device-auth")).toBeNull();
    expect(controlsActions.queryByText("claude auth login")).toBeNull();
    expect(controlsActions.queryByText("gh auth login --hostname github.com --git-protocol https")).toBeNull();
    expect(controlsActions.queryByText("gh auth setup-git")).toBeNull();
    expect(controlsActions.queryByText("detent hub runner setup-signing")).toBeNull();
    expect(controlsActions.queryByTestId("sprite-commit-signing-guidance")).toBeNull();
    cleanup();

    mountPool({ ...emptyPool, max_runners: 2, members: [freshMember] }, true);
    fireEvent.click(await screen.findByRole("button", { name: "Configure pool" }));
    const dialog = within(await screen.findByRole("dialog", { name: "Organization Sprite pool" }));
    const dialogActions = within(await dialog.findByTestId("sprite-setup-actions"));
    expect(dialogActions.getByText("Run on your Mac")).toBeDefined();
    expect(dialogActions.getByText("sprite console -o example-org-two -s sprite-fresh-pool")).toBeDefined();
    expect(dialogActions.queryByText("Run inside the Sprite")).toBeNull();
    expect(dialogActions.queryByText("codex login --device-auth")).toBeNull();
    expect(dialogActions.queryByText("claude auth login")).toBeNull();
    expect(dialogActions.queryByText("gh auth login --hostname github.com --git-protocol https")).toBeNull();
    expect(dialogActions.queryByText("gh auth setup-git")).toBeNull();
    expect(dialogActions.queryByText("detent hub runner setup-signing")).toBeNull();
    expect(dialogActions.queryByTestId("sprite-commit-signing-guidance")).toBeNull();
  });
});
