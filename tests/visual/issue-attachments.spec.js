const { createHash, randomBytes } = require("node:crypto");
const { test, expect } = require("@playwright/test");
const { startHostedHub, STARTUP_TIMEOUT_MS } = require("./hosted-hub");

const png = Buffer.from("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+ip1sAAAAASUVORK5CYII=", "base64");
let hub;
test.beforeAll(async () => {
  test.setTimeout(STARTUP_TIMEOUT_MS + 30_000);
  hub = await startHostedHub("issue-attachments");
});
test.afterAll(async () => { await hub?.stop(); });

async function openIssue(page) {
  await page.goto(hub.fixture.accounts.owner);
  await page.goto(`${hub.fixture.url}/work/i/${hub.fixture.work_item}`);
  await expect(page.getByTestId("issue-body")).toBeVisible();
}

async function attachmentStore(page) {
  const files = new Map();
  const reads = [];
  await page.route("**/projects/*/attachments**", async (route) => {
    const request = route.request();
    const match = /\/projects\/([^/]+)\/attachments(?:\/(att_[a-f0-9]+))?$/.exec(new URL(request.url()).pathname);
    if (!match) return route.continue();
    const [, project, id] = match;
    if (request.method() === "POST") {
      expect(request.headers()["x-csrf-token"]).toBeTruthy();
      const name = /filename="([^"]+)"/.exec(request.postData() ?? "")?.[1];
      const image = name?.endsWith(".png");
      const file = { id: `att_${randomBytes(16).toString("hex")}`, project_id: project, name, content_type: image ? "image/png" : "text/plain", size: image ? png.length : 5, width: image ? 1 : 0, height: image ? 1 : 0 };
      const sha256 = createHash("sha256").update(image ? png : "hello").digest("hex");
      const seeded = await page.request.post(`${hub.fixture.url}/__preview/attachments`, { data: { ...file, sha256 } });
      expect(seeded.status(), await seeded.text()).toBe(201);
      files.set(file.id, file);
      return route.fulfill({ status: 201, json: file });
    }
    reads.push(request.url());
    const file = files.get(id);
    if (!file || file.project_id !== project) return route.fulfill({ status: 404 });
    return route.fulfill({ contentType: file.content_type, body: file.content_type.startsWith("image/") ? png : "hello" });
  });
  await page.route("**/projects/*/attachments/*/metadata", async (route) => {
    const [, project, id] = /\/projects\/([^/]+)\/attachments\/(att_[a-f0-9]+)\/metadata$/.exec(new URL(route.request().url()).pathname) ?? [];
    const file = files.get(id);
    return file?.project_id === project ? route.fulfill({ json: file }) : route.fulfill({ status: 404 });
  });
  return { files, reads };
}

async function transfer(editor, kind, name) {
  await editor.evaluate((element, { kind, name, data }) => {
    const bytes = Uint8Array.from(atob(data), (char) => char.charCodeAt(0));
    const transfer = new DataTransfer();
    transfer.items.add(new File([bytes], name, { type: "image/png" }));
    const event = kind === "paste" ? new ClipboardEvent("paste", { clipboardData: transfer, bubbles: true, cancelable: true }) : new DragEvent("drop", { dataTransfer: transfer, bubbles: true, cancelable: true });
    element.dispatchEvent(event);
  }, { kind, name, data: png.toString("base64") });
}

