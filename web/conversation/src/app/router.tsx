import { resolveReadable, redirectLegacyIssue, redirectLegacyProject } from "./work/readableRoutes.ts";
// Routes.
//
// The hub serves the application shell for every non-API path.
// The router's basepath is the hub's base path
// (`/` at the root of an origin, `/organizations/ORG` behind the shared Cloud
// entry), and every path below is absolute within it. Chat lives under
// `/chat`, Work under `/work`, and `routes.account.tsx` adds the account,
// settings, project and fleet screens.
import {
  createRootRoute,
  createRoute,
  createRouter,
  lazyRouteComponent,
  Outlet,
  redirect,
  useRouterState,
  useRouter,
  type ErrorComponentProps,
  type AnyRoute,
  type RouterHistory,
} from "@tanstack/react-router";
import type { ReactElement } from "react";

import { Button } from "../components/ui/button.tsx";
import { WorkApiError } from "./work/lib/workHttp.ts";

import { Shell } from "./App.tsx";
import { accountRoutes } from "./routes.account.tsx";
import { SupportRoute } from "./account/Support.tsx";
import { routerBasePath, withoutBasePath } from "../runtime/basePath.ts";
import { plainSearchOptions } from "./lib/searchParams.ts";
import { lastAccountBootstrap } from "../runtime/bootstrap.ts";

// --- Design system (dev builds only) ----------------------------------------
//
// `/design-system` is the component gallery (`src/design-system/gallery`). It
// exists only when `import.meta.env.DEV` is true: production builds replace
// that with `false`, so the routes, the lazy import and the gallery chunk are
// dropped from the bundle. It renders outside the Shell — no sidebar, no
// conversation list — because it is a viewer of components, not a screen of
// the app, and each specimen frame is a page of its own.

/** True for the gallery and its specimen frames. */
export function isDesignSystemPath(pathname: string): boolean {
  return pathname === "/design-system" || pathname.startsWith("/design-system/");
}

/** The gallery routes, or none outside a dev build. */
export function designSystemRoutes(parent: AnyRoute, dev: boolean): AnyRoute[] {
  if (!dev) return [];
  const gallery = lazyRouteComponent(() => import("../design-system/gallery/Gallery.tsx"), "GalleryRoute");
  const frame = lazyRouteComponent(() => import("../design-system/gallery/Gallery.tsx"), "FrameRoute");
  return [
    createRoute({ getParentRoute: () => parent, path: "/design-system", component: gallery }),
    createRoute({ getParentRoute: () => parent, path: "/design-system/$entryId", component: gallery }),
    createRoute({
      getParentRoute: () => parent,
      path: "/design-system/frame/$entryId/$specimenId",
      component: frame,
    }),
  ] as unknown as AnyRoute[];
}

/** The Shell everywhere except the dev-only gallery, which brings its own chrome. */
function DevRoot(): ReactElement {
  const pathname: string = useRouterState({ select: (state) => withoutBasePath(state.location.pathname, routerBasePath()) });
  return isDesignSystemPath(pathname) ? <Outlet /> : <Shell />;
}

const rootRoute = createRootRoute({ component: import.meta.env.DEV ? DevRoot : Shell });

