const { test, expect } = require("@playwright/test");
const { startHostedHub, STARTUP_TIMEOUT_MS } = require("./hosted-hub");

test.describe.configure({ mode: "serial" });

let hub;
test.beforeAll(async () => {
  test.setTimeout(STARTUP_TIMEOUT_MS + 30_000);
  hub = await startHostedHub("issue-ask", {
    env: { DETENT_HOSTED_BROWSER_ISSUE_ASK: "1" },
  });
});
test.afterAll(async () => {
  await hub?.stop();
});

async function openIssue(page) {
  await page.goto(hub.fixture.accounts.owner);
  await page.goto(`${hub.fixture.url}/work/i/${hub.fixture.work_item}`);
  await expect(page.getByTestId("issue-body")).toBeVisible();
}
async function read(page, suffix) {
  return page.evaluate(
    async ({ project, suffix }) => {
      const bootstrap = await (await fetch("/chat/bootstrap")).json();
      const response = await fetch(
        `${bootstrap.api_base}/projects/${project}/${suffix}`,
      );
      if (!response.ok) throw new Error(`Read failed: ${response.status}`);
      return response.json();
    },
    { project: hub.fixture.project_id, suffix },
  );
}

const panel = (page) => page.getByTestId("issue-ask-panel");

test("panel question creates a subject thread and citations highlight Activity", async ({
  page,
}) => {
  await openIssue(page);
  await page.getByTestId("issue-ask-button").click();
  const before = await read(
    page,
    `work-items/${hub.fixture.work_item}/comments`,
  );
  await panel(page)
    .getByRole("textbox", { name: "Ask message", exact: true })
    .fill("Why is this Blocked?");
  await page
    .getByTestId("issue-ask-panel")
    .getByRole("button", { name: "Ask", exact: true })
    .click();
  await expect(panel(page).getByText(/lane history records/)).toBeVisible();
  await page.getByRole("heading", { name: "Renew the lease before the handoff completes", exact: true, level: 1 }).click();
  await page.keyboard.press("a");
  await expect(panel(page).getByRole("textbox", { name: "Ask message", exact: true })).toBeFocused();
  const citation = panel(page).getByRole("link", { name: /Lane history/ });
  await citation.click();
  await expect(page.locator('[data-citation-highlight="true"]')).toContainText(
    "Blocked",
  );
  const chats = await read(
    page,
    `conversations?subject_work_item_id=${hub.fixture.work_item}`,
  );
  const thread = chats.conversations.find((thread) =>
    thread.title.endsWith("Why is this Blocked?"),
  );
  expect(thread.subject_work_item_id).toBe(hub.fixture.work_item);
  expect(thread.work_item_id).toBeNull();
  expect(thread.visibility).toBe("private");
  expect(
    (await read(page, `work-items/${hub.fixture.work_item}/comments`)).items,
  ).toEqual(before.items);
  await panel(page)
    .getByRole("button", { name: "Open in Chat", exact: true })
    .click();
  await expect(page).toHaveURL(new RegExp(`/chat/c/${thread.id}$`));
  await expect(
    page.getByRole("textbox", { name: "Message", exact: true }),
  ).toBeVisible();
  const comments = async () => (await read(page, `work-items/${hub.fixture.work_item}/comments`)).items;
  const beforeAnswer = await comments();
  await page.goto(`${hub.fixture.url}/work/i/${hub.fixture.work_item}`);
  await page.getByTestId("issue-ask-button").click();
  await expect(panel(page).getByTestId("issue-ask-context")).toContainText("body, comments, history, runs and pull request on every turn");
  await expect(panel(page)).toContainText("Only you see this chat.");
  await panel(page).getByRole("combobox", { name: "Issue chats" }).selectOption(thread.id);
  await panel(page).getByRole("textbox", { name: "Ask message", exact: true }).fill("Post answer as comment");
  await page.keyboard.press("Enter");
  const approval = panel(page).getByTestId("operator-action-card").last();
  await expect(approval.getByRole("button", { name: "Approve" })).toBeVisible();
  expect(await comments()).toEqual(beforeAnswer);
  await approval.getByRole("button", { name: "Approve" }).click();
  await expect.poll(async () => (await comments()).length).toBe(beforeAnswer.length + 1);
});

