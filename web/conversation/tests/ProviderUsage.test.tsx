// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";
import {
  deduplicateProviderCapacities,
  ProviderCapacityCell,
  ProviderFreshness,
  ProviderUsage,
  usageBarTone,
  UsageWindowCell,
  windowElapsedPercent,
} from "../src/app/fleet/ProviderUsage";
import type { ProviderCapacity } from "../src/contracts/account";

afterEach(() => {
  cleanup();
});

const now = Date.parse("2026-12-04T21:00:00Z");

function makeCapacity(percentUsed: number | undefined, overrides: Partial<ProviderCapacity> = {}): ProviderCapacity {
  return {
    provider: "anthropic",
    backend: "claude",
    account_alias: "example-account",
    billing: "subscription",
    availability: "unknown",
    observed_at: "2026-12-04T20:55:00Z",
    used: 0,
    state: "ready",
    usage_windows: [
      {
        kind: "seven_day",
        percent_used: percentUsed,
        observed_at: "2026-12-04T20:55:00Z",
        reset_at: "2026-12-09T15:00:00Z",
      },
    ],
    ...overrides,
  };
}

describe("ProviderUsage percentage formatting", () => {
  it.each([
    { percentUsed: 55.00000000000001, wantCell: "55%", wantDetail: /55% used/ },
    { percentUsed: 0, wantCell: "0%", wantDetail: /0% used/ },
    { percentUsed: 100, wantCell: "100%", wantDetail: /100% used/ },
    { percentUsed: undefined, wantCell: "?", wantDetail: /Usage unknown/ },
  ])("formats $percentUsed cleanly", ({ percentUsed, wantCell, wantDetail }) => {
    const capacity = makeCapacity(percentUsed);
    const { unmount } = render(<UsageWindowCell capacity={capacity} kind="seven_day" now={now} />);
    expect(screen.getByText(wantCell)).toBeTruthy();
    if (percentUsed === undefined) {
      expect(screen.queryByRole("meter")).toBeNull();
    } else {
      expect(screen.getByRole("meter").getAttribute("aria-valuenow")).toBe(String(Math.round(percentUsed)));
    }
    unmount();

    render(<ProviderUsage capacity={capacity} now={now} />);
    expect(screen.getByText(wantDetail)).toBeTruthy();
  });
});

