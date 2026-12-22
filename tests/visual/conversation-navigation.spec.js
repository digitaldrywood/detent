const { test, expect } = require("@playwright/test");
const { startHostedHub, STARTUP_TIMEOUT_MS } = require("./hosted-hub");
const {
  watchConsole,
  sidebar,
  openChat: openChatOn,
  openLinkedConversation: openLinkedConversationOn,
  hubAPI,
  conversationPath: conversationPathOn,
  currentConversation,
  expectOneHeadingOne,
  composer,
  expectComposerText,
  sendWithKeyboard,
  expectNoSeriousAxeViolations,
} = require("./conversation-helpers");

test.describe.configure({ mode: "serial" });

let hub;

test.beforeAll(async () => {
  test.setTimeout(STARTUP_TIMEOUT_MS + 30_000);
  hub = await startHostedHub("conversation", {
    env: { DETENT_HOSTED_BROWSER_CHAT_ORIGIN: "1" },
  });
});

test.afterAll(async () => {
  await hub?.stop();
  hub = undefined;
});

function openChat(page, route = "") {
  return openChatOn(hub, page, route);
}

function openLinkedConversation(page, account = "owner") {
  return openLinkedConversationOn(hub, page, account);
}

function conversationPath(id) {
  return conversationPathOn(hub, id);
}

test("sends both linked-conversation paths to the issue page", async ({ page }) => {
  const errors = watchConsole(page);
  await openChat(page, `/issues/${hub.fixture.work_item}`);
  await expect(page).toHaveURL(/\/local-organization\/browser-collaboration\/issues\/2$/);

  await expectOneHeadingOne(page, "Renew the lease before the handoff completes");
  await expect(page.getByTestId("issue-properties")).toBeVisible();
  await expect(page.getByRole("button", { name: /^Open/ }).first()).toBeEnabled();

  await page.getByRole("tab", { name: "Timeline", exact: true }).click();
  await expect(page.getByTestId("issue-live-row")).toBeVisible();
  await expect(page.getByTestId("conversation-surface")).toHaveCount(0);

  const surface = await openLinkedConversation(page);

  await expect(surface.getByTestId("composer-context-strip")).toContainText("#");
  await expect(page.getByTestId("execution-copy")).toContainText("Waiting for a runner");
  await expect(page.getByTestId("execution-copy")).toContainText(
    "The issue is queued. Nothing is running yet.",
  );

  const card = surface.getByTestId("issue-card");
  await expect(card).toContainText("Renew the lease before the handoff completes");
  await expect(card).toContainText("Waiting for a runner");

  await expectOneHeadingOne(page, "Renew the lease before the handoff completes");
  await expectNoSeriousAxeViolations(page, "the issue with its conversation panel");
  expect(errors).toEqual([]);
});

