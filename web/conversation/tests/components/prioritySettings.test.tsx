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
import { afterEach, describe, expect, it, vi } from "vitest";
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
  overrides: Partial<FleetRunner> & { readonly id: string; readonly display_name: string },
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
        project_ranks: {},
        project_capacity_limits: {},
        isolation_tier: "sandbox",
        host_services: [],
        availability: { timezone: "", windows: [], hard_deadline: "" },
      },
    }),
  ];
}

afterEach(() => {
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
}: {
  readonly role?: string;
  readonly canManageRunners?: boolean;
  readonly list?: readonly ProjectSummary[];
  readonly runners?: FleetRunner[];
  readonly rankOutcome?: "ok" | "conflict" | "error";
  readonly routingOutcome?: "ok" | "conflict" | "error";
  readonly loadError?: boolean;
} = {}) {
  const rankWrites: Record<string, unknown>[] = [];
  const routingWrites: { readonly runnerId: string; readonly body: Record<string, unknown> }[] = [];
  let order = list.map((project) => project.id);
  let rankRevision = 7;
  let fleetRunners = initialRunners.map((runner) => structuredClone(runner));
  let shouldFailLoad = loadError;

  vi.spyOn(globalThis, "fetch").mockImplementation(async (url, init) => {
    const path = String(url);
    if (path.endsWith("/project-rank")) {
      if (init?.method === "PUT") {
        const body = JSON.parse(String(init.body)) as Record<string, unknown>;
        rankWrites.push(body);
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
      const response: FleetResponse = {
        editable: canManageRunners,
        runners: fleetRunners,
        usage: { window_ends_at: "2026-12-31T00:00:00Z", allowances: {} },
        spend: null,
      };
      return new Response(JSON.stringify(response));
    }

    const routingMatch = /\/runners\/([^/]+)\/routing$/.exec(path);
    if (routingMatch && init?.method === "PUT") {
      const runnerId = decodeURIComponent(routingMatch[1]!);
      const body = JSON.parse(String(init.body)) as Record<string, unknown>;
      routingWrites.push({ runnerId, body });
      if (routingOutcome === "conflict") {
        return new Response(
          JSON.stringify({ code: "revision_conflict", message: "conflict" }),
          { status: 409 },
        );
      }
      if (routingOutcome === "error") {
        return new Response(
          JSON.stringify({ code: "invalid_request", message: "Routing rejected" }),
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
            scope: (body.scope as "projects" | "organization" | undefined) ?? current.scope,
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
  return { rankWrites, routingWrites, onNavigate };
}

describe("PrioritySettings", () => {
  it("renders organization project priority order and at-a-glance runner roles", async () => {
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

    expect(within(rows[1]!).getByText("#2")).toBeTruthy();
    expect(within(rows[1]!).getByText("Beta")).toBeTruthy();
    expect(within(rows[1]!).getByText("P0")).toBeTruthy();

    const sharedCard = screen.getByTestId("runner-assignment-run_shared");
    expect(within(sharedCard).getByText("Assigned (2)")).toBeTruthy();
    expect(within(sharedCard).getByText("Override: 0")).toBeTruthy();
  });

  it("reorders projects with accessible Move up and Move down buttons", async () => {
    const { rankWrites } = harness();

    await screen.findByRole("table", {
      name: "Project scheduling priority order",
    });

    const moveAlphaUp = screen.getByRole("button", { name: "Move Alpha up" });
    expect((moveAlphaUp as HTMLButtonElement).disabled).toBe(true);

    const moveGammaDown = screen.getByRole("button", { name: "Move Gamma down" });
    expect((moveGammaDown as HTMLButtonElement).disabled).toBe(true);

    fireEvent.click(screen.getByRole("button", { name: "Move Alpha down" }));

    await waitFor(() => {
      expect(rankWrites).toEqual([
        {
          expected_revision: 7,
          project_ids: ["prj_beta", "prj_alpha", "prj_gamma"],
        },
      ]);
    });

    const table = screen.getByRole("table", {
      name: "Project scheduling priority order",
    });
    const rows = within(table).getAllByRole("row").slice(1);
    expect(within(rows[0]!).getByText("Beta")).toBeTruthy();
    expect(within(rows[1]!).getByText("Alpha")).toBeTruthy();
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

  it("reloads and shows an info toast when project rank returns 409 conflict", async () => {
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
  });

  it("removes a runner from a project and strips its per-project capacity limit", async () => {
    const { routingWrites } = harness();

    await screen.findByTestId("runner-assignment-run_dedicated");

    fireEvent.click(
      screen.getByRole("button", { name: "Remove Alpha from Alpha Dedicated" }),
    );

    await waitFor(() => {
      expect(routingWrites).toHaveLength(1);
    });
    expect(routingWrites[0]!.runnerId).toBe("run_dedicated");
    expect(routingWrites[0]!.body.project_ids).toEqual([]);
    expect(routingWrites[0]!.body.project_capacity_limits).toEqual({});
    expect(typeof routingWrites[0]!.body.idempotency_key).toBe("string");

    await waitFor(() => {
      const card = screen.getByTestId("runner-assignment-run_dedicated");
      expect(within(card).getByText("Unassigned")).toBeTruthy();
    });
  });

  it("adds a project to a runner via the + Add project menu", async () => {
    const { routingWrites } = harness();

    await screen.findByTestId("runner-assignment-run_dedicated");

    fireEvent.click(
      screen.getByRole("button", { name: "Add project to Alpha Dedicated" }),
    );

    const gammaItem = await screen.findByRole("menuitem", { name: "Gamma" });
    fireEvent.click(gammaItem);

    await waitFor(() => {
      expect(routingWrites).toHaveLength(1);
    });
    expect(routingWrites[0]!.runnerId).toBe("run_dedicated");
    expect(routingWrites[0]!.body.project_ids).toEqual(["prj_alpha", "prj_gamma"]);

    await waitFor(() => {
      const card = screen.getByTestId("runner-assignment-run_dedicated");
      expect(within(card).getByText("Assigned (2)")).toBeTruthy();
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

  it("sets a per-runner project capacity limit with an idempotency key", async () => {
    const { routingWrites } = harness();

    await screen.findByTestId("runner-assignment-run_shared");

    fireEvent.click(
      screen.getByRole("button", {
        name: "Slot limit for Alpha on Shared Worker: Inherits 6",
      }),
    );

    const input = await screen.findByLabelText("Project slot limit");
    fireEvent.change(input, { target: { value: "2" } });
    fireEvent.click(screen.getByRole("button", { name: "Save" }));

    await waitFor(() => {
      expect(routingWrites).toHaveLength(1);
    });
    expect(routingWrites[0]!.body.project_capacity_limits).toEqual({
      prj_alpha: 2,
    });
    expect(typeof routingWrites[0]!.body.idempotency_key).toBe("string");
  });

  it("hides write controls for read-only members", async () => {
    harness({ role: "member", canManageRunners: false, runners: defaultRunners().map((r) => ({ ...r, editable: false, can_edit_projects: false, can_convert_scope: false })) });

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