describe("deduplicateProviderCapacities", () => {
  it("keeps conflicting billing modes separate on the same provider and account", () => {
    const subscription = makeCapacity(40, { backend: "claude", account_label: "owner@example.com", billing: "subscription" });
    const apiKey = makeCapacity(undefined, { backend: "claude-api", account_label: "owner@example.com", billing: "api_key", usage_windows: [] });
    const result = deduplicateProviderCapacities([subscription, apiKey]);
    expect(result).toHaveLength(2);
    expect(result.map((item) => item.capacity.billing).sort()).toEqual(["api_key", "subscription"]);
  });

  it("does not merge unlabeled entries when multiple labeled accounts share the same alias regardless of order", () => {
    const first = makeCapacity(25, { backend: "claude", account_alias: "default", account_label: "one@example.com" });
    const second = makeCapacity(50, { backend: "claude", account_alias: "default", account_label: "two@example.com" });
    const unlabeledUpper = makeCapacity(75, { backend: "Build", account_alias: "default", account_label: undefined });
    const unlabeledLower = makeCapacity(80, { backend: "build", account_alias: "default", account_label: undefined });
    expect(deduplicateProviderCapacities([first, second, unlabeledUpper, unlabeledLower])).toHaveLength(4);
    expect(deduplicateProviderCapacities([unlabeledLower, unlabeledUpper, first, second])).toHaveLength(4);
  });

  it("prefers newer observed_at (including sub-millisecond precision) over an older numeric reading", () => {
    const staleNumeric = makeCapacity(90, {
      backend: "claude",
      account_alias: "default",
      usage_windows: [{ kind: "five_hour", percent_used: 90, observed_at: "2026-12-04T20:55:00.123100Z", reset_at: "2026-12-04T21:00:00Z" }],
    });
    const newerUnknown = makeCapacity(undefined, {
      backend: "claude-alt",
      account_alias: "default",
      usage_windows: [{ kind: "five_hour", percent_used: undefined, observed_at: "2026-12-04T20:55:00.123900Z", reset_at: "2026-12-05T01:00:00Z" }],
    });
    const result = deduplicateProviderCapacities([staleNumeric, newerUnknown]);
    expect(result).toHaveLength(1);
    expect(result[0]!.capacity.backend).toBe("claude");
    expect(result[0]!.capacity.usage_windows?.[0]?.percent_used).toBeUndefined();
    expect(result[0]!.capacity.usage_windows?.[0]?.observed_at).toBe("2026-12-04T20:55:00.123900Z");
  });

  it.each([
    {
      name: "signed-out",
      accountState: "signed_out" as const,
      designWindows: [],
      wantDesignPercent: undefined,
    },
    {
      name: "explicitly unknown",
      accountState: "unknown" as const,
      designWindows: [
        {
          kind: "seven_day",
          percent_used: 82,
          observed_at: "2026-12-04T20:56:00Z",
          reset_at: "2026-12-09T15:00:00Z",
        },
      ],
      wantDesignPercent: 82,
    },
    {
      name: "unlabeled signed-in",
      accountState: "signed_in" as const,
      designWindows: [
        {
          kind: "seven_day",
          percent_used: 77,
          observed_at: "2026-12-04T20:56:00Z",
          reset_at: "2026-12-09T15:00:00Z",
        },
      ],
      wantDesignPercent: 77,
    },
    {
      name: "unlabeled legacy",
      accountState: undefined,
      designWindows: [
        {
          kind: "seven_day",
          percent_used: 64,
          observed_at: "2026-12-04T20:56:00Z",
          reset_at: "2026-12-09T15:00:00Z",
        },
      ],
      wantDesignPercent: 64,
    },
  ])("keeps a $name separately named backend distinct from a signed-in backend sharing the same alias", ({ accountState, designWindows, wantDesignPercent }) => {
    const signedIn = makeCapacity(35, {
      backend: "claude",
      account_alias: "mac-studio",
      account_label: "operator@example.com",
      account_state: "signed_in",
    });
    const design = makeCapacity(undefined, {
      backend: "claude-design",
      account_alias: "mac-studio",
      account_label: undefined,
      account_state: accountState,
      billing: "unknown",
      usage_windows: designWindows,
    });
    const result = deduplicateProviderCapacities([signedIn, design]);
    expect(result).toHaveLength(2);
    const byBackend = new Map(result.map((entry) => [entry.capacity.backend, entry.capacity]));
    expect(byBackend.get("claude")?.account_label).toBe("operator@example.com");
    expect(byBackend.get("claude")?.account_state).toBe("signed_in");
    expect(byBackend.get("claude")?.usage_windows?.[0]?.percent_used).toBe(35);
    expect(byBackend.get("claude-design")?.account_state).toBe(accountState);
    expect(byBackend.get("claude-design")?.account_label).toBeUndefined();
    expect(byBackend.get("claude-design")?.usage_windows?.[0]?.percent_used).toBe(wantDesignPercent);
  });
});

describe("usageBarTone", () => {
  it.each([
    [0, false, undefined, "green"],
    [59.9, false, undefined, "green"],
    [60, false, undefined, "yellow"],
    [84.9, false, undefined, "yellow"],
    [85, false, undefined, "red"],
    [100, false, undefined, "red"],
    [40, true, undefined, "muted"],
    [95, true, undefined, "muted"],
    [undefined, false, undefined, "muted"],
    [80, false, 80, "green"],
    [85, false, 80, "green"],
    [86, false, 80, "yellow"],
    [62, false, 43, "yellow"],
    [63, false, 43, "red"],
    [100, false, 99, "red"],
    [95, true, 43, "muted"],
  ] as const)("maps percent=%s dimmed=%s elapsed=%s to %s", (percent, dimmed, elapsed, expected) => {
    expect(usageBarTone(percent, dimmed, elapsed)).toBe(expected);
  });
});