test("confirms automatic chat linking when creating an issue on a phone", async ({
  page,
}) => {
  await page.setViewportSize({ width: 390, height: 844 });
  const errors = watchConsole(page);
  await openChat(page);
  await sendWithKeyboard(page, "Move the renewal behind the acknowledgement");
  await expect(page).toHaveURL(/\/chat\/c\/conv_[0-9a-f]+$/);
  await expect(page.getByTestId("user-turn").last()).toContainText(
    "Move the renewal behind the acknowledgement",
  );

  await page.getByRole("button", { name: "Conversation scope" }).click();
  await page.getByRole("menuitem", { name: "Create linked issue" }).click();

  const form = page.getByRole("dialog", { name: "Create linked issue" });
  await expect(form).toBeVisible();
  const title = form.getByLabel("Title", { exact: true });
  await expect(title).toBeFocused();
  await page.keyboard.press("Tab");
  await expect(form.getByLabel("Objective")).toBeFocused();

  const next = form.getByTestId("handoff-next");
  await expect(next).toContainText("What happens next");
  await expect(next.getByLabel("Lane")).toHaveValue("Backlog");
  await expect(next.getByLabel("Dispatch")).toHaveValue("later");
  await page.keyboard.press("Tab");
  await expect(next.getByLabel("Lane")).toBeFocused();
  await page.keyboard.press("Tab");
  await expect(next.getByLabel("Priority")).toBeFocused();
  await expect(next.getByLabel("Priority")).toHaveValue("");
  await page.keyboard.press("Tab");
  await expect(next.getByLabel("Dispatch")).toBeFocused();
  await page.keyboard.press("Tab");

  await expect(form.getByRole("button", { name: "Cancel" })).toBeFocused();
  await expect(form.getByTestId("handoff-audience")).toContainText(
    "By choosing Create linked issue, you confirm sharing this history.",
  );
  await expect(form.getByRole("checkbox")).toHaveCount(0);
  await form.getByLabel("Objective").fill("   ");
  await form.getByRole("button", { name: "Create linked issue" }).click();
  await expect(form.getByRole("alert")).toHaveText(
    "Enter an objective describing the issue before creating it.",
  );
  await expect(form.getByLabel("Objective")).toBeFocused();
  await form.getByLabel("Objective").fill("Move the renewal behind the acknowledgement");

  await form.getByRole("button", { name: "Create linked issue" }).focus();
  await page.keyboard.press("Enter");

  await expect(form).toBeHidden();
  await expect(page).toHaveURL(/\/local-organization\/browser-collaboration\/issues\/\d+(?:\?|$)/);
  await expect(page.getByTestId("issue-card").last()).toContainText(
    "Move the renewal behind the acknowledgement",
  );

  await expect(page.getByTestId("composer-context-strip")).toContainText("#");
  await expect(page.getByTestId("execution-copy")).toContainText("Waiting for a runner");
  expect(errors).toEqual([]);
});

test("restores the transcript and the unsent draft after a reload", async ({ page }) => {
  const errors = watchConsole(page);
  await openChat(page);
  await sendWithKeyboard(page, "Why does the checkout lock lapse?");
  await expect(page).toHaveURL(/\/chat\/c\/conv_[0-9a-f]+$/);
  const url = page.url();
  await expect(page.getByTestId("user-turn").first()).toContainText(
    "Why does the checkout lock lapse?",
  );

  await composer(page).focus();
  await page.keyboard.type("half a thought I have not sent");
  await expectComposerText(page, "half a thought I have not sent");

  await page.reload({ waitUntil: "domcontentloaded" });
  await expect(page).toHaveURL(url);
  await expect(page.getByTestId("user-turn").first()).toContainText(
    "Why does the checkout lock lapse?",
  );
  await expectComposerText(page, "half a thought I have not sent");
  expect(errors).toEqual([]);
});

