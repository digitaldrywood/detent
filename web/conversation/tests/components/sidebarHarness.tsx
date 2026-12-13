// @vitest-environment jsdom
import { render } from "@testing-library/react";
import type React from "react";
import {
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  RouterProvider,
} from "@tanstack/react-router";
import { vi } from "vitest";

import { useUiStateStore } from "../../src/uiStateStore.ts";
import ThreadSidebar from "../../src/components/Sidebar.tsx";
import { SidebarProvider } from "../../src/components/ui/sidebar.tsx";
import {
  publishSidebarData,
  usePublishProjectCounts,
  type ProjectCounts,
  SidebarDataProvider,
  type SidebarShellData,
} from "../../src/app/adapters/sidebarData.tsx";
import { useSettledOverrideStore } from "../../src/app/adapters/settledOverrides.ts";
import { ToastProvider } from "../../src/components/ui/toast.tsx";
import type { Conversation } from "../../src/contracts/index.ts";
import { ClientContext } from "../../src/app/client.ts";
import type { ConversationClient } from "../../src/runtime/bootstrap.ts";

export const PROJECTS = [
  { id: "proj_alpha", name: "alpha", can_write: true },
  { id: "proj_beta", name: "beta", can_write: true },
] as const;

export interface SidebarHarness {
  readonly onSelect: ReturnType<typeof vi.fn>;
  readonly onNewChat: ReturnType<typeof vi.fn>;
  readonly onNavigate: ReturnType<typeof vi.fn>;
  readonly navigated: string[];
  readonly setOrganization: (name: string) => void;
  readonly setCounts: (counts: ProjectCounts) => void;
}

/** Every shelf and override the sidebar persists, back to its first-run state. */
export function resetSidebarState(): void {
  window.localStorage.clear();
  useUiStateStore.setState({ sidebarProjectScopeKey: null, sidebarProjectWorkingSetKeys: [], sidebarProjectScopeAccountKey: null, sidebarProjectScopesByAccount: {} });
  useSettledOverrideStore.setState({ settledAtById: {}, unsettledAtById: {} });
}

export async function renderSidebar(
  overrides: Partial<SidebarShellData> = {},
  options: { readonly path?: string; readonly client?: ConversationClient; readonly counts?: ProjectCounts } = {},
): Promise<SidebarHarness> {
  const onSelect = vi.fn();
  const onNewChat = vi.fn();
  const onNavigate = vi.fn();
  const navigated: string[] = [];

  let data: SidebarShellData = {
    organizationName: "Example Organization",
    projects: [...PROJECTS],
    activeProjectId: "proj_alpha",
    onProjectChange: vi.fn(),
    conversations: [],
    serverResults: [],
    activeConversationId: null,
    onSelect,
    onNewChat,
    onRename: vi.fn(async () => undefined),
    attention: new Set<string>(),
    navigation: { activePath: options.path ?? "/chat", onNavigate },
    ...overrides,
  };
  publishSidebarData(data);

  function Counts() { usePublishProjectCounts(options.counts); return null; }
  const Mounted = (): React.ReactElement => (
    <ClientContext.Provider value={options.client ?? null}>
    <ToastProvider>
      <SidebarProvider>
        <Counts />
        <ThreadSidebar />
      </SidebarProvider>
    </ToastProvider>
    </ClientContext.Provider>
  );
  const root = createRootRoute();
  // Every route the copied sidebar navigates to renders the sidebar, so a
  // click resolves rather than throwing and the sidebar stays mounted across
  // it: the conversation route, the new-chat surface, the project scope, and
  // the footer's three destinations.
  const children = [
    "/chat",
    "/chat/c/$conversationId",
    "/chat/p/$projectId",
    "/diagnostics",
    "/settings",
    "/usage",
    "/work",
    "/work/changes",
  ].map((path) =>
    createRoute({ getParentRoute: () => root, path, component: Mounted }),
  );
  const router = createRouter({
    routeTree: root.addChildren(children),
    history: createMemoryHistory({ initialEntries: [options.path ?? "/chat"] }),
  });
  router.subscribe("onResolved", (event) => {
    navigated.push(event.toLocation.pathname);
  });
  // The router resolves its first match asynchronously; without this the
  // provider's first paint is the pending frame and nothing is in the DOM.
  await (router as unknown as { load: () => Promise<void> }).load();
  let providedCounts: ProjectCounts | undefined;
  const mounted = render(<SidebarDataProvider value={data} counts={providedCounts}><RouterProvider router={router as never} /></SidebarDataProvider>);
  const setOrganization = (organizationName: string) => {
    data = { ...data, organizationName };
    publishSidebarData(data);
    mounted.rerender(<SidebarDataProvider value={data} counts={providedCounts}><RouterProvider router={router as never} /></SidebarDataProvider>);
  };
  const setCounts = (counts: ProjectCounts) => {
    providedCounts = counts;
    mounted.rerender(<SidebarDataProvider value={data} counts={providedCounts}><RouterProvider router={router as never} /></SidebarDataProvider>);
  };
  return { onSelect, onNewChat, onNavigate, navigated, setOrganization, setCounts };
}

/** The row for a conversation, card or slim, as the copied sidebar renders it. */
export function rowFor(
  container: HTMLElement,
  title: string,
): HTMLElement | null {
  for (const row of container.querySelectorAll<HTMLElement>(
    "[data-testid='sidebar-row-card'], [data-testid='sidebar-row-slim']",
  )) {
    if (row.textContent?.includes(title)) return row;
  }
  return null;
}

export type { Conversation };