describe("windowElapsedPercent and ProviderCapacityCell pace/reset display", () => {
  it.each([
    { kind: "weekly", resetOffsetMs: 4 * 24 * 60 * 60 * 1000, expected: 43 },
    { kind: "seven_day", resetOffsetMs: 3.5 * 24 * 60 * 60 * 1000, expected: 50 },
    { kind: "five_hour", resetOffsetMs: 2.5 * 60 * 60 * 1000, expected: 50 },
    { kind: "weekly", resetOffsetMs: -1000, expected: null },
    { kind: "weekly", resetOffsetMs: 8 * 24 * 60 * 60 * 1000, expected: null },
    { kind: "unknown_kind", resetOffsetMs: 3 * 60 * 60 * 1000, expected: null },
  ])("computes elapsed pace for $kind", ({ kind, resetOffsetMs, expected }) => {
    const resetAt = new Date(now + resetOffsetMs).toISOString();
    expect(windowElapsedPercent({ kind, reset_at: resetAt }, now)).toBe(expected);
  });

  it("renders inline pace marker and reset countdown for five_hour and weekly rows", () => {
    const capacity = makeCapacity(undefined, {
      usage_windows: [
        {
          kind: "five_hour",
          percent_used: 20,
          observed_at: "2026-12-04T20:59:30Z",
          reset_at: new Date(now + 2 * 60 * 60 * 1000).toISOString(),
        },
        {
          kind: "weekly",
          percent_used: 61,
          observed_at: "2026-12-04T20:59:30Z",
          reset_at: new Date(now + 4 * 24 * 60 * 60 * 1000).toISOString(),
        },
      ],
    });
    const { container } = render(
      <ProviderCapacityCell runnerName="Example host" capacity={capacity} aliases={[]} now={now} />,
    );
    const fiveHourRow = container.querySelector('[data-usage-window="five_hour"]')!;
    expect(fiveHourRow.querySelector('[data-pace-marker="60"]')).toBeTruthy();
    expect(fiveHourRow.querySelector("[data-reset-countdown]")?.textContent).toBe("2h");

    const weeklyRow = container.querySelector('[data-usage-window="weekly"]')!;
    expect(weeklyRow.querySelector('[data-pace-marker="43"]')).toBeTruthy();
    expect(weeklyRow.querySelector("[data-reset-countdown]")?.textContent).toBe("4d");
  });

  it("pins and dismisses provider details on click/tap for touch devices", async () => {
    const capacity = makeCapacity(42, {
      account_label: "operator@example.com",
      usage_windows: [
        {
          kind: "weekly",
          percent_used: 42,
          observed_at: "2026-12-04T20:59:30Z",
          reset_at: new Date(now + 4 * 24 * 60 * 60 * 1000).toISOString(),
        },
      ],
    });
    render(
      <ProviderCapacityCell runnerName="Example host" capacity={capacity} aliases={["claude-alt"]} now={now} />,
    );
    const trigger = screen.getByRole("button", {
      name: "claude · Subscription · operator@example.com · Alias: claude-alt",
    });
    expect(trigger.querySelector("[data-provider-account]")?.textContent).toBe("operator@example.com");
    expect(trigger.querySelector('[data-usage-window="weekly"]')).toBeTruthy();
    expect(document.querySelector('[data-slot="popover-popup"]')).toBeNull();

    fireEvent.click(trigger);
    expect(await screen.findByText(/Alias: claude-alt/)).toBeTruthy();
    expect(screen.getByText(/Resets in 4d/)).toBeTruthy();
    expect(document.querySelector('[data-slot="popover-popup"]')?.textContent).toContain("Account: operator@example.com");
    expect(document.querySelector('[data-slot="tooltip-popup"]')).toBeNull();

    fireEvent.click(trigger);
    await waitFor(() => {
      expect(document.querySelector('[data-slot="popover-popup"]')).toBeNull();
    });
    expect(trigger.querySelector("[data-provider-account]")?.textContent).toBe("operator@example.com");
  });

  it.each([
    { accountState: "signed_out" as const, windows: [], wantText: "Not signed in" },
    { accountState: "unknown" as const, windows: [], wantText: "Account unknown" },
    {
      accountState: "unknown" as const,
      windows: [
        {
          kind: "five_hour",
          percent_used: 34,
          observed_at: "2026-12-04T20:59:30Z",
          reset_at: new Date(now + 2 * 60 * 60 * 1000).toISOString(),
        },
      ],
      wantText: "Account unknown",
    },
  ])("renders $accountState account state inline and in the provider detail", async ({ accountState, windows, wantText }) => {
    const capacity = makeCapacity(undefined, {
      backend: "claude-design",
      billing: windows.length > 0 ? "subscription" : "unknown",
      account_label: undefined,
      account_state: accountState,
      usage_windows: windows,
    });
    render(
      <ProviderCapacityCell runnerName="Example host" capacity={capacity} aliases={[]} now={now} />,
    );
    const trigger = screen.getByRole("button", {
      name: `claude-design · ${windows.length > 0 ? "Subscription" : "Billing unknown"} · ${wantText}`,
    });
    expect(trigger.querySelector("[data-provider-account]")?.textContent).toContain(wantText);
    if (windows.length > 0) {
      expect(trigger.querySelector('[data-usage-window="five_hour"]')).toBeTruthy();
    }
    fireEvent.click(trigger);
    expect((await screen.findAllByText(wantText)).length).toBeGreaterThanOrEqual(1);
    expect(document.querySelector('[data-slot="popover-popup"]')?.textContent).toContain(`Account: ${wantText}`);
  });
});

