// @vitest-environment jsdom
import {
  createMemoryHistory,
  createRootRoute,
  createRouter,
  RouterProvider,
} from "@tanstack/react-router";
import {
  act,
  cleanup,
  fireEvent,
  render,
  screen,
  waitFor,
  within,
} from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import * as Schema from "effect/Schema";

import { PrioritySettings } from "../../src/app/settings/PrioritySettings.tsx";
import { ClientContext } from "../../src/app/client.ts";
import type { ConversationClient } from "../../src/runtime/bootstrap.ts";
import {
  AccountBootstrap,
  type FleetResponse,
  type FleetRunner,
  type ProjectSummary,
} from "../../src/contracts/account.ts";
import accountFixture from "../../src/contracts/fixtures/account-bootstrap.json";
import { toastManager } from "../../src/components/ui/toast.tsx";
import { TooltipProvider } from "../../src/components/ui/tooltip.tsx";

const PROJECTS: readonly ProjectSummary[] = [
  {
    id: "prj_alpha",
    slug: "alpha",
    name: "Alpha",
    profile: "native",
    states: [],
    can_write: true,
    can_manage_runners: true,
    onboarding: { ready: true, steps: [] },
  },
  {
    id: "prj_beta",
    slug: "beta",
    name: "Beta",
    profile: "native",
    states: [],
    can_write: true,
    can_manage_runners: true,
    onboarding: { ready: true, steps: [] },
  },
  {
    id: "prj_gamma",
    slug: "gamma",
    name: "Gamma",
    profile: "github_compatible",
    states: [],
    can_write: true,
    can_manage_runners: true,
    onboarding: { ready: true, steps: [] },
  },
];

function makeRunner(
  overrides: Partial<FleetRunner> & {
    readonly id: string;
    readonly display_name: string;
  },
): FleetRunner {
  return {
    id: overrides.id,
    display_name: overrides.display_name,
    machine_id: overrides.machine_id ?? `m_${overrides.id}`,
    hostname: overrides.hostname ?? `${overrides.id}.local`,
    health: overrides.health ?? "healthy",
    state: overrides.state ?? "active",
    os: overrides.os ?? "linux",
    architecture: overrides.architecture ?? "amd64",
    host_capacity: overrides.host_capacity ?? 8,
    host_used: overrides.host_used ?? 1,
    capacity_limit: overrides.capacity_limit ?? 4,
    reported_capacity: overrides.reported_capacity ?? 4,
    provider_capacity: overrides.provider_capacity ?? [],
    last_heartbeat_at: overrides.last_heartbeat_at ?? "2026-12-11T15:00:00Z",
    leases: overrides.leases ?? [],
    editable: overrides.editable ?? true,
    can_edit_projects: overrides.can_edit_projects ?? true,
    can_convert_scope: overrides.can_convert_scope ?? true,
    revision: overrides.revision ?? 3,
    ...(overrides.capacity_configuration !== undefined
      ? { capacity_configuration: overrides.capacity_configuration }
      : {}),
    routing: overrides.routing ?? {
      scope: "projects",
      display_name: overrides.display_name,
      tags: [],
      state: "active",
      capacity_limit: overrides.capacity_limit ?? 4,
      project_ids: ["prj_alpha"],
      project_ranks: {},
      project_capacity_limits: {},
      isolation_tier: "sandbox",
      host_services: [],
      availability: { timezone: "", windows: [], hard_deadline: "" },
    },
  };
}

