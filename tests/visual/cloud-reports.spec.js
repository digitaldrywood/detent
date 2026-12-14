const { test, expect } = require("@playwright/test");
const { startHostedHub, STARTUP_TIMEOUT_MS } = require("./hosted-hub");

let hub;
test.beforeAll(async () => {
  test.setTimeout(STARTUP_TIMEOUT_MS + 30_000);
  hub = await startHostedHub("cloud-reports");
});
test.afterAll(async () => {
  await hub?.stop();
});

const TABS = [
  { id: "overview", label: "Overview", path: "/reports", headline: "Headline metrics" },
  { id: "flow", label: "Flow", path: "/reports/flow", headline: "Flow headline" },
  { id: "quality", label: "Quality", path: "/reports/quality", headline: "Quality headline" },
  { id: "cost", label: "Cost", path: "/reports/cost", headline: "Cost headline" },
  { id: "failures", label: "Failures", path: "/reports/failures", headline: "Failures headline" },
];

test("Reports follows the project select and decodes the real read on every tab", async ({ page }) => {
  await page.goto(hub.fixture.accounts.owner);
  const response = await page.request.get(`${hub.fixture.url}/app/bootstrap`);
  const projects = (await response.json()).projects;
  expect(projects.length).toBeGreaterThan(1);
  for (const tab of TABS) {
    await page.goto(`${hub.fixture.url}${tab.path}`);
    await expect(page.getByTestId("reports-page").getByRole("region", { name: tab.headline, exact: true })).toBeVisible();
    await expect(page.getByTestId("reports-page")).not.toContainText("Reports are temporarily unavailable.");
  }
  await page.goto(`${hub.fixture.url}/reports/quality?range=90d`);
  await expect(page.getByRole("region", { name: "Quality headline" })).toBeVisible();
  await expect(page.getByTestId("reports-page")).not.toContainText("Reports are temporarily unavailable.");
  const next = projects.find((p) => p.id !== hub.fixture.project_id);
  const request = page.waitForRequest(
    (r) => r.url().includes("/reports?") && new URL(r.url()).searchParams.get("project") === next.id,
  );
  await page.getByRole("combobox", { name: "Project", exact: true }).click();
  await page.getByRole("option", { name: next.name, exact: true }).click();
  await request;
  await expect(page).toHaveURL(new RegExp(`/reports/quality\\?project=${next.id}&range=90d$`));
  await expect(page.getByRole("navigation", { name: "Reports breadcrumb" })).toContainText(next.name);
});
