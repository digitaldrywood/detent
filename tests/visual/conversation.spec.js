// End-to-end accessibility and keyboard cover for the conversation client.
//
// This spec drives the real thing: `hosted-hub.js` starts the Go preview test,
// which serves a hosted hub with the conversation product enabled, a fake
// WorkOS provider and one conversation already
// linked to an issue. Everything below then happens through the browser with
// the keyboard and through accessible names, so a control that a screen reader
// or a keyboard cannot reach fails the test rather than passing on a class
// name.
const { test, expect } = require("@playwright/test");
const { startHostedHub, STARTUP_TIMEOUT_MS } = require("./hosted-hub");
const {
  watchConsole,
  shell,
  sidebar,
  openChatAs: openChatAsOn,
  openChat: openChatOn,
  openLinkedConversation: openLinkedConversationOn,
  hubAPI,
  conversationPath: conversationPathOn,
  currentConversation,
  expectOneHeadingOne,
  composer,
  tooltip,
  expectComposerText,
  sendWithKeyboard,
  expectNoSeriousAxeViolations,
} = require("./conversation-helpers");

test.describe.configure({ mode: "serial" });

let hub;

test.beforeAll(async () => {
  test.setTimeout(STARTUP_TIMEOUT_MS + 30_000);
  hub = await startHostedHub("conversation", {
    env: { DETENT_HOSTED_BROWSER_CHAT_ORIGIN: "1", DETENT_HOSTED_BROWSER_RESTART: "1" },
  });
});

test.afterAll(async () => {
  await hub?.stop();
  hub = undefined;
});

function openChat(page, route = "") {
  return openChatOn(hub, page, route);
}

function openChatAs(page, account, route = "") {
  return openChatAsOn(hub, page, account, route);
}

function openLinkedConversation(page, account = "owner") {
  return openLinkedConversationOn(hub, page, account);
}

function conversationPath(id) {
  return conversationPathOn(hub, id);
}

test("creates a chat from the keyboard", async ({ page }) => {
  const errors = watchConsole(page);
  await openChat(page);

  // The new-chat surface is the centred composer, focused, with the greeting.
  await expect(page.getByTestId("hero-headline")).toContainText("What should we build in");
  await expect(page.locator(".dc-hero")).toBeVisible();
  await expect(composer(page)).toBeFocused();
  // No hint line under the card, and nothing on the right of the context strip
  // (Michael's review, September 11): "Enter to send · Shift + Enter for a new
  // line" said nothing a reader had not learnt, and "No linked issue" is true
  // of every draft.
  await expect(page.getByText("Enter to send")).toHaveCount(0);
  await expect(page.getByText("No linked issue")).toHaveCount(0);
  await expect(page.getByTestId("composer-context-issue")).toHaveText("");

  await expectOneHeadingOne(page, "What should we build in");
  await expectNoSeriousAxeViolations(page, "the new-chat route");

  await sendWithKeyboard(page, "Why does the lease lapse under load?");

  await expect(page).toHaveURL(/\/chat\/c\/conv_[0-9a-f]+$/);
  // The message the reader typed is on screen, and the composer keeps focus
  // across the route change so the next message needs no mouse.
  await expect(page.getByTestId("user-turn").first()).toContainText(
    "Why does the lease lapse under load?",
  );
  await expect(composer(page)).toBeFocused();
  await expectComposerText(page, "");

  // The conversation names itself once, at level one: the breadcrumb's current
  // segment is the heading, and the sidebar sections stay at level two.
  await expectOneHeadingOne(page, "Why does the lease lapse under load?");
  await expectNoSeriousAxeViolations(page, "an active conversation");
  const projectCrumb = page.locator("[data-chat-header]").getByRole("button", {
    name: "New thread in Browser collaboration", exact: true,
  });
  await projectCrumb.hover();
  await expect(tooltip(page)).toHaveText("New thread in Browser collaboration");
  await projectCrumb.click();
  await expect(page).toHaveURL(/\/chat$/);
  await expect(page.getByTestId("hero-headline")).toContainText("Browser collaboration");
  await expect(composer(page)).toBeFocused();
  expect(errors).toEqual([]);
});

