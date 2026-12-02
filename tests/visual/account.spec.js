// End-to-end accessibility and keyboard cover for the account screens.
//
// Like `conversation.spec.js`, this drives the real thing: `hosted-hub.js`
// starts the Go preview test, which serves a hosted hub with real sessions,
// real authorization and a fixture organization with an `owner` and a `viewer`
// account. Everything below happens through the browser, with the keyboard and
// through accessible names, so a control a screen reader or a keyboard cannot
// reach fails the test rather than passing on a class name.
//
// The React routes these tests exercise are served by the hub for every
// non-API path, and they read the JSON endpoints
// of the hosted JSON API. The public login uses the client shell; `/organization` remains
// a server-rendered page.
const { test, expect } = require("@playwright/test");
const AxeBuilder = require("@axe-core/playwright").default;
const { startHostedHub, STARTUP_TIMEOUT_MS } = require("./hosted-hub");

let hub;

test.beforeEach(async () => {
  test.setTimeout(STARTUP_TIMEOUT_MS + 30_000);
  hub = await startHostedHub("account", { env: { DETENT_HOSTED_BROWSER_UNSIGNED_MEMBER: "1" } });
});

test.afterEach(async ({ page }) => {
  await page.context().close();
  await hub?.stop();
  hub = undefined;
});

/** Collects everything the page logs as an error, for a per-test assertion. */
function watchConsole(page, expected = () => false) {
  const errors = [];
  page.on("console", (message) => {
    if (message.type() === "error" && !expected(message)) errors.push(message.text());
  });
  page.on("pageerror", (error) => errors.push(String(error)));
  return errors;
}

/** Signs in as one of the fixture's accounts and opens an application route. */
async function openAs(page, account, route) {
  await page.goto(hub.fixture.accounts[account], { waitUntil: "domcontentloaded" });
  await page.goto(new URL(route, hub.fixture.url).toString(), { waitUntil: "domcontentloaded" });
}

/**
 * Fails on any serious or critical axe violation, naming the rules it found.
 * `page-has-heading-one` is gated too: axe scores it "moderate", but a route
 * with no level-one heading gives a screen reader nothing to jump to, which is
 * the finding these specs exist to keep fixed.
 */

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

/** Asserts the route names itself once, at level one. */
async function expectOneHeadingOne(page, text) {
  const heading = page.getByRole("heading", { level: 1 });
  await expect(heading).toHaveCount(1);
  if (text !== undefined) await expect(heading).toContainText(text);
}

test("the organization page lists the members and gates the controls by role", async ({
  page,
}) => {
  const errors = watchConsole(page);
  await openAs(page, "owner", "/settings/organization");
  await expect(page.getByRole("button", { name: "Overview", exact: true })).toHaveAttribute("aria-current", "page");
  await expect(page.getByRole("heading", { name: "Your organizations", exact: true })).toBeVisible();
  await page.getByRole("button", { name: /^Members/ }).click();

  await expect(page).toHaveURL(/\/settings\/organization\/members$/);
  await expectOneHeadingOne(page, "Settings");
  const table = page.getByRole("table");
  await expect(table).toBeVisible();
  const identities = table.getByRole("row").filter({ has: page.getByRole("button", { name: /^Actions for/ }) });
  await expect(identities).toHaveCount(3);
  for (const identity of await identities.all()) {
    await expect(identity).not.toHaveText(/^\s*$/);
  }
  const unsigned = table.getByRole("row").filter({ hasText: "unsigned@example.test" });
  await expect(unsigned).toContainText("Unsigned Member");
  await expect(unsigned).toContainText("Hasn't signed in");
  await expect(unsigned.getByRole("button", { name: "Actions for unsigned@example.test" })).toBeEnabled();
  // An owner gets the mutating controls.
  await expect(page.getByRole("button", { name: /^Actions for/ }).first()).toBeVisible();
  await expectNoSeriousAxeViolations(page, "/organization as owner");
  expect(errors, "console errors on /organization").toEqual([]);
  await unsigned.getByRole("button", { name: "Actions for unsigned@example.test" }).click();
  await page.getByRole("menuitem", { name: "Remove from organization" }).click();
  await page.getByRole("button", { name: "Remove", exact: true }).last().click();
  await expect(unsigned).toHaveCount(0);

  // A viewer sees the same data and none of the controls.
  await openAs(page, "viewer", "/settings/organization/members");
  await expect(page.getByRole("table")).toBeVisible();
  await expect(page.getByRole("button", { name: "Remove" })).toHaveCount(0);
  await expect(page.getByRole("button", { name: "Invite member", exact: true })).toHaveCount(0);
  await expectNoSeriousAxeViolations(page, "/organization as viewer");
});