function defaultRunners(): FleetRunner[] {
  return [
    makeRunner({
      id: "run_dedicated",
      display_name: "Alpha Dedicated",
      capacity_limit: 4,
      capacity_configuration: {
        scope: "runner",
        dispatch_constraint: "none",
        runner_id: "run_dedicated",
        revision: 1,
        desired: 4,
        applied: null,
        effective: 3,
        status: "applied",
        limits: [],
        projects: {
          prj_alpha: { desired: 2, applied: 2, effective: 2, used: 1 },
        },
      },
      routing: {
        scope: "projects",
        display_name: "Alpha Dedicated",
        tags: [],
        state: "active",
        capacity_limit: 4,
        project_ids: ["prj_alpha"],
        project_ranks: {},
        project_capacity_limits: { prj_alpha: 2 },
        isolation_tier: "sandbox",
        host_services: [],
        availability: { timezone: "", windows: [], hard_deadline: "" },
      },
    }),
    makeRunner({
      id: "run_shared",
      display_name: "Shared Worker",
      capacity_limit: 6,
      capacity_configuration: {
        scope: "runner",
        dispatch_constraint: "none",
        runner_id: "run_shared",
        revision: 1,
        desired: 6,
        applied: null,
        effective: 2,
        status: "applied",
        limits: [],
        projects: {
          prj_alpha: { desired: null, applied: null, effective: 2, used: 0 },
          prj_beta: { desired: null, applied: null, effective: 2, used: 0 },
        },
      },
      routing: {
        scope: "projects",
        display_name: "Shared Worker",
        tags: [],
        state: "active",
        capacity_limit: 6,
        project_ids: ["prj_alpha", "prj_beta"],
        project_ranks: { prj_beta: 0 },
        project_capacity_limits: {},
        isolation_tier: "sandbox",
        host_services: [],
        availability: { timezone: "", windows: [], hard_deadline: "" },
      },
    }),
    makeRunner({
      id: "run_failover",
      display_name: "Org Failover",
      capacity_limit: 8,
      routing: {
        scope: "organization",
        display_name: "Org Failover",
        tags: [],
        state: "active",
        capacity_limit: 8,
        project_ids: [],
        project_ranks: { prj_alpha: 1, prj_beta: 2 },
        project_capacity_limits: { prj_alpha: 3, prj_beta: 4 },
        isolation_tier: "sandbox",
        host_services: [],
        availability: { timezone: "", windows: [], hard_deadline: "" },
      },
    }),
  ];
}

interface Deferred<T> {
  readonly promise: Promise<T>;
  readonly resolve: (value: T) => void;
  readonly reject: (reason?: unknown) => void;
}

const openDeferreds: Deferred<Response>[] = [];

function createDeferredResponse(): Deferred<Response> {
  let resolve!: (value: Response) => void;
  let reject!: (reason?: unknown) => void;
  const promise = new Promise<Response>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  const deferred = { promise, resolve, reject };
  openDeferreds.push(deferred);
  return deferred;
}

beforeEach(() => {
  vi.stubGlobal("PointerEvent", MouseEvent);
});

