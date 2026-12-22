const { expect } = require("@playwright/test");
const AxeBuilder = require("@axe-core/playwright").default;

const UNSERVED_PROJECT_ACTIONS = /\/api\/v2\/organizations\/[^/]+\/projects\/[^/]+\/actions$/;
const UNREPORTED_UPDATES = /\/app\/updates$/;
const UNLINKED_CONVERSATION = /\/api\/v2\/organizations\/[^/]+\/projects\/[^/]+\/work-items\/[^/]+\/conversation$/;
const NOT_FOUND = /status of 404\b/;

function watchConsole(page, expected = () => false) {
  const errors = [];
  page.on("console", (message) => {
    if (message.type() !== "error" || expected(message)) return;
    const url = message.location().url ?? "";
    const expected404 =
      NOT_FOUND.test(message.text()) &&
      (UNSERVED_PROJECT_ACTIONS.test(url) || UNREPORTED_UPDATES.test(url) ||
        UNLINKED_CONVERSATION.test(url));
    if (expected404) return;
    errors.push(message.text());
  });
  page.on("pageerror", (error) => errors.push(String(error)));
  return errors;
}

function shell(page) {
  return page.locator("[data-slot='sidebar-wrapper']");
}

function sidebar(page) {
  return page.locator("aside.dc-side");
}

async function openChatAs(hub, page, account, route = "") {
  await page.goto(hub.fixture.accounts[account], { waitUntil: "domcontentloaded" });
  await page.goto(`${hub.fixture.chat}${route}`, { waitUntil: "domcontentloaded" });

  await expect(shell(page)).toBeAttached();
  const narrow = page.viewportSize().width < 768;
  if (!narrow) await expect(sidebar(page)).toBeVisible();
}

async function openChat(hub, page, route = "") {
  await openChatAs(hub, page, "owner", route);
}

async function openLinkedConversation(hub, page, account = "owner") {
  await page.goto(hub.fixture.accounts[account], { waitUntil: "domcontentloaded" });
  await page.goto(`${hub.fixture.chat}/c/${hub.fixture.conversation}`, {
    waitUntil: "domcontentloaded",
  });
  await expect(page).toHaveURL(/\/local-organization\/browser-collaboration\/issues\/2(?:\?|$)/);
  await expect(page.getByTestId("conversation-surface")).toBeVisible();
  return page.getByTestId("conversation-surface");
}

async function hubAPI(page, method, path, body) {
  return page.evaluate(
    async ({ method, path, body }) => {
      const bootstrap = await (await fetch("/chat/bootstrap")).json();
      const response = await fetch(`${bootstrap.api_base}${path}`, {
        method,
        headers: { "Content-Type": "application/json", "X-CSRF-Token": bootstrap.csrf_token },
        ...(body === undefined ? {} : { body: JSON.stringify(body) }),
      });
      return { status: response.status, payload: await response.json() };
    },
    { method, path, body },
  );
}

function conversationPath(hub, id) {
  return `/projects/${hub.fixture.project_id}/conversations/${id}`;
}

function currentConversation(page) {
  const id = page.url().split("/").pop();
  expect(id).toMatch(/^conv_[0-9a-f]+$/);
  return id;
}

async function expectOneHeadingOne(page, text) {
  const heading = page.getByRole("heading", { level: 1 });
  await expect(heading).toHaveCount(1);
  if (text !== undefined) await expect(heading).toContainText(text);
}

function composer(page) {
  return page.getByRole("textbox", { name: "Message" });
}

function tooltip(page) {
  return page.locator("[data-slot='tooltip-popup']");
}

function composerValue(page) {
  return composer(page).evaluate((node) => node.innerText.replace(/\n$/, ""));
}

function expectComposerText(page, text) {
  return expect.poll(() => composerValue(page)).toBe(text);
}

async function sendWithKeyboard(page, text) {
  await composer(page).focus();
  await page.keyboard.type(text);
  await page.keyboard.press("Enter");
}

const CONVERSATION_THREAD_ROW = /data-testid="sidebar-row-(card|slim)"/;

function withoutConversationThreadRowNesting(violations) {
  return violations.flatMap((violation) => {
    if (violation.id !== "nested-interactive") return [violation];
    const nodes = violation.nodes.filter((node) => !CONVERSATION_THREAD_ROW.test(node.html ?? ""));
    return nodes.length === 0 ? [] : [{ ...violation, nodes }];
  });
}

async function expectNoSeriousAxeViolations(page, label) {
  const results = await new AxeBuilder({ page }).analyze();
  const describe = (violation) =>
    `${violation.id} (${violation.impact}) x${violation.nodes.length}: ${violation.nodes[0]?.target?.join(" ")}`;

  const serious = withoutConversationThreadRowNesting(results.violations).filter(
    (violation) => violation.impact === "serious" || violation.impact === "critical",
  );
  expect(serious.map(describe), `serious or critical axe violations on ${label}`).toEqual([]);

  const headings = results.violations.filter(
    (violation) => violation.id === "page-has-heading-one",
  );
  expect(headings.map(describe), `page-has-heading-one on ${label}`).toEqual([]);
}

module.exports = {
  watchConsole,
  shell,
  sidebar,
  openChatAs,
  openChat,
  openLinkedConversation,
  hubAPI,
  conversationPath,
  currentConversation,
  expectOneHeadingOne,
  composer,
  tooltip,
  composerValue,
  expectComposerText,
  sendWithKeyboard,
  expectNoSeriousAxeViolations,
};
