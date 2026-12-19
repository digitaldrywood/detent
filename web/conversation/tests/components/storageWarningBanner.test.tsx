// @vitest-environment jsdom
import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";

import { ClientContext } from "../../src/app/client.ts";
import { StorageWarningBanner } from "../../src/app/StorageWarningBanner.tsx";
import { decodeAccountBootstrap } from "../../src/contracts/account.ts";
import accountFixture from "../../src/contracts/fixtures/account-bootstrap.json";
import type { ConversationClient } from "../../src/runtime/bootstrap.ts";

afterEach(cleanup);

function mount(storageWarning?: { used_bytes: number; allowance_bytes: number; message: string }): void {
  const account = decodeAccountBootstrap({
    ...accountFixture,
    plan: { id: "team", name: "Team", source: "base", window_ends_at: "2026-12-31T00:00:00Z", storage_warning: storageWarning },
  });
  render(
    <ClientContext.Provider value={{ http: { origin: "", apiBase: account.api_base, csrfToken: account.csrf_token }, account } as ConversationClient}>
      <StorageWarningBanner />
    </ClientContext.Provider>,
  );
}

describe("StorageWarningBanner", () => {
  it("stays hidden while the organization has storage room", () => {
    mount();
    expect(screen.queryByRole("alert")).toBeNull();
  });

  it.each([
    [950, "Storage is almost full"],
    [1000, "Storage is full"],
  ])("shows the hub message and a plan link at %i of 1000 bytes", (used, title) => {
    const message = "Storage is nearly used up. Upgrade the plan or delete issues.";
    mount({ used_bytes: used, allowance_bytes: 1000, message });
    expect(screen.getByRole("alert").textContent).toContain(title);
    expect(screen.getByRole("alert").textContent).toContain(message);
    expect(screen.getByRole("link", { name: "Review plan and usage" }).getAttribute("href")).toContain("/settings/billing");
  });
});