afterEach(() => {
  while (openDeferreds.length > 0) {
    openDeferreds.pop()?.resolve(new Response(JSON.stringify({}), { status: 200 }));
  }
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

function harness({
  role = "owner",
  canManageRunners = true,
  list = PROJECTS,
  runners: initialRunners = defaultRunners(),
  rankOutcome = "ok",
  routingOutcome = "ok",
  loadError = false,
  onRankPut,
  onFleetGet,
  onRoutingPut,
}: {
  readonly role?: string;
  readonly canManageRunners?: boolean;
  readonly list?: readonly ProjectSummary[];
  readonly runners?: FleetRunner[];
  readonly rankOutcome?: "ok" | "conflict" | "error";
  readonly routingOutcome?: "ok" | "conflict" | "error" | "network";
  readonly loadError?: boolean;
  readonly onRankPut?: (
    body: Record<string, unknown>,
    defaultApply: () => Response,
  ) => Promise<Response> | Response;
  readonly onFleetGet?: (
    callIndex: number,
    defaultResponse: () => Response,
  ) => Promise<Response> | Response;
  readonly onRoutingPut?: (
    runnerId: string,
    body: Record<string, unknown>,
    defaultApply: () => Response,
  ) => Promise<Response> | Response;
} = {}) {
  const rankWrites: Record<string, unknown>[] = [];
  const routingWrites: {
    readonly runnerId: string;
    readonly body: Record<string, unknown>;
  }[] = [];
  let order = list.map((project) => project.id);
  let rankRevision = 7;
  let fleetRunners = initialRunners.map((runner) => structuredClone(runner));
  let shouldFailLoad = loadError;
  let fleetGetCount = 0;

  vi.spyOn(globalThis, "fetch").mockImplementation(async (url, init) => {
    const path = String(url);
    if (path.endsWith("/project-rank")) {
      if (init?.method === "PUT") {
        const body = JSON.parse(String(init.body)) as Record<string, unknown>;
        rankWrites.push(body);
        const defaultApply = () => {
          if (rankOutcome === "conflict") {
            order = [...order].reverse();
            rankRevision = 9;
            return new Response(
              JSON.stringify({ code: "revision_conflict", message: "conflict" }),
              { status: 409 },
            );
          }
          if (rankOutcome === "error") {
            return new Response(
              JSON.stringify({ code: "unavailable", message: "failed" }),
              { status: 500 },
            );
          }
          order = body.project_ids as string[];
          rankRevision++;
          return new Response(
            JSON.stringify({ revision: rankRevision, project_ids: order }),
          );
        };
        if (onRankPut) return onRankPut(body, defaultApply);
        return defaultApply();
      }
      return new Response(
        JSON.stringify({ revision: rankRevision, project_ids: order }),
      );
    }

    if (path.endsWith("/projects")) {
      if (shouldFailLoad) {
        shouldFailLoad = false;
        return new Response(
          JSON.stringify({ code: "unavailable", message: "load failed" }),
          { status: 500 },
        );
      }
      return new Response(JSON.stringify(list));
    }

    if (path.endsWith("/fleet")) {
      fleetGetCount++;
      const defaultResponse = () => {
        const response: FleetResponse = {
          editable: canManageRunners,
          runners: structuredClone(fleetRunners),
          usage: { window_ends_at: "2026-12-31T00:00:00Z", allowances: {} },
          spend: null,
        };
        return new Response(JSON.stringify(response));
      };
      if (onFleetGet) return onFleetGet(fleetGetCount, defaultResponse);
      return defaultResponse();
    }

    const routingMatch = /\/runners\/([^/]+)\/routing$/.exec(path);
    if (routingMatch && init?.method === "PUT") {
      const runnerId = decodeURIComponent(routingMatch[1]!);
      const body = JSON.parse(String(init.body)) as Record<string, unknown>;
      routingWrites.push({ runnerId, body });
      const defaultApply = () => {
        if (routingOutcome === "network") {
          return new Response(
            JSON.stringify({ code: "unavailable", message: "Lost ack" }),
            { status: 503 },
          );
        }
        if (routingOutcome === "conflict") {
          return new Response(
            JSON.stringify({ code: "revision_conflict", message: "conflict" }),
            { status: 409 },
          );
        }
        if (routingOutcome === "error") {
          return new Response(
            JSON.stringify({
              code: "invalid_request",
              message: "Routing rejected",
            }),
            { status: 422 },
          );
        }
        fleetRunners = fleetRunners.map((runner) => {
          if (runner.id !== runnerId) return runner;
          const current = runner.routing!;
          return {
            ...runner,
            revision: (runner.revision ?? 0) + 1,
            routing: {
              ...current,
              scope:
                (body.scope as "projects" | "organization" | undefined) ??
                current.scope,
              project_ids: (body.project_ids as string[]) ?? current.project_ids,
              project_ranks:
                body.project_ranks !== undefined
                  ? (body.project_ranks as Record<string, number>)
                  : current.project_ranks,
              project_capacity_limits:
                body.project_capacity_limits !== undefined
                  ? (body.project_capacity_limits as Record<string, number>)
                  : current.project_capacity_limits,
            },
          };
        });
        return new Response(JSON.stringify({ ok: true }));
      };
      if (onRoutingPut) return onRoutingPut(runnerId, body, defaultApply);
      return defaultApply();
    }

    return new Response(JSON.stringify({}));
  });

  const account = Schema.decodeUnknownSync(AccountBootstrap)(accountFixture);
  const client = {
    http: {
      origin: "",
      apiBase: accountFixture.api_base,
      csrfToken: accountFixture.csrf_token,
    },
    account: {
      ...account,
      actor: {
        ...account.actor,
        role,
        can_manage: role === "owner" || role === "admin",
        can_manage_runners: canManageRunners,
      },
    },
  } as unknown as ConversationClient;

  const onNavigate = vi.fn();
  const route = createRootRoute({
    component: () => (
      <ClientContext.Provider value={client}>
        <TooltipProvider>
          <PrioritySettings onNavigate={onNavigate} />
        </TooltipProvider>
      </ClientContext.Provider>
    ),
  });
  const router = createRouter({
    routeTree: route,
    history: createMemoryHistory({ initialEntries: ["/"] }),
  });

  render(<RouterProvider router={router} />);
  return {
    rankWrites,
    routingWrites,
    onNavigate,
    getFleetGetCount: () => fleetGetCount,
  };
}

describe("PrioritySettings", () => {
  it("renders organization project priority order, runner roles, and configured vs effective capacity", async () => {
    harness();

    const table = await screen.findByRole("table", {
      name: "Project scheduling priority order",
    });
    const rows = within(table).getAllByRole("row").slice(1);
    expect(rows).toHaveLength(3);
    expect(within(rows[0]!).getByText("#1")).toBeTruthy();
    expect(within(rows[0]!).getByText("Alpha")).toBeTruthy();
    expect(within(rows[0]!).getByText("Dedicated")).toBeTruthy();
    expect(within(rows[0]!).getByText("Assigned")).toBeTruthy();
    expect(within(rows[0]!).getByText("Failover")).toBeTruthy();

    const sharedCard = screen.getByTestId("runner-assignment-run_shared");
    expect(within(sharedCard).getByText("Assigned (2)")).toBeTruthy();
    expect(within(sharedCard).getByText("Org order (#1)")).toBeTruthy();
    expect(within(sharedCard).getByText("Override: 0")).toBeTruthy();
    expect(
      within(sharedCard).getByRole("button", {
        name: "Slot limit for Alpha on Shared Worker: Inherits 6 · eff. 2",
      }),
    ).toBeTruthy();

    const failoverCard = screen.getByTestId("runner-assignment-run_failover");
    expect(
      within(failoverCard).getByRole("button", {
        name: "Slot limit for Gamma on Org Failover: Inherits 8 · eff. unknown",
      }),
    ).toBeTruthy();
  });

  it("defers committed live-region announcement until save resolves and preserves focus across boundary moves", async () => {
    const deferred = createDeferredResponse();
    let resolveApply!: () => Response;
    const { rankWrites } = harness({
      onRankPut: (_body, defaultApply) => {
        resolveApply = defaultApply;
        return deferred.promise;
      },
    });

    await screen.findByRole("table", {
      name: "Project scheduling priority order",
    });

    const moveBetaUp = screen.getByRole("button", { name: "Move Beta up" });
    moveBetaUp.focus();
    fireEvent.click(moveBetaUp);

    expect(
      screen.getByRole("status", { name: "Scheduling status" }).textContent,
    ).toBe("");

    await act(async () => {
      deferred.resolve(resolveApply());
    });

    await waitFor(() => {
      expect(rankWrites).toEqual([
        {
          expected_revision: 7,
          project_ids: ["prj_beta", "prj_alpha", "prj_gamma"],
        },
      ]);
    });

    await waitFor(() => {
      expect(
        screen.getByRole("status", { name: "Scheduling status" }).textContent,
      ).toContain("Saved. Beta, position 1 of 3");
    });
    expect(document.activeElement).toBe(
      screen.getByRole("button", { name: "Move Beta down" }),
    );
  });

  it("announces restored position on failed rank save and preserves focus", async () => {
    harness({ rankOutcome: "error" });

    await screen.findByRole("table", {
      name: "Project scheduling priority order",
    });

    const moveBetaUp = screen.getByRole("button", { name: "Move Beta up" });
    moveBetaUp.focus();
    fireEvent.click(moveBetaUp);

    await waitFor(() => {
      expect(
        screen.getByRole("status", { name: "Scheduling status" }).textContent,
      ).toContain(
        "Could not save project order. Restored Beta, position 2 of 3",
      );
    });
    expect(document.activeElement).toBe(
      screen.getByRole("button", { name: "Move Beta up" }),
    );
  });

  it("reloads, toasts, and announces when project rank returns 409 conflict", async () => {
    const toastSpy = vi.spyOn(toastManager, "add");
    harness({ rankOutcome: "conflict" });

    await screen.findByRole("table", {
      name: "Project scheduling priority order",
    });

    fireEvent.click(screen.getByRole("button", { name: "Move Alpha down" }));

    await waitFor(() => {
      expect(toastSpy).toHaveBeenCalledWith(
        expect.objectContaining({
          type: "info",
          title: "Project order changed elsewhere. Showing the latest order.",
        }),
      );
    });
    expect(
      screen.getByRole("status", { name: "Scheduling status" }).textContent,
    ).toContain("Project order changed elsewhere. Reloaded latest order.");
  });

  it("reorders projects via keyboard Space + ArrowDown + Space on the drag handle", async () => {
    const { rankWrites } = harness();

    await screen.findByRole("table", {
      name: "Project scheduling priority order",
    });

    const handle = screen.getByRole("button", { name: "Reorder Alpha" });
    fireEvent.keyDown(handle, { key: " ", code: "Space" });
    fireEvent.keyDown(handle, { key: "ArrowDown" });
    fireEvent.keyDown(handle, { key: " ", code: "Space" });

    await waitFor(() => {
      expect(rankWrites).toEqual([
        {
          expected_revision: 7,
          project_ids: ["prj_beta", "prj_alpha", "prj_gamma"],
        },
      ]);
    });
  });

  it("clears removed project's rank override (including {}) and preserves other projects on remove -> reload -> re-add", async () => {
    const runners = [
      makeRunner({
        id: "run_shared",
        display_name: "Shared Worker",
        capacity_limit: 6,
        routing: {
          scope: "projects",
          display_name: "Shared Worker",
          tags: [],
          state: "active",
          capacity_limit: 6,
          project_ids: ["prj_alpha", "prj_beta"],
          project_ranks: { prj_beta: 0 },
          project_capacity_limits: { prj_alpha: 3, prj_beta: 2 },
          isolation_tier: "sandbox",
          host_services: [],
          availability: { timezone: "", windows: [], hard_deadline: "" },
        },
      }),
    ];
    const { routingWrites } = harness({ runners });

    await screen.findByTestId("runner-assignment-run_shared");

    fireEvent.click(
      screen.getByRole("button", { name: "Remove Beta from Shared Worker" }),
    );

    await waitFor(() => {
      expect(routingWrites).toHaveLength(1);
    });
    expect(routingWrites[0]!.body.project_ids).toEqual(["prj_alpha"]);
    expect(routingWrites[0]!.body.project_ranks).toEqual({});
    expect(routingWrites[0]!.body.project_capacity_limits).toEqual({
      prj_alpha: 3,
    });

    fireEvent.click(
      await screen.findByRole("button", {
        name: "Add project to Shared Worker",
      }),
    );
    fireEvent.click(await screen.findByRole("menuitem", { name: "Beta" }));

    await waitFor(() => {
      expect(routingWrites).toHaveLength(2);
    });
    const sharedCard = screen.getByTestId("runner-assignment-run_shared");
    await waitFor(() => {
      expect(within(sharedCard).getByText("Org order (#2)")).toBeTruthy();
    });
    expect(within(sharedCard).queryByText("Override: 0")).toBeNull();
    expect(
      within(sharedCard).getByRole("button", {
        name: "Slot limit for Alpha on Shared Worker: Max 3 · eff. unknown",
      }),
    ).toBeTruthy();
  });

  it("collects selected projects before converting an org-wide runner and retains limits/overrides for kept projects", async () => {
    const user = userEvent.setup();
    const { routingWrites } = harness();

    await screen.findByTestId("runner-assignment-run_failover");

    await user.click(
      screen.getByRole("combobox", { name: "Scope for Org Failover" }),
    );
    await user.click(
      await screen.findByRole("option", { name: "Selected projects" }),
    );

    const dialog = await screen.findByRole("dialog", {
      name: "Select projects for Org Failover",
    });
    expect(routingWrites).toHaveLength(0);

    const betaCheckbox = within(dialog).getByRole("checkbox", { name: "Beta" });
    await user.click(betaCheckbox);

    await user.click(within(dialog).getByRole("button", { name: "Save scope" }));

    await waitFor(() => {
      expect(routingWrites).toHaveLength(1);
    });
    expect(routingWrites[0]!.runnerId).toBe("run_failover");
    expect(routingWrites[0]!.body.scope).toBe("projects");
    expect(routingWrites[0]!.body.project_ids).toEqual(["prj_alpha"]);
    expect(routingWrites[0]!.body.project_capacity_limits).toEqual({
      prj_alpha: 3,
    });
    expect(routingWrites[0]!.body.project_ranks).toEqual({ prj_alpha: 1 });
  });

  it("merges rank save without clobbering concurrent runner edit and drops out-of-order fleet refreshes", async () => {
    const deferredRank = createDeferredResponse();
    let applyRank!: () => Response;
    const deferredFleet1 = createDeferredResponse();
    let applyFleet1!: () => Response;
    let fleetCall = 0;

    const { routingWrites } = harness({
      onRankPut: (_body, defaultApply) => {
        applyRank = defaultApply;
        return deferredRank.promise;
      },
      onFleetGet: (callIndex, defaultResponse) => {
        fleetCall = callIndex;
        if (callIndex === 2) {
          applyFleet1 = defaultResponse;
          return deferredFleet1.promise;
        }
        return defaultResponse();
      },
    });

    await screen.findByRole("table", {
      name: "Project scheduling priority order",
    });

    fireEvent.click(screen.getByRole("button", { name: "Move Alpha down" }));

    fireEvent.click(
      screen.getByRole("button", { name: "Add project to Alpha Dedicated" }),
    );
    fireEvent.click(await screen.findByRole("menuitem", { name: "Gamma" }));

    await waitFor(() => {
      expect(routingWrites).toHaveLength(1);
      expect(fleetCall).toBe(2);
    });

    fireEvent.click(
      screen.getByRole("button", { name: "Remove Beta from Shared Worker" }),
    );

    await waitFor(() => {
      expect(routingWrites).toHaveLength(2);
      expect(fleetCall).toBe(3);
    });

    await waitFor(() => {
      const sharedCard = screen.getByTestId("runner-assignment-run_shared");
      expect(within(sharedCard).getAllByText("Dedicated").length).toBeGreaterThan(0);
    });

    await act(async () => {
      deferredFleet1.resolve(applyFleet1());
      deferredRank.resolve(applyRank());
    });

    const table = screen.getByRole("table", {
      name: "Project scheduling priority order",
    });
    await waitFor(() => {
      const rows = within(table).getAllByRole("row").slice(1);
      expect(within(rows[0]!).getByText("Beta")).toBeTruthy();
    });
    const sharedCard = screen.getByTestId("runner-assignment-run_shared");
    expect(within(sharedCard).getAllByText("Dedicated").length).toBeGreaterThan(0);
  });

  it("retries uncertain routing PUT with the exact same idempotency_key and payload", async () => {
    let failOnce = true;
    const { routingWrites } = harness({
      onRoutingPut: (_runnerId, _body, defaultApply) => {
        if (failOnce) {
          failOnce = false;
          return new Response(
            JSON.stringify({ code: "unavailable", message: "Lost ack" }),
            { status: 503 },
          );
        }
        return defaultApply();
      },
    });

    await screen.findByTestId("runner-assignment-run_shared");

    fireEvent.click(
      screen.getByRole("button", {
        name: "Slot limit for Alpha on Shared Worker: Inherits 6 · eff. 2",
      }),
    );
    const input = await screen.findByLabelText("Project slot limit");
    fireEvent.change(input, { target: { value: "2" } });
    fireEvent.click(screen.getByRole("button", { name: "Save" }));

    const retryButton = await screen.findByRole("button", {
      name: "Retry save",
    });
    expect(routingWrites).toHaveLength(1);
    const firstKey = routingWrites[0]!.body.idempotency_key;
    expect(typeof firstKey).toBe("string");

    fireEvent.click(retryButton);

    await waitFor(() => {
      expect(routingWrites).toHaveLength(2);
    });
    expect(routingWrites[1]!.body.idempotency_key).toBe(firstKey);
    expect(routingWrites[1]!.body).toEqual(routingWrites[0]!.body);
  });

  it("separates successful routing PUT from failed GET refresh and retries GET only", async () => {
    let failSecondFleetGet = true;
    const { routingWrites, getFleetGetCount } = harness({
      onFleetGet: (callIndex, defaultResponse) => {
        if (callIndex === 2 && failSecondFleetGet) {
          failSecondFleetGet = false;
          return new Response(
            JSON.stringify({ code: "unavailable", message: "Fleet read failed" }),
            { status: 500 },
          );
        }
        return defaultResponse();
      },
    });

    await screen.findByTestId("runner-assignment-run_dedicated");

    fireEvent.click(
      screen.getByRole("button", { name: "Remove Alpha from Alpha Dedicated" }),
    );

    const refreshButton = await screen.findByRole("button", {
      name: "Refresh",
    });
    expect(routingWrites).toHaveLength(1);
    expect(
      screen.getByText(
        "Runner changes were saved, but the latest runner state could not be refreshed.",
      ),
    ).toBeTruthy();

    fireEvent.click(refreshButton);

    await waitFor(() => {
      expect(getFleetGetCount()).toBe(3);
    });
    expect(routingWrites).toHaveLength(1);
    await waitFor(() => {
      const card = screen.getByTestId("runner-assignment-run_dedicated");
      expect(within(card).getByText("Unassigned")).toBeTruthy();
    });
  });

  it("sets and clears a per-runner project priority override", async () => {
    const { routingWrites } = harness();

    await screen.findByTestId("runner-assignment-run_shared");

    fireEvent.click(
      screen.getByRole("button", {
        name: "Priority override for Beta on Shared Worker: Override: 0",
      }),
    );

    const input = await screen.findByLabelText("Runner priority rank");
    fireEvent.change(input, { target: { value: "5" } });
    fireEvent.click(screen.getByRole("button", { name: "Save" }));

    await waitFor(() => {
      expect(routingWrites).toHaveLength(1);
    });
    expect(routingWrites[0]!.body.project_ranks).toEqual({ prj_beta: 5 });

    await waitFor(() => {
      expect(
        screen.getByRole("button", {
          name: "Priority override for Beta on Shared Worker: Override: 5",
        }),
      ).toBeTruthy();
    });

    fireEvent.click(
      screen.getByRole("button", {
        name: "Priority override for Beta on Shared Worker: Override: 5",
      }),
    );
    fireEvent.click(await screen.findByRole("button", { name: "Reset" }));

    await waitFor(() => {
      expect(routingWrites).toHaveLength(2);
    });
    expect(routingWrites[1]!.body.project_ranks).toEqual({});
  });

  it("hides write controls for read-only members", async () => {
    harness({
      role: "member",
      canManageRunners: false,
      runners: defaultRunners().map((runner) => ({
        ...runner,
        editable: false,
        can_edit_projects: false,
        can_convert_scope: false,
      })),
    });

    await screen.findByRole("table", {
      name: "Project scheduling priority order",
    });

    expect(screen.queryByRole("button", { name: "Move Alpha down" })).toBeNull();
    expect(
      screen.queryByRole("button", { name: "Add project to Alpha Dedicated" }),
    ).toBeNull();
    expect(
      screen.queryByRole("button", { name: "Remove Alpha from Alpha Dedicated" }),
    ).toBeNull();
  });

  it("shows an error alert and retries on load failure", async () => {
    harness({ loadError: true });

    await screen.findByText("Scheduling priority is not available");
    await act(async () => {
      fireEvent.click(screen.getByRole("button", { name: "Try again" }));
    });

    await screen.findByRole("table", {
      name: "Project scheduling priority order",
    });
  });
});
