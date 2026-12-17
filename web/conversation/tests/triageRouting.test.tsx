// @vitest-environment jsdom
import { createMemoryHistory, Outlet } from "@tanstack/react-router";
import { RouterProvider } from "@tanstack/react-router";
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import type React from "react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

import { ClientContext } from "../src/app/client.ts";
import { SidebarSearchProvider } from "../src/app/adapters/sidebarData.tsx";
import { makeRouter } from "../src/app/router.tsx";
import { clearBoardCache } from "../src/app/work/lib/boardStore.ts";
import { NewIssueProvider } from "../src/app/work/NewIssue.tsx";
import { SidebarProvider } from "../src/components/ui/sidebar.tsx";
import account from "../src/contracts/fixtures/account-bootstrap.json";
import { resetHubPaths } from "../src/runtime/basePath.ts";
import { loadBootstrap, type ConversationClient } from "../src/runtime/bootstrap.ts";
import { workPaginationFixture } from "./workPaginationFixture.ts";

const shell = vi.hoisted(() => ({ projectId: "proj_alpha" as string | null, wrap: null as null | ((children: React.ReactNode) => React.ReactNode) }));
vi.mock("../src/app/App.tsx", () => ({
  Shell: () => shell.wrap!(<Outlet />),
  useShell: () => ({ projectId: shell.projectId, conversations: [], connection: { tone: "dc-ok", label: "Connected", detail: null, tooltip: "Fixture" } }),
}));

const bootstrap = {
  ...account,
  organization: { ...account.organization, slug: "example-org" },
  projects: ["alpha", "beta"].map((slug) => ({ ...account.projects[0]!, id: `proj_${slug}`, name: slug, slug })),
};

beforeEach(async () => {
  shell.projectId = "proj_alpha";
  finished.value = false;
  await loadBootstrap("", async () => Response.json(bootstrap));
});

afterEach(() => {
  cleanup();
  clearBoardCache();
  resetHubPaths();
  document.head.querySelector('meta[name="detent-router-base"]')?.remove();
  vi.unstubAllGlobals();
  globalThis.localStorage.clear();
});

const finished = { value: false };

function session(id: string) {
  return {
    organization_id: "org_example", project_id: "proj_alpha", id, title: `Session ${id}`, source_kind: "manual", status: "active",
    created_at: "2026-12-15T00:00:00Z", updated_at: "2026-12-15T00:00:00Z",
    total_items: 1, pending_items: finished.value ? 0 : 1, applied_items: 0, decided_items: 0, edited_items: 0, failed_items: 0,
  };
}

async function open(path: string, readable = true) {
  if (readable) {
    const meta = document.createElement("meta");
    meta.name = "detent-router-base";
    meta.content = "/example-org";
    document.head.append(meta);
  }
  const fixture = workPaginationFixture();
  await fixture.control();
  const fetch: typeof fixture.fetch = async (input, init) => {
    const path = new URL(input, "http://fixture.test").pathname;
    const slug = /\/readable\/([^/]+)$/.exec(path)?.[1];
    if (slug !== undefined) return Response.json({ project_id: `proj_${slug}`, work_item_id: "" });
    const match = /\/projects\/([^/]+)\/triage-sessions(?:\/([^/]+))?$/.exec(path);
    if (match === null) return fixture.fetch(input, init);
    const reqProjectId = match[1]!;
    if (match[2] === undefined) {
      if (reqProjectId === "proj_beta") return Response.json({ sessions: [] });
      return Response.json({ sessions: [session("ts_1"), session("ts_2")] });
    }
    if (!["ts_1", "ts_2"].includes(match[2])) return Response.json({ code: "not_found", message: "Triage session not found" }, { status: 404 });
    return Response.json({
      session: session(match[2]),
      items: [{
        work_item_id: `wi_${match[2]}`, session_id: match[2], bucket_key: "ready", bucket_label: "Ready", bucket_order: 0, item_order: 0,
        ai_recommendation: "none", staged_action: "none", decision_origin: "none", applied_at: null, updated_at: "2026-12-15T00:00:00Z",
      }],
    });
  };
  vi.stubGlobal("fetch", fetch);
  const client = { ...fixture.client, account: bootstrap } as unknown as ConversationClient;
  shell.wrap = (children) => (
    <SidebarProvider><SidebarSearchProvider work><NewIssueProvider>{children}</NewIssueProvider></SidebarSearchProvider></SidebarProvider>
  );
  const history = createMemoryHistory({ initialEntries: [path] });
  const router = makeRouter(history);
  render(<ClientContext.Provider value={client}><RouterProvider router={router} /></ClientContext.Provider>);
  return history;
}

