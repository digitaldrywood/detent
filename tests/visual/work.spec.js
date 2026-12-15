const { test, expect } = require("@playwright/test");
const AxeBuilder = require("@axe-core/playwright").default;
const { startHostedHub, resetSavedWorkViews, STARTUP_TIMEOUT_MS } = require("./hosted-hub");

test.describe.configure({ mode: "serial" });

let hub;

test.beforeAll(async () => {
  test.setTimeout(STARTUP_TIMEOUT_MS + 30_000);
  hub = await startHostedHub("work");
});

test.afterAll(async () => {
  await hub?.stop();
  hub = undefined;
});

const UNSERVED_PROJECT_ACTIONS = /\/api\/v2\/organizations\/[^/]+\/projects\/[^/]+\/actions$/;
const UNLINKED_CONVERSATION = /\/api\/v2\/organizations\/[^/]+\/projects\/[^/]+\/work-items\/[^/]+\/conversation$/;
const NOT_FOUND = /status of 404\b/;

function watchConsole(page) {
  const errors = [];
  page.on("console", (message) => {
    if (message.type() !== "error") return;
    const expected404 =
      NOT_FOUND.test(message.text()) &&
      (UNSERVED_PROJECT_ACTIONS.test(message.location().url ?? "") ||
        UNLINKED_CONVERSATION.test(message.location().url ?? ""));
    if (expected404) return;
    errors.push(message.text());
  });
  page.on("pageerror", (error) => errors.push(String(error)));
  return errors;
}

async function openWork(page, route = "/work") {
  await page.goto(hub.fixture.accounts.owner, { waitUntil: "domcontentloaded" });
  await resetSavedWorkViews(page);
  await page.goto(new URL(route, hub.fixture.url).toString(), {
    waitUntil: "domcontentloaded",
  });
  await expect(page.locator("aside.dc-side")).toBeVisible();
}

const CONVERSATION_THREAD_ROW = /data-testid="sidebar-row-(card|slim)"/;

function withoutConversationThreadRowNesting(violations) {
  return violations.flatMap((violation) => {
    if (violation.id !== "nested-interactive") return [violation];
    const nodes = violation.nodes.filter((node) => !CONVERSATION_THREAD_ROW.test(node.html ?? ""));
    return nodes.length === 0 ? [] : [{ ...violation, nodes }];
  });
}

async function scan(page, name) {
  const results = await new AxeBuilder({ page }).analyze();
  const serious = withoutConversationThreadRowNesting(results.violations).filter(
    (violation) => violation.impact === "serious" || violation.impact === "critical",
  );
  expect(serious.map((violation) => `${name}: ${violation.id}`), JSON.stringify(serious, null, 2)).toEqual([]);
  const headings = results.violations.filter((violation) => violation.id === "page-has-heading-one");
  expect(headings.map((violation) => `${name}: ${violation.id}`)).toEqual([]);
}

const REVIEW_CARD = { name: "Review the invitation flow", exact: true };
const ISSUE_URL = /\/local-organization\/browser-collaboration\/issues\/\d+(?:\?|$)/;

async function typeInto(box, page, text) {
  await box.focus();
  await page.keyboard.type(text);
}

async function createWorkItem(page, projectId, fields) {
  return page.evaluate(async ({ projectId, fields }) => {
    const bootstrap = await (await fetch("/chat/bootstrap")).json();
    const response = await fetch(`${bootstrap.api_base}/projects/${projectId}/work-items`, {
      method: "POST",
      headers: { "Content-Type": "application/json", "X-CSRF-Token": bootstrap.csrf_token },
      body: JSON.stringify(fields),
    });
    return response.status;
  }, { projectId, fields });
}

test.describe("the work board", () => {
  test("renders the project's lanes and opens an issue from the board", async ({ page }) => {
    const errors = watchConsole(page);
    await openWork(page, `/work/p/${hub.fixture.project_id}`);

    const lanes = page.locator('[data-testid="board-lane"]');
    await expect(lanes.first()).toBeVisible();
    expect(await lanes.count()).toBeGreaterThan(1);
    await expect(page.locator('[data-testid="board-lane"][data-lane="Todo"]')).toBeVisible();
    await scan(page, "board");

    await page.getByRole("button", REVIEW_CARD).first().click();
    await expect(page).toHaveURL(ISSUE_URL);
    await expect(page.getByRole("heading", { level: 1 })).toHaveCount(1);
    await expect(page.getByTestId("issue-identifier")).toContainText("#");
    await expect(page.getByTestId("issue-body")).toBeVisible();
    const properties = page.getByTestId("issue-properties");
    await expect(properties.getByTestId("issue-state-pill")).toBeVisible();
    await expect(properties.getByTestId("issue-assignee")).toBeVisible();
    await scan(page, "issue");
    expect(errors).toEqual([]);
  });

  test("moves an issue between lanes from the keyboard", async ({ page }) => {
    await openWork(page, `/work/p/${hub.fixture.project_id}`);
    const card = page.locator('[data-testid="issue-card"]', { has: page.getByRole("button", REVIEW_CARD) });
    await expect(card).toBeVisible();

    await card.getByRole("button", { name: /^Move / }).focus();
    await page.keyboard.press("Enter");
    const menu = page.getByRole("menu", { name: "Move to" });
    await expect(menu).toBeVisible();
    const items = menu.getByRole("menuitem");
    expect(await items.count()).toBeGreaterThan(0);
    const target = await items.first().innerText();

    let released;
    const held = new Promise((resolve) => {
      released = resolve;
    });
    await page.route("**/work-items/*/workflow", async (route) => {
      await held;
      await route.continue();
    });
    const inTarget = () => page
      .locator(`[data-testid="board-lane"][data-lane="${target}"]`)
      .getByRole("button", REVIEW_CARD);
    await page.keyboard.press("Enter");
    await expect(inTarget()).toBeVisible({ timeout: 2_000 });
    const moved = page.waitForResponse((response) =>
      response.request().method() === "POST" && new URL(response.url()).pathname.endsWith("/workflow"));
    released();
    expect((await moved).ok()).toBe(true);

    await expect(inTarget()).toBeVisible();
    await page.reload({ waitUntil: "domcontentloaded" });
    await expect(inTarget()).toBeVisible();
  });
});