// Each screen is its own chunk, fetched the first time its route matches, so
// the entry carries the shell and nothing a reader has not opened yet.
const NewChat = lazyRouteComponent(() => import("./ChatRoutes.tsx"), "NewChat");
const ConversationRoute = lazyRouteComponent(() => import("./ChatRoutes.tsx"), "ConversationRoute");
const ProjectNewChat = lazyRouteComponent(() => import("./ChatRoutes.tsx"), "ProjectNewChat");
const AllProjectsWorkBoard = lazyRouteComponent(() => import("./work/WorkRoutes.tsx"), "AllProjectsWorkBoard");
const ProjectWorkBoard = lazyRouteComponent(() => import("./work/WorkRoutes.tsx"), "ProjectWorkBoard");
const ReadableProjectBoard = lazyRouteComponent(() => import("./work/WorkRoutes.tsx"), "ReadableProjectWorkBoard");
const TriagePage = lazyRouteComponent(() => import("./work/TriagePage.tsx"), "TriagePage");
const ChangesPage = lazyRouteComponent(() => import("./work/ChangesPage.tsx"), "ChangesPage");
const IssuePage = lazyRouteComponent(() => import("./work/IssuePage.tsx"), "IssuePage");
const ChangeRequestPage = lazyRouteComponent(() => import("./work/ChangeRequestPage.tsx"), "ChangeRequestPage");
const MyIssues = lazyRouteComponent(() => import("./reporter/MyIssues.tsx"), "MyIssues");
const ConnectAI = lazyRouteComponent(() => import("./reporter/ConnectAI.tsx"), "ConnectAI");
const ReporterLanding = lazyRouteComponent(() => import("./reporter/ReporterShell.tsx"), "ReporterLanding");
const reporterRoutes = [
  createRoute({ getParentRoute: () => rootRoute, path: "/my-issues", component: MyIssues, beforeLoad: requireReporter }),
  createRoute({ getParentRoute: () => rootRoute, path: "/connect-ai", component: ConnectAI, beforeLoad: requireReporter }),
  createRoute({ getParentRoute: () => rootRoute, path: "/reporter", component: ReporterLanding, beforeLoad: requireReporter }),
];

function requireReporter() {
  if (lastAccountBootstrap()?.actor.role !== "reporter") throw redirect({ to: "/work", replace: true });
}

// `/` is not a screen of its own: Work is the application's home ("the
// hub redirects a successful sign-in to /work"), so the root sends the reader
// there rather than rendering a second, emptier front door.
const homeRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/",
  beforeLoad: () => {
    throw redirect({ to: lastAccountBootstrap()?.actor.role === "reporter" ? "/reporter" : "/work" });
  },
});

// --- Chat -------------------------------------------------------------------

const newChatRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/chat",
  component: NewChat,
});

const conversationRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/chat/c/$conversationId",
  component: ConversationRoute,
});

// `/chat/issues/:workItem` was the linked conversation; the issue page is the
// destination now, so the old path is a redirect rather
// than a second view of the same thing. It is a route-level redirect because
// the work item id is in the path: nothing has to be read to resolve it.
const issueRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/chat/issues/$workItemId",
  beforeLoad: ({ params }) => {
    throw redirect({
      to: "/work/i/$workItemId",
      params: { workItemId: (params as { workItemId: string }).workItemId },
      replace: true,
    });
  },
});

const projectRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/chat/p/$projectId",
  component: ProjectNewChat,
});

// --- Work ------------------------------------------------------------------
//
// `/work` is the all-projects board, `/work/p/:project` one project's, and
// `/work/i/:workItem` one issue. The view, the filters, the sort and the lane
// set all live in the query string (`src/app/work/lib/viewState.ts`), not in
// the path, so a filtered board is a link and the back button undoes a filter.
//
// `/work/changes` is declared before the `$projectId` route so the static
// segment cannot be read as a project id.

const workRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/work",
  component: AllProjectsWorkBoard,
});

const workViewsRoute = createRoute({
  getParentRoute: () => rootRoute, path: "/work/views",
  component: lazyRouteComponent(() => import("./work/SavedViews.tsx"), "ViewsPage"),
});
const workSavedViewRoute = createRoute({
  getParentRoute: () => rootRoute, path: "/work/views/$viewId",
  component: lazyRouteComponent(() => import("./work/SavedViews.tsx"), "SavedViewPage"),
});

const workChangesRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/work/changes",
  component: ChangesPage,
});

function WorkRoutePending(): ReactElement {
  return (
    <div className="flex min-h-0 flex-1 flex-col items-center justify-center gap-3 p-8 text-center text-muted-foreground text-sm">
      <p>Opening…</p>
    </div>
  );
}

function WorkRouteError({ error }: ErrorComponentProps): ReactElement {
  const router = useRouter();
  return (
    <div className="flex min-h-0 flex-1 flex-col items-center justify-center gap-3 p-8 text-center text-muted-foreground text-sm">
      <p>{error instanceof WorkApiError ? error.message : "The hub could not complete the request."}</p>
      <Button size="sm" variant="outline" onClick={() => void router.invalidate()}>
        Try again
      </Button>
    </div>
  );
}

