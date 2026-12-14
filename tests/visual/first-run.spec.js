// The first-run experience of a new organization's Work board, against the
// real hosted hub `hosted-hub.js` starts.
//
// The preview seeds two projects, so the empty organization is the same hub
// with the bootstrap's project list emptied in the browser: every screen that
// reads projects reads them from that payload. Creating a project lifts the
// override, and from there the flow runs against the hub's own state.
const { test, expect } = require("@playwright/test");
const { startHostedHub, STARTUP_TIMEOUT_MS } = require("./hosted-hub");

test.describe.configure({ mode: "serial" });

let hub;
let studioBoard;

test.beforeAll(async () => {
  test.setTimeout(STARTUP_TIMEOUT_MS + 30_000);
  hub = await startHostedHub("first-run", { env: { DETENT_HOSTED_BROWSER_RUNNER: "1" } });
});

test.afterAll(async () => {
  await hub?.stop();
  hub = undefined;
});

const UNSERVED = [
  /\/api\/v2\/organizations\/[^/]+\/projects\/[^/]+\/actions$/,
  /\/app\/updates$/,
];
const NOT_FOUND = /status of 404\b/;

function watchConsole(page) {
  const errors = [];
  page.on("console", (message) => {
    if (message.type() !== "error") return;
    const url = message.location().url ?? "";
    if (NOT_FOUND.test(message.text()) && UNSERVED.some((pattern) => pattern.test(url))) return;
    errors.push(message.text());
  });
  page.on("pageerror", (error) => errors.push(String(error)));
  return errors;
}

const BOOTSTRAP = "**/app/bootstrap";
const CONVERSATIONS = /\/api\/v2\/organizations\/[^/]+\/conversations(\?|$)/;
function issueBody(description) {
  return `## Acceptance criteria\n${description}\n## Must not break\nExisting behavior.\n## How we know it worked\nFocused checks pass.`;
}

/**
 * Serves the bootstrap with no projects and the conversation list empty, as a
 * new owner's organization has them.
 */
async function emptyOrganization(page) {
  await page.route(BOOTSTRAP, async (route) => {
    const response = await route.fetch();
    const payload = await response.json();
    await route.fulfill({ response, json: { ...payload, projects: [] } });
  });
  await page.route(CONVERSATIONS, async (route) => {
    if (route.request().method() !== "GET") return route.fallback();
    await route.fulfill({ json: { conversations: [], next_cursor: null } });
  });
}

async function restoreOrganization(page) {
  await page.unroute(BOOTSTRAP);
  await page.unroute(CONVERSATIONS);
}

async function openEmptyWork(page) {
  await emptyOrganization(page);
  await page.goto(hub.fixture.accounts.owner, { waitUntil: "domcontentloaded" });
  await page.goto(new URL("/work", hub.fixture.url).toString(), {
    waitUntil: "domcontentloaded",
  });
  await expect(page.getByTestId("first-run")).toBeVisible();
}

test("creating the first project lands on its board and the checklist advances", async ({
  page,
}) => {
  const errors = watchConsole(page);
  await openEmptyWork(page);

  await page.getByTestId("first-run-step-project").getByRole("button", { name: "New project" }).click();
  const dialog = page.getByRole("dialog", { name: "New project" });
  await dialog.getByLabel("Name").fill("Example Studio");

  await restoreOrganization(page);
  const onboardingResponse = page.waitForResponse((response) =>
    /\/projects\/[^/]+\/onboarding$/.test(new URL(response.url()).pathname) && response.request().method() === "GET",
  );
  await dialog.getByRole("button", { name: "Create project" }).click();
  const projectId = new URL((await onboardingResponse).url()).pathname.split("/").at(-2);

  await expect(page).toHaveURL(new RegExp(`/projects/${projectId}/setup$`));
  await page.goto(new URL("/local-organization/example-studio", hub.fixture.url).toString(), {
    waitUntil: "domcontentloaded",
  });
  await expect(page).toHaveURL(/\/local-organization\/example-studio$/);
  await expect(page.getByRole("heading", { level: 1 })).toContainText("Example Studio");
  await expect(page.getByTestId("first-run-step-project")).toHaveAttribute("data-done", "true");
  await expect(page.getByTestId("first-run-progress")).toContainText("of 4 done");
  await expect(page.getByTestId("work-board")).toHaveCount(0);
  await expect(page.getByTestId("first-run-step-runner")).toHaveAttribute("data-done", "false");
  await expect(page.getByTestId("first-run-step-runner").getByRole("button", { name: "Configure runner" })).toBeVisible();

  const policyStatus = await page.evaluate(async ({ source, target }) => {
    const bootstrap = await (await fetch("/app/bootstrap")).json();
    const base = bootstrap.api_base;
    const approval = await (await fetch(`${base}/projects/${source}/policy`)).json();
    return (await fetch(`${base}/projects/${target}/policy`, {
      method: "PUT",
      headers: { "Content-Type": "application/json", "X-CSRF-Token": bootstrap.csrf_token },
      body: JSON.stringify({ policy: approval.policy }),
    })).status;
  }, { source: hub.fixture.project_id, target: projectId });
  expect(policyStatus).toBe(200);

  await page.getByTestId("first-run-step-issue").getByRole("button", { name: "New issue" }).click();
  const issue = page.getByRole("dialog", { name: "New issue" });
  await issue.getByLabel("Title").fill("Write the welcome page");
  await issue.getByLabel("What needs doing").fill(issueBody("Welcome visitors with an introduction explaining the studio mission, available services, contact details, opening hours, location, accessibility arrangements, and booking process."));
  await issue.getByRole("button", { name: "Create issue" }).click();
  await expect(issue).toHaveCount(0);

  await expect(page.getByText("Write the welcome page").first()).toBeVisible();
  await expect(page.getByTestId("first-run")).toHaveCount(0);
  studioBoard = page.url();
  expect(errors).toEqual([]);
});