const heading = (id: string) => screen.findByRole("heading", { name: `Session ${id}` }, { timeout: 5000 });
const board = () => screen.findByTestId("board-triage-backlog", undefined, { timeout: 5000 });

it("gives an open session its own page and returns to the exact board", async () => {
  const history = await open("/example-org/work?completed=1h");
  fireEvent.click(await screen.findByRole("button", { name: "Resume Triage (1 left)" }, { timeout: 5000 }));
  await heading("ts_1");
  expect(history.location.href).toBe("/example-org/alpha/triage/ts_1");

  await act(async () => history.back());
  await board();
  expect(history.location.href).toBe("/example-org/work?completed=1h");
  await act(async () => history.forward());
  await heading("ts_1");

  fireEvent.click(screen.getByRole("button", { name: "Back to Board" }));
  await board();
  expect(history.location.href).toBe("/example-org/work?completed=1h");
});

it("reopens the exact session from a direct link and switches by path", async () => {
  const history = await open("/example-org/alpha/triage/ts_2");
  await heading("ts_2");
  fireEvent.click(await screen.findByTestId("triage-session-switcher"));
  fireEvent.click(await screen.findByTestId("triage-switch-ts_1"));
  await heading("ts_1");
  expect(history.location.href).toBe("/example-org/alpha/triage/ts_1");
});

it("uses the project ID path where readable pages are not served", async () => {
  const history = await open("/work/p/proj_alpha/triage/ts_2", false);
  await heading("ts_2");
  fireEvent.click(screen.getByRole("button", { name: "Back to Board" }));
  await board();
  expect(history.location.pathname).toBe("/work");
});

it("explains a link to a missing session", async () => {
  await open("/example-org/alpha/triage/ts_gone");
  expect((await screen.findByRole("alert", undefined, { timeout: 5000 })).textContent).toContain("Triage session not found");
  fireEvent.click(screen.getByRole("button", { name: "Back to Board" }));
  await board();
});

it("leaves triage when the sidebar moves to another project", async () => {
  shell.projectId = "proj_beta";
  const history = await open("/example-org/alpha/triage/ts_1");
  await board();
  await waitFor(() => expect(history.location.pathname).toBe("/example-org/work"));
});

it("offers a new session once every issue in the open ones has moved on", async () => {
  finished.value = true;
  await open("/example-org/work");
  expect(await screen.findByRole("button", { name: "Triage Backlog" }, { timeout: 5000 })).toBeTruthy();
  await act(async () => {});
  expect(screen.queryByRole("button", { name: /Resume Triage/ })).toBeNull();
});

it("shows a project dropdown for Triage Backlog when All is selected and opens existing or new triage", async () => {
  shell.projectId = null;
  const history = await open("/example-org/work");
  const trigger = await board();
  fireEvent.click(trigger);
  expect(await screen.findByTestId("board-triage-project-proj_alpha")).toBeTruthy();
  expect(screen.getByTestId("board-triage-project-proj_beta")).toBeTruthy();

  // Picking a project with an active session jumps straight into it and Back returns to All.
  fireEvent.click(screen.getByTestId("board-triage-project-proj_alpha"));
  await heading("ts_1");
  expect(history.location.href).toBe("/example-org/alpha/triage/ts_1");
  fireEvent.click(screen.getByRole("button", { name: "Back to Board" }));
  await board();
  expect(history.location.href).toBe("/example-org/work");

  // Picking a project with no open sessions opens the launcher dialog for that project.
  fireEvent.click(await board());
  fireEvent.click(await screen.findByTestId("board-triage-project-proj_beta"));
  const dialog = await screen.findByRole("dialog");
  expect(dialog.textContent).toContain("Review and batch-apply decisions for beta.");
});
