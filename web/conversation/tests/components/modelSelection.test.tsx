// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { ModelSelectionSettings } from "../../src/app/account/ModelSelectionSettings.tsx";
import { AccountError } from "../../src/app/account/api.ts";
import type { CloudModelSelection, CloudSelection } from "../../src/contracts/account.ts";

const context = vi.hoisted(() => ({ api: { modelSelection: vi.fn(), saveModelSelection: vi.fn() } }));
vi.mock("../../src/app/account/context.ts", () => ({
  useAccountApi: () => context.api,
}));
vi.mock("../../src/app/client.ts", () => ({ useClient: () => ({ bootstrap: { preferences: { models: [
  { id: "gpt-6.1-sol", label: "Codex Sol", provider: "codex", default: true },
  { id: "gpt-6-astra", label: "Codex Astra", provider: "codex", default: false },
  { id: "gemini-4-neon-medium", label: "Gemini 4 Neon", provider: "antigravity", default: false },
  { id: "claude-fable-5-2", label: "Claude Fable", provider: "claude_code", default: false },
  { id: "example-model", label: "Example model", provider: "example", default: false },
] } } }) }));

const selection: CloudSelection = {
  enabled: true,
  stages: {
    plan: { model: "gpt-6-astra", effort: "low" },
    code: { model: "gpt-6.1-sol", effort: "high" },
    rework: { model: "gpt-6.1-sol", effort: "high" },
    review: {},
    merge: { model: "gpt-6.1-sol", effort: "high" },
    validator: { model: "gpt-6-astra", effort: "medium" },
    routine: { model: "gpt-6.1-sol", effort: "high" },
    security_audit: { model: "gpt-6.1-sol", effort: "high" },
  },
};
let response: CloudModelSelection;
beforeEach(() => {
  vi.clearAllMocks();
  vi.stubGlobal("PointerEvent", MouseEvent);
  response = { revision: "1", selection, effective: selection };
  context.api.modelSelection.mockImplementation(async () => response);
  context.api.saveModelSelection.mockImplementation(async (input: { selection: CloudSelection | null }) => {
    response = { revision: "2", selection: input.selection, effective: input.selection ?? selection };
    return response;
  });
});
afterEach(() => { cleanup(); vi.restoreAllMocks(); vi.unstubAllGlobals(); });

async function mount(props: { projectId?: string; canManage?: boolean } = {}) {
  render(<ModelSelectionSettings canManage={props.canManage ?? true} projectId={props.projectId} />);
  const user = userEvent.setup();
  if (props.projectId) await user.click(await screen.findByRole("button", { name: "Edit model selection" }));
  await screen.findByRole("table", { name: "Stages" });
  return user;
}
async function choose(user: ReturnType<typeof userEvent.setup>, label: string, option: string) {
  await user.click(screen.getByRole("combobox", { name: label }));
  await user.click(await screen.findByRole("option", { name: option }));
}
async function save(user: ReturnType<typeof userEvent.setup>) {
  await user.click(screen.getByRole("button", { name: "Save changes" }));
  await screen.findByText("Model selection saved.");
  return context.api.saveModelSelection.mock.calls.at(-1)![0].selection as CloudSelection;
}