test.describe("first-slice review corrections", () => {
  test("creates one conversation when the create key is retried", async ({ page }) => {
    const errors = watchConsole(page);
    await openChat(page);

    const created = page.waitForRequest(
      (request) =>
        request.method() === "POST" && new URL(request.url()).pathname.endsWith("/conversations"),
    );
    await sendWithKeyboard(page, "Retried create");
    const request = await created;
    await expect(page).toHaveURL(/\/chat\/c\/conv_[0-9a-f]+$/);
    const id = currentConversation(page);

    const body = request.postData();
    expect(JSON.parse(body).key).toEqual(expect.any(String));
    const replay = await page.evaluate(
      async ({ url, body, csrf }) => {
        const response = await fetch(url, {
          method: "POST",
          headers: { "Content-Type": "application/json", "X-CSRF-Token": csrf },
          body,
        });
        return { status: response.status, payload: await response.json() };
      },
      { url: request.url(), body, csrf: request.headers()["x-csrf-token"] },
    );
    expect(replay.status).toBe(201);
    expect(replay.payload.conversation.id).toBe(id);

    await page.reload({ waitUntil: "domcontentloaded" });
    await expect(page).toHaveURL(new RegExp(`/chat/c/${id}$`));
    await expect(page.getByTestId("user-turn")).toHaveCount(1);
    await expect(
      sidebar(page).getByTestId("sidebar-row-card").filter({ hasText: "Retried create" }),
    ).toHaveCount(1);
    expect(errors).toEqual([]);
  });

  test("refuses to retry a delivered message", async ({ page }) => {
    const errors = watchConsole(page);
    await openChat(page);
    await sendWithKeyboard(page, "Retry rules");
    await expect(page).toHaveURL(/\/chat\/c\/conv_[0-9a-f]+$/);
    const id = currentConversation(page);
    await expect(page.getByTestId("assistant-turn").last()).toContainText("Hello, world.", {
      timeout: 30_000,
    });

    await expect(page.getByTestId("user-turn")).toHaveCount(1);
    await expect(page.getByTestId("message-retry")).toHaveCount(0);
    await expect(page.getByTestId("message-retry-note")).toHaveCount(0);

    const snapshot = await hubAPI(page, "GET", conversationPath(id));
    expect(snapshot.status).toBe(200);
    const sent = snapshot.payload.messages.find((message) => message.role === "user");
    expect(sent.delivery).toBe("delivered");
    expect(errors).toEqual([]);

    const refused = await hubAPI(page, "POST", `${conversationPath(id)}/commands`, {
      key: "spec-retry-settled",
      kind: "retry",
      message_id: sent.id,
    });
    expect(refused.status).toBe(422);
    expect(refused.payload.code).toBe("invalid_request");

    const after = await hubAPI(page, "GET", conversationPath(id));
    expect(after.payload.conversation.message_count).toBe(
      snapshot.payload.conversation.message_count,
    );
    await expect(page.getByTestId("user-turn")).toHaveCount(1);
    expect(errors.filter((entry) => !entry.includes("422"))).toEqual([]);
  });
});

test("archives native work, finds retained history, and restores from the archived list", async ({ page }) => {
  const errors = watchConsole(page);
  await openChat(page);
  const project = `/projects/${hub.fixture.project_id}`;
  const created = await hubAPI(page, "POST", `${project}/work-items`, {
    idempotency_key: `archive-browser-${Date.now()}`,
    title: "Retain completed archive history",
    body: "This issue remains readable after archive.",
    state: "Done",
  });
  expect(created.status).toBe(200);
  const item = created.payload.work_item_id;
  await page.goto(new URL(`/work/i/${item}`, hub.fixture.url).toString());
  await expect(page.getByRole("button", { name: "Archive issue", exact: true })).toBeEnabled();
  await page.getByRole("button", { name: "Archive issue", exact: true }).click();
  await expect(page.getByRole("button", { name: "Restore issue", exact: true })).toBeEnabled();
  await expect(page.getByTestId("issue-identifier")).toContainText("Archived");
  await expect(page.getByText("This issue remains readable after archive.", { exact: true })).toBeVisible();
  const history = await hubAPI(page, "GET", `${project}/work-items/${item}/history`);
  expect(history.status).toBe(200);
  expect(JSON.stringify(history.payload)).toContain('"operation":"archive"');
  await page.goto(new URL(`/work/p/${hub.fixture.project_id}?view=list&tab=closed`, hub.fixture.url).toString());
  await expect(page.getByTestId("list-tab-closed")).toHaveAttribute("aria-pressed", "true");
  await expect(page.getByTestId("work-list").or(page.getByTestId("work-list-empty"))).toBeVisible();
  await expect(page.getByText("Retain completed archive history", { exact: true })).toHaveCount(0);
  await page.getByTestId("work-archived").click();
  await expect(page.getByText("Retain completed archive history", { exact: true })).toBeVisible();
  await expect(page).toHaveURL(/archived=true/);
  await page.reload();
  await expect(page.getByTestId("work-archived")).toHaveAttribute("aria-pressed", "true");
  await expect(page.getByTestId("list-tab-closed")).toHaveAttribute("aria-pressed", "true");
  await page.getByText("Retain completed archive history", { exact: true }).click();
  await page.getByRole("button", { name: "Restore issue", exact: true }).click();
  await expect(page.getByRole("button", { name: "Archive issue", exact: true })).toBeEnabled();
  await expect(page.getByTestId("issue-identifier")).not.toContainText("Archived");
  const restored = await hubAPI(page, "GET", `${project}/work-items/${item}`);
  expect(restored.payload.archived).toBe(false);
  expect(restored.payload.state).toBe("Done");
  expect(errors).toEqual([]);
});

