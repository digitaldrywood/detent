// @vitest-environment jsdom
import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";
import { deduplicateProviderCapacities, ProviderFreshness, ProviderUsage, usageBarTone, UsageWindowCell } from "../src/app/fleet/ProviderUsage";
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
});

describe("usageBarTone", () => {
  it.each([
    [0, false, "green"],
    [59.9, false, "green"],
    [60, false, "yellow"],
    [84.9, false, "yellow"],
    [85, false, "red"],
    [100, false, "red"],
    [40, true, "muted"],
    [95, true, "muted"],
    [undefined, false, "muted"],
  ] as const)("maps percent=%s dimmed=%s to %s", (percent, dimmed, expected) => {
    expect(usageBarTone(percent, dimmed)).toBe(expected);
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