test("paste uploads a comment image, retains markdown across reload and expands it", async ({ page }) => {
  const store = await attachmentStore(page);
  await openIssue(page);
  await page.getByRole("tab", { name: "Timeline", exact: true }).click();
  const editor = page.getByRole("textbox", { name: "Comment", exact: true });
  await transfer(editor, "paste", "pasted.png");
  await expect(editor).toContainText(/!\[pasted.png\]\(attachment:att_/);
  await page.getByRole("button", { name: "Send message", exact: true }).click();
  const image = page.getByTestId("issue-comment-body").getByRole("button", { name: "Preview pasted.png" }).last();
  await expect(image).toBeVisible();
  await page.reload();
  await page.getByRole("tab", { name: "Timeline", exact: true }).click();
  await expect(image).toBeVisible();
  expect(await image.evaluate((node) => node.naturalWidth)).toBe(1);
  await image.click();
  await expect(page.getByRole("dialog", { name: "Expanded image preview" })).toBeVisible();
  expect(store.reads.every((url) => new URL(url).origin === new URL(hub.fixture.url).origin && url.includes(`/projects/${hub.fixture.project_id}/attachments/`))).toBe(true);
});

test("another project's attachment renders unavailable without requesting bytes", async ({ page }) => {
  const store = await attachmentStore(page);
  await openIssue(page);
  await page.getByRole("tab", { name: "Timeline", exact: true }).click();
  const id = `att_${randomBytes(16).toString("hex")}`;
  store.files.set(id, { id, project_id: "prj_other", name: "private.png", content_type: "image/png", size: png.length, width: 1, height: 1 });
  const metadataReads = [];
  page.on("request", (request) => { if (request.url().includes(id)) metadataReads.push(request.url()); });
  const marker = `Cross-project attachment ${id}`;
  await page.getByRole("textbox", { name: "Comment", exact: true }).fill(`${marker}\n\n![private](attachment:${id})`);
  await page.getByRole("button", { name: "Send message", exact: true }).click();
  const comment = page.getByTestId("issue-comment").filter({ hasText: marker });
  await expect(comment.getByTestId("attachment-unavailable")).toBeVisible();
  expect(metadataReads.length).toBeGreaterThan(0);
  expect(metadataReads.every((url) => new URL(url).origin === new URL(hub.fixture.url).origin && url.includes(`/projects/${hub.fixture.project_id}/attachments/`) && url.endsWith("/metadata"))).toBe(true);
  expect(store.reads.filter((url) => url.includes(id))).toEqual([]);
});

test("attach works in the issue body and new issue editors", async ({ page }) => {
  await attachmentStore(page);
  await openIssue(page);
  await page.getByRole("button", { name: "Edit body", exact: true }).click();
  const editor = page.getByRole("textbox", { name: "Issue body", exact: true });
  const bodyChooser = page.waitForEvent("filechooser");
  await page.getByTestId("issue-body").getByRole("button", { name: "Attach files", exact: true }).click();
  await (await bodyChooser).setFiles({ name: "body-attach.png", mimeType: "image/png", buffer: png });
  await expect(editor).toHaveValue(/attachment:att_/);
  await page.getByRole("button", { name: "Save body", exact: true }).click();
  await expect(page.getByTestId("issue-body").getByTestId("issue-attachment-image")).toBeVisible();

  await page.goto(`${hub.fixture.url}/work/p/${hub.fixture.project_id}`);
  await page.getByTestId("board-new-issue").click();
  const dialog = page.getByRole("dialog", { name: "New issue", exact: true });
  await dialog.getByLabel("Title", { exact: true }).fill("Ocean sunset");
  const body = dialog.getByLabel("What needs doing", { exact: true });
  await body.fill("## Acceptance criteria\nThe issue retains its attachment.\n## Must not break\nExisting issue attachments remain accessible.\n## How we know it worked\nOpen the created issue and view its attachment.\n");
  const dialogChooser = page.waitForEvent("filechooser");
  await dialog.getByRole("button", { name: "Attach files", exact: true }).click();
  await (await dialogChooser).setFiles({ name: "notes.txt", mimeType: "text/plain", buffer: Buffer.from("hello") });
  await expect(body).toHaveValue(/attachment:att_/);
  await dialog.getByRole("button", { name: "Create issue", exact: true }).click();
  await expect(dialog).toHaveCount(0);
  await page.getByTestId("issue-card").filter({ hasText: "Ocean sunset" }).getByTestId("issue-card-open").click();
  const chip = page.getByTestId("issue-body").getByTestId("issue-attachment-file");
  await expect(chip).toBeVisible();
  await expect(chip).toContainText("notes.txt");
  await expect(chip).toHaveAttribute("download", "notes.txt");
});