test.describe("the issue page", () => {
  test("records the issue's creation and a lane change from the properties sidebar", async ({ page }) => {
    const errors = watchConsole(page);
    await openWork(page, `/work/i/${hub.fixture.work_item}`);
    await page.getByRole("tab", { name: "Timeline", exact: true }).click();
    const feed = page.getByTestId("issue-activity");
    await expect(feed.getByText(/created the issue/).first()).toBeVisible();

    const properties = page.getByTestId("issue-properties");
    const trigger = properties.getByTestId("state-menu");
    await expect(trigger).toBeEnabled();
    const before = await properties.getByTestId("issue-state-pill").innerText();

    await trigger.click();
    const picker = page.getByTestId("state-picker");
    const item = picker
      .getByRole("option")
      .and(page.locator(`:not([data-testid="state-menu-${before}"])`))
      .and(page.locator(":not([aria-disabled='true'])"))
      .first();
    await expect(item).toBeVisible();
    const target = (await item.getAttribute("data-testid")).slice("state-menu-".length);
    await item.click();

    await expect(properties.getByTestId("issue-state-pill")).toHaveText(target);
    expect(target).not.toBe(before);
    await expect(feed.getByText(new RegExp(`moved it from ${before} to `))).toBeVisible();
    expect(errors).toEqual([]);
  });

  test("opens the conversation in the right panel and steers from it", async ({ page }) => {
    const errors = watchConsole(page);
    await openWork(page, `/work/i/${hub.fixture.work_item}`);
    await page.getByRole("tab", { name: "Timeline", exact: true }).click();
    const live = page.getByTestId("issue-live-row");
    await expect(live.getByTestId("live-row-sentence")).not.toBeEmpty();
    await live.getByTestId("view-conversation").click();

    await expect(page.getByTestId("conversation-surface")).toBeVisible();
    const composer = page.getByRole("textbox", { name: "Message" });
    await typeInto(composer, page, "steer from the panel");
    await page.keyboard.press("Enter");
    await expect(page.getByTestId("user-turn").last()).toContainText("steer from the panel");
    expect(errors).toEqual([]);
  });

  test("posts a comment that appears as a card in the feed", async ({ page }) => {
    const errors = watchConsole(page);
    await openWork(page, `/work/i/${hub.fixture.work_item}`);
    await page.getByRole("tab", { name: "Timeline", exact: true }).click();
    const composer = page.getByRole("textbox", { name: "Comment" });
    const body = `comment from the browser ${Date.now()}`;
    await typeInto(composer, page, body);
    await page.keyboard.press("Enter");
    await expect(page.getByTestId("issue-comment").filter({ hasText: body })).toBeVisible();
    expect(errors).toEqual([]);
  });

  test("sets a priority and then takes it off again", async ({ page }) => {
    await openWork(page, `/work/i/${hub.fixture.work_item}`);
    const properties = page.getByTestId("issue-properties");
    const patched = () => page.waitForResponse((response) => response.request().method() === "PATCH"
      && new URL(response.url()).pathname.endsWith(`/work-items/${hub.fixture.work_item}`));

    await properties.getByTestId("priority-menu").click();
    const savedHigh = patched();
    await page.getByTestId("priority-picker").getByTestId("priority-menu-High").click();
    expect((await savedHigh).ok()).toBe(true);
    await expect(properties.getByTestId("issue-priority")).toHaveText("High");

    await properties.getByTestId("priority-menu").click();
    const savedNone = patched();
    await page.getByTestId("priority-picker").getByTestId("priority-menu-none").click();
    expect((await savedNone).ok()).toBe(true);
    await expect(properties.getByTestId("issue-priority")).toHaveText("No priority");

    await page.reload({ waitUntil: "domcontentloaded" });
    await expect(page.getByTestId("issue-priority")).toHaveText("No priority");
  });

  test("makes a label, attaches it and takes it off", async ({ page }) => {
    await openWork(page, `/work/i/${hub.fixture.work_item}`);
    const name = `flaky-${Date.now()}`;

    await page.getByRole("heading", { level: 1 }).click();
    await page.keyboard.press("l");
    const picker = page.getByTestId("label-picker");
    const search = picker.getByRole("combobox");
    await expect(search).toBeFocused();
    await expect(picker).toHaveCSS("opacity", "1");
    await scan(page, "label picker");
    await search.fill(name);
    await expect(picker.getByRole("option", { name: `Create label "${name}"` })).toBeVisible();
    await page.keyboard.press("ArrowDown");
    await page.keyboard.press("Enter");
    await expect(page.getByTestId("issue-labels").getByTestId(`label-${name}`)).toBeVisible();
    await page.keyboard.press("Escape");
    await expect(picker).toHaveCount(0);

    await page.getByTestId("add-label").click();
    const again = page.getByTestId("label-picker");
    await expect(again.getByTestId(`label-menu-${name}`)).toHaveAttribute("aria-selected", "true");
    await again.getByTestId(`label-menu-${name}`).click();
    await expect(page.getByTestId("issue-labels").getByTestId(`label-${name}`)).toHaveCount(0);
  });

  test("assigns a member of the organization and unassigns again", async ({ page }) => {
    await openWork(page, `/work/i/${hub.fixture.work_item}`);
    const properties = page.getByTestId("issue-properties");
    await expect(properties.getByTestId("issue-assignee")).toContainText("Assign");

    await properties.getByTestId("issue-assignee").click();
    await page.getByTestId("assignee-picker").getByTestId("assignee-menu-viewer@example.test").click();
    await expect(properties.getByTestId("issue-assignee")).toContainText("viewer@example.test");

    await properties.getByTestId("issue-assignee").click();
    await page.getByTestId("assignee-picker").getByTestId("assignee-menu-none").click();
    await expect(properties.getByTestId("issue-assignee")).toContainText("Assign");
  });

  test("relates another issue and takes the relation off from the row", async ({ page }) => {
    await openWork(page, `/work/i/${hub.fixture.work_item}`);
    const related = page.getByTestId("issue-related");

    await related.getByTestId("add-related").click();
    await page.getByTestId("related-picker").getByRole("option").first().click();

    const remove = related.getByTestId("remove-related");
    await expect(remove).toHaveCount(1);
    await remove.locator("..").hover();
    await remove.click();
    await expect(remove).toHaveCount(0);
  });
});