describe("model selection settings", () => {
  it("renders only flat per-stage controls without complexity-ladder sections", async () => {
    await mount();
    expect(screen.queryByRole("table", { name: "Complexity levels" })).toBeNull();
    expect(screen.queryByRole("radiogroup", { name: "Unavailable model" })).toBeNull();
    const stageRows = within(screen.getByRole("table", { name: "Stages" })).getAllByRole("row").slice(1);
    expect(stageRows.map((row) => within(row).getAllByRole("cell")[0]?.textContent)).toEqual([
      "Plan", "Code", "Rework", "Review", "Merge", "Validator", "Routine", "Security audit",
    ]);
    expect(screen.getByText(/request_review/)).toBeTruthy();
  });

  it("edits stage model, effort ceiling, and custom model IDs", async () => {
    const user = await mount();
    await choose(user, "Plan stage model", "Codex Sol gpt-6.1-sol");
    await user.click(screen.getByRole("button", { name: "Plan stage effort ceiling: medium" }));
    const saved = await save(user);
    expect(saved.stages?.plan).toEqual({ model: "gpt-6.1-sol", effort: "medium" });

    await user.click(screen.getByRole("combobox", { name: "Code stage model" }));
    await user.type(await screen.findByRole("combobox", { name: "Search code stage model" }), "unlisted-id");
    await user.click(await screen.findByRole("option", { name: "Other model ID…" }));
    await user.clear(screen.getByRole("textbox", { name: "Code stage model: other model ID" }));
    await user.type(screen.getByRole("textbox", { name: "Code stage model: other model ID" }), "unlisted-id");
    await user.click(screen.getByRole("button", { name: "Use" }));
    await user.click(screen.getByRole("button", { name: "Code stage effort ceiling: default" }));
    const customSaved = await save(user);
    expect(customSaved.stages?.code).toEqual({ model: "unlisted-id", effort: "" });
  });

  it("configures per-stage backends and catalog models for cross-model review", async () => {
    const user = await mount();
    await choose(user, "Code stage backend", "Antigravity");
    await choose(user, "Review stage backend", "Claude Code");
    const saved = await save(user);
    expect(saved.stages?.code).toEqual({ backend: "antigravity", model: "gemini-4-neon-medium", effort: "high" });
    expect(saved.stages?.review).toEqual({ backend: "claude_code", model: "claude-fable-5-2" });

    await choose(user, "Review stage backend", "OpenCode");
    expect(screen.getByText("Choose an explicit model for Review when a stage backend is set.")).toBeTruthy();
    expect((screen.getByRole("button", { name: "Save changes" }) as HTMLButtonElement).disabled).toBe(true);

    await choose(user, "Review stage backend", "Default backend");
    expect(screen.queryByText("Choose an explicit model for Review when a stage backend is set.")).toBeNull();
    const cleared = await save(user);
    expect(cleared.stages?.review).toEqual({ backend: "" });
  });

  it("discards changes and removes the bar when values are restored", async () => {
    const user = await mount();
    const automatic = screen.getByRole("switch", { name: "Automatic model selection" });
    await user.click(automatic);
    expect(screen.getByRole("region", { name: "Unsaved model selection" })).toBeTruthy();
    await user.click(automatic);
    expect(screen.queryByRole("region", { name: "Unsaved model selection" })).toBeNull();
    await choose(user, "Plan stage model", "Default model");
    await user.click(screen.getByRole("button", { name: "Discard" }));
    expect(screen.getByRole("combobox", { name: "Plan stage model" }).textContent).toContain("Codex Astra");
    expect(context.api.saveModelSelection).not.toHaveBeenCalled();
  });

  it("starts inherited projects with a summary and opens the editor for an override", async () => {
    response = { ...response, selection: null };
    render(<ModelSelectionSettings projectId="project_a" canManage />);
    const user = userEvent.setup();
    await screen.findByText("Using organization default");
    expect(screen.queryByRole("table")).toBeNull();
    expect(screen.queryByRole("combobox")).toBeNull();
    expect(screen.queryByRole("button", { name: "Edit model selection" })).toBeNull();
    await user.click(screen.getByRole("switch", { name: "Override organization model selection" }));
    expect(screen.getByText("On · 7 stages")).toBeTruthy();
    expect(screen.queryByRole("table")).toBeNull();
    await user.click(screen.getByRole("button", { name: "Edit model selection" }));
    await screen.findByRole("table", { name: "Stages" });
    await user.click(screen.getByRole("switch", { name: "Automatic model selection" }));
    await user.click(screen.getByRole("button", { name: "Collapse" }));
    expect(screen.queryByRole("table")).toBeNull();
    expect(screen.getByRole("region", { name: "Unsaved model selection" })).toBeTruthy();
    await save(user);
    expect(context.api.saveModelSelection.mock.calls[0]![0]).toMatchObject({ projectId: "project_a", revision: "1", selection: { ...selection, enabled: false } });
  });

  it("saves null when disabling a project override and hides inherited controls", async () => {
    const user = await mount({ projectId: "project_a" });
    await user.click(screen.getByRole("switch", { name: "Override organization model selection" }));
    expect(screen.queryByRole("switch", { name: "Automatic model selection" })).toBeNull();
    expect(screen.getByText("Using organization default")).toBeTruthy();
    expect(screen.getByRole("link", { name: "Organization models" }).getAttribute("href")).toBe("/settings/organization/models");
    await save(user);
    expect(context.api.saveModelSelection.mock.calls[0]![0]).toMatchObject({ projectId: "project_a", revision: "1", selection: null });
  });

  it("refreshes a revision conflict and shows the existing message", async () => {
    const user = await mount();
    context.api.saveModelSelection.mockImplementation(async () => {
      const refreshed: CloudSelection = { ...selection, stages: { ...selection.stages, code: { model: "new-model", effort: "high" } } };
      response = { revision: "new", selection: refreshed, effective: refreshed };
      throw new AccountError({ status: 409, code: "revision_conflict", message: "Conflict" });
    });
    await user.click(screen.getByRole("switch", { name: "Automatic model selection" }));
    await user.click(screen.getByRole("button", { name: "Save changes" }));
    await screen.findByText("These settings changed. Review the latest values and save again.");
    expect(screen.getByRole("combobox", { name: "Code stage model" }).textContent).toContain("new-model");
    expect(screen.queryByRole("region", { name: "Unsaved model selection" })).toBeNull();
  });

  it("renders read-only values without mutation controls for members", async () => {
    await mount({ canManage: false });
    for (const control of screen.getAllByRole("combobox")) expect(control.hasAttribute("disabled")).toBe(true);
    fireEvent.click(screen.getByRole("switch", { name: "Automatic model selection" }));
    expect(screen.queryByRole("region", { name: "Unsaved model selection" })).toBeNull();
    expect(context.api.saveModelSelection).not.toHaveBeenCalled();
  });
});