test("the split suggestion proposes one batch in Ask and confirmation files its dependencies", async ({ page }) => {
  await openIssue(page);
  await page.getByTestId("issue-ask-button").click();
  const workItems = async () => (await read(page, "work-items")).items;
  const before = await workItems();
  const splitPrompt = "Use the split-issue skill to break this issue into smaller issues that can each land on their own. Wire up the dependencies so independent pieces can run in parallel, and show me the whole split as one proposal so I can confirm it once.";
  await page.getByTestId("issue-ask-panel")
    .getByRole("button", { name: "Split into smaller issues", exact: true }).click();
  await expect(panel(page).getByTestId("operator-action-card")).toHaveCount(1);
  const approval = panel(page).getByTestId("operator-action-card");
  const proposal = approval.getByTestId("issue-split-proposal");
  await expect(proposal).toBeVisible();
  await expect(proposal.getByTestId("issue-split-lane-summary")).toHaveText("Children will be created in Blocked");
  for (const title of ["1. Split storage", "2. Split API", "3. Split UI"]) {
    await expect(proposal.getByRole("heading", { name: title, exact: true })).toBeVisible();
  }
  await expect(proposal.getByRole("group", { name: "Dependency graph" }))
    .toContainText("2. Split API — Blocked by: 1. Split storage");
  await expect(approval.locator("iframe")).toHaveCount(0);
  await expect(panel(page)).not.toContainText("(empty response)");
  const threadId = await panel(page).getByRole("combobox", { name: "Issue chats" }).inputValue();
  const detail = await read(page, `conversations/${threadId}`);
  expect(detail.conversation.subject_work_item_id).toBe(hub.fixture.work_item);
  expect(detail.messages.find((message) => message.role === "user").text).toBe(splitPrompt);
  expect(await workItems()).toHaveLength(before.length);
  expect(detail.messages.filter((message) => message.role === "assistant").map((message) => message.text).join(" ")).toContain("All 3 children will be created in Blocked, matching #2.");
  const action = detail.messages.find((message) => message.data.operator_action).data.operator_action.action;
  const bootstrap = await page.evaluate(async () => (await fetch("/chat/bootstrap")).json());
  const denied = await page.request.post(`${hub.fixture.url}${bootstrap.api_base}/projects/${hub.fixture.project_id}/conversations/${threadId}/actions`, {
    headers: { "X-CSRF-Token": "forged" }, data: action,
  });
  expect(denied.status()).toBe(403);
  expect(await workItems()).toHaveLength(before.length);
  await panel(page).getByTestId("operator-action-card").scrollIntoViewIfNeeded();
  await expect(proposal).toBeVisible();
  await approval.getByRole("button", { name: "Approve", exact: true }).click();
  await expect.poll(async () => (await workItems()).length).toBe(before.length + 3);
  const children = (await workItems()).filter((item) => item.title.startsWith("Split "));
  const storage = children.find((item) => item.title === "Split storage");
  const api = await read(page, `work-items/${children.find((item) => item.title === "Split API").work_item_id}`);
  expect(api.state).toBe("Blocked");
  expect(api.dependencies).toEqual([storage.work_item_id]);
  const ui = await read(page, `work-items/${children.find((item) => item.title === "Split UI").work_item_id}`);
  expect(ui.dependencies).toEqual([]);
  const parent = await read(page, `work-items/${hub.fixture.work_item}`);
  expect(new Set(parent.dependencies)).toEqual(new Set(children.map((item) => item.work_item_id)));
  await expect(panel(page).getByText(/into 3 issues: succeeded/)).toBeVisible();
  for (const path of [hub.fixture.chat, `${hub.fixture.url}/work/i/${hub.fixture.work_item}`]) {
    const response = await page.request.get(path);
    expect(response.headers()["content-security-policy"]).toContain("frame-ancestors 'none'");
  }
});