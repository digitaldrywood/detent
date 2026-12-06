// @vitest-environment jsdom
import React from "react";
import { cleanup, render, screen, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { CapacityPanel } from "../src/app/fleet/CapacityPanel";
import { ProviderAccountCell, ProviderUsage, UsageWindowCell } from "../src/app/fleet/ProviderUsage";
import type { FleetRunner, ProviderCapacity } from "../src/contracts/account";

vi.mock("@tanstack/react-router", () => ({
  Link: ({ to, children, ...props }: { to: string; children: React.ReactNode }) => <a href={to} {...props}>{children}</a>,
}));

afterEach(() => {
  cleanup();
});

const now = Date.parse("2026-12-04T21:00:00Z");

function makeCapacity(percentUsed: number | undefined, overrides: Partial<ProviderCapacity> = {}): ProviderCapacity {
  return {
    provider: "anthropic",
    backend: "claude-design",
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
    unmount();

    render(<ProviderUsage capacity={capacity} now={now} />);
    expect(screen.getByText(wantDetail)).toBeTruthy();
  });
});

describe("ProviderAccountCell and CapacityPanel account display", () => {
  it.each([
    { identity: "operator@example.com", wantText: "operator@example.com", wantState: "known" },
    { identity: "unauthenticated", wantText: "Not signed in", wantState: "unauthenticated" },
    { identity: undefined, wantText: "Unknown", wantState: "unknown" },
  ])("renders account identity state $wantState", ({ identity, wantText, wantState }) => {
    render(<ProviderAccountCell capacity={makeCapacity(10, { account_identity: identity })} />);
    const el = screen.getByText(wantText);
    expect(el.getAttribute("data-account-identity")).toBe(wantState);
  });

  it("renders logged-in account identity and usage windows for all configured backends", () => {
    const runner: FleetRunner = {
      id: "runner_one",
      machine_id: "machine_one",
      display_name: "Example Studio",
      hostname: "example-studio",
      health: "online",
      state: "active",
      os: "darwin",
      architecture: "arm64",
      host_capacity: 8,
      host_used: 2,
      capacity_limit: 8,
      reported_capacity: 8,
      last_heartbeat_at: "2026-12-04T20:59:30Z",
      leases: [],
      provider_capacity: [
        makeCapacity(84, {
          provider: "google",
          backend: "antigravity",
          account_identity: "gemini-ops@example.com",
          usage_windows: [
            { kind: "five_hour", percent_used: 28, observed_at: "2026-12-04T20:59:00Z", reset_at: "2026-12-05T00:00:00Z" },
            { kind: "weekly", percent_used: 84, observed_at: "2026-12-04T20:59:00Z", reset_at: "2026-12-08T23:00:00Z" },
          ],
        }),
        makeCapacity(32, {
          provider: "anthropic",
          backend: "claude",
          account_identity: "claude-ops@example.com",
          usage_windows: [
            { kind: "five_hour", percent_used: 12, observed_at: "2026-12-04T20:59:00Z", reset_at: "2026-12-05T00:00:00Z" },
            { kind: "seven_day", percent_used: 32, observed_at: "2026-12-04T20:59:00Z", reset_at: "2026-12-09T15:00:00Z" },
          ],
        }),
        makeCapacity(45, {
          provider: "anthropic",
          backend: "claude-design",
          account_identity: "design@example.com",
          usage_windows: [
            { kind: "seven_day", percent_used: 45, observed_at: "2026-12-04T20:59:00Z", reset_at: "2026-12-09T15:00:00Z" },
          ],
        }),
        makeCapacity(18, {
          provider: "openai",
          backend: "codex",
          account_identity: "codex@example.com",
          usage_windows: [
            { kind: "five_hour", percent_used: 15, observed_at: "2026-12-04T20:59:00Z", reset_at: "2026-12-05T00:00:00Z" },
            { kind: "weekly", percent_used: 18, observed_at: "2026-12-04T20:59:00Z", reset_at: "2026-12-09T15:00:00Z" },
          ],
        }),
      ],
    };
    render(<CapacityPanel runners={[runner]} now={now} />);
    expect(screen.getByRole("columnheader", { name: "Account" })).toBeTruthy();
    for (const [backend, email, pct] of [
      ["antigravity", "gemini-ops@example.com", "84%"],
      ["claude", "claude-ops@example.com", "32%"],
      ["claude-design", "design@example.com", "45%"],
      ["codex", "codex@example.com", "18%"],
    ] as const) {
      const row = screen.getByRole("row", { name: `Example Studio ${backend} provider capacity` });
      expect(within(row).getByText(email)).toBeTruthy();
      expect(within(row).getByText(pct)).toBeTruthy();
    }
  });

  it("expands multi-profile provider capacities into separate account rows", () => {
    const runner: FleetRunner = {
      id: "runner_multi",
      machine_id: "machine_multi",
      display_name: "Multi Profile Studio",
      hostname: "multi-studio.local",
      state: "active",
      health: "online",
      os: "darwin",
      architecture: "arm64",
      host_capacity: 4,
      host_used: 1,
      capacity_limit: 4,
      reported_capacity: 4,
      last_heartbeat_at: "2026-12-04T20:59:30Z",
      leases: [],
      provider_capacity: [
        makeCapacity(undefined, {
          provider: "google",
          backend: "antigravity",
          account_identity: undefined,
          usage_windows: undefined,
          profiles: [
            {
              billing: "subscription",
              account_identity: "alice@example.com",
              usage_windows: [{ kind: "seven_day", percent_used: 25, observed_at: "2026-12-04T20:59:00Z", reset_at: "2026-12-09T15:00:00Z" }],
            },
            {
              billing: "subscription",
              account_identity: "bob@example.com",
              usage_windows: [{ kind: "seven_day", percent_used: 75, observed_at: "2026-12-04T20:59:00Z", reset_at: "2026-12-10T15:00:00Z" }],
            },
          ],
        }),
      ],
    };
    render(<CapacityPanel runners={[runner]} now={now} />);
    const rows = screen.getAllByRole("row", { name: "Multi Profile Studio antigravity provider capacity" });
    expect(rows).toHaveLength(2);
    expect(within(rows[0]!).getByText("alice@example.com")).toBeTruthy();
    expect(within(rows[0]!).getByText("25%")).toBeTruthy();
    expect(within(rows[1]!).getByText("bob@example.com")).toBeTruthy();
    expect(within(rows[1]!).getByText("75%")).toBeTruthy();
  });
});