test("keeps an open chat visible when its session cookie expires and reconnects", async ({ page, context }) => {
  await page.addInitScript(() => {
    const NativeEventSource = window.EventSource;
    window.conversationStreams = { opened: 0, closed: [] };
    window.EventSource = class extends NativeEventSource {
      constructor(url, options) {
        super(url, options);
        if (!String(url).includes("/conversations/")) return;
        this.addEventListener("open", () => window.conversationStreams.opened++);
        this.addEventListener("closed", (event) => {
          window.conversationStreams.closed.push(JSON.parse(event.data).reason);
        });
      }
    };
  });
  await openChat(page);
  const message = "Keep this chat through session refresh";
  await sendWithKeyboard(page, message);
  await expect(page).toHaveURL(/\/chat\/c\/conv_[0-9a-f]+$/);
  const chatURL = page.url();
  await expect(page.getByTestId("user-turn").first()).toContainText(message);
  await expect(page.getByTestId("assistant-turn").last()).toContainText("Hello, world.");
  await expect.poll(() => page.evaluate(() => window.conversationStreams.opened)).toBeGreaterThan(0);
  await composer(page).fill("Unsent draft survives refresh");
  const original = (await context.cookies()).find((cookie) => cookie.name === "detent_hosted_session");
  expect(original).toBeDefined();
  const opened = await page.evaluate(() => window.conversationStreams.opened);
  const expired = await page.evaluate(async () => {
    return (await fetch("/__preview/session/expire", { method: "POST" })).status;
  });
  expect(expired).toBe(204);
  await expect.poll(() => page.evaluate(() => window.conversationStreams.closed), { timeout: 40_000 }).toContain("server_error");
  await expect(page.getByTestId("user-turn").first()).toContainText(message);
  await expectComposerText(page, "Unsent draft survives refresh");
  await expect(page.getByText("Conversation unavailable")).toHaveCount(0);
  await expect(page.getByText("Your access to this conversation was removed.")).toHaveCount(0);
  await expect.poll(() => page.evaluate(() => window.conversationStreams.opened)).toBeGreaterThan(opened);
  const refreshed = (await context.cookies()).find((cookie) => cookie.name === "detent_hosted_session");
  expect(refreshed.value).not.toBe(original.value);
  await expect(page).toHaveURL(chatURL);
  expect(await page.evaluate(() => window.conversationStreams.closed)).not.toContain("access_revoked");
  const accepted = await hubAPI(page, "POST", `${conversationPath(currentConversation(page))}/commands`, {
    key: "session-refresh-follow-up",
    kind: "message",
    text: "Message after reconnect",
  });
  expect(accepted.status).toBe(200);
  await expect(page.getByTestId("user-turn").last()).toContainText("Message after reconnect");
  await expectComposerText(page, "Unsent draft survives refresh");
});