test("invitations are sent, resent and revoked from their rows and viewers cannot manage them", async ({ page }) => {
  await openAs(page, "owner", "/settings/organization/members");
  const invitations = page.getByRole("region", { name: "Pending invitations" });
  const emails = ["older-invite@example.test", "withdraw@example.test"];
  for (const email of emails) {
    await page.getByRole("button", { name: "Invite member", exact: true }).first().click();
    await page.getByLabel("Email addresses", { exact: true }).fill(email);
    await page.getByRole("combobox", { name: "Role", exact: true }).click();
    await page.getByRole("option", { name: "Viewer", exact: true }).click();
    const responsePromise = page.waitForResponse((response) =>
      response.request().method() === "POST" && response.url().endsWith("/members/invitations"),
    );
    await page.getByRole("button", { name: "Send 1 invitation", exact: true }).click();
    const response = await responsePromise;
    expect(response.status()).toBe(201);
    const created = await response.json();
    expect(created.email).toBe(email);
    expect(created.expires_at).toBeTruthy();
    const expiry = await page.evaluate((value) => new Date(value).toLocaleDateString(), created.expires_at);
    await expect(page.getByRole("dialog", { name: "Invite members", exact: true })).toHaveCount(0);
    const newest = invitations.getByRole("group", { name: /^Invitation to/ }).first();
    await expect(newest).toContainText(email);
    await expect(newest).toContainText(`Invited as Viewer. Expires ${expiry}.`);
    await page.reload();
    await expect(invitations.getByRole("group", { name: /^Invitation to/ }).first()).toContainText(`Expires ${expiry}.`);
  }

  const email = emails[1];
  const row = page.getByRole("group", { name: `Invitation to ${email}`, includeHidden: true });
  await expect(row).toBeVisible();
  const providerInvitations = async () => {
    const response = await page.request.get(`${hub.fixture.url}/__preview/invitations`);
    expect(response.ok()).toBe(true);
    return Object.values(await response.json()).filter((invitation) => invitation.email === email);
  };
  const [invitation] = await providerInvitations();
  expect(invitation.state).toBe("pending");
  await row.getByRole("button", { name: "Resend", exact: true }).click();
  await expect(row.getByRole("status")).toHaveText("Invitation resent.");
  expect(await providerInvitations()).toHaveLength(1);
  await row.getByRole("button", { name: "Revoke", exact: true }).click();
  const dialog = page.getByRole("alertdialog");
  await expect(dialog).toContainText(`Revoke invitation to ${email}?`);
  await dialog.getByRole("button", { name: "Keep invitation", exact: true }).click();
  await expect(row).toBeVisible();
  await row.getByRole("button", { name: "Revoke", exact: true }).click();
  await dialog.getByRole("button", { name: "Revoke invitation", exact: true }).click();
  await expect(dialog).toHaveCount(0);
  await expect(row).toHaveCount(0);
  expect((await providerInvitations())[0].state).toBe("revoked");
  await openAs(page, "viewer", "/settings/organization/members");
  await expect(page.getByRole("button", { name: "Revoke", exact: true })).toHaveCount(0);
  await expect(page.getByRole("button", { name: "Resend", exact: true })).toHaveCount(0);
});

test("removing the last owner is refused by the hub and said in the page", async ({ page }) => {
  await openAs(page, "owner", "/settings/organization/members");

  // The owner's row by the owner's address, with no fallback. This used to
  // read `hub.fixture.accounts.owner_email ?? "@"`, and `accounts` maps an
  // account *name* to a sign-in URL and has no `owner_email` key at all, so the
  // filter quietly degraded to "@" — which matches every member row. `.first()`
  // then took whichever member the hub happened to list first, and the test
  // removed the viewer instead of the owner and waited for a refusal that was
  // never coming.
  const ownerRow = page.getByRole("row").filter({ hasText: hub.fixture.owner_email });
  await expect(ownerRow).toHaveCount(1);
  const remove = ownerRow.getByRole("button", { name: `Actions for ${hub.fixture.owner_email}` });
  await expect(remove).toBeVisible();
  await remove.click();
  await page.getByRole("menuitem", { name: "Remove from organization" }).click();
  await page.getByRole("button", { name: "Remove", exact: true }).last().click();
  // The alert is the hub's refusal said in the page, which arrives after a
  // round trip; under a loaded machine that has taken longer than the default
  // expectation window, so this one waits as long as a navigation.
  await expect(page.getByRole("alertdialog").getByRole("alert")).toContainText("owner", { timeout: 30_000 });
});