const workResolverOptions = {
  errorComponent: WorkRouteError,
  pendingComponent: WorkRoutePending,
  pendingMs: 0,
  pendingMinMs: 0,
};

const workProjectRoute = createRoute({
  ...workResolverOptions,
  getParentRoute: () => rootRoute,
  path: "/work/p/$projectId",
  component: ProjectWorkBoard,
  beforeLoad: ({ params, search }) => redirectLegacyProject(params.projectId, search),
});

const workTriageRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/work/p/$projectId/triage/$sessionId",
  component: TriagePage,
});

const workItemRoute = createRoute({
  ...workResolverOptions,
  getParentRoute: () => rootRoute,
  path: "/work/i/$workItemId",
  component: IssuePage,
  beforeLoad: ({ params, search }) => redirectLegacyIssue(params.workItemId, search),
});

// One Change Request, under the issue it belongs to: the hub addresses a
// change through its primary work item, so the URL does too.
const workChangeRoute = createRoute({
  ...workResolverOptions,
  getParentRoute: () => rootRoute,
  path: "/work/i/$workItemId/changes/$changeId",
  component: ChangeRequestPage,
  beforeLoad: ({ params, search }) => redirectLegacyIssue(params.workItemId, search, params.changeId),
});

// --- Support ----------------------------------------------------------------
//
// `/support` is the one screen a Detent staff account reaches before it has
// any organization access at all, so it renders without the bootstrap; the
// entry point mounts it directly when the bootstrap is refused.

const supportRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/support",
  component: SupportRoute,
});

const supportOrganizationRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/support/$organization",
  component: SupportRoute,
});

const readableProjectRoute = createRoute({ ...workResolverOptions, getParentRoute: () => rootRoute, path: "/$projectSlug", component: ReadableProjectBoard, beforeLoad: ({ params }) => resolveReadable(params.projectSlug) });
const readableTriageRoute = createRoute({ ...workResolverOptions, getParentRoute: () => rootRoute, path: "/$projectSlug/triage/$sessionId", component: TriagePage, beforeLoad: ({ params }) => resolveReadable(params.projectSlug) });
const readableIssueRoute = createRoute({ ...workResolverOptions, getParentRoute: () => rootRoute, path: "/$projectSlug/issues/$number", component: IssuePage, beforeLoad: ({ params }) => resolveReadable(params.projectSlug, params.number) });
const readableChangeRoute = createRoute({ ...workResolverOptions, getParentRoute: () => rootRoute, path: "/$projectSlug/issues/$number/changes/$changeId", component: ChangeRequestPage, beforeLoad: ({ params }) => resolveReadable(params.projectSlug, params.number) });

const routeTree = rootRoute.addChildren([
  ...reporterRoutes,
  readableProjectRoute, readableTriageRoute, readableIssueRoute, readableChangeRoute,
  homeRoute,
  newChatRoute,
  conversationRoute,
  issueRoute,
  projectRoute,
  workRoute,
  workViewsRoute,
  workSavedViewRoute,
  workChangesRoute,
  workProjectRoute,
  workTriageRoute,
  workItemRoute,
  workChangeRoute,
  supportRoute,
  supportOrganizationRoute,
  ...accountRoutes(rootRoute),
  // The literal guard (not just the parameter) is what lets the production
  // build drop `designSystemRoutes` and its dynamic import entirely.
  ...(import.meta.env.DEV ? designSystemRoutes(rootRoute as unknown as AnyRoute, true) : []),
] as unknown as AnyRoute[]);

/** `history` is for tests, which have no browser location to navigate. */
export function makeRouter(history?: RouterHistory, basepath: string = routerBasePath()) {
  return createRouter({ routeTree, basepath, ...plainSearchOptions, ...(history === undefined ? {} : { history }) });
}

declare module "@tanstack/react-router" {
  interface Register {
    router: ReturnType<typeof makeRouter>;
  }
}