describe("ProviderUsage hourly freshness", () => {
  it("stays fresh between hourly polls with future reset and marks stale after a missed refresh or reset expiry", () => {
    const betweenPolls = makeCapacity(42, {
      observed_at: new Date(now - 55 * 60 * 1000).toISOString(),
      usage_windows: [{
        kind: "five_hour",
        percent_used: 42,
        observed_at: new Date(now - 55 * 60 * 1000).toISOString(),
        reset_at: new Date(now + 2 * 60 * 60 * 1000).toISOString(),
      }],
    });
    const { rerender } = render(<>
      <UsageWindowCell capacity={betweenPolls} kind="five_hour" now={now} />
      <ProviderFreshness capacity={betweenPolls} now={now} />
      <ProviderUsage capacity={betweenPolls} now={now} />
    </>);
    expect(screen.getByRole("meter").getAttribute("aria-label")).toBe("five hour · 42% used");
    expect(screen.getByLabelText("Observed 55 minutes ago")).toBeTruthy();
    expect(screen.queryByText("Stale")).toBeNull();

    const missedRefresh = makeCapacity(42, {
      observed_at: new Date(now - 2 * 60 * 60 * 1000).toISOString(),
      usage_windows: [{
        kind: "five_hour",
        percent_used: 42,
        observed_at: new Date(now - 2 * 60 * 60 * 1000).toISOString(),
        reset_at: new Date(now + 2 * 60 * 60 * 1000).toISOString(),
      }],
    });
    rerender(<>
      <UsageWindowCell capacity={missedRefresh} kind="five_hour" now={now} />
      <ProviderFreshness capacity={missedRefresh} now={now} />
      <ProviderUsage capacity={missedRefresh} now={now} />
    </>);
    expect(screen.getByRole("meter").getAttribute("aria-label")).toBe("five hour · 42% used · Stale");
    expect(screen.getByLabelText("Stale · observed 2 hours ago")).toBeTruthy();
    expect(screen.getByText("Stale")).toBeTruthy();

    const resetExpired = makeCapacity(42, {
      observed_at: new Date(now - 30 * 1000).toISOString(),
      usage_windows: [{
        kind: "five_hour",
        percent_used: 42,
        observed_at: new Date(now - 30 * 1000).toISOString(),
        reset_at: new Date(now).toISOString(),
      }],
    });
    rerender(<>
      <UsageWindowCell capacity={resetExpired} kind="five_hour" now={now} />
      <ProviderFreshness capacity={resetExpired} now={now} />
      <ProviderUsage capacity={resetExpired} now={now} />
    </>);
    expect(screen.getByRole("meter").getAttribute("aria-label")).toBe("five hour · 42% used · Stale");
    expect(screen.getByLabelText(/^Stale · observed/)).toBeTruthy();
    expect(screen.getByText("Stale")).toBeTruthy();
  });
});