test("lists the chat in the sidebar and filters it from the search box", async ({ page }) => {
  const errors = watchConsole(page);
  await openChat(page);
  await sendWithKeyboard(page, "Explain the admission gate to me");
  await expect(page).toHaveURL(/\/chat\/c\/conv_[0-9a-f]+$/);
  const conversationURL = page.url();
  const userTurn = page.getByTestId("user-turn").first();
  await expect(userTurn).toContainText("Explain the admission gate to me");
  await expect(composer(page)).toBeFocused();

  let releaseConversation;
  const conversationReady = new Promise((resolve) => { releaseConversation = resolve; });
  await page.route(/\/api\/v2\/organizations\/[^/]+\/projects\/[^/]+\/conversations\/conv_[^/?]+$/, async (route) => {
    if (route.request().method() !== "GET") return route.continue();
    const response = await route.fetch();
    await conversationReady;
    await route.fulfill({ response });
  });
  await page.reload({ waitUntil: "domcontentloaded" });
  await expect(page).toHaveURL(conversationURL);

  const side = page.getByRole("complementary", { name: "Conversations" });
  const newRow = side
    .getByTestId("sidebar-row-card")
    .filter({ hasText: "Explain the admission gate" });
  await expect(newRow).toBeVisible();

  const search = side.getByRole("combobox", { name: "Search threads" });
  await search.focus();
  await expect(search).toBeFocused();
  await expect(page.getByText("Opening conversation…", { exact: true })).toBeVisible();
  releaseConversation();
  await expect(composer(page)).toBeEditable();
  await expect(search).toBeFocused();
  await expect(userTurn).toContainText("Explain the admission gate to me");
  const searchRequest = page.waitForRequest((request) => {
    const url = new URL(request.url());
    return request.method() === "GET" && url.pathname.endsWith("/conversations") && url.searchParams.get("q") === "Lease renewal";
  });
  await page.keyboard.type("Lease renewal");
  await expect(search).toHaveValue("Lease renewal");
  await expect(search).toBeFocused();
  await expectComposerText(page, "");
  await searchRequest;

  const results = side.getByRole("listbox", { name: "Thread search results" });
  await expect(results.getByText(/Lease renewal under load/)).toBeVisible();
  await expect(results.getByText(/Explain the admission gate/)).toHaveCount(0);

  await page.keyboard.press("ControlOrMeta+a");
  await page.keyboard.press("Backspace");
  await expect(search).toHaveValue("");
  await expect(search).toBeFocused();
  await expect(newRow).toBeVisible();
  await expect(page).toHaveURL(conversationURL);
  await expect(userTurn).toContainText("Explain the admission gate to me");
  expect(errors).toEqual([]);
});

test("serves the Detent favicon on Hub routes", async ({ page }) => {
  await page.goto(hub.fixture.accounts.owner, { waitUntil: "domcontentloaded" });
  for (const route of ["/chat", "/work"]) {
    await page.goto(`${hub.fixture.url}${route}`, { waitUntil: "domcontentloaded" });
    for (const icon of [
      { rel: "icon", type: "image/svg+xml", sizes: null, file: "favicon.svg" },
      { rel: "icon", type: "image/png", sizes: "32x32", file: "favicon-32.png" },
      { rel: "apple-touch-icon", type: null, sizes: "180x180", file: "apple-touch-icon.png" },
    ]) {
      const link = page.locator(`head link[rel="${icon.rel}"][href$="/${icon.file}"]`);
      await expect(link).toHaveCount(1);
      if (icon.type) await expect(link).toHaveAttribute("type", icon.type);
      if (icon.sizes) await expect(link).toHaveAttribute("sizes", icon.sizes);
      const href = await link.getAttribute("href");
      const response = await page.request.get(new URL(href, page.url()).toString());
      expect(response.status()).toBe(200);
      expect(response.headers()["content-type"]).toContain(icon.type ?? "image/png");
    }
  }
});