test("open chat reconnects after a Hub restart and replays the gap once", async ({ page }) => {
  await page.addInitScript(() => {
    const NativeEventSource = window.EventSource;
    window.restartStreams = { urls: [], closed: [], hold: false, held: [], source: null };
    window.EventSource = class extends NativeEventSource {
      constructor(url, options) {
        const conversation = String(url).includes("/conversations/");
        if (conversation && window.restartStreams.hold) {
          super(url, options);
          this.close();
          window.restartStreams.held.push(String(url));
          setTimeout(() => this.dispatchEvent(new Event("error")), 0);
          return;
        }
        super(url, options);
        if (!conversation) return;
        window.restartStreams.source = this;
        window.restartStreams.urls.push(String(url));
        this.addEventListener("closed", (event) => {
          const reason = JSON.parse(event.data).reason;
          window.restartStreams.closed.push(reason);
          if (reason === "server_shutdown") window.restartStreams.hold = true;
        });
      }
    };
    window.restartMarker = true;
  });
  await openChat(page);
  await sendWithKeyboard(page, "Keep this chat through restart");
  await expect(page).toHaveURL(/\/chat\/c\/conv_[0-9a-f]+$/);
  await expect(page.getByTestId("assistant-turn").last()).toContainText("Hello, world.");
  const conversation = currentConversation(page);
  const before = await hubAPI(page, "GET", conversationPath(conversation));
  const cursor = before.payload.cursor;
  await composer(page).fill("Unsent draft survives restart");
  await expect.poll(() => page.evaluate(() => window.restartStreams.source?.readyState === EventSource.OPEN)).toBe(true);
  const url = page.url();
  const response = await fetch(hub.fixture.restart, { method: "POST", signal: AbortSignal.timeout(20_000) });
  expect(response.status).toBe(204);
  await expect.poll(() => page.evaluate(() => window.restartStreams.closed)).toContain("server_shutdown");
  const gap = await hubAPI(page, "POST", `${conversationPath(conversation)}/commands`, {
    key: "spec-message-during-restart-gap", kind: "message", text: "Published during the reconnect gap",
  });
  expect(gap.status).toBe(200);
  await expect.poll(async () => {
    const snapshot = await hubAPI(page, "GET", conversationPath(conversation));
    return snapshot.payload.messages.find((message) => message.id === gap.payload.message_id)?.delivery;
  }).toBe("delivered");
  await expect.poll(() => page.evaluate(() => window.restartStreams.held.length)).toBeGreaterThan(0);
  await page.evaluate(() => { window.restartStreams.hold = false; });
  await expect(page.getByTestId("user-turn").filter({ hasText: "Published during the reconnect gap" })).toHaveCount(1);
  await expect.poll(() => page.evaluate(() => window.restartStreams.urls.length)).toBeGreaterThan(1);
  const resumed = await page.evaluate(() => window.restartStreams.urls.at(-1));
  expect(Number(new URL(resumed, url).searchParams.get("after"))).toBe(cursor);
  expect(page.url()).toBe(url);
  expect(await page.evaluate(() => window.restartMarker)).toBe(true);
  await expectComposerText(page, "Unsent draft survives restart");
  await expect(page.getByTestId("user-turn")).toHaveCount(2);
  await expect(page.getByTestId("assistant-turn")).toHaveCount(2);
  await expect(page.getByTestId("message-retry")).toHaveCount(0);
});

test("a Luna turn abandoned by restart offers Retry and clears sending", async ({ page }) => {
  await openChat(page);
  const blocked = await fetch(`${hub.fixture.restart}/block`, { method: "POST" });
  expect(blocked.status).toBe(204);
  await sendWithKeyboard(page, "Retry this turn after restart");
  await expect(page).toHaveURL(/\/chat\/c\/conv_[0-9a-f]+$/);
  await expect(page.getByTestId("assistant-turn").last()).toContainText("Working before restart");
  const url = page.url();
  await page.evaluate(() => { window.restartMarker = true; });
  const response = await fetch(hub.fixture.restart, { method: "POST", signal: AbortSignal.timeout(20_000) });
  expect(response.status).toBe(204);
  const retry = page.getByTestId("message-retry");
  await expect(retry).toBeVisible();
  expect(page.url()).toBe(url);
  expect(await page.evaluate(() => window.restartMarker)).toBe(true);
  const snapshot = await hubAPI(page, "GET", conversationPath(currentConversation(page)));
  expect(snapshot.status).toBe(200);
  expect(snapshot.payload.conversation.execution.status).toBe("failed");
  expect(snapshot.payload.messages.find((message) => message.role === "user").delivery).toBe("failed");
  await retry.click();
  await expect(page.getByTestId("assistant-turn").last()).toContainText("Hello, world.");
  await expect(retry).toHaveCount(0);
  await expect(page.getByTestId("user-turn")).toHaveCount(1);
  await expect(composer(page)).toBeEditable();
});