test("an enrolled runner does not complete an unvalidated project's setup", async ({ page }) => {
  const errors = watchConsole(page);
  await openEmptyWork(page);
  await page.getByTestId("first-run-step-project").getByRole("button", { name: "New project" }).click();
  const dialog = page.getByRole("dialog", { name: "New project" });
  await dialog.getByLabel("Name").fill("Unserved project");
  await restoreOrganization(page);
  const onboardingResponse = page.waitForResponse((response) =>
    /\/projects\/[^/]+\/onboarding$/.test(new URL(response.url()).pathname) && response.request().method() === "GET",
  );
  await dialog.getByRole("button", { name: "Create project" }).click();
  const onboardingResult = await onboardingResponse;
  const projectId = new URL(onboardingResult.url()).pathname.split("/").at(-2);
  await expect(page).toHaveURL(new RegExp(`/projects/${projectId}/setup$`));
  await page.goto(new URL("/local-organization/unserved-project", hub.fixture.url).toString(), {
    waitUntil: "domcontentloaded",
  });
  await expect(page).toHaveURL(/\/local-organization\/unserved-project$/);
  const onboarding = await onboardingResult.json();
  const fleetResponse = await page.request.get(new URL("/api/v2/organizations/org_browser_preview/fleet", hub.fixture.url).toString());
  expect(fleetResponse.ok()).toBe(true);
  expect((await fleetResponse.json()).runners.length).toBeGreaterThan(0);
  expect(onboarding.steps.find((step) => step.name === "Runner").state).toBe("action_required");
  expect(onboarding.steps.find((step) => step.name === "Checkout").state).toBe("action_required");
  const remaining = onboarding.steps.filter((step) => step.state !== "ready").length;
  await expect(page.getByTestId("first-run-step-runner")).toHaveAttribute("data-done", "false");
  await expect(page.getByTestId("first-run-step-runner").getByRole("button", { name: "Configure runner" })).toBeVisible();
  await expect(page.getByTestId("first-run-progress")).toHaveText("1 of 4 done");
  await expect(page.getByRole("progressbar")).toHaveAttribute("aria-valuenow", "1");
  await expect(page.getByTestId("first-run-step-setup")).toContainText(`${remaining} setup steps left`);
  await page.getByTestId("first-run-step-setup").getByRole("button", { name: "Finish setup" }).click();
  await expect(page).toHaveURL(new RegExp(`/projects/${projectId}/setup$`));
  expect(errors).toEqual([]);
});

async function openStudioBoard(page) {
  expect(studioBoard, "the first-project test ran first").toBeTruthy();
  await page.goto(hub.fixture.accounts.owner, { waitUntil: "domcontentloaded" });
  await page.goto(studioBoard, { waitUntil: "domcontentloaded" });
  await expect(page.getByTestId("work-board")).toBeVisible();
  await expect(page.getByTestId("first-run")).toHaveCount(0);
}

test("the board header creates an issue", async ({ page }) => {
  const errors = watchConsole(page);
  await openStudioBoard(page);
  await page.getByTestId("board-new-issue").click();
  const dialog = page.getByRole("dialog", { name: "New issue" });
  await expect(dialog).toBeVisible();
  await expect(dialog.getByLabel("Title")).toBeFocused();
  const title = "Created from the header";
  await dialog.getByLabel("Title").fill(title);
  await dialog.getByLabel("What needs doing").fill(issueBody("Document keyboard navigation across menus, dialogs, search boxes, tabs, buttons, and links, including focus restoration, escape handling, shortcuts, and screen reader announcements."));
  await dialog.getByRole("button", { name: "Create issue" }).click();
  await expect(dialog).toHaveCount(0);
  await expect(page.getByTestId("work-board").getByText(title)).toBeVisible();
  expect(errors).toEqual([]);
});