test("Runners enrolls a host through the hub with a masked command", async ({ page }) => {
  const errors = watchConsole(page);
  await openAs(page, "owner", "/settings/organization/members");
  const granted = await page.evaluate(async () => {
    const bootstrap = await (await fetch("/app/bootstrap")).json();
    const base = bootstrap.api_base;
    const members = await (await fetch(`${base}/members`)).json();
    const me = members.members.find((member) => member.user_id === bootstrap.actor.subject);
    if (me === undefined) return false;
    for (const project of bootstrap.projects) {
      const response = await fetch(`${base}/members/${encodeURIComponent(me.id)}/grants`, {
        method: "PUT",
        headers: { "Content-Type": "application/json", "X-CSRF-Token": bootstrap.csrf_token },
        body: JSON.stringify({
          project_id: project.id,
          write: true,
          runner: true,
          revoke: false,
          idempotency_key: `spec-runner-grant-${project.id}`,
        }),
      });
      if (!response.ok) return false;
    }
    return true;
  });
  expect(granted, "the fixture owner could be granted runner management").toBe(true);

  await openAs(page, "owner", "/fleet");
  await expect(page).toHaveURL(/\/settings\/runners$/);
  await page.getByRole("button", { name: "Add runner", exact: true }).click();
  await page.getByRole("menuitem", { name: "Manual", exact: true }).click();

  const dialog = page.getByRole("dialog");
  await expect(dialog.getByRole("heading", { name: "Enroll a runner" })).toBeVisible();
  await dialog.getByLabel("Runner scope").selectOption("projects");
  const projects = await page.evaluate(async () => (await (await fetch("/app/bootstrap")).json()).projects);
  expect(projects.length).toBeGreaterThan(0);
  for (const project of projects) {
    await dialog.getByRole("checkbox", { name: project.name, exact: true }).setChecked(project.id === hub.fixture.project_id);
  }
  await dialog.getByRole("radio", { name: "macOS", exact: true }).check();
  await dialog.getByRole("checkbox", { name: /Install it as a background service/ }).uncheck();
  await dialog.getByLabel("Name").fill("Build host");
  await dialog.getByLabel("Concurrency", { exact: true }).fill("1");
  await dialog.getByRole("radio", { name: "Sandbox", exact: true }).check();
  const enrollmentResponse = page.waitForResponse((response) => response.url().endsWith("/runner-enrollments") && response.request().method() === "POST");
  await dialog.getByRole("button", { name: "Create command" }).click();
  const response = await enrollmentResponse;
  expect(response.status()).toBe(201);
  expect(response.request().postDataJSON()).toEqual({
    scope: "projects",
    project_ids: [hub.fixture.project_id],
    operations: ["read", "collaborate", "claim", "heartbeat", "events"],
    ttl_seconds: 900,
  });

  await expect(dialog.getByRole("button", { name: "Copy the register command" })).toBeVisible({ timeout: 15_000 });
  await expect(dialog).toContainText("detent_••••••••");
  await expect(dialog.getByText(/Waiting for Build host to check in/)).toBeVisible();
  await dialog.getByRole("button", { name: "Show token" }).click();
  const registerCommand = dialog.getByText(/^detent hub runner register --url \S+ (--organization \S+ )?--token \S+ --name 'Build host' --isolation-tier sandbox$/);
  await expect(registerCommand).toBeVisible();
  const token = (await registerCommand.textContent()).match(/--token (\S+)/)[1];
  await dialog.getByRole("button", { name: "Hide token" }).click();
  expect(await dialog.innerHTML()).not.toContain(token);
  await page.keyboard.press("Escape");
  await expect(dialog).toHaveCount(0);
  await expect(page.getByRole("heading", { name: "Waiting to connect" })).toBeVisible();
  expect(await page.locator("body").innerHTML()).not.toContain(token);
  expect(errors, "console errors while enrolling a runner").toEqual([]);
});

test("the first-run setup wizard renders all four steps against the hub", async ({ page }) => {
  const errors = watchConsole(page);
  await openAs(page, "owner", `/projects/${hub.fixture.project_id}/setup`);

  const steps = page.getByRole("list", { name: "Setup steps" }).getByRole("listitem");
  await expect(steps).toHaveCount(4);
  await expect(steps.first()).toContainText("Runner");
  await expect(steps.locator('[aria-current="step"]')).toHaveCount(1);
  await page.getByRole("list", { name: "Setup steps" }).getByRole("button", { name: /Run files/ }).click();
  await expect(page.getByRole("heading", { level: 1, name: "Where should run files go?" })).toBeVisible();
  await expectNoSeriousAxeViolations(page, "/projects/:project/setup");
  expect(errors, "console errors on the wizard").toEqual([]);
});
