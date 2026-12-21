const { test: base, expect } = require("@playwright/test");
const { startEntryPreview } = require("./entry-preview");

const test = base.extend({
  entry: async ({}, use) => {
    const entry = await startEntryPreview({ fallback: true });
    try { await use(entry); } finally { await entry.stop(); }
  },
});
test.setTimeout(210_000);

const VIEWPORTS = [
  { name: "desktop", viewport: { width: 1440, height: 1100 } },
  { name: "mobile", viewport: { width: 390, height: 844 } },
];

for (const mode of ["denied", "stopped", "unavailable"]) {
  test(`${mode} uses the standalone sign-in surface on desktop and mobile`, async ({ page, entry }) => {
    const origin = entry.fixture.origin;
    const start = await page.request.get(`${origin}/auth/oidc/start?organization=org_alpha`, { maxRedirects: 0 });
    expect(start.status()).toBe(303);
    const state = new URL(start.headers().location).searchParams.get("state");
    const query = new URLSearchParams({ state, code: "user_alice:porg_alpha" });
    await page.goto(`${origin}/auth/oidc/callback?${query}`, { waitUntil: "domcontentloaded" });
    if (mode === "stopped") {
      expect((await page.request.post(`${origin}/__preview/stop-tenant`)).status()).toBe(204);
      const json = await page.request.get(`${origin}/organizations/org_alpha`, { headers: { Accept: "application/json" } });
      expect(json.status()).toBe(502);
      expect(await json.text()).toBe('{"code":"tenant_unavailable","message":"The organization is temporarily unavailable"}');
    }
    if (mode === "unavailable") {
      expect((await page.request.post(`${origin}/__preview/outage`)).status()).toBe(204);
    }
    const target = mode === "denied" ? "/platform" : mode === "stopped" ? "/organizations/org_alpha?tab=work&view=board" : "/organizations/org_alpha/organization?tab=work&view=board";
    for (const { viewport } of VIEWPORTS) {
      await page.setViewportSize(viewport);
      const response = await page.goto(`${origin}${target}`, { waitUntil: "domcontentloaded" });
      expect(response.status()).toBe(mode === "denied" ? 403 : mode === "stopped" ? 502 : 503);
      const card = page.getByRole("region", { name: mode === "denied" ? "Access unavailable" : "Temporarily unavailable" });
      await expect(card).toBeVisible();
      await expect(page.locator("script")).toHaveCount(0);
      await expect(page.locator("details")).toHaveCount(0);
      await expect(page.locator("nav")).toBeVisible();
      await expect(page.locator("nav")).toContainText("alice@example.test");
      await expect(card.locator("form")).toHaveAttribute("action", "/logout");
      await expect(card.locator("form")).toHaveAttribute("method", "post");
      await expect(card.locator('input[name="csrf"]')).not.toHaveValue("");
      if (mode === "denied") {
        await expect(card.getByRole("link", { name: "Return to organization" })).toHaveAttribute("href", "/organizations");
        await expect(card.getByRole("link", { name: "Sign in again" })).toHaveAttribute("href", "/organizations");
      } else {
        await expect(card.getByRole("link", { name: "Try again" })).toHaveAttribute("href", target);
      }
      await card.getByRole("button", { name: "Sign out" }).focus();
      await expect(card.getByRole("button", { name: "Sign out" })).toBeFocused();
    }
    const card = page.getByRole("region", { name: mode === "denied" ? "Access unavailable" : "Temporarily unavailable" });
    const csrf = await card.locator('input[name="csrf"]').inputValue();
    const cspRefusals = [];
    page.on("console", (message) => {
      if (message.text().includes("form-action")) cspRefusals.push(message.text());
    });
      const destination = await page.context().newCDPSession(page);
      await destination.send("Fetch.enable", {
        patterns: [{ urlPattern: "https://detent.build/", requestStage: "Request" }],
      });
      const interceptedDestination = new Promise((resolve) => destination.once("Fetch.requestPaused", resolve));
      const logoutResponse = page.waitForResponse(`${origin}/logout`);
      const destinationRequest = page.waitForRequest("https://detent.build/");
      await page.keyboard.press("Enter");
      const { requestId } = await interceptedDestination;
      await destination.send("Fetch.fulfillRequest", {
        requestId,
        responseCode: 200,
        responseHeaders: [{ name: "Content-Type", value: "text/html" }],
        body: Buffer.from("<!doctype html><title>Signed out</title><p>Signed out</p>").toString("base64"),
      });
      await destination.detach();
      const logout = await logoutResponse;
      expect(logout.request().method()).toBe("POST");
      expect(new URLSearchParams(logout.request().postData()).get("csrf")).toBe(csrf);
      expect(logout.status()).toBe(303);
      expect(logout.headers().location).toBe("https://detent.build");
      expect((await destinationRequest).isNavigationRequest()).toBe(true);
      await expect(page).toHaveURL("https://detent.build/");
      await expect(page.getByText("Signed out", { exact: true })).toBeVisible();
      expect(cspRefusals).toEqual([]);
      expect((await page.context().cookies(origin)).filter((cookie) => cookie.name === "detent_entry_session")).toEqual([]);
  });
}
