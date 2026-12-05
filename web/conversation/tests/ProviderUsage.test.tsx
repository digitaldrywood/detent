// @vitest-environment jsdom
import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";
import { ProviderUsage, UsageWindowCell } from "../src/app/fleet/ProviderUsage";
import type { ProviderCapacity } from "../src/contracts/account";

afterEach(() => {
  cleanup();
});

const now = Date.parse("2026-12-04T21:00:00Z");

function makeCapacity(percentUsed: number | undefined): ProviderCapacity {
  return {
    provider: "anthropic",
    backend: "claude-design",
    account_alias: "example-account",
    billing: "subscription",
    availability: "unknown",
    observed_at: "2026-12-04T20:55:00Z",
    used: 0,
    state: "available",
    usage_windows: [
      {
        kind: "seven_day",
        percent_used: percentUsed,
        observed_at: "2026-12-04T20:55:00Z",
        reset_at: "2026-12-09T15:00:00Z",
      },
    ],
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
    unmount();

    render(<ProviderUsage capacity={capacity} now={now} />);
    expect(screen.getByText(wantDetail)).toBeTruthy();
  });
});