// The issue page carries two composers: the conversation panel's Message box
// and the comment box under the issue, which mounts a beat later, once the
// issue body's data lands. A Lexical editor whose initial state carries a
// selection takes the caret the moment its root element attaches — Lexical
// reconciles that selection into the document, and a DOM selection inside a
// `contenteditable` moves the browser's focus into it — so the late composer
// used to steal the caret mid-typing and the keystrokes dispatched before it
// came back landed in the comment box. A long draft is what catches it: the
// typing has to still be going when the second composer attaches.
test("keeps every character of a long draft typed at speed", async ({ page }) => {
  const errors = watchConsole(page);
  await openLinkedConversation(page);
  await page.getByRole("tab", { name: "Timeline", exact: true }).click();

  const box = composer(page);
  await box.focus();
  const long = Array.from({ length: 200 }, (_, index) =>
    String.fromCharCode(97 + (index % 26)),
  ).join("");
  await page.keyboard.type(long);

  await expectComposerText(page, long);
  await expect(box).toBeFocused();
  // And nothing leaked into the issue page's own comment box.
  await expect(page.getByRole("textbox", { name: "Comment" })).toHaveText("");

  // Clear the draft so it does not leak into the reload test's expectations.
  await page.keyboard.press("ControlOrMeta+a");
  await page.keyboard.press("Backspace");
  await expectComposerText(page, "");
  expect(errors).toEqual([]);
});

test("keeps runner conversations out of Chat while preserving issue access", async ({ page }) => {
  const errors = watchConsole(page);
  await openChat(page);
  await sendWithKeyboard(page, "Manual chat stays visible");
  await expect(page).toHaveURL(/\/chat\/c\/conv_[0-9a-f]+$/);
  const rows = sidebar(page).getByTestId("sidebar-row-card");
  await expect(rows.filter({ hasText: "Manual chat stays visible" })).toBeVisible();
  await expect(rows.filter({ hasText: "Lease renewal under load" })).toBeVisible();
  await expect(rows.filter({ hasText: "Runner session isolation" })).toHaveCount(0);

  for (const path of [
    "/conversations",
    `/projects/${hub.fixture.project_id}/conversations`,
  ]) {
    const listed = await hubAPI(page, "GET", path);
    expect(listed.status).toBe(200);
    expect(listed.payload.conversations.map((chat) => chat.id)).not.toContain(hub.fixture.worker_conversation);
    expect(listed.payload.conversations.map((chat) => chat.id)).toContain(hub.fixture.conversation);
  }

  await page.addInitScript((id) => {
    const NativeEventSource = window.EventSource;
    window.workerConversationStream = { opened: false, updates: 0 };
    window.EventSource = class extends NativeEventSource {
      constructor(url, options) {
        super(url, options);
        if (!String(url).includes(`/conversations/${id}/events`)) return;
        this.addEventListener("open", () => { window.workerConversationStream.opened = true; });
        this.addEventListener("conversation.updated", () => { window.workerConversationStream.updates++; });
      }
    };
  }, hub.fixture.worker_conversation);
  await page.goto(new URL(`/work/i/${hub.fixture.worker_work_item}?panel=conversation`, hub.fixture.url).toString());
  await expect(page.getByTestId("conversation-surface")).toBeVisible();
  await page.getByTestId("properties-disclosure").click();
  await expect(page.getByTestId("issue-properties")).toBeVisible();
  const linked = await hubAPI(page, "GET", `/projects/${hub.fixture.project_id}/work-items/${hub.fixture.worker_work_item}/conversation`);
  expect(linked.status).toBe(200);
  expect(linked.payload.conversation.id).toBe(hub.fixture.worker_conversation);
  await expect.poll(() => page.evaluate(() => window.workerConversationStream.opened)).toBe(true);
  const updated = await hubAPI(page, "PATCH", conversationPath(hub.fixture.worker_conversation), {
    title: "Runner session remains on the issue",
  });
  expect(updated.status).toBe(200);
  await expect.poll(() => page.evaluate(() => window.workerConversationStream.updates)).toBeGreaterThan(0);
  await expect(sidebar(page).getByTestId("sidebar-row-card").filter({ hasText: /Runner session/ })).toHaveCount(0);
  expect(errors).toEqual([]);
});