test("keeps project scope across reloads and navigation", async ({ page }) => {
  const errors = watchConsole(page);
  await openWork(page);
  const secondProjectId = new URL(hub.fixture.private_project).pathname.split("/").at(-1);
  const projects = [
    { id: hub.fixture.project_id, name: "Browser collaboration", title: "Completed collaboration work" },
    { id: secondProjectId, name: "Owner private project", title: "Completed private work" },
  ];
  for (const project of projects) {
    expect(await createWorkItem(page, project.id, {
      idempotency_key: `scope-done-${project.id}`, title: project.title, state: "Done",
    })).toBe(200);
  }
  const scope = page.getByRole("combobox", { name: "Filter threads by project" });
  const workingSet = page.getByRole("list", { name: "Project working set" });
  await scope.click();
  await page.getByRole("button", { name: "Select all", exact: true }).click();
  await page.keyboard.press("Escape");
  const closedTab = page.getByTestId("list-tab-closed");
  const closed = page.getByTestId("work-list");
  const expectProject = async (project) => {
    await expect(page.getByRole("heading", { level: 1 })).toHaveText(project.name);
    await expect(workingSet.getByRole("button", { name: project.name, exact: true })).toHaveAttribute("aria-pressed", "true");
    if (await closedTab.count() === 0) await page.getByTestId("view-list").click();
    if (await closedTab.getAttribute("aria-pressed") !== "true") await closedTab.click();
    await expect(closedTab).toHaveText("Closed 1");
    await expect(closed.getByText(project.title, { exact: true })).toBeVisible();
    const other = projects.find((candidate) => candidate.id !== project.id);
    await expect(closed.getByText(other.title, { exact: true })).toHaveCount(0);
  };
  await workingSet.getByRole("button", { name: projects[0].name, exact: true }).click();
  await expectProject(projects[0]);
  await workingSet.getByRole("button", { name: projects[1].name, exact: true }).click();
  await expectProject(projects[1]);
  await page.reload();
  await expectProject(projects[1]);
  await page.getByTestId("nav-chat").click();
  await expect(page.getByRole("textbox", { name: "Message", exact: true })).toBeVisible();
  await page.getByTestId("nav-work").click();
  await expectProject(projects[1]);
  await workingSet.getByRole("button", { name: projects[0].name, exact: true }).click();
  await expectProject(projects[0]);
  expect(errors).toEqual([]);
});
